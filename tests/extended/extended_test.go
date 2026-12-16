//go:build extended

// Package extended holds end-to-end tests that run against ct-archive-serve
// containers reading the sample archive from a real S3 server (Garage). Run
// them with tests/extended/run.sh or make test-extended, which set
// CT_EXTENDED_GZIP_URL and CT_EXTENDED_NOGZIP_URL.
package extended

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"ct-archive-serve/tests/extended/sample"
)

func baseURL(t *testing.T, env string) string {
	t.Helper()
	u := os.Getenv(env)
	if u == "" {
		t.Skipf("%s not set; run tests/extended/run.sh", env)
	}
	return strings.TrimSuffix(u, "/")
}

// rawClient does not add Accept-Encoding or decompress, so tests see the
// bytes on the wire.
var rawClient = &http.Client{
	Timeout:   30 * time.Second,
	Transport: &http.Transport{DisableCompression: true},
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func do(t *testing.T, client *http.Client, method, url string, header map[string]string) response {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, url, err)
	}
	return response{resp.StatusCode, resp.Header, body}
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("gzip header: %v", err)
	}
	out, err := io.ReadAll(zr) // checks the CRC-32 and size trailer
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	return out
}

func mustEntry(t *testing.T, name string) []byte {
	t.Helper()
	b, ok := sample.Lookup(name)
	if !ok {
		t.Fatalf("sample has no %s", name)
	}
	return b
}

var dataTiles = []string{"tile/data/000", "tile/data/001.p/5"}

// TestDataTiles_Gzip checks that Deflate data tiles are sent gzip-encoded
// (whatever Accept-Encoding says), with a Content-Length that matches the
// body, and that they gunzip to the original bytes.
func TestDataTiles_Gzip(t *testing.T) {
	base := baseURL(t, "CT_EXTENDED_GZIP_URL")
	for _, tile := range dataTiles {
		want := mustEntry(t, tile)
		url := base + "/" + sample.Log + "/" + tile
		for _, ae := range []string{"", "gzip", "identity"} {
			r := do(t, rawClient, http.MethodGet, url, map[string]string{"Accept-Encoding": ae})
			if r.status != http.StatusOK {
				t.Fatalf("GET %s (Accept-Encoding %q): status %d", tile, ae, r.status)
			}
			if ce := r.header.Get("Content-Encoding"); ce != "gzip" {
				t.Errorf("GET %s (Accept-Encoding %q): Content-Encoding %q, want gzip", tile, ae, ce)
			}
			if cl := r.header.Get("Content-Length"); cl != strconv.Itoa(len(r.body)) {
				t.Errorf("GET %s: Content-Length %q, body %d bytes", tile, cl, len(r.body))
			}
			if len(r.body) >= len(want) {
				t.Errorf("GET %s: %d bytes on the wire for %d decoded, want compressed", tile, len(r.body), len(want))
			}
			if got := gunzip(t, r.body); !bytes.Equal(got, want) {
				t.Errorf("GET %s: gunzipped %d bytes differ from the %d expected", tile, len(got), len(want))
			}
			if ct := r.header.Get("Content-Type"); ct != "application/octet-stream" {
				t.Errorf("GET %s: Content-Type %q", tile, ct)
			}
		}

		// HEAD: same headers, no body.
		h := do(t, rawClient, http.MethodHead, url, nil)
		g := do(t, rawClient, http.MethodGet, url, nil)
		if h.status != http.StatusOK || len(h.body) != 0 {
			t.Errorf("HEAD %s: status %d, %d body bytes", tile, h.status, len(h.body))
		}
		for _, k := range []string{"Content-Encoding", "Content-Length", "Content-Type", "Cache-Control"} {
			if h.header.Get(k) != g.header.Get(k) {
				t.Errorf("HEAD %s: %s %q, GET has %q", tile, k, h.header.Get(k), g.header.Get(k))
			}
		}

		// Go's default client asks for gzip and decodes it transparently.
		d := do(t, &http.Client{Timeout: 30 * time.Second}, http.MethodGet, url, nil)
		if !bytes.Equal(d.body, want) {
			t.Errorf("GET %s with the default client: %d bytes, want %d decoded", tile, len(d.body), len(want))
		}
	}
}

// TestDataTiles_GzipDisabled checks CT_DATA_TILE_GZIP=false: data tiles are
// sent decompressed, without Content-Encoding, with an exact Content-Length.
func TestDataTiles_GzipDisabled(t *testing.T) {
	base := baseURL(t, "CT_EXTENDED_NOGZIP_URL")
	for _, tile := range dataTiles {
		want := mustEntry(t, tile)
		url := base + "/" + sample.Log + "/" + tile
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			r := do(t, rawClient, method, url, map[string]string{"Accept-Encoding": "gzip"})
			if r.status != http.StatusOK {
				t.Fatalf("%s %s: status %d", method, tile, r.status)
			}
			if ce := r.header.Get("Content-Encoding"); ce != "" {
				t.Errorf("%s %s: Content-Encoding %q, want none", method, tile, ce)
			}
			if cl := r.header.Get("Content-Length"); cl != strconv.Itoa(len(want)) {
				t.Errorf("%s %s: Content-Length %q, want %d", method, tile, cl, len(want))
			}
			if method == http.MethodGet && !bytes.Equal(r.body, want) {
				t.Errorf("GET %s: %d bytes, want the %d decompressed bytes", tile, len(r.body), len(want))
			}
		}
	}
}

// TestOtherAssets checks that checkpoints, hash tiles, issuers and log.v3.json
// are served unencoded and byte-for-byte, by both containers.
func TestOtherAssets(t *testing.T) {
	for _, env := range []string{"CT_EXTENDED_GZIP_URL", "CT_EXTENDED_NOGZIP_URL"} {
		base := baseURL(t, env)
		for _, name := range []string{"checkpoint", "log.v3.json", "tile/0/000", "tile/0/001.p/5", "tile/1/000.p/1", "issuer/" + sample.IssuerFingerprint()} {
			r := do(t, rawClient, http.MethodGet, base+"/"+sample.Log+"/"+name, map[string]string{"Accept-Encoding": "gzip"})
			if r.status != http.StatusOK {
				t.Errorf("%s GET %s: status %d", env, name, r.status)
				continue
			}
			if ce := r.header.Get("Content-Encoding"); ce != "" {
				t.Errorf("%s GET %s: Content-Encoding %q, want none", env, name, ce)
			}
			if want := mustEntry(t, name); !bytes.Equal(r.body, want) {
				t.Errorf("%s GET %s: %d bytes differ from the %d expected", env, name, len(r.body), len(want))
			}
		}
	}
}

// TestNotFound checks 404s for missing tiles, parts, logs, and for objects
// discovery must ignore (outside the prefix, or folders not matching ct_*).
func TestNotFound(t *testing.T) {
	base := baseURL(t, "CT_EXTENDED_GZIP_URL")
	for _, path := range []string{
		"/" + sample.Log + "/tile/data/002",      // not in the part
		"/" + sample.Log + "/tile/data/x001/000", // part 001 is outside the prefix
		"/" + sample.Log + "/tile/0/002",         // missing hash tile
		"/" + sample.Log + "/issuer/" + strings.Repeat("0", 64),
		"/not_a_log/checkpoint", // folder without the ct_ prefix
		"/no_such_log/checkpoint",
	} {
		if r := do(t, rawClient, http.MethodGet, base+path, nil); r.status != http.StatusNotFound {
			t.Errorf("GET %s: status %d, want 404", path, r.status)
		}
	}
}

// TestLogList checks that /logs.v3.json lists exactly the sample log, with
// URLs on this server and has_issuers set.
func TestLogList(t *testing.T) {
	base := baseURL(t, "CT_EXTENDED_GZIP_URL")
	r := do(t, rawClient, http.MethodGet, base+"/logs.v3.json", nil)
	if r.status != http.StatusOK {
		t.Fatalf("GET /logs.v3.json: status %d", r.status)
	}
	var list struct {
		Operators []struct {
			TiledLogs []map[string]any `json:"tiled_logs"`
		} `json:"operators"`
	}
	if err := json.Unmarshal(r.body, &list); err != nil {
		t.Fatalf("logs.v3.json: %v\n%s", err, r.body)
	}
	var logs []map[string]any
	for _, op := range list.Operators {
		logs = append(logs, op.TiledLogs...)
	}
	if len(logs) != 1 {
		t.Fatalf("logs.v3.json has %d tiled logs, want 1:\n%s", len(logs), r.body)
	}
	if !strings.Contains(string(r.body), "/"+sample.Log) {
		t.Errorf("logs.v3.json does not reference /%s:\n%s", sample.Log, r.body)
	}
	if !strings.Contains(string(r.body), `"has_issuers":true`) {
		t.Errorf("logs.v3.json: want has_issuers true:\n%s", r.body)
	}
}

// TestMetrics checks that /metrics shows the S3 backend at work.
func TestMetrics(t *testing.T) {
	base := baseURL(t, "CT_EXTENDED_GZIP_URL")
	// Make sure at least one tile was read from S3.
	_ = do(t, rawClient, http.MethodGet, base+"/"+sample.Log+"/tile/data/000", nil)
	r := do(t, rawClient, http.MethodGet, base+"/metrics", nil)
	if r.status != http.StatusOK {
		t.Fatalf("GET /metrics: status %d", r.status)
	}
	for _, series := range []string{
		`ct_archive_serve_s3_requests_total{op="list",result="ok"}`,
		`ct_archive_serve_s3_requests_total{op="stat",result="ok"}`,
		`ct_archive_serve_s3_requests_total{op="get",result="ok"}`,
	} {
		v, ok := metricValue(string(r.body), series)
		if !ok || v < 1 {
			t.Errorf("%s = %v (found %v), want >= 1", series, v, ok)
		}
	}
	if v, ok := metricValue(string(r.body), "ct_archive_serve_s3_bytes_read_total"); !ok || v <= 0 {
		t.Errorf("ct_archive_serve_s3_bytes_read_total = %v (found %v), want > 0", v, ok)
	}
	if v, ok := metricValue(string(r.body), `ct_archive_serve_s3_requests_total{op="get",result="error"}`); ok && v != 0 {
		t.Errorf("S3 get errors = %v, want 0", v)
	}
}

func metricValue(text, series string) (float64, bool) {
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(line, series+" "); ok {
			v, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
			return v, err == nil
		}
	}
	return 0, false
}
