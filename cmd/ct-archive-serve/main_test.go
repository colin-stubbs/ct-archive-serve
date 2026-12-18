package main

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestParseFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args    []string
		want    options
		wantErr bool
	}{
		{nil, options{}, false},
		{[]string{"-v", "-d"}, options{verbose: true, debug: true}, false},
		{[]string{"--verbose", "--debug"}, options{verbose: true, debug: true}, false},
		{[]string{"-h"}, options{help: true}, false},
		{[]string{"-help"}, options{help: true}, false},
		{[]string{"-healthcheck"}, options{healthcheck: true}, false},
		{[]string{"-x"}, options{}, true},
		{[]string{"extra"}, options{}, true},
	} {
		got, _, err := parseFlags(tc.args, io.Discard)
		if (err != nil) != tc.wantErr {
			t.Errorf("parseFlags(%q) error = %v, want error %v", tc.args, err, tc.wantErr)
			continue
		}
		if !tc.wantErr && got != tc.want {
			t.Errorf("parseFlags(%q) = %+v, want %+v", tc.args, got, tc.want)
		}
	}
}

// TestHelp_ListsEveryVariable checks that -h documents every environment
// variable the configuration reads, and the flags.
func TestHelp_ListsEveryVariable(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Join("..", "..", "internal", "ct-archive-serve", "config.go"))
	if err != nil {
		t.Fatal(err)
	}
	vars := regexp.MustCompile(`"(CT_[A-Z0-9_]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(vars) < 20 {
		t.Fatalf("found only %d variables in config.go; has the parsing moved?", len(vars))
	}

	var out bytes.Buffer
	if err := run(t.Context(), []string{"-h"}, &out, io.Discard, "", nil); err != nil {
		t.Fatalf("run(-h) error = %v", err)
	}
	help := out.String()
	for _, v := range vars {
		if !strings.Contains(help, v[1]) {
			t.Errorf("help does not mention %s", v[1])
		}
	}
	for _, flag := range []string{"-verbose", "-debug", "-help"} {
		if !strings.Contains(help, flag) {
			t.Errorf("help does not mention %s", flag)
		}
	}
}

// newTestArchive writes an archive with log "test" and points the
// environment at it.
func newTestArchive(t *testing.T) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "ct_test")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "000.zip"))
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	for name, body := range map[string]string{
		"checkpoint":     "checkpoint body",
		"log.v3.json":    `{"description":"Test"}`,
		"tile/data/x000": strings.Repeat("data ", 100),
	} {
		fw, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(fw, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CT_ARCHIVE_PATH", root)
}

// startRun runs the server in the background and returns its base URL and a
// function that stops it and returns run's error.
func startRun(t *testing.T, args ...string) (base string, stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	addrc := make(chan net.Addr, 1)
	errc := make(chan error, 1)
	go func() { errc <- run(ctx, args, io.Discard, io.Discard, "127.0.0.1:0", func(a net.Addr) { addrc <- a }) }()
	select {
	case a := <-addrc:
		base = "http://" + a.String()
	case err := <-errc:
		cancel()
		t.Fatalf("run() returned before listening: %v", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("run() did not start listening")
	}
	return base, func() error {
		cancel()
		select {
		case err := <-errc:
			return err
		case <-time.After(15 * time.Second):
			t.Fatal("run() did not return after cancel")
			return nil
		}
	}
}

func get(t *testing.T, url string) (status int, header http.Header, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(url, "/tile/") {
		req.Header.Set("Accept-Encoding", "gzip") // see the tile encoding on the wire
	}
	resp, err := (&http.Transport{DisableCompression: true}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(b)
}

// TestRun_ServesAndShutsDown starts the real server over a local archive,
// checks each kind of endpoint, then cancels and expects a clean shutdown.
func TestRun_ServesAndShutsDown(t *testing.T) {
	newTestArchive(t)
	base, stop := startRun(t, "-v")

	if code, _, body := get(t, base+"/test/checkpoint"); code != http.StatusOK || body != "checkpoint body" {
		t.Errorf("GET /test/checkpoint = %d %q", code, body)
	}
	if code, h, _ := get(t, base+"/test/tile/data/x000"); code != http.StatusOK || h.Get("Content-Encoding") != "gzip" {
		t.Errorf("GET data tile = %d, Content-Encoding %q; want 200 gzip", code, h.Get("Content-Encoding"))
	}
	if code, _, body := get(t, base+"/logs.v3.json"); code != http.StatusOK || !strings.Contains(body, `"description":"Test"`) {
		t.Errorf("GET /logs.v3.json = %d %q", code, body)
	}
	code, _, body := get(t, base+"/metrics")
	if code != http.StatusOK {
		t.Fatalf("GET /metrics = %d", code)
	}
	for _, series := range []string{"go_goroutines", "process_", "ct_archive_serve_archive_logs_discovered 1", `ct_archive_serve_http_log_requests_total{log="test"} 2`} {
		if !strings.Contains(body, series) {
			t.Errorf("/metrics lacks %q", series)
		}
	}

	if err := stop(); err != nil {
		t.Errorf("run() after cancel = %v, want nil", err)
	}
}

// TestRun_GzipOffNoEntryCache checks the CT_DATA_TILE_GZIP=false and
// CT_ENTRY_CACHE_MAX_BYTES=0 wiring.
func TestRun_GzipOffNoEntryCache(t *testing.T) {
	newTestArchive(t)
	t.Setenv("CT_DATA_TILE_GZIP", "false")
	t.Setenv("CT_ENTRY_CACHE_MAX_BYTES", "0")
	base, stop := startRun(t)
	code, h, body := get(t, base+"/test/tile/data/x000")
	if code != http.StatusOK || h.Get("Content-Encoding") != "" || body != strings.Repeat("data ", 100) {
		t.Errorf("GET data tile = %d, Content-Encoding %q, %d bytes; want 200, none, decompressed", code, h.Get("Content-Encoding"), len(body))
	}
	if err := stop(); err != nil {
		t.Errorf("run() after cancel = %v", err)
	}
}

// TestRun_StartupErrors checks that each startup failure is reported, not
// served around.
func TestRun_StartupErrors(t *testing.T) {
	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := busy.Close(); err != nil {
			t.Error(err)
		}
	})

	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
		addr string
		want string
	}{
		{name: "bad flag", args: []string{"-nope"}, want: "parse flags"},
		{name: "bad config", env: map[string]string{"CT_ZIP_CACHE_MAX_OPEN": "0"}, want: "CT_ZIP_CACHE_MAX_OPEN"},
		{name: "bad S3 endpoint", env: map[string]string{
			"CT_ARCHIVE_BACKEND": "s3", "CT_ARCHIVE_S3_ENDPOINT": "s3.example.net", "CT_ARCHIVE_S3_BUCKET": "b",
		}, want: "S3 archive backend"},
		{name: "missing archive", env: map[string]string{"CT_ARCHIVE_PATH": filepath.Join(t.TempDir(), "absent")}, want: "archive index"},
		{name: "port in use", addr: busy.Addr().String(), want: "listen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newTestArchive(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			addr := tc.addr
			if addr == "" {
				addr = "127.0.0.1:0"
			}
			err := run(t.Context(), tc.args, io.Discard, io.Discard, addr, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("run() error = %v, want one mentioning %q", err, tc.want)
			}
		})
	}
}

// freeAddr returns a loopback address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// TestRun_MetricsAddr checks that CT_HTTP_METRICS_ADDR serves /metrics on its
// own listener and hides it on the main one.
func TestRun_MetricsAddr(t *testing.T) {
	newTestArchive(t)
	metricsAddr := freeAddr(t)
	t.Setenv("CT_HTTP_METRICS_ADDR", metricsAddr)
	base, stop := startRun(t)

	if code, _, _ := get(t, base+"/metrics"); code != http.StatusNotFound {
		t.Errorf("GET main /metrics = %d, want 404", code)
	}
	if code, _, body := get(t, base+"/logs.v3.json"); code != http.StatusOK || !strings.Contains(body, "log_list_timestamp") {
		t.Errorf("GET main /logs.v3.json = %d", code)
	}
	code, _, body := get(t, "http://"+metricsAddr+"/metrics")
	if code != http.StatusOK || !strings.Contains(body, "ct_archive_serve_archive_logs_discovered 1") {
		t.Errorf("GET metrics listener /metrics = %d, body has logs_discovered: %v", code, strings.Contains(body, "logs_discovered"))
	}
	if code, _, _ := get(t, "http://"+metricsAddr+"/logs.v3.json"); code != http.StatusNotFound {
		t.Errorf("GET metrics listener /logs.v3.json = %d, want 404", code)
	}
	if err := stop(); err != nil {
		t.Errorf("run() after cancel = %v, want nil", err)
	}
}

// TestRun_MetricsAddrInUse checks that a busy metrics port is a startup error.
func TestRun_MetricsAddrInUse(t *testing.T) {
	newTestArchive(t)
	busy, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cerr := busy.Close(); cerr != nil {
			t.Error(cerr)
		}
	})
	t.Setenv("CT_HTTP_METRICS_ADDR", busy.Addr().String())
	err = run(t.Context(), nil, io.Discard, io.Discard, "127.0.0.1:0", nil)
	if err == nil || !strings.Contains(err.Error(), "CT_HTTP_METRICS_ADDR") {
		t.Errorf("run() error = %v, want one naming CT_HTTP_METRICS_ADDR", err)
	}
}

// TestRun_Healthcheck checks -healthcheck against a running server, and that
// it fails when nothing listens.
func TestRun_Healthcheck(t *testing.T) {
	newTestArchive(t)
	base, stop := startRun(t)
	addr := strings.TrimPrefix(base, "http://")
	if err := run(t.Context(), []string{"-healthcheck"}, io.Discard, io.Discard, addr, nil); err != nil {
		t.Errorf("-healthcheck against a running server = %v, want nil", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"-healthcheck"}, io.Discard, io.Discard, addr, nil); err == nil {
		t.Error("-healthcheck with no server = nil, want an error")
	}
}

func TestHealthcheck_Responses(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		status int
		body   string
		ok     bool
	}{
		{"log list", http.StatusOK, `{"log_list_timestamp":"x"}`, true},
		{"not a log list", http.StatusOK, `hello`, false},
		{"server error", http.StatusServiceUnavailable, `{"log_list_timestamp":"x"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				if _, err := io.WriteString(w, tc.body); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			if err := healthcheck(t.Context(), srv.URL+"/logs.v3.json"); (err == nil) != tc.ok {
				t.Errorf("healthcheck() = %v, want ok %v", err, tc.ok)
			}
		})
	}
	if err := healthcheck(t.Context(), "http://bad host/"); err == nil {
		t.Error("healthcheck(bad URL) = nil, want an error")
	}
}

func TestHealthcheckURL(t *testing.T) {
	t.Parallel()
	for addr, want := range map[string]string{
		":8080":          "http://127.0.0.1:8080/logs.v3.json",
		"127.0.0.1:1234": "http://127.0.0.1:1234/logs.v3.json",
		"":               "http://127.0.0.1:8080/logs.v3.json",
	} {
		if got := healthcheckURL(addr); got != want {
			t.Errorf("healthcheckURL(%q) = %q, want %q", addr, got, want)
		}
	}
}
