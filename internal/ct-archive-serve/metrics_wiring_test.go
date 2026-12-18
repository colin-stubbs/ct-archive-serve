package ctarchiveserve

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

// TestMetrics_EntryCache checks that the entry content cache keeps its hit,
// miss, eviction, bytes and items metrics up to date.
func TestMetrics_EntryCache(t *testing.T) {
	t.Parallel()
	m := NewMetrics(prometheus.NewRegistry())
	// 64 shards of 100 bytes.
	c := NewEntryContentCache(6400, m)

	if _, ok := c.Get("a.zip", "x"); ok {
		t.Fatal("hit on an empty cache")
	}
	c.Put("a.zip", "x", make([]byte, 60))
	if _, ok := c.Get("a.zip", "x"); !ok {
		t.Fatal("miss after Put")
	}
	assertGauge(t, "hits", m.entryCacheHits, 1)
	assertGauge(t, "misses", m.entryCacheMisses, 1)
	assertGauge(t, "bytes", m.entryCacheBytes, 60)
	assertGauge(t, "items", m.entryCacheItems, 1)

	// Replacing the entry in place changes the bytes held.
	c.Put("a.zip", "x", make([]byte, 80))
	assertGauge(t, "bytes after an in-place update", m.entryCacheBytes, 80)
	assertGauge(t, "items after an in-place update", m.entryCacheItems, 1)

	// Fill one shard past its budget to force an eviction.
	shard := c.shardFor(compositeKey("a.zip", "x"))
	for i := 0; ; i++ {
		name := fmt.Sprintf("y%d", i)
		if c.shardFor(compositeKey("a.zip", name)) != shard {
			continue
		}
		c.Put("a.zip", name, make([]byte, 60))
		break
	}
	assertGauge(t, "evictions", m.entryCacheEvictions, 1)
	assertGauge(t, "bytes after eviction", m.entryCacheBytes, 60)
	assertGauge(t, "items after eviction", m.entryCacheItems, 1)
}

// TestMetrics_EntryCacheConcurrent runs Put on many shards at once with
// metrics enabled, so -race sees the totals computed for the gauges.
func TestMetrics_EntryCacheConcurrent(t *testing.T) {
	t.Parallel()
	m := NewMetrics(prometheus.NewRegistry())
	c := NewEntryContentCache(1<<20, m)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Go(func() {
			for i := range 200 {
				c.Put(fmt.Sprintf("%d.zip", g), strconv.Itoa(i), make([]byte, 16))
			}
		})
	}
	wg.Wait()
	assertGauge(t, "items", m.entryCacheItems, 8*200)
	assertGauge(t, "bytes", m.entryCacheBytes, 8*200*16)
}

// TestMetrics_PartCache checks the zip cache open gauge, eviction counter and
// integrity pass/fail counters.
func TestMetrics_PartCache(t *testing.T) {
	t.Parallel()
	m := NewMetrics(prometheus.NewRegistry())
	dir := t.TempDir()
	paths := makeParts(t, dir, 3*defaultPartCacheShards)
	c := NewPartCache(NewLocalPartStore(), PartCacheOptions{MaxOpen: defaultPartCacheShards, FailTTL: time.Minute, Metrics: m})

	for _, p := range paths {
		h, err := c.Acquire(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
	}
	assertGauge(t, "integrity passed", m.zipIntegrityPassed, float64(len(paths)))
	assertGauge(t, "open", m.zipCacheOpen, float64(c.Len()))
	if got := testutil.ToFloat64(m.zipCacheEvictions); got != float64(len(paths)-c.Len()) {
		t.Errorf("evictions = %v, want %d (parts loaded %d - still open %d)", got, len(paths)-c.Len(), len(paths), c.Len())
	}

	bad := filepath.Join(dir, "bad.zip")
	if err := os.WriteFile(bad, []byte("not-a-zip"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second attempt is answered from the fail TTL
		if _, err := c.Acquire(t.Context(), bad); err == nil {
			t.Fatal("Acquire() of a non-zip succeeded")
		}
	}
	assertGauge(t, "integrity failed", m.zipIntegrityFailed, 1)
}

// TestMetrics_ArchiveDiscovered checks the discovered logs and parts gauges.
func TestMetrics_ArchiveDiscovered(t *testing.T) {
	t.Parallel()
	f := newErrorFixture(t)
	m := f.server.metrics
	assertGauge(t, "logs", m.archiveLogsDiscovered, 3)
	assertGauge(t, "parts", m.archiveZipPartsDiscovered, 3)
}

// TestMetrics_Requests checks that requests are counted per discovered log,
// whatever their status, that unknown log names create no series, and that
// /logs.v3.json requests are counted.
func TestMetrics_Requests(t *testing.T) {
	t.Parallel()
	f := newErrorFixture(t)
	m := f.server.metrics

	for _, req := range []struct{ method, path string }{
		{http.MethodGet, "/good/checkpoint"},        // 200
		{http.MethodHead, "/good/tile/0/x000"},      // 200
		{http.MethodGet, "/good/tile/0/x001"},       // 404
		{http.MethodPost, "/good/checkpoint"},       // 405
		{http.MethodGet, "/broken/checkpoint"},      // 503
		{http.MethodGet, "/no_such_log/checkpoint"}, // unknown log: no series
		{http.MethodGet, "/logs.v3.json"},           // 500: no builder
		{http.MethodGet, "/metrics"},
	} {
		serve(t, f.server, req.method, req.path)
	}

	if got := testutil.ToFloat64(m.logRequestsTotal.WithLabelValues("good")); got != 4 {
		t.Errorf(`log_requests_total{log="good"} = %v, want 4`, got)
	}
	if got := testutil.ToFloat64(m.logRequestsTotal.WithLabelValues("broken")); got != 1 {
		t.Errorf(`log_requests_total{log="broken"} = %v, want 1`, got)
	}
	if n := testutil.CollectAndCount(m.logRequestsTotal); n != 2 {
		t.Errorf("log_requests_total has %d series, want 2 (good, broken)", n)
	}
	if n := testutil.CollectAndCount(m.logRequestDuration); n != 2 {
		t.Errorf("log_request_duration_seconds has %d series, want 2", n)
	}
	assertGauge(t, "logs.v3.json requests", m.logListV3JSONRequestsTotal, 1)
	if n := testutil.CollectAndCount(m.logListV3JSONRequestDuration); n != 1 {
		t.Errorf("loglistv3_json_request_duration_seconds has %d series, want 1", n)
	}
}

func assertGauge(t *testing.T, name string, c prometheus.Collector, want float64) {
	t.Helper()
	if got := testutil.ToFloat64(c); got != want {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

// TestMetrics_NilReceiver checks that every recording method is a no-op on
// a nil *Metrics, which components get when metrics are not wired up.
func TestMetrics_NilReceiver(t *testing.T) {
	t.Parallel()
	var m *Metrics
	m.ObserveLogListV3JSONRequest(time.Millisecond)
	m.ObserveLogRequest("a", time.Millisecond)
	m.SetArchiveDiscovered(1, 1)
	m.SetZipCacheOpen(1)
	m.IncZipCacheEvictions()
	m.IncZipIntegrityPassed()
	m.IncZipIntegrityFailed()
	m.IncEntryCacheHits()
	m.IncEntryCacheMisses()
	m.IncEntryCacheEvictions()
	m.AddEntryCacheBytes(1)
	m.AddEntryCacheItems(1)
	m.ObservePartIndexLoad(time.Millisecond)
	m.AddPartIndexBytes(1)
	m.ObserveS3Request("get", "ok", time.Millisecond)
	m.AddS3BytesRead(1)
	if m.Handler() == nil {
		t.Error("nil Metrics has no Handler")
	}
}
