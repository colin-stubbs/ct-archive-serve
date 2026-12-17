package ctarchiveserve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// errorFixture is an archive with three logs:
//   - good: 000.zip holds every asset kind
//   - empty: 000.zip is a valid zip that holds none of them
//   - broken: 000.zip is not a zip at all
type errorFixture struct {
	server *Server
	cfg    Config
	ai     *ArchiveIndex
	zr     *ZipReader
}

const testLogV3JSON = `{"description":"Good Log","log_id":"aWQ=","key":"a2V5","mmd":86400,"log_type":"test","state":{}}`

func newErrorFixture(t *testing.T) errorFixture {
	t.Helper()
	root := t.TempDir()
	write := func(folder string, contents func(path string)) {
		dir := filepath.Join(root, folder)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		contents(filepath.Join(dir, "000.zip"))
	}
	write("ct_good", func(p string) {
		mustCreateZip(t, p, map[string][]byte{
			"checkpoint":          []byte("checkpoint body"),
			"log.v3.json":         []byte(testLogV3JSON),
			"tile/0/x000":         []byte("hash tile"),
			"tile/data/x000":      []byte("data tile"),
			"issuer/abc123def456": []byte("issuer cert"),
		})
	})
	write("ct_empty", func(p string) {
		mustCreateZip(t, p, map[string][]byte{"unrelated": []byte("x")})
	})
	write("ct_broken", func(p string) {
		if err := os.WriteFile(p, []byte("not-a-zip"), 0o600); err != nil {
			t.Fatal(err)
		}
	})

	cfg := Config{ArchivePath: root, ArchiveFolderPattern: "ct_*", ArchiveFolderPrefix: "ct_"}
	metrics := NewMetrics(prometheus.NewRegistry())
	ai, err := NewArchiveIndex(cfg, nil, metrics)
	if err != nil {
		t.Fatal(err)
	}
	zr := NewZipReader(newTestPartCache(metrics))
	return errorFixture{server: NewServer(cfg, nil, metrics, ai, zr, nil), cfg: cfg, ai: ai, zr: zr}
}

// assetRoutes are the per-log routes served from a zip part, with the
// Content-Type and body each answers for log "good".
var assetRoutes = []struct {
	name, path, contentType, body string
}{
	{"checkpoint", "checkpoint", "text/plain; charset=utf-8", "checkpoint body"},
	{"log.v3.json", "log.v3.json", "application/json", testLogV3JSON},
	{"hash tile", "tile/0/x000", "application/octet-stream", "hash tile"},
	{"data tile", "tile/data/x000", "application/octet-stream", "data tile"},
	{"issuer", "issuer/abc123def456", "application/pkix-cert", "issuer cert"},
}

// TestServer_AssetRoutes_Statuses checks every asset route's answer for a
// served entry, an unknown log, a missing entry, an unusable zip part and a
// server that was not fully initialized. Only 200s may be marked immutable:
// a cached 404 or 503 would outlive the problem.
func TestServer_AssetRoutes_Statuses(t *testing.T) {
	t.Parallel()
	f := newErrorFixture(t)
	uninitialized := NewServer(f.cfg, nil, nil, nil, nil, nil)
	noZipReader := NewServer(f.cfg, nil, nil, f.ai, nil, nil)

	for _, rt := range assetRoutes {
		t.Run(rt.name, func(t *testing.T) {
			t.Parallel()
			cases := []struct {
				name   string
				server *Server
				log    string
				want   int
			}{
				{"served", f.server, "good", http.StatusOK},
				{"unknown log", f.server, "nope", http.StatusNotFound},
				{"missing entry", f.server, "empty", http.StatusNotFound},
				{"unusable part", f.server, "broken", http.StatusServiceUnavailable},
				{"uninitialized", uninitialized, "good", http.StatusInternalServerError},
				{"no zip reader", noZipReader, "good", http.StatusInternalServerError},
			}
			for _, c := range cases {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					path := "/" + c.log + "/" + rt.path
					w := serve(t, c.server, method, path)
					if w.Code != c.want {
						t.Errorf("%s %s %s: status %d, want %d", c.name, method, path, w.Code, c.want)
						continue
					}
					cc := w.Header().Get("Cache-Control")
					if c.want != http.StatusOK {
						if cc != "" {
							t.Errorf("%s %s %s: Cache-Control %q on a %d", c.name, method, path, cc, w.Code)
						}
						continue
					}
					if cc != immutableCacheControl {
						t.Errorf("%s %s: Cache-Control %q, want %q", method, path, cc, immutableCacheControl)
					}
					if ct := w.Header().Get("Content-Type"); ct != rt.contentType {
						t.Errorf("%s %s: Content-Type %q, want %q", method, path, ct, rt.contentType)
					}
					wantBody := rt.body
					if method == http.MethodHead {
						wantBody = ""
					}
					got := w.Body.String()
					if method == http.MethodGet && w.Header().Get("Content-Encoding") == "gzip" {
						got = string(gunzip(t, w.Body.Bytes())) // data tiles: deflate entries are sent gzip-framed
					}
					if got != wantBody {
						t.Errorf("%s %s: body %q, want %q", method, path, got, wantBody)
					}
				}
			}
		})
	}
}

// TestServer_TilesInMissingParts checks that tiles whose zip part is not in
// the archive answer 404 without touching the store.
func TestServer_TilesInMissingParts(t *testing.T) {
	t.Parallel()
	f := newErrorFixture(t)
	for _, path := range []string{
		"/good/tile/0/x065/536",    // level 0, index 65536: part 001
		"/good/tile/1/256",         // level 1, index 256: part 001
		"/good/tile/2/x001",        // level 2, index 1: part 001
		"/good/tile/data/x065/536", // data, index 65536: part 001
		"/good/tile/data/x000.p/5", // partial data tile absent from 000.zip
		"/good/tile/0/x001",        // hash tile absent from 000.zip
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			if w := serve(t, f.server, method, path); w.Code != http.StatusNotFound {
				t.Errorf("%s %s: status %d, want 404", method, path, w.Code)
			}
		}
	}
	// Level 3+ hash tiles always come from the lowest part, here 000.zip.
	if w := serve(t, f.server, http.MethodGet, "/good/tile/3/x000"); w.Code != http.StatusNotFound {
		t.Errorf("GET /good/tile/3/x000: status %d, want 404 (absent from 000.zip)", w.Code)
	}
}

// TestServer_LogList_Statuses checks /logs.v3.json before the builder exists,
// after a failed refresh, and once a refresh has succeeded.
func TestServer_LogList_Statuses(t *testing.T) {
	t.Parallel()
	f := newErrorFixture(t)

	t.Run("no builder", func(t *testing.T) {
		t.Parallel()
		s := NewServer(f.cfg, nil, nil, f.ai, f.zr, nil)
		if w := serve(t, s, http.MethodGet, "/logs.v3.json"); w.Code != http.StatusInternalServerError {
			t.Errorf("status %d, want 500", w.Code)
		}
	})

	t.Run("not yet refreshed", func(t *testing.T) {
		t.Parallel()
		b := NewLogListV3JSONBuilder(f.cfg, f.zr, f.ai, nil)
		s := NewServer(f.cfg, nil, nil, f.ai, f.zr, b)
		assertLogList503(t, serve(t, s, http.MethodGet, "/logs.v3.json"))
	})

	t.Run("refresh failed", func(t *testing.T) {
		t.Parallel()
		b := NewLogListV3JSONBuilder(f.cfg, f.zr, nil, nil) // no archive index: BuildSnapshot fails
		b.refreshOnce("http://placeholder")
		s := NewServer(f.cfg, nil, nil, f.ai, f.zr, b)
		assertLogList503(t, serve(t, s, http.MethodGet, "/logs.v3.json"))
	})

	t.Run("refreshed", func(t *testing.T) {
		t.Parallel()
		b := NewLogListV3JSONBuilder(f.cfg, NewZipReader(newTestPartCache(nil)), f.ai, nil)
		b.refreshOnce("http://placeholder")
		s := NewServer(f.cfg, nil, nil, f.ai, f.zr, b)
		w := serve(t, s, http.MethodGet, "/logs.v3.json")
		if w.Code != http.StatusOK {
			t.Fatalf("status %d, want 200", w.Code)
		}
		if ct := w.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type %q, want application/json", ct)
		}
		var got LogListV3JSONSnapshot
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("body is not JSON: %v\n%s", err, w.Body)
		}
		// Only "good" has a usable log.v3.json; "empty" and "broken" are skipped.
		logs := got.Operators[0].TiledLogs
		if len(logs) != 1 || logs[0].Description != "Good Log" {
			t.Fatalf("tiled logs = %+v, want only Good Log", logs)
		}
		if want := "http://example.com/good"; logs[0].SubmissionURL != want || logs[0].MonitoringURL != want {
			t.Errorf("URLs = %q, %q; want %q (from the request, not the refresh placeholder)", logs[0].SubmissionURL, logs[0].MonitoringURL, want)
		}
	})
}

func assertLogList503(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	resp := w.Result()
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type %q, want application/json", ct)
	}
	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || body["error"] == "" {
		t.Errorf("body = %v (decode error %v), want a JSON error", body, err)
	}
}

// TestWriteZipError checks the status chosen for each kind of ZipReader error.
func TestWriteZipError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		err  error
		want int
	}{
		{ErrNotFound, http.StatusNotFound},
		{ErrZipTemporarilyUnavailable, http.StatusServiceUnavailable},
		{os.ErrPermission, http.StatusInternalServerError},
	} {
		w := httptest.NewRecorder()
		writeZipError(w, nil, tc.err)
		if w.Code != tc.want {
			t.Errorf("writeZipError(%v): status %d, want %d", tc.err, w.Code, tc.want)
		}
	}
}
