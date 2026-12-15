package ctarchiveserve

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// newGzipTestServer builds a Server over one log folder (ct_test_log) whose
// 000.zip holds files, using the given zip method and cache setting.
func newGzipTestServer(t *testing.T, method uint16, files map[string][]byte, caches, disableGzip bool) (server *Server, zipPath string) {
	t.Helper()

	root := t.TempDir()
	logFolder := filepath.Join(root, "ct_test_log")
	if err := os.MkdirAll(logFolder, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	zipPath = filepath.Join(logFolder, "000.zip")
	mustCreateZipWithMethod(t, zipPath, method, files)

	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_",
		DisableDataTileGzip:  disableGzip,
	}
	metrics := NewMetrics(prometheus.NewRegistry())
	archiveIndex, err := NewArchiveIndex(cfg, NewLogger(LoggerOptions{}), metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}
	return NewServer(cfg, nil, metrics, archiveIndex, newTestZipReader(caches, caches), nil), zipPath
}

// corruptEntryData flips bytes in the middle of entryName's stored data in the
// zip at zipPath, leaving the central directory (and its CRC-32) unchanged.
func corruptEntryData(t *testing.T, zipPath, entryName string) {
	t.Helper()

	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("zip.OpenReader() error = %v", err)
	}
	var off, n int64
	for _, f := range zr.File {
		if f.Name == entryName {
			if off, err = f.DataOffset(); err != nil {
				t.Fatalf("DataOffset() error = %v", err)
			}
			n = int64(f.CompressedSize64) //nolint:gosec // small test entry
		}
	}
	_ = zr.Close()
	if n < 64 {
		t.Fatalf("entry %q not found or too small (%d bytes)", entryName, n)
	}

	//nolint:gosec // G304: test path
	f, err := os.OpenFile(zipPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("OpenFile() error = %v", err)
	}
	defer func() { _ = f.Close() }()
	mid := off + n/2
	buf := make([]byte, 16)
	if _, err := f.ReadAt(buf, mid); err != nil {
		t.Fatalf("ReadAt() error = %v", err)
	}
	for i := range buf {
		buf[i] ^= 0xff
	}
	if _, err := f.WriteAt(buf, mid); err != nil {
		t.Fatalf("WriteAt() error = %v", err)
	}
}

// TestServer_DataTileGzip_RealHTTPClient serves data tiles over a real HTTP
// connection and checks what Go's http.Client sees: with transparent
// decompression the original bytes, and with it disabled a valid gzip body
// whose length matches Content-Length on the wire.
func TestServer_DataTileGzip_RealHTTPClient(t *testing.T) {
	t.Parallel()

	payload := tileLikePayload(120_000)
	server, _ := newGzipTestServer(t, zip.Deflate, map[string][]byte{"tile/data/x000": payload}, true, false)
	ts := httptest.NewServer(server)
	defer ts.Close()

	t.Run("transparent decompression", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/test_log/tile/data/x000", nil)
		if err != nil {
			t.Fatalf("NewRequest error = %v", err)
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("GET error = %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body error = %v", err)
		}
		if !resp.Uncompressed {
			t.Errorf("resp.Uncompressed = false, want true (transport should have decoded gzip)")
		}
		if !bytes.Equal(body, payload) {
			t.Errorf("body mismatch: %d bytes, want %d", len(body), len(payload))
		}
	})

	t.Run("raw gzip with Accept-Encoding identity", func(t *testing.T) {
		tr := &http.Transport{DisableCompression: true}
		defer tr.CloseIdleConnections()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/test_log/tile/data/x000", nil)
		if err != nil {
			t.Fatalf("NewRequest error = %v", err)
		}
		// static-ct-api: gzip is sent without negotiation, even for identity.
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := (&http.Client{Transport: tr}).Do(req)
		if err != nil {
			t.Fatalf("GET error = %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body error = %v", err)
		}
		if ce := resp.Header.Get("Content-Encoding"); ce != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", ce)
		}
		if resp.ContentLength != int64(len(raw)) {
			t.Errorf("ContentLength = %d, body = %d bytes", resp.ContentLength, len(raw))
		}
		if len(raw) >= len(payload) {
			t.Errorf("gzip body %d bytes is not smaller than payload %d bytes", len(raw), len(payload))
		}
		if got := gunzip(t, raw); !bytes.Equal(got, payload) {
			t.Errorf("gunzipped body mismatch: %d bytes, want %d", len(got), len(payload))
		}
	})
}

// TestServer_DataTileGzip_PartialTile checks that partial data tiles
// (tile/data/<N>.p/<W>) are served gzip-encoded like full ones.
func TestServer_DataTileGzip_PartialTile(t *testing.T) {
	t.Parallel()

	payload := tileLikePayload(9_000)
	for _, caches := range []bool{false, true} {
		t.Run("caches="+strconv.FormatBool(caches), func(t *testing.T) {
			t.Parallel()
			server, _ := newGzipTestServer(t, zip.Deflate, map[string][]byte{"tile/data/x000.p/7": payload}, caches, false)

			w := httptest.NewRecorder()
			server.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/tile/data/x000.p/7", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", w.Code)
			}
			if ce := w.Header().Get("Content-Encoding"); ce != "gzip" {
				t.Fatalf("Content-Encoding = %q, want gzip", ce)
			}
			if got := gunzip(t, w.Body.Bytes()); !bytes.Equal(got, payload) {
				t.Errorf("body mismatch: %d bytes, want %d", len(got), len(payload))
			}
		})
	}
}

// TestServer_DataTileGzip_ErrorsHaveNoContentEncoding checks that 404s for a
// missing data tile never carry Content-Encoding: gzip.
func TestServer_DataTileGzip_ErrorsHaveNoContentEncoding(t *testing.T) {
	t.Parallel()

	server, _ := newGzipTestServer(t, zip.Deflate, map[string][]byte{"tile/data/x000": tileLikePayload(1000)}, true, false)
	for _, path := range []string{
		"/test_log/tile/data/x001",     // entry missing from the zip
		"/test_log/tile/data/x000.p/9", // partial entry missing
		"/no_such_log/tile/data/x000",  // log missing
	} {
		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		if w.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", path, w.Code)
		}
		if ce := w.Header().Get("Content-Encoding"); ce != "" {
			t.Errorf("%s: Content-Encoding = %q, want none", path, ce)
		}
	}
}

// TestServer_DataTileGzip_CorruptEntry documents what happens when a Deflate
// data tile's stored bytes are corrupt but the zip structure is intact.
//
// With gzip passthrough the server cannot see the corruption (it never
// inflates), so it sends 200 and the client's gzip reader rejects the body.
// With CT_DATA_TILE_GZIP=false and the entry cache on, the server inflates
// the entry, detects the error and answers 503, so corrupt bytes are never
// cached or served.
func TestServer_DataTileGzip_CorruptEntry(t *testing.T) {
	t.Parallel()

	const entry = "tile/data/x000"
	payload := tileLikePayload(50_000)

	t.Run("gzip on: client detects corruption", func(t *testing.T) {
		t.Parallel()
		server, zipPath := newGzipTestServer(t, zip.Deflate, map[string][]byte{entry: payload}, true, false)
		corruptEntryData(t, zipPath, entry)

		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/"+entry, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", w.Code)
		}
		gr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
		if err != nil {
			t.Fatalf("gzip.NewReader() error = %v", err)
		}
		if _, err := io.ReadAll(gr); err == nil {
			t.Fatalf("gzip decode of corrupt entry succeeded; want a DEFLATE or CRC-32 error")
		}
	})

	t.Run("gzip off: server returns 503", func(t *testing.T) {
		t.Parallel()
		server, zipPath := newGzipTestServer(t, zip.Deflate, map[string][]byte{entry: payload}, true, true)
		corruptEntryData(t, zipPath, entry)

		w := httptest.NewRecorder()
		server.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/"+entry, nil))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503", w.Code)
		}
	})
}

// TestServer_DataTileGzip_Concurrent fetches the same and different data tiles
// from many goroutines with all caches on, so the race detector can check the
// gzip cache path, and verifies every body.
func TestServer_DataTileGzip_Concurrent(t *testing.T) {
	t.Parallel()

	files := map[string][]byte{}
	for i := range 4 {
		files["tile/data/x00"+strconv.Itoa(i)] = tileLikePayload(20_000 + i*1000)
	}
	server, _ := newGzipTestServer(t, zip.Deflate, files, true, false)

	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for g := range 32 {
		wg.Go(func() {
			name := "tile/data/x00" + strconv.Itoa(g%4)
			w := httptest.NewRecorder()
			server.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/"+name, nil))
			if w.Code != http.StatusOK || w.Header().Get("Content-Encoding") != "gzip" {
				errs <- name + ": bad status or encoding"
				return
			}
			gr, err := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
			if err != nil {
				errs <- name + ": " + err.Error()
				return
			}
			got, err := io.ReadAll(gr)
			if err != nil || !bytes.Equal(got, files[name]) {
				errs <- name + ": body mismatch"
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
