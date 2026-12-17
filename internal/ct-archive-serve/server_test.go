package ctarchiveserve

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

func TestHTTPMethodPolicy_SupportedRoutes_GETAndHEAD(t *testing.T) {
	t.Parallel()

	// Create a minimal server with /metrics endpoint
	cfg := Config{
		ArchivePath:          "/tmp/test",
		ArchiveFolderPattern: "ct_*",
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())
	server := NewServer(cfg, logger, metrics, nil, nil, nil)

	// Test /metrics accepts GET
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("GET /metrics status = %d, want %d", w.Code, http.StatusOK)
	}

	// Test /metrics accepts HEAD
	req = httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/metrics", nil)
	w = httptest.NewRecorder()
	server.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Errorf("HEAD /metrics status = %d, want %d", w.Code, http.StatusOK)
	}
	if w.Body.Len() > 0 {
		t.Errorf("HEAD /metrics body length = %d, want 0 (no body for HEAD)", w.Body.Len())
	}
}

// TestMetricsEndpoint_ServesAppRegistry checks that /metrics serves the
// registry the app's metrics are registered with, not the default one.
func TestMetricsEndpoint_ServesAppRegistry(t *testing.T) {
	t.Parallel()
	metrics := NewMetrics(prometheus.NewRegistry())
	metrics.SetArchiveDiscovered(9, 23)
	server := NewServer(Config{}, NewLogger(LoggerOptions{}), metrics, nil, nil, nil)

	w := httptest.NewRecorder()
	server.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", w.Code)
	}
	for _, want := range []string{"ct_archive_serve_archive_logs_discovered 9", "ct_archive_serve_archive_zip_parts_discovered 23"} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("GET /metrics body lacks %q", want)
		}
	}
}

func TestHTTPMethodPolicy_UnsupportedMethods_405(t *testing.T) {
	t.Parallel()

	cfg := Config{
		ArchivePath:          "/tmp/test",
		ArchiveFolderPattern: "ct_*",
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())
	server := NewServer(cfg, logger, metrics, nil, nil, nil)

	methods := []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions}

	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), method, "/metrics", nil)
			w := httptest.NewRecorder()
			server.ServeHTTP(w, req)
			if w.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s /metrics status = %d, want %d", method, w.Code, http.StatusMethodNotAllowed)
			}
			allow := w.Header().Get("Allow")
			if !strings.Contains(allow, "GET") || !strings.Contains(allow, "HEAD") {
				t.Errorf("%s /metrics Allow header = %q, want to contain GET and HEAD", method, allow)
			}
		})
	}
}

func TestHTTPMethodPolicy_UnknownRoutes_404(t *testing.T) {
	t.Parallel()

	cfg := Config{
		ArchivePath:          "/tmp/test",
		ArchiveFolderPattern: "ct_*",
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())
	server := NewServer(cfg, logger, metrics, nil, nil, nil)

	methods := []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut}

	for _, method := range methods {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), method, "/unknown/route", nil)
			w := httptest.NewRecorder()
			server.ServeHTTP(w, req)
			if w.Code != http.StatusNotFound {
				t.Errorf("%s /unknown/route status = %d, want %d", method, w.Code, http.StatusNotFound)
			}
		})
	}
}

func TestPublicBaseURL_UntrustedSource_UsesHost(t *testing.T) {
	t.Parallel()

	cfg := Config{
		ArchivePath:          "/tmp/test",
		ArchiveFolderPattern: "ct_*",
		HTTPTrustedSources:   []netip.Prefix{}, // empty = no trusted sources
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())
	server := NewServer(cfg, logger, metrics, nil, nil, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/logs.v3.json", nil)
	req.Host = "example.com"
	req.RemoteAddr = "192.168.1.100:12345" // untrusted IP
	req.Header.Set("X-Forwarded-Host", "evil.com")
	req.Header.Set("X-Forwarded-Proto", "https")

	baseURL := server.derivePublicBaseURL(req)
	if baseURL != "http://example.com" {
		t.Errorf("derivePublicBaseURL() = %q, want %q (should ignore X-Forwarded-* from untrusted source)", baseURL, "http://example.com")
	}
}

func TestPublicBaseURL_TrustedSource_UsesXForwarded(t *testing.T) {
	t.Parallel()

	//nolint:errcheck // Test helper with known-good value
	trusted, _ := netip.ParsePrefix("127.0.0.1/32")
	cfg := Config{
		ArchivePath:          "/tmp/test",
		ArchiveFolderPattern: "ct_*",
		HTTPTrustedSources:   []netip.Prefix{trusted},
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())
	server := NewServer(cfg, logger, metrics, nil, nil, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/logs.v3.json", nil)
	req.Host = "example.com"
	req.RemoteAddr = "127.0.0.1:12345" // trusted IP
	req.Header.Set("X-Forwarded-Host", "proxy.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")

	baseURL := server.derivePublicBaseURL(req)
	if baseURL != "https://proxy.example.com" {
		t.Errorf("derivePublicBaseURL() = %q, want %q (should use X-Forwarded-* from trusted source)", baseURL, "https://proxy.example.com")
	}
}

func TestPublicBaseURL_TrustedSource_NoXForwarded_UsesHost(t *testing.T) {
	t.Parallel()

	//nolint:errcheck // Test helper with known-good value
	trusted, _ := netip.ParsePrefix("127.0.0.1/32")
	cfg := Config{
		ArchivePath:          "/tmp/test",
		ArchiveFolderPattern: "ct_*",
		HTTPTrustedSources:   []netip.Prefix{trusted},
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())
	server := NewServer(cfg, logger, metrics, nil, nil, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/logs.v3.json", nil)
	req.Host = "example.com"
	req.RemoteAddr = "127.0.0.1:12345" // trusted IP, but no X-Forwarded-* headers

	baseURL := server.derivePublicBaseURL(req)
	if baseURL != "http://example.com" {
		t.Errorf("derivePublicBaseURL() = %q, want %q (should fallback to Host when X-Forwarded-* missing)", baseURL, "http://example.com")
	}
}

func TestPublicBaseURL_CommaSeparated_FirstNonEmpty(t *testing.T) {
	t.Parallel()

	//nolint:errcheck // Test helper with known-good value
	trusted, _ := netip.ParsePrefix("127.0.0.1/32")
	cfg := Config{
		ArchivePath:          "/tmp/test",
		ArchiveFolderPattern: "ct_*",
		HTTPTrustedSources:   []netip.Prefix{trusted},
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())
	server := NewServer(cfg, logger, metrics, nil, nil, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/logs.v3.json", nil)
	req.Host = "example.com"
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Forwarded-Host", " , proxy.example.com , other.com")
	req.Header.Set("X-Forwarded-Proto", "https,http")

	baseURL := server.derivePublicBaseURL(req)
	if baseURL != "https://proxy.example.com" {
		t.Errorf("derivePublicBaseURL() = %q, want %q (should use first non-empty after trimming)", baseURL, "https://proxy.example.com")
	}
}

func TestPublicBaseURL_SchemeLowercased(t *testing.T) {
	t.Parallel()

	//nolint:errcheck // Test helper with known-good value
	trusted, _ := netip.ParsePrefix("127.0.0.1/32")
	cfg := Config{
		ArchivePath:          "/tmp/test",
		ArchiveFolderPattern: "ct_*",
		HTTPTrustedSources:   []netip.Prefix{trusted},
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())
	server := NewServer(cfg, logger, metrics, nil, nil, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/logs.v3.json", nil)
	req.Host = "example.com"
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Set("X-Forwarded-Proto", "HTTPS")

	baseURL := server.derivePublicBaseURL(req)
	if baseURL != "https://example.com" {
		t.Errorf("derivePublicBaseURL() = %q, want %q (should lowercase scheme)", baseURL, "https://example.com")
	}
}

func TestServer_HandleCheckpoint_200(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	logFolder := filepath.Join(root, "ct_test_log")
	if err := os.MkdirAll(logFolder, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	zipPath := filepath.Join(logFolder, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"checkpoint": []byte("test checkpoint data"),
	})

	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_", // Parsed from pattern
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/checkpoint", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("GET /test_log/checkpoint status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", ct, "text/plain; charset=utf-8")
	}
	if body := w.Body.String(); body != "test checkpoint data" {
		t.Errorf("body = %q, want %q", body, "test checkpoint data")
	}
}

func TestServer_HandleCheckpoint_404(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_", // Parsed from pattern
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/nonexistent/checkpoint", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("GET /nonexistent/checkpoint status = %d, want %d", w.Code, http.StatusNotFound)
	}
}

func TestServer_HandleCheckpoint_HEAD(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	logFolder := filepath.Join(root, "ct_test_log")
	if err := os.MkdirAll(logFolder, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	zipPath := filepath.Join(logFolder, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"checkpoint": []byte("test checkpoint data"),
	})

	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_", // Parsed from pattern
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodHead, "/test_log/checkpoint", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("HEAD /test_log/checkpoint status = %d, want %d", w.Code, http.StatusOK)
	}
	if w.Body.Len() > 0 {
		t.Errorf("HEAD /test_log/checkpoint body length = %d, want 0 (no body for HEAD)", w.Body.Len())
	}
}

func TestServer_HandleLogV3JSON_200(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	logFolder := filepath.Join(root, "ct_test_log")
	if err := os.MkdirAll(logFolder, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	zipPath := filepath.Join(logFolder, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"log.v3.json": []byte(`{"description":"Test Log"}`),
	})

	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_", // Parsed from pattern
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/log.v3.json", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("GET /test_log/log.v3.json status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/json")
	}
}

func TestServer_HandleHashTile_200(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	logFolder := filepath.Join(root, "ct_test_log")
	if err := os.MkdirAll(logFolder, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	// Create zip with hash tile at level 0, index 0 (should be in 000.zip)
	zipPath := filepath.Join(logFolder, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"tile/0/x000": []byte("hash tile data"),
	})

	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_",
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/tile/0/x000", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("GET /test_log/tile/0/x000 status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/octet-stream")
	}
	if body := w.Body.String(); body != "hash tile data" {
		t.Errorf("body = %q, want %q", body, "hash tile data")
	}
}

func TestServer_HandleDataTile_200(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	logFolder := filepath.Join(root, "ct_test_log")
	if err := os.MkdirAll(logFolder, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	// Create zip with data tile at index 0 (should be in 000.zip)
	zipPath := filepath.Join(logFolder, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"tile/data/x000": []byte("data tile data"),
	})

	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_",
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/tile/data/x000", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("GET /test_log/tile/data/x000 status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/octet-stream" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/octet-stream")
	}
	if ce := w.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("Content-Encoding = %q, want %q", ce, "gzip")
	}
	if cl, want := w.Header().Get("Content-Length"), strconv.Itoa(w.Body.Len()); cl != want {
		t.Errorf("Content-Length = %q, want %q", cl, want)
	}
	if body := string(gunzip(t, w.Body.Bytes())); body != "data tile data" {
		t.Errorf("body = %q, want %q", body, "data tile data")
	}
}

// TestServer_HandleDataTile_Encoding checks that Deflate data tiles go out as
// Content-Encoding: gzip regardless of Accept-Encoding, that Stored ones go out
// as-is, and that HEAD reports the same headers with no body.
func TestServer_HandleDataTile_Encoding(t *testing.T) {
	t.Parallel()

	payload := tileLikePayload(50_000)
	tests := []struct {
		name           string
		method         uint16
		httpMethod     string
		acceptEncoding string
		wantGzip       bool
	}{
		{"deflate GET gzip accepted", zip.Deflate, http.MethodGet, "gzip", true},
		{"deflate GET no Accept-Encoding", zip.Deflate, http.MethodGet, "", true},
		{"deflate HEAD", zip.Deflate, http.MethodHead, "", true},
		{"store GET", zip.Store, http.MethodGet, "gzip", false},
		{"store HEAD", zip.Store, http.MethodHead, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			root := t.TempDir()
			logFolder := filepath.Join(root, "ct_test_log")
			if err := os.MkdirAll(logFolder, 0o700); err != nil {
				t.Fatalf("MkdirAll() error = %v", err)
			}
			mustCreateZipWithMethod(t, filepath.Join(logFolder, "000.zip"), tt.method, map[string][]byte{
				"tile/data/x000": payload,
			})

			cfg := Config{ArchivePath: root, ArchiveFolderPattern: "ct_*", ArchiveFolderPrefix: "ct_"}
			metrics := NewMetrics(prometheus.NewRegistry())
			archiveIndex, err := NewArchiveIndex(cfg, NewLogger(LoggerOptions{}), metrics)
			if err != nil {
				t.Fatalf("NewArchiveIndex() error = %v", err)
			}
			server := NewServer(cfg, nil, metrics, archiveIndex, newTestZipReader(true), nil)

			req := httptest.NewRequestWithContext(t.Context(), tt.httpMethod, "/test_log/tile/data/x000", nil)
			if tt.acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", tt.acceptEncoding)
			}
			w := httptest.NewRecorder()
			server.ServeHTTP(w, req)

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", w.Code, http.StatusOK)
			}
			if got := w.Header().Get("Content-Encoding") == "gzip"; got != tt.wantGzip {
				t.Fatalf("gzip = %v, want %v", got, tt.wantGzip)
			}
			cl, err := strconv.Atoi(w.Header().Get("Content-Length"))
			if err != nil {
				t.Fatalf("Content-Length %q: %v", w.Header().Get("Content-Length"), err)
			}
			if tt.httpMethod == http.MethodHead {
				if w.Body.Len() != 0 {
					t.Errorf("HEAD body length = %d, want 0", w.Body.Len())
				}
				if !tt.wantGzip && cl != len(payload) {
					t.Errorf("Content-Length = %d, want %d", cl, len(payload))
				}
				return
			}
			if cl != w.Body.Len() {
				t.Errorf("Content-Length = %d, body length = %d", cl, w.Body.Len())
			}
			body := w.Body.Bytes()
			if tt.wantGzip {
				body = gunzip(t, body)
			}
			if !bytes.Equal(body, payload) {
				t.Errorf("body mismatch: %d bytes, want %d", len(body), len(payload))
			}
		})
	}
}

// TestServer_HandleDataTile_GzipDisabled checks that with DisableDataTileGzip
// (CT_DATA_TILE_GZIP=false) Deflate data tiles are inflated and sent without
// Content-Encoding, with and without the entry content cache.
func TestServer_HandleDataTile_GzipDisabled(t *testing.T) {
	t.Parallel()

	payload := tileLikePayload(50_000)
	for _, withCaches := range []bool{false, true} {
		for _, httpMethod := range []string{http.MethodGet, http.MethodHead} {
			name := httpMethod
			if withCaches {
				name += " cached"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				root := t.TempDir()
				logFolder := filepath.Join(root, "ct_test_log")
				if err := os.MkdirAll(logFolder, 0o700); err != nil {
					t.Fatalf("MkdirAll() error = %v", err)
				}
				mustCreateZipWithMethod(t, filepath.Join(logFolder, "000.zip"), zip.Deflate, map[string][]byte{
					"tile/data/x000": payload,
				})

				cfg := Config{
					ArchivePath:          root,
					ArchiveFolderPattern: "ct_*",
					ArchiveFolderPrefix:  "ct_",
					DisableDataTileGzip:  true,
				}
				metrics := NewMetrics(prometheus.NewRegistry())
				archiveIndex, err := NewArchiveIndex(cfg, NewLogger(LoggerOptions{}), metrics)
				if err != nil {
					t.Fatalf("NewArchiveIndex() error = %v", err)
				}
				server := NewServer(cfg, nil, metrics, archiveIndex, newTestZipReader(withCaches), nil)

				// Serve twice so the second request is a cache hit when caches are on.
				for i := range 2 {
					req := httptest.NewRequestWithContext(t.Context(), httpMethod, "/test_log/tile/data/x000", nil)
					req.Header.Set("Accept-Encoding", "gzip")
					w := httptest.NewRecorder()
					server.ServeHTTP(w, req)

					if w.Code != http.StatusOK {
						t.Fatalf("request %d: status = %d, want %d", i, w.Code, http.StatusOK)
					}
					if ce := w.Header().Get("Content-Encoding"); ce != "" {
						t.Fatalf("request %d: Content-Encoding = %q, want none", i, ce)
					}
					if cl, want := w.Header().Get("Content-Length"), strconv.Itoa(len(payload)); cl != want {
						t.Fatalf("request %d: Content-Length = %q, want %q", i, cl, want)
					}
					if httpMethod == http.MethodHead {
						if w.Body.Len() != 0 {
							t.Fatalf("request %d: HEAD body length = %d, want 0", i, w.Body.Len())
						}
						continue
					}
					if !bytes.Equal(w.Body.Bytes(), payload) {
						t.Fatalf("request %d: body mismatch: %d bytes, want %d", i, w.Body.Len(), len(payload))
					}
				}
			})
		}
	}
}

func TestServer_HandleHashTile_Partial_200(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	logFolder := filepath.Join(root, "ct_test_log")
	if err := os.MkdirAll(logFolder, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	// Create zip with partial hash tile
	zipPath := filepath.Join(logFolder, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"tile/0/x000.p/128": []byte("partial tile data"),
	})

	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_",
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/tile/0/x000.p/128", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("GET /test_log/tile/0/x000.p/128 status = %d, want %d", w.Code, http.StatusOK)
	}
	if body := w.Body.String(); body != "partial tile data" {
		t.Errorf("body = %q, want %q", body, "partial tile data")
	}
}

func TestServer_HandleIssuer_200(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	logFolder := filepath.Join(root, "ct_test_log")
	if err := os.MkdirAll(logFolder, 0o700); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}

	zipPath := filepath.Join(logFolder, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"issuer/abc123def456": []byte("cert data"),
	})

	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_",
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/test_log/issuer/abc123def456", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Errorf("GET /test_log/issuer/abc123def456 status = %d, want %d", w.Code, http.StatusOK)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/pkix-cert" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/pkix-cert")
	}
	if body := w.Body.String(); body != "cert data" {
		t.Errorf("body = %q, want %q", body, "cert data")
	}
}

func TestServer_HandleIssuer_404(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cfg := Config{
		ArchivePath:          root,
		ArchiveFolderPattern: "ct_*",
		ArchiveFolderPrefix:  "ct_",
	}
	logger := NewLogger(LoggerOptions{})
	metrics := NewMetrics(prometheus.NewRegistry())

	archiveIndex, err := NewArchiveIndex(cfg, logger, metrics)
	if err != nil {
		t.Fatalf("NewArchiveIndex() error = %v", err)
	}

	zic := newTestPartCache(metrics)
	zr := NewZipReader(zic)
	server := NewServer(cfg, logger, metrics, archiveIndex, zr, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/nonexistent/issuer/abc123", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("GET /nonexistent/issuer/abc123 status = %d, want %d", w.Code, http.StatusNotFound)
	}
}

// TestRequestLog_IncludesRawURI checks that request logs carry the request
// target as the client sent it, not only the decoded path (issue #4).
func TestRequestLog_IncludesRawURI(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	server := NewServer(Config{}, logger, NewMetrics(prometheus.NewRegistry()), nil, nil, nil)

	const raw = "/%2e%2e/%2e%2e/etc/passwd?x=1"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want %d", w.Code, http.StatusNotFound)
	}

	var entry struct {
		Path string `json:"path"`
		URI  string `json:"uri"`
	}
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("decode log line %q: %v", buf.String(), err)
	}
	if entry.URI != raw {
		t.Errorf("uri = %q, want %q", entry.URI, raw)
	}
	if entry.Path != "/../../etc/passwd" {
		t.Errorf("path = %q, want %q", entry.Path, "/../../etc/passwd")
	}
}

// TestRequestLog_EscapesClientValues checks that control characters, terminal
// escapes and non-ASCII bytes from the URL and forwarded headers reach the log
// only as \xHH escapes, so they cannot forge log lines or drive a terminal.
func TestRequestLog_EscapesClientValues(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	server := NewServer(Config{}, logger, NewMetrics(prometheus.NewRegistry()), nil, nil, nil)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/x%0a%1b%5b2J%c3%a9/checkpoint", nil)
	// Raw bytes as some clients send them, without percent-encoding.
	req.RequestURI = "/x\n\x1b[2J\xc3\xa9/checkpoint"
	req.Header.Set("X-Forwarded-Host", "evil\x1b]0;pwned\x07.example")
	req.Header.Set("X-Forwarded-Proto", "https\r\nfake")
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	line := buf.Bytes()
	for i, c := range line[:len(line)-1] { // last byte is the record's newline
		if c < 0x20 || c > 0x7e {
			t.Fatalf("log byte %d = %#x is not printable ASCII: %q", i, c, line)
		}
	}

	var entry map[string]any
	if err := json.Unmarshal(line, &entry); err != nil {
		t.Fatalf("decode log line %q: %v", line, err)
	}
	want := map[string]string{
		"path":              `/x\x0a\x1b[2J\xc3\xa9/checkpoint`,
		"uri":               `/x\x0a\x1b[2J\xc3\xa9/checkpoint`,
		"x_forwarded_host":  `evil\x1b]0;pwned\x07.example`,
		"x_forwarded_proto": `https\x0d\x0afake`,
	}
	for k, v := range want {
		if entry[k] != v {
			t.Errorf("%s = %q, want %q", k, entry[k], v)
		}
	}
}
