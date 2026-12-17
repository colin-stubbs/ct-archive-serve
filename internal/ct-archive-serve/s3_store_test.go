package ctarchiveserve

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/johannesboyne/gofakes3"
	"github.com/johannesboyne/gofakes3/backend/s3mem"
	"github.com/minio/minio-go/v7"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestS3Store_Live reads real parts from a bucket. It runs only when
// CT_TEST_S3_ENDPOINT, CT_TEST_S3_BUCKET and CT_TEST_S3_KEYS (comma-separated
// part keys) are set. Requests are anonymous, so the bucket must allow reads.
func TestS3Store_Live(t *testing.T) {
	endpoint, bucket, keys := os.Getenv("CT_TEST_S3_ENDPOINT"), os.Getenv("CT_TEST_S3_BUCKET"), os.Getenv("CT_TEST_S3_KEYS")
	if endpoint == "" || bucket == "" || keys == "" {
		t.Skip("CT_TEST_S3_ENDPOINT, CT_TEST_S3_BUCKET and CT_TEST_S3_KEYS not set")
	}
	store, err := NewS3Store(S3Options{Endpoint: endpoint, Bucket: bucket, PathStyle: true, Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	zr := NewZipReader(NewPartCache(store, PartCacheOptions{FailTTL: time.Minute}))

	for _, key := range strings.Split(keys, ",") {
		start := time.Now()
		h, err := zr.parts.Acquire(t.Context(), key)
		if err != nil {
			t.Fatalf("%s: Acquire() error = %v", key, err)
		}
		ix := h.Index
		h.Release()
		t.Logf("%s: %d entries, index %.1f MB, loaded in %s", key, ix.Len(), float64(ix.memoryBytes())/1e6, time.Since(start).Round(time.Millisecond))

		// One data tile, gzip-framed from a single ranged GET, must gunzip.
		var tile string
		for i := range ix.entries {
			if n := ix.name(&ix.entries[i]); strings.HasPrefix(n, "tile/data/") {
				tile = n
				break
			}
		}
		e, err := zr.OpenEntryGzip(t.Context(), key, tile)
		if err != nil {
			t.Fatalf("%s %s: OpenEntryGzip() error = %v", key, tile, err)
		}
		gz, err := gzip.NewReader(e)
		if err != nil {
			t.Fatal(err)
		}
		n, err := io.Copy(io.Discard, gz) // verifies CRC-32 and ISIZE
		_ = e.Close()
		if err != nil {
			t.Fatalf("%s %s: gunzip error = %v", key, tile, err)
		}
		t.Logf("%s %s: %d bytes gzip, %d bytes decoded", key, tile, e.Size, n)
	}

	if _, err := zr.parts.Acquire(t.Context(), "no-such-log/000.zip"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Acquire(missing) error = %v, want ErrNotFound", err)
	}
}

// backendFixture is one archive served by the local and the S3 backend.
type backendFixture struct {
	local, s3 *Server
	s3mem     *s3mem.Backend
	s3store   *S3Store
	s3URL     string
}

// newBackendFixture writes the same two-log archive to a temp dir (folders
// ct_ipng_<log>) and to an in-process fake S3 bucket (folders <log>, plus
// objects discovery must ignore), and builds a Server over each. Both serve
// the logs as ipng_<log>.
func newBackendFixture(t *testing.T) *backendFixture {
	t.Helper()
	logV3 := []byte(`{"description":"Test Log","log_id":"dGVzdF9sb2dfaWRfMzJfYnl0ZXNfbG9uZyEh","key":"dGVzdF9rZXlfMzJfYnl0ZXNfbG9uZ19kYXRhISE=","mmd":86400,"log_type":"prod","state":{}}`)
	type part struct {
		folder string
		index  int
		files  map[string][]byte
		method uint16
	}
	parts := []part{
		{"alpha", 0, map[string][]byte{
			"checkpoint": []byte("alpha checkpoint\n"), "log.v3.json": logV3,
			"issuer/abcdef": []byte("issuer cert"), "tile/0/000": bytes.Repeat([]byte{7}, 8192),
		}, zip.Store},
		{"alpha", 1, map[string][]byte{"tile/data/x256/000": tileLikePayload(300_000)}, zip.Deflate},
		{"beta", 0, map[string][]byte{"checkpoint": []byte("beta\n"), "log.v3.json": logV3}, zip.Store},
	}
	// 000.zip mixes Stored metadata and hash tiles with Deflate data tiles, as
	// photocamera-archiver writes them.
	zipAlpha0 := func(path string) {
		f, err := os.Create(path) //nolint:gosec // test temp path
		if err != nil {
			t.Fatal(err)
		}
		w := zip.NewWriter(f)
		for name, data := range parts[0].files {
			mustWriteZipEntry(t, w, name, zip.Store, data)
		}
		for i := range 3 {
			mustWriteZipEntry(t, w, fmt.Sprintf("tile/data/%03d", i), zip.Deflate, tileLikePayload(100_000+i))
		}
		mustWriteZipEntry(t, w, "tile/data/003.p/17", zip.Deflate, tileLikePayload(5_000))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}

	root := t.TempDir()
	backend := s3mem.New()
	if err := backend.CreateBucket("archive"); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(gofakes3.New(backend).Server())
	t.Cleanup(ts.Close)
	s3store, err := NewS3Store(S3Options{Endpoint: ts.URL, Bucket: "archive", Prefix: "/ct/", PathStyle: true,
		AccessKey: "test", SecretKey: "test"})
	if err != nil {
		t.Fatal(err)
	}
	// Upload through the S3 API, so the fake sets the object headers
	// (Last-Modified, ETag) that a real store sends.
	put := func(key string, b []byte) {
		if _, err := s3store.core.Client.PutObject(t.Context(), "archive", key, bytes.NewReader(b), int64(len(b)), minio.PutObjectOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range parts {
		if p.files == nil {
			continue
		}
		dir := filepath.Join(root, "ct_ipng_"+p.folder)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, fmt.Sprintf("%03d.zip", p.index))
		if p.folder == "alpha" && p.index == 0 {
			zipAlpha0(path)
		} else {
			mustCreateZipWithMethod(t, path, p.method, p.files)
		}
		b, err := os.ReadFile(path) //nolint:gosec // test temp path
		if err != nil {
			t.Fatal(err)
		}
		put(fmt.Sprintf("ct/%s/%03d.zip", p.folder, p.index), b)
	}
	put("ct/alpha/index.html", []byte("not a part"))
	put("ct/alpha/1.zip", []byte("not a part name"))
	put("ct/README.txt", []byte("not in a folder"))
	put("elsewhere/gamma/000.zip", []byte("outside the prefix"))

	newServer := func(cfg Config, store PartStore, lister PartLister) *Server {
		metrics := NewMetrics(prometheus.NewRegistry())
		ai, err := NewArchiveIndexWithLister(cfg, lister, nil, metrics)
		if err != nil {
			t.Fatal(err)
		}
		zr := NewZipReader(NewPartCache(store, PartCacheOptions{FailTTL: time.Minute}))
		ll := NewLogListV3JSONBuilder(cfg, zr, ai, nil)
		ll.refreshOnce("http://placeholder")
		return NewServer(cfg, nil, metrics, ai, zr, ll)
	}
	localCfg := Config{ArchivePath: root, ArchiveFolderPrefix: "ct_"}
	s3Cfg := Config{ArchiveFolderPrefix: "", LogNamePrefix: "ipng_", ArchiveBackend: "s3"}
	return &backendFixture{
		local:   newServer(localCfg, NewLocalPartStore(), NewLocalPartLister(root, "ct_")),
		s3:      newServer(s3Cfg, s3store, s3store),
		s3mem:   backend,
		s3store: s3store,
		s3URL:   ts.URL,
	}
}

func mustWriteZipEntry(t *testing.T, w *zip.Writer, name string, method uint16, data []byte) {
	t.Helper()
	fw, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
}

func TestS3Store_ListFolders(t *testing.T) {
	t.Parallel()
	fx := newBackendFixture(t)
	folders, err := fx.s3store.ListFolders(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(folders)
	want := "[{alpha ct/alpha [0 1]} {beta ct/beta [0]}]"
	if got != want {
		t.Errorf("ListFolders() = %s, want %s", got, want)
	}
}

// TestBackends_ServeIdentically requests every route from the local and the
// S3 backend and requires identical responses.
func TestBackends_ServeIdentically(t *testing.T) {
	t.Parallel()
	fx := newBackendFixture(t)
	requests := []struct{ method, path string }{
		{"GET", "/ipng_alpha/checkpoint"},
		{"GET", "/ipng_alpha/log.v3.json"},
		{"GET", "/ipng_alpha/issuer/abcdef"},
		{"GET", "/ipng_alpha/tile/0/000"},
		{"GET", "/ipng_alpha/tile/data/000"},
		{"GET", "/ipng_alpha/tile/data/002"},
		{"GET", "/ipng_alpha/tile/data/003.p/17"},
		{"GET", "/ipng_alpha/tile/data/x256/000"},
		{"HEAD", "/ipng_alpha/tile/data/001"},
		{"HEAD", "/ipng_alpha/checkpoint"},
		{"GET", "/ipng_beta/checkpoint"},
		{"GET", "/ipng_alpha/tile/data/004"},      // not in the part: 404
		{"GET", "/ipng_alpha/tile/data/x512/000"}, // no such part: 404
		{"GET", "/ipng_gamma/checkpoint"},         // outside the prefix: 404
		{"GET", "/ipng_alpha/issuer/000000"},
	}
	for _, r := range requests {
		var got [2]*httptest.ResponseRecorder
		for i, s := range []*Server{fx.local, fx.s3} {
			got[i] = httptest.NewRecorder()
			s.ServeHTTP(got[i], httptest.NewRequestWithContext(t.Context(), r.method, r.path, nil))
		}
		l, s := got[0], got[1]
		if l.Code != s.Code || !bytes.Equal(l.Body.Bytes(), s.Body.Bytes()) {
			t.Errorf("%s %s: local %d (%d B), s3 %d (%d B)", r.method, r.path, l.Code, l.Body.Len(), s.Code, s.Body.Len())
			continue
		}
		for _, h := range []string{"Content-Type", "Content-Encoding", "Content-Length", "Cache-Control"} {
			if l.Header().Get(h) != s.Header().Get(h) {
				t.Errorf("%s %s: %s local %q, s3 %q", r.method, r.path, h, l.Header().Get(h), s.Header().Get(h))
			}
		}
	}

	// logs.v3.json: same logs and has_issuers (timestamps are per process).
	var lists [2]string
	for i, s := range []*Server{fx.local, fx.s3} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/logs.v3.json", nil))
		lists[i] = regexp.MustCompile(`"timestamp":"[^"]*"`).ReplaceAllString(w.Body.String(), "")
	}
	if lists[0] != lists[1] || !strings.Contains(lists[0], `"has_issuers":true`) {
		t.Errorf("logs.v3.json differs:\nlocal %s\ns3    %s", lists[0], lists[1])
	}
}

// TestS3Store_ObjectReplaced checks that a part replaced in the bucket after
// its index was loaded gives 503 (its ETag no longer matches) and is then
// reloaded, rather than serving bytes from the new object at old offsets.
func TestS3Store_ObjectReplaced(t *testing.T) {
	t.Parallel()
	fx := newBackendFixture(t)
	get := func() int {
		w := httptest.NewRecorder()
		fx.s3.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "GET", "/ipng_beta/checkpoint", nil))
		return w.Code
	}
	if c := get(); c != 200 {
		t.Fatalf("before: status %d", c)
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	mustWriteZipEntry(t, w, "padding", zip.Store, make([]byte, 1000))
	mustWriteZipEntry(t, w, "checkpoint", zip.Store, []byte("replaced\n"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.s3store.core.Client.PutObject(t.Context(), "archive", "ct/beta/000.zip", bytes.NewReader(buf.Bytes()), int64(buf.Len()), minio.PutObjectOptions{}); err != nil {
		t.Fatal(err)
	}
	// The entry cache would hide the change; the response for the cached
	// checkpoint is fine to serve. Ask for an entry not yet cached instead.
	rec := httptest.NewRecorder()
	fx.s3.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/ipng_beta/log.v3.json", nil))
	if rec.Code != 503 {
		t.Fatalf("after replace: status %d, want 503", rec.Code)
	}
	rec = httptest.NewRecorder()
	fx.s3.ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), "GET", "/ipng_beta/log.v3.json", nil))
	if rec.Code != 404 {
		t.Fatalf("after reload: status %d, want 404 (the new part has no log.v3.json)", rec.Code)
	}
}

// TestS3Store_Metrics checks the S3 request, bytes-read and part index metrics.
func TestS3Store_Metrics(t *testing.T) {
	t.Parallel()
	fx := newBackendFixture(t)
	metrics := NewMetrics(prometheus.NewRegistry())
	store, err := NewS3Store(S3Options{Endpoint: fx.s3URL, Bucket: "archive", Prefix: "ct", PathStyle: true,
		AccessKey: "test", SecretKey: "test", Metrics: metrics})
	if err != nil {
		t.Fatal(err)
	}
	cache := NewPartCache(store, PartCacheOptions{FailTTL: time.Minute, Metrics: metrics})
	zr := NewZipReader(cache)

	if _, listErr := store.ListFolders(t.Context()); listErr != nil {
		t.Fatal(listErr)
	}
	e, err := zr.OpenEntryGzip(t.Context(), "ct/alpha/001.zip", "tile/data/x256/000")
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, e)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.Close()
	if _, missErr := cache.Acquire(t.Context(), "ct/alpha/002.zip"); !errors.Is(missErr, ErrNotFound) {
		t.Fatalf("Acquire(missing) error = %v, want ErrNotFound", missErr)
	}

	count := func(op, result string) float64 {
		return testutil.ToFloat64(metrics.s3Requests.WithLabelValues(op, result))
	}
	for _, c := range []struct {
		op, result string
		want       float64
	}{
		{"list", "ok", 1},
		{"stat", "ok", 1},
		{"stat", "not_found", 1},
		{"get", "error", 0},
	} {
		if got := count(c.op, c.result); got != c.want {
			t.Errorf("s3_requests_total{op=%q,result=%q} = %v, want %v", c.op, c.result, got, c.want)
		}
	}
	// The index takes one or two GETs and the tile one more.
	if gets := count("get", "ok"); gets < 2 || gets > 3 {
		t.Errorf("s3_requests_total{op=get,result=ok} = %v, want 2 or 3", gets)
	}
	// Bytes read cover at least the tile's stored bytes (the response less
	// the 18 bytes of gzip framing).
	if got := testutil.ToFloat64(metrics.s3BytesRead); got < float64(n-gzipFramingSize) {
		t.Errorf("s3_bytes_read_total = %v, want >= %d", got, n-gzipFramingSize)
	}
	if got := testutil.CollectAndCount(metrics.partIndexLoadDuration); got != 1 {
		t.Errorf("part_index_load_duration_seconds series = %d, want 1", got)
	}
	h, err := cache.Acquire(t.Context(), "ct/alpha/001.zip")
	if err != nil {
		t.Fatal(err)
	}
	want := h.Index.memoryBytes()
	h.Release()
	if got := testutil.ToFloat64(metrics.partIndexBytes); got != float64(want) {
		t.Errorf("part_index_bytes = %v, want %d", got, want)
	}
	cache.Invalidate("ct/alpha/001.zip")
	if got := testutil.ToFloat64(metrics.partIndexBytes); got != 0 {
		t.Errorf("part_index_bytes after Invalidate = %v, want 0", got)
	}
}
