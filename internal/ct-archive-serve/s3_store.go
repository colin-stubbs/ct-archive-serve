package ctarchiveserve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Options configures an S3Store.
type S3Options struct {
	// Endpoint is the S3 endpoint URL; its scheme selects TLS, e.g.
	// "https://s3.example.net" or "http://weed0.example.net:8333".
	Endpoint string
	Bucket   string
	// Prefix is the key prefix under which the archive folders live, without
	// leading or trailing slash. Empty means the bucket root.
	Prefix string
	Region string
	// AccessKey and SecretKey sign requests. Both empty means anonymous
	// requests, which some stores allow for reads but not for listing.
	AccessKey, SecretKey string
	// PathStyle selects path-style addressing (bucket in the path), which
	// self-hosted stores usually need.
	PathStyle bool
	// MaxConns bounds the idle keep-alive connections to the endpoint.
	MaxConns int
	// Timeout bounds each request, including reading its response body.
	Timeout time.Duration
	// MaxRetries is the most attempts per request, including the first;
	// 1 disables retries and 0 means 3. Retries stay within Timeout.
	MaxRetries int
	// ListTimeout bounds one ListFolders call, across all its pages. 0
	// means 5 minutes.
	ListTimeout time.Duration
	// Metrics, if not nil, receives a count and duration per request, and
	// the bytes read.
	Metrics *Metrics
}

// NewS3StoreFromConfig builds an S3Store from cfg. Without credentials,
// requests are anonymous.
func NewS3StoreFromConfig(cfg S3Config, metrics *Metrics) (*S3Store, error) {
	opts := S3Options{
		Endpoint:    cfg.Endpoint,
		Bucket:      cfg.Bucket,
		Prefix:      cfg.Prefix,
		Region:      cfg.Region,
		PathStyle:   cfg.PathStyle,
		MaxConns:    cfg.MaxConns,
		Timeout:     cfg.Timeout,
		AccessKey:   cfg.AccessKey,
		MaxRetries:  cfg.MaxRetries,
		ListTimeout: cfg.ListTimeout,
		SecretKey:   string(cfg.SecretKey),
		Metrics:     metrics,
	}
	return NewS3Store(opts)
}

// S3Store serves ZIP parts from objects in an S3 bucket, with one ranged GET
// per read. It implements PartStore and PartLister. Keys are
// <prefix>/<folder>/NNN.zip.
type S3Store struct {
	core    minio.Core
	opts    S3Options
	timeout time.Duration
}

// NewS3Store returns an S3Store for opts.
func NewS3Store(opts S3Options) (*S3Store, error) {
	u, err := url.Parse(opts.Endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("s3 endpoint %q: want http(s)://host[:port]", opts.Endpoint)
	}
	if opts.Bucket == "" {
		return nil, errors.New("s3 bucket is required")
	}
	if (opts.AccessKey == "") != (opts.SecretKey == "") {
		return nil, errors.New("s3 access key and secret key must be set together")
	}
	opts.Prefix = strings.Trim(opts.Prefix, "/")
	if opts.MaxConns <= 0 {
		opts.MaxConns = 256
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 10 * time.Second
	}
	if opts.MaxRetries <= 0 {
		opts.MaxRetries = 3
	}
	if opts.ListTimeout <= 0 {
		opts.ListTimeout = 5 * time.Minute
	}

	secure := u.Scheme == "https"
	transport, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, fmt.Errorf("s3 transport: %w", err)
	}
	transport.MaxIdleConns = opts.MaxConns
	transport.MaxIdleConnsPerHost = opts.MaxConns

	creds := credentials.NewStatic("", "", "", credentials.SignatureAnonymous)
	if opts.AccessKey != "" {
		creds = credentials.NewStaticV4(opts.AccessKey, opts.SecretKey, "")
	}
	lookup := minio.BucketLookupAuto
	if opts.PathStyle {
		lookup = minio.BucketLookupPath
	}
	core, err := minio.NewCore(u.Host, &minio.Options{
		Creds:        creds,
		Secure:       secure,
		Transport:    transport,
		Region:       opts.Region,
		BucketLookup: lookup,
		MaxRetries:   opts.MaxRetries,
	})
	if err != nil {
		return nil, fmt.Errorf("s3 client: %w", err)
	}
	return &S3Store{core: *core, opts: opts, timeout: opts.Timeout}, nil
}

// String describes the store in logs. It never includes credentials.
func (s *S3Store) String() string {
	return fmt.Sprintf("s3:%s/%s/%s", strings.TrimSuffix(s.opts.Endpoint, "/"), s.opts.Bucket, s.opts.Prefix)
}

// Open stats the object key and returns it as a Part. The object's ETag pins
// later reads to this version of the object.
func (s *S3Store) Open(ctx context.Context, key string) (Part, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	start := time.Now()
	info, err := s.core.StatObject(ctx, s.opts.Bucket, key, minio.StatObjectOptions{})
	err = s.observe("stat", key, start, err)
	if err != nil {
		return nil, err
	}
	return &s3Part{s: s, key: key, size: info.Size, etag: info.ETag}, nil
}

// ListFolders lists <prefix>/<folder>/NNN.zip objects and groups them by
// folder. The whole listing, every page, must finish within ListTimeout; a
// listing that fails part way returns an error, never a partial result.
func (s *S3Store) ListFolders(ctx context.Context) ([]ArchiveFolder, error) {
	ctx, cancel := context.WithTimeout(ctx, s.opts.ListTimeout)
	defer cancel()
	base := ""
	if s.opts.Prefix != "" {
		base = s.opts.Prefix + "/"
	}
	parts := map[string][]int{}
	start := time.Now()
	for obj := range s.core.Client.ListObjects(ctx, s.opts.Bucket, minio.ListObjectsOptions{Prefix: base, Recursive: true}) {
		if obj.Err != nil {
			return nil, s.observe("list", base, start, obj.Err)
		}
		folder, name, ok := strings.Cut(strings.TrimPrefix(obj.Key, base), "/")
		if !ok || folder == "" || strings.Contains(name, "/") {
			continue
		}
		if n, ok := parsePartName(name); ok {
			parts[folder] = append(parts[folder], n)
		}
	}

	s.opts.Metrics.ObserveS3Request("list", "ok", time.Since(start))

	out := make([]ArchiveFolder, 0, len(parts))
	for folder, ns := range parts {
		sort.Ints(ns)
		out = append(out, ArchiveFolder{Name: folder, Path: base + folder, Parts: ns})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// observe records a request that started at start, and wraps its err,
// mapping a missing object to ErrNotFound and an ETag mismatch to
// ErrPartChanged. A listing counts as one request,
// however many pages it took.
func (s *S3Store) observe(op, key string, start time.Time, err error) error {
	result := "ok"
	if err != nil {
		resp := minio.ToErrorResponse(err)
		switch {
		case resp.StatusCode == http.StatusNotFound || resp.Code == minio.NoSuchKey:
			result = "not_found"
			err = fmt.Errorf("%w: s3 %s %s: %w", ErrNotFound, op, key, err)
		case resp.StatusCode == http.StatusPreconditionFailed:
			result = "changed"
			err = fmt.Errorf("%w: s3 %s %s: %w", ErrPartChanged, op, key, err)
		default:
			result = "error"
			err = fmt.Errorf("s3 %s %s: %w", op, key, err)
		}
	}
	s.opts.Metrics.ObserveS3Request(op, result, time.Since(start))
	return err
}

// s3Part is one object, read with ranged GETs that must match its ETag.
type s3Part struct {
	s    *S3Store
	key  string
	size int64
	etag string
}

func (p *s3Part) ReadAt(ctx context.Context, b []byte, off int64) error {
	rc, err := p.OpenRange(ctx, off, int64(len(b)))
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	if _, err := io.ReadFull(rc, b); err != nil {
		return fmt.Errorf("s3 read %s at %d: %w", p.key, off, err)
	}
	return nil
}

// OpenRange issues one GET for bytes [off, off+n). If the object no longer
// has the ETag it had when opened, the store answers 412 and the read fails,
// so the caller reloads the part's index.
func (p *s3Part) OpenRange(ctx context.Context, off, n int64) (io.ReadCloser, error) {
	if n == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	if off < 0 || n < 0 || off+n > p.size {
		return nil, fmt.Errorf("s3 read %s: range %d+%d outside %d bytes", p.key, off, n, p.size)
	}
	opts := minio.GetObjectOptions{}
	if err := opts.SetRange(off, off+n-1); err != nil {
		return nil, fmt.Errorf("s3 range: %w", err)
	}
	if p.etag != "" {
		if err := opts.SetMatchETag(p.etag); err != nil {
			return nil, fmt.Errorf("s3 etag: %w", err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, p.s.timeout)
	start := time.Now()
	body, _, _, err := p.s.core.GetObject(ctx, p.s.opts.Bucket, p.key, opts)
	if err = p.s.observe("get", p.key, start, err); err != nil {
		cancel()
		return nil, err
	}
	return &s3Body{ReadCloser: body, cancel: cancel, metrics: p.s.opts.Metrics}, nil
}

func (p *s3Part) Size() int64     { return p.size }
func (p *s3Part) Version() string { return p.etag }
func (p *s3Part) Close() error    { return nil }

// s3Body is a response body that counts the bytes read, and ends the
// request's context when it is closed.
type s3Body struct {
	io.ReadCloser
	cancel  context.CancelFunc
	metrics *Metrics
}

func (c *s3Body) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.metrics.AddS3BytesRead(n)
	return n, err //nolint:wrapcheck // io.EOF must reach the caller unwrapped
}

func (c *s3Body) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	if err != nil {
		return fmt.Errorf("close s3 body: %w", err)
	}
	return nil
}

var (
	_ PartStore  = (*S3Store)(nil)
	_ PartLister = (*S3Store)(nil)
	_ Part       = (*s3Part)(nil)
)
