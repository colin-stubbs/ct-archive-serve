package ctarchiveserve

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// TestMetricsAddr_MovesMetricsOffMainHandler checks that with
// CT_HTTP_METRICS_ADDR set the main handler hides /metrics and
// MetricsHandler serves it, for GET and HEAD only.
func TestMetricsAddr_MovesMetricsOffMainHandler(t *testing.T) {
	t.Parallel()
	metrics := NewMetrics(prometheus.NewRegistry())
	metrics.SetArchiveDiscovered(3, 4)
	server := NewServer(Config{HTTPMetricsAddr: "127.0.0.1:9090"}, NewLogger(LoggerOptions{}), metrics, nil, nil, nil)

	w := httptest.NewRecorder()
	server.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	if w.Code != http.StatusNotFound {
		t.Errorf("main handler GET /metrics = %d, want 404", w.Code)
	}

	h := server.MetricsHandler()
	for _, tc := range []struct {
		method, path string
		want         int
		wantBody     bool
	}{
		{http.MethodGet, "/metrics", http.StatusOK, true},
		{http.MethodHead, "/metrics", http.StatusOK, false},
		{http.MethodPost, "/metrics", http.StatusMethodNotAllowed, false},
		{http.MethodGet, "/logs.v3.json", http.StatusNotFound, false},
		{http.MethodGet, "/", http.StatusNotFound, false},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil))
		if w.Code != tc.want {
			t.Errorf("metrics handler %s %s = %d, want %d", tc.method, tc.path, w.Code, tc.want)
		}
		if got := strings.Contains(w.Body.String(), "ct_archive_serve_archive_logs_discovered 3"); got != tc.wantBody {
			t.Errorf("metrics handler %s %s body has metrics = %v, want %v", tc.method, tc.path, got, tc.wantBody)
		}
	}
}

func TestParseConfig_MetricsAddr(t *testing.T) {
	t.Parallel()
	cfg, err := parseConfigFromMap(map[string]string{})
	if err != nil || cfg.HTTPMetricsAddr != "" {
		t.Fatalf("default HTTPMetricsAddr = %q, %v; want empty", cfg.HTTPMetricsAddr, err)
	}
	for _, v := range []string{":9090", "127.0.0.1:9090", "[::1]:9090"} {
		cfg, err := parseConfigFromMap(map[string]string{"CT_HTTP_METRICS_ADDR": v})
		if err != nil || cfg.HTTPMetricsAddr != v {
			t.Errorf("CT_HTTP_METRICS_ADDR=%q: got %q, %v", v, cfg.HTTPMetricsAddr, err)
		}
	}
	for _, v := range []string{"9090", "localhost", "a:b:c"} {
		if _, err := parseConfigFromMap(map[string]string{"CT_HTTP_METRICS_ADDR": v}); err == nil {
			t.Errorf("CT_HTTP_METRICS_ADDR=%q: error = nil, want one", v)
		}
	}
}
