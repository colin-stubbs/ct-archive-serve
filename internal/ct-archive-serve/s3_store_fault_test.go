package ctarchiveserve

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// s3Op classifies an S3 request the way S3Store's metrics do.
func s3Op(r *http.Request) string {
	switch {
	case r.Method == http.MethodHead:
		return "stat"
	case r.URL.Query().Has("list-type") || r.URL.Query().Has("prefix") || r.URL.Query().Has("location"):
		return "list"
	default:
		return "get"
	}
}

// fault is an injected failure: a delay, then a status (0 passes the request
// on, after the delay, to the fake).
type fault struct {
	status int
	delay  time.Duration
}

// faultyS3 is an in-process fake S3 (gofakes3) behind a middleware that can
// fail or delay requests by operation, and that records what it saw.
type faultyS3 struct {
	url string

	mu     sync.Mutex
	faults map[string]fault // by s3Op; "list-page2" fails only continued listings
	seen   []*http.Request
	counts map[string]int

	listPageSize atomic.Int32 // >0 forces paged listings of this size
}

// newFaultyS3 starts a fake S3 with bucket "archive" holding one valid part,
// ct/beta/000.zip, plus `extra` more one-part folders ct/fNNN/000.zip.
func newFaultyS3(t *testing.T, extra int) *faultyS3 {
	t.Helper()
	backend := s3mem.New()
	if err := backend.CreateBucket("archive"); err != nil {
		t.Fatal(err)
	}
	fs := &faultyS3{faults: map[string]fault{}, counts: map[string]int{}}
	fake := gofakes3.New(backend).Server()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := s3Op(r)
		q := r.URL.Query()
		if op == "list" && fs.listPageSize.Load() > 0 && q.Has("list-type") {
			q.Set("max-keys", strconv.Itoa(int(fs.listPageSize.Load())))
			r.URL.RawQuery = q.Encode()
		}
		fs.mu.Lock()
		fs.seen = append(fs.seen, r.Clone(r.Context()))
		fs.counts[op]++
		f, ok := fs.faults[op]
		if !ok && op == "list" && q.Get("continuation-token") != "" {
			f, ok = fs.faults["list-page2"]
		}
		fs.mu.Unlock()
		if ok {
			select {
			case <-time.After(f.delay):
			case <-r.Context().Done():
				return
			}
			if f.status != 0 {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(f.status)
				_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>injected %d</Message></Error>`, f.status)
				return
			}
		}
		fake.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	fs.url = ts.URL

	client, err := minio.New(strings.TrimPrefix(ts.URL, "http://"), &minio.Options{
		Creds: credentials.NewStaticV4("test", "test", ""), BucketLookup: minio.BucketLookupPath,
	})
	if err != nil {
		t.Fatal(err)
	}
	put := func(key string, b []byte) {
		if _, err := client.PutObject(t.Context(), "archive", key, bytes.NewReader(b), int64(len(b)), minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	mustWriteZipEntry(t, zw, "checkpoint", zip.Store, []byte("beta checkpoint\n"))
	mustWriteZipEntry(t, zw, "tile/data/000", zip.Deflate, tileLikePayload(20_000))
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	put("ct/beta/000.zip", buf.Bytes())
	for i := range extra {
		put(fmt.Sprintf("ct/f%03d/000.zip", i), buf.Bytes())
	}
	fs.reset()
	return fs
}

func (fs *faultyS3) set(op string, f fault) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.faults[op] = f
}

func (fs *faultyS3) reset() {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	fs.faults = map[string]fault{}
	fs.seen = nil
	fs.counts = map[string]int{}
}

func (fs *faultyS3) count(op string) int {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.counts[op]
}

func (fs *faultyS3) requests() []*http.Request {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return append([]*http.Request(nil), fs.seen...)
}

// store returns an S3Store over the fake with the given options; Endpoint,
// Bucket and Prefix are filled in.
func (fs *faultyS3) store(t *testing.T, opts S3Options) *S3Store {
	t.Helper()
	opts.Endpoint, opts.Bucket, opts.Prefix = fs.url, "archive", "ct"
	if opts.AccessKey == "" {
		opts.AccessKey, opts.SecretKey = "test", "test"
	}
	opts.PathStyle = true
	s, err := NewS3Store(opts)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// s3Server builds a Server over store, serving folder "beta" as log "beta".
func s3Server(t *testing.T, store *S3Store, metrics *Metrics) *Server {
	t.Helper()
	cfg := Config{ArchiveBackend: "s3"}
	ai, err := NewArchiveIndexWithLister(cfg, store, nil, metrics)
	if err != nil {
		t.Fatal(err)
	}
	zr := NewZipReader(NewPartCache(store, PartCacheOptions{FailTTL: time.Minute, Metrics: metrics}))
	return NewServer(cfg, nil, metrics, ai, zr, nil)
}

func serve(t *testing.T, s *Server, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, nil))
	return w
}

// TestNewS3Store_Validation checks the options NewS3Store refuses.
func TestNewS3Store_Validation(t *testing.T) {
	t.Parallel()
	ok := S3Options{Endpoint: "https://s3.example.net", Bucket: "b"}
	cases := map[string]struct {
		mutate func(*S3Options)
		valid  bool
	}{
		"https":              {func(*S3Options) {}, true},
		"http with port":     {func(o *S3Options) { o.Endpoint = "http://127.0.0.1:3900" }, true},
		"trailing slash":     {func(o *S3Options) { o.Endpoint = "https://s3.example.net/" }, true},
		"anonymous":          {func(o *S3Options) { o.AccessKey, o.SecretKey = "", "" }, true},
		"no scheme":          {func(o *S3Options) { o.Endpoint = "s3.example.net" }, false},
		"bare host and port": {func(o *S3Options) { o.Endpoint = "s3.example.net:3900" }, false},
		"ftp scheme":         {func(o *S3Options) { o.Endpoint = "ftp://s3.example.net" }, false},
		"path":               {func(o *S3Options) { o.Endpoint = "https://s3.example.net/bucket" }, false},
		"no host":            {func(o *S3Options) { o.Endpoint = "https://" }, false},
		"empty endpoint":     {func(o *S3Options) { o.Endpoint = "" }, false},
		"bad url":            {func(o *S3Options) { o.Endpoint = "http://[::1" }, false},
		"no bucket":          {func(o *S3Options) { o.Bucket = "" }, false},
		"key id only":        {func(o *S3Options) { o.AccessKey = "AKID" }, false},
		"secret only":        {func(o *S3Options) { o.SecretKey = "s" }, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := ok
			tc.mutate(&o)
			_, err := NewS3Store(o)
			if (err == nil) != tc.valid {
				t.Errorf("NewS3Store(%+v) error = %v, want valid %v", o, err, tc.valid)
			}
		})
	}
}

// TestNewS3StoreFromConfig_Wiring parses CT_ARCHIVE_S3_* variables, builds the
// store from the config, and checks that the requests it sends use the
// configured endpoint, bucket, prefix, path style, region and credentials.
func TestNewS3StoreFromConfig_Wiring(t *testing.T) {
	t.Parallel()
	fs := newFaultyS3(t, 0)
	cases := map[string]struct {
		env      map[string]string
		wantAuth string // substring of Authorization, "" for none
	}{
		"credentials and region": {
			env: map[string]string{
				"CT_ARCHIVE_S3_ACCESS_KEY_ID":     "AKIDWIRING",
				"CT_ARCHIVE_S3_SECRET_ACCESS_KEY": "test",
				"CT_ARCHIVE_S3_REGION":            "eu-test-1",
			},
			wantAuth: "Credential=AKIDWIRING/",
		},
		"anonymous": {env: map[string]string{"CT_ARCHIVE_S3_REGION": "eu-test-1"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{
				"CT_ARCHIVE_BACKEND":         "s3",
				"CT_ARCHIVE_S3_ENDPOINT":     fs.url,
				"CT_ARCHIVE_S3_BUCKET":       "archive",
				"CT_ARCHIVE_S3_PREFIX":       "/ct/",
				"CT_ARCHIVE_S3_TIMEOUT":      "5s",
				"CT_ARCHIVE_S3_MAX_RETRIES":  "1",
				"CT_ARCHIVE_S3_LIST_TIMEOUT": "5s",
			}
			for k, v := range tc.env {
				env[k] = v
			}
			cfg, err := parseConfigFromMap(env)
			if err != nil {
				t.Fatal(err)
			}
			store, err := NewS3StoreFromConfig(cfg.S3, nil)
			if err != nil {
				t.Fatal(err)
			}
			if s := store.String(); s != "s3:"+fs.url+"/archive/ct" || strings.Contains(s, "AKID") {
				t.Errorf("String() = %q", s)
			}
			fs.reset()
			folders, err := store.ListFolders(t.Context())
			// gofakes3 does not check signatures, so anonymous listing works here.
			if err != nil || len(folders) != 1 || folders[0].Path != "ct/beta" {
				t.Fatalf("ListFolders() = %v, %v", folders, err)
			}
			if _, err := store.Open(t.Context(), "ct/beta/000.zip"); err != nil {
				t.Fatalf("Open() error = %v", err)
			}
			reqs := fs.requests()
			if len(reqs) == 0 {
				t.Fatal("no requests seen")
			}
			for _, r := range reqs {
				if !strings.HasPrefix(r.URL.Path, "/archive") {
					t.Errorf("%s %s: not path-style for bucket archive", r.Method, r.URL)
				}
				if p := r.URL.Query().Get("prefix"); s3Op(r) == "list" && r.URL.Query().Has("list-type") && p != "ct/" {
					t.Errorf("list prefix = %q, want ct/", p)
				}
				auth := r.Header.Get("Authorization")
				if tc.wantAuth == "" {
					if auth != "" {
						t.Errorf("%s %s: anonymous request has Authorization %q", r.Method, r.URL, auth)
					}
					continue
				}
				if !strings.Contains(auth, tc.wantAuth) || !strings.Contains(auth, "/eu-test-1/s3/aws4_request") {
					t.Errorf("%s %s: Authorization = %q, want key and region eu-test-1", r.Method, r.URL, auth)
				}
			}
		})
	}
}

// TestS3Store_Timeout checks that a slow store fails a request within
// CT_ARCHIVE_S3_TIMEOUT, answers 503 and not 404, and that the part's index
// survives, so the next request after recovery needs no new stat.
func TestS3Store_Timeout(t *testing.T) {
	t.Parallel()
	fs := newFaultyS3(t, 0)
	metrics := NewMetrics(prometheus.NewRegistry())
	store := fs.store(t, S3Options{Timeout: 300 * time.Millisecond, MaxRetries: 3, Metrics: metrics})
	srv := s3Server(t, store, metrics)
	if w := serve(t, srv, "GET", "/beta/checkpoint"); w.Code != 200 {
		t.Fatalf("warm-up: status %d", w.Code)
	}
	stats := fs.count("stat")

	fs.set("get", fault{delay: 5 * time.Second})
	start := time.Now()
	w := serve(t, srv, "GET", "/beta/tile/data/000")
	if el := time.Since(start); el > 2*time.Second {
		t.Errorf("slow GET took %s, want about the 300ms timeout", el)
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("slow GET: status %d, want 503", w.Code)
	}
	if got := testutil.ToFloat64(metrics.s3Requests.WithLabelValues("get", "error")); got < 1 {
		t.Errorf("s3_requests_total{get,error} = %v, want >= 1", got)
	}

	fs.reset()
	if w := serve(t, srv, "GET", "/beta/tile/data/000"); w.Code != 200 || w.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("after recovery: status %d, Content-Encoding %q", w.Code, w.Header().Get("Content-Encoding"))
	}
	if n := fs.count("stat"); n != 0 {
		t.Errorf("after recovery: %d stats (from %d before), want the index kept", n, stats)
	}

	// A slow stat when the part is first opened is also a 503, not remembered.
	store2 := fs.store(t, S3Options{Timeout: 300 * time.Millisecond})
	srv2 := s3Server(t, store2, nil)
	fs.set("stat", fault{delay: 5 * time.Second})
	if w := serve(t, srv2, "GET", "/beta/checkpoint"); w.Code != http.StatusServiceUnavailable {
		t.Errorf("slow stat: status %d, want 503", w.Code)
	}
	fs.reset()
	if w := serve(t, srv2, "GET", "/beta/checkpoint"); w.Code != 200 {
		t.Errorf("after slow stat: status %d, want 200 (failure must not be remembered)", w.Code)
	}
}

// TestS3Store_ServerErrors checks 5xx answers: retried up to
// CT_ARCHIVE_S3_MAX_RETRIES attempts, then 503 to the client, never cached as
// an integrity failure.
func TestS3Store_ServerErrors(t *testing.T) {
	t.Parallel()
	for _, status := range []int{500, 502, 503} {
		for _, retries := range []int{1, 3} {
			t.Run(fmt.Sprintf("%d/%d attempts", status, retries), func(t *testing.T) {
				t.Parallel()
				fs := newFaultyS3(t, 0)
				metrics := NewMetrics(prometheus.NewRegistry())
				store := fs.store(t, S3Options{Timeout: 10 * time.Second, MaxRetries: retries, Metrics: metrics})
				srv := s3Server(t, store, metrics)
				if w := serve(t, srv, "GET", "/beta/checkpoint"); w.Code != 200 {
					t.Fatalf("warm-up: status %d", w.Code)
				}

				fs.reset()
				fs.set("get", fault{status: status})
				if w := serve(t, srv, "GET", "/beta/tile/data/000"); w.Code != http.StatusServiceUnavailable {
					t.Errorf("GET: status %d, want 503", w.Code)
				}
				if n := fs.count("get"); n != retries {
					t.Errorf("GET attempts = %d, want %d", n, retries)
				}
				if got := testutil.ToFloat64(metrics.s3Requests.WithLabelValues("get", "error")); got != 1 {
					t.Errorf("s3_requests_total{get,error} = %v, want 1", got)
				}

				fs.reset()
				fs.set("stat", fault{status: status})
				fresh := s3Server(t, fs.store(t, S3Options{MaxRetries: retries}), nil)
				if w := serve(t, fresh, "GET", "/beta/checkpoint"); w.Code != http.StatusServiceUnavailable {
					t.Errorf("stat %d: status %d, want 503", status, w.Code)
				}
				fs.reset()
				if w := serve(t, fresh, "GET", "/beta/checkpoint"); w.Code != 200 {
					t.Errorf("after stat %d: status %d, want 200", status, w.Code)
				}
				if w := serve(t, srv, "GET", "/beta/tile/data/000"); w.Code != 200 {
					t.Errorf("after GET %d: status %d, want 200", status, w.Code)
				}
			})
		}
	}
}

// TestS3Store_ListFailures checks that a listing failing on its first page,
// part way through its pages, or by ListTimeout returns an error and never a
// partial folder set, and that an archive refresh then keeps the previous
// index.
func TestS3Store_ListFailures(t *testing.T) {
	t.Parallel()
	const folders = 7
	fs := newFaultyS3(t, folders-1) // beta plus f000..f005
	fs.listPageSize.Store(2)

	metrics := NewMetrics(prometheus.NewRegistry())
	store := fs.store(t, S3Options{MaxRetries: 1, ListTimeout: 500 * time.Millisecond, Metrics: metrics})
	got, err := store.ListFolders(t.Context())
	if err != nil || len(got) != folders {
		t.Fatalf("paged ListFolders() = %d folders, %v; want %d", len(got), err, folders)
	}
	if n := fs.count("list"); n < folders/2 {
		t.Fatalf("listing took %d requests, want it paged", n)
	}

	ai, err := NewArchiveIndexWithLister(Config{ArchiveBackend: "s3"}, store, nil, metrics)
	if err != nil {
		t.Fatal(err)
	}

	for name, f := range map[string]struct {
		op string
		f  fault
	}{
		"first page": {"list", fault{status: 500}},
		"later page": {"list-page2", fault{status: 503}},
		"timeout":    {"list-page2", fault{delay: 5 * time.Second}},
	} {
		fs.reset()
		fs.set(f.op, f.f)
		before := testutil.ToFloat64(metrics.s3Requests.WithLabelValues("list", "error"))
		start := time.Now()
		got, err := store.ListFolders(t.Context())
		if err == nil || got != nil {
			t.Errorf("%s: ListFolders() = %v, %v; want an error and no folders", name, got, err)
		}
		if el := time.Since(start); el > 3*time.Second {
			t.Errorf("%s: ListFolders() took %s, want it bounded by ListTimeout", name, el)
		}
		if after := testutil.ToFloat64(metrics.s3Requests.WithLabelValues("list", "error")); after != before+1 {
			t.Errorf("%s: s3_requests_total{list,error} %v -> %v, want +1", name, before, after)
		}
		ai.refreshOnce()
		if n := len(ai.GetAllLogs().Logs); n != folders {
			t.Errorf("%s: after a failed refresh the index has %d logs, want %d kept", name, n, folders)
		}
	}

	// At startup a failing listing fails NewArchiveIndexWithLister.
	fs.reset()
	fs.set("list", fault{status: 500})
	if _, err := NewArchiveIndexWithLister(Config{ArchiveBackend: "s3"}, store, nil, nil); err == nil {
		t.Error("NewArchiveIndexWithLister() with a failing listing: want an error")
	}
}

// TestS3Store_NotFoundVsError checks that only a missing object is
// ErrNotFound (404 to clients); a 403 is an error (503), so a credentials
// problem is not reported as missing tiles.
func TestS3Store_NotFoundVsError(t *testing.T) {
	t.Parallel()
	fs := newFaultyS3(t, 0)
	store := fs.store(t, S3Options{MaxRetries: 1})
	if _, err := store.Open(t.Context(), "ct/beta/999.zip"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Open(missing) error = %v, want ErrNotFound", err)
	}
	fs.set("stat", fault{status: http.StatusForbidden})
	_, err := store.Open(t.Context(), "ct/beta/000.zip")
	if err == nil || errors.Is(err, ErrNotFound) || errors.Is(err, ErrPartChanged) {
		t.Errorf("Open() on 403 error = %v, want a plain store error", err)
	}
}
