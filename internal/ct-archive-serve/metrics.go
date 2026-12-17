package ctarchiveserve

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics provides low-cardinality Prometheus metrics for ct-archive-serve.
//
// Per specs/001-ct-archive-serve/spec.md (NFR-009), metrics are limited to:
// - `/logs.v3.json` aggregate
// - per-`<log>` aggregates for all `/<log>/...` requests combined
//
// Metrics MUST NOT be labeled by status code, endpoint name, or full request path.
type Metrics struct {
	gatherer prometheus.Gatherer

	logListV3JSONRequestsTotal   prometheus.Counter
	logListV3JSONRequestDuration prometheus.Histogram

	logRequestsTotal   *prometheus.CounterVec
	logRequestDuration *prometheus.HistogramVec

	archiveLogsDiscovered     prometheus.Gauge
	archiveZipPartsDiscovered prometheus.Gauge

	zipCacheOpen       prometheus.Gauge
	zipCacheEvictions  prometheus.Counter
	zipIntegrityPassed prometheus.Counter
	zipIntegrityFailed prometheus.Counter

	entryCacheHits      prometheus.Counter
	entryCacheMisses    prometheus.Counter
	entryCacheEvictions prometheus.Counter
	entryCacheBytes     prometheus.Gauge
	entryCacheItems     prometheus.Gauge

	partIndexLoadDuration prometheus.Histogram
	partIndexBytes        prometheus.Gauge

	s3Requests        *prometheus.CounterVec
	s3RequestDuration *prometheus.HistogramVec
	s3BytesRead       prometheus.Counter
}

// NewMetrics constructs and registers the service's metrics. If reg is also
// a prometheus.Gatherer (as a *prometheus.Registry is), Handler serves it;
// otherwise Handler serves the default registry.
func NewMetrics(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	gatherer, ok := reg.(prometheus.Gatherer)
	if !ok {
		gatherer = prometheus.DefaultGatherer
	}

	m := &Metrics{
		gatherer: gatherer,
		logListV3JSONRequestsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Subsystem: "http",
			Name:      "loglistv3_json_requests_total",
			Help:      "Total number of /logs.v3.json requests.",
		}),
		logListV3JSONRequestDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "ct_archive_serve",
			Subsystem: "http",
			Name:      "loglistv3_json_request_duration_seconds",
			Help:      "Duration of /logs.v3.json requests in seconds.",
			Buckets:   prometheus.DefBuckets,
		}),
		logRequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Subsystem: "http",
			Name:      "log_requests_total",
			Help:      "Total number of requests under /<log>/... aggregated by log.",
		}, []string{"log"}),
		logRequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "ct_archive_serve",
			Subsystem: "http",
			Name:      "log_request_duration_seconds",
			Help:      "Duration of requests under /<log>/... in seconds aggregated by log.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"log"}),

		archiveLogsDiscovered: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "ct_archive_serve",
			Name:      "archive_logs_discovered",
			Help:      "Number of archive logs currently discovered by the archive index.",
		}),
		archiveZipPartsDiscovered: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "ct_archive_serve",
			Name:      "archive_zip_parts_discovered",
			Help:      "Number of zip parts currently discovered across all logs by the archive index.",
		}),

		zipCacheOpen: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "ct_archive_serve",
			Name:      "zip_cache_open",
			Help:      "Current number of open zip parts held by the zip cache.",
		}),
		zipCacheEvictions: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Name:      "zip_cache_evictions_total",
			Help:      "Total number of zip cache evictions.",
		}),
		zipIntegrityPassed: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Name:      "zip_integrity_passed_total",
			Help:      "Total number of zip parts that passed structural integrity checks.",
		}),
		zipIntegrityFailed: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Name:      "zip_integrity_failed_total",
			Help:      "Total number of zip parts that failed structural integrity checks.",
		}),

		entryCacheHits: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Name:      "entry_cache_hits_total",
			Help:      "Total number of entry content cache hits.",
		}),
		entryCacheMisses: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Name:      "entry_cache_misses_total",
			Help:      "Total number of entry content cache misses.",
		}),
		entryCacheEvictions: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Name:      "entry_cache_evictions_total",
			Help:      "Total number of entry content cache evictions.",
		}),
		entryCacheBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "ct_archive_serve",
			Name:      "entry_cache_bytes",
			Help:      "Current bytes of decompressed content in the entry cache.",
		}),
		entryCacheItems: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "ct_archive_serve",
			Name:      "entry_cache_items",
			Help:      "Current number of items in the entry content cache.",
		}),

		partIndexLoadDuration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Namespace: "ct_archive_serve",
			Name:      "part_index_load_duration_seconds",
			Help:      "Time to open a zip part and load its central directory index.",
			Buckets:   prometheus.ExponentialBuckets(0.001, 4, 9), // 1ms to about 65s
		}),
		partIndexBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "ct_archive_serve",
			Name:      "part_index_bytes",
			Help:      "Approximate memory held by the indexes of the loaded zip parts.",
		}),

		s3Requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Name:      "s3_requests_total",
			Help:      "S3 requests by operation (stat, get, list) and result (ok, not_found, changed, error).",
		}, []string{"op", "result"}),
		s3RequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "ct_archive_serve",
			Name:      "s3_request_duration_seconds",
			Help:      "S3 request duration by operation, until the response headers for get.",
			Buckets:   prometheus.DefBuckets,
		}, []string{"op"}),
		s3BytesRead: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "ct_archive_serve",
			Name:      "s3_bytes_read_total",
			Help:      "Bytes read from S3 object bodies.",
		}),
	}

	reg.MustRegister(
		m.logListV3JSONRequestsTotal,
		m.logListV3JSONRequestDuration,
		m.logRequestsTotal,
		m.logRequestDuration,
		m.archiveLogsDiscovered,
		m.archiveZipPartsDiscovered,
		m.zipCacheOpen,
		m.zipCacheEvictions,
		m.zipIntegrityPassed,
		m.zipIntegrityFailed,
		m.entryCacheHits,
		m.entryCacheMisses,
		m.entryCacheEvictions,
		m.entryCacheBytes,
		m.entryCacheItems,
		m.partIndexLoadDuration,
		m.partIndexBytes,
		m.s3Requests,
		m.s3RequestDuration,
		m.s3BytesRead,
	)
	// Pre-create the S3 series, so they read 0 rather than being absent.
	for _, op := range []string{"stat", "get", "list"} {
		for _, result := range []string{"ok", "not_found", "changed", "error"} {
			m.s3Requests.WithLabelValues(op, result)
		}
	}

	return m
}

// Handler serves the registry the metrics were registered with.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return promhttp.Handler()
	}
	return promhttp.HandlerFor(m.gatherer, promhttp.HandlerOpts{})
}

func (m *Metrics) ObserveLogListV3JSONRequest(d time.Duration) {
	if m == nil {
		return
	}
	m.logListV3JSONRequestsTotal.Inc()
	m.logListV3JSONRequestDuration.Observe(d.Seconds())
}

func (m *Metrics) ObserveLogRequest(log string, d time.Duration) {
	if m == nil {
		return
	}
	m.logRequestsTotal.WithLabelValues(log).Inc()
	m.logRequestDuration.WithLabelValues(log).Observe(d.Seconds())
}

func (m *Metrics) SetArchiveDiscovered(logCount, zipPartCount int) {
	if m == nil {
		return
	}
	m.archiveLogsDiscovered.Set(float64(logCount))
	m.archiveZipPartsDiscovered.Set(float64(zipPartCount))
}

func (m *Metrics) SetZipCacheOpen(n int) {
	if m == nil {
		return
	}
	m.zipCacheOpen.Set(float64(n))
}

func (m *Metrics) IncZipCacheEvictions() {
	if m == nil {
		return
	}
	m.zipCacheEvictions.Inc()
}

func (m *Metrics) IncZipIntegrityPassed() {
	if m == nil {
		return
	}
	m.zipIntegrityPassed.Inc()
}

func (m *Metrics) IncZipIntegrityFailed() {
	if m == nil {
		return
	}
	m.zipIntegrityFailed.Inc()
}

// Entry content cache metrics.

func (m *Metrics) IncEntryCacheHits() {
	if m == nil {
		return
	}
	m.entryCacheHits.Inc()
}

func (m *Metrics) IncEntryCacheMisses() {
	if m == nil {
		return
	}
	m.entryCacheMisses.Inc()
}

func (m *Metrics) IncEntryCacheEvictions() {
	if m == nil {
		return
	}
	m.entryCacheEvictions.Inc()
}

// AddEntryCacheBytes adjusts the bytes held by the entry content cache.
func (m *Metrics) AddEntryCacheBytes(delta int64) {
	if m == nil {
		return
	}
	m.entryCacheBytes.Add(float64(delta))
}

// AddEntryCacheItems adjusts the number of entries held by the entry content cache.
func (m *Metrics) AddEntryCacheItems(delta int64) {
	if m == nil {
		return
	}
	m.entryCacheItems.Add(float64(delta))
}
// Part index and S3 metrics.

// ObservePartIndexLoad records the time to open a part and load its index.
func (m *Metrics) ObservePartIndexLoad(d time.Duration) {
	if m == nil {
		return
	}
	m.partIndexLoadDuration.Observe(d.Seconds())
}

// AddPartIndexBytes adjusts the memory held by loaded part indexes.
func (m *Metrics) AddPartIndexBytes(delta int64) {
	if m == nil {
		return
	}
	m.partIndexBytes.Add(float64(delta))
}

// ObserveS3Request records one S3 request. op is stat, get or list; result
// is ok, not_found, changed (ETag mismatch) or error.
func (m *Metrics) ObserveS3Request(op, result string, d time.Duration) {
	if m == nil {
		return
	}
	m.s3Requests.WithLabelValues(op, result).Inc()
	m.s3RequestDuration.WithLabelValues(op).Observe(d.Seconds())
}

// AddS3BytesRead counts bytes read from S3 object bodies.
func (m *Metrics) AddS3BytesRead(n int) {
	if m == nil {
		return
	}
	m.s3BytesRead.Add(float64(n))
}
