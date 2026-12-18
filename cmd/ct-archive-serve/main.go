package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	ctarchiveserve "ct-archive-serve/internal/ct-archive-serve"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// listenAddr is where the HTTP server listens (spec.md: plain HTTP on 8080).
const listenAddr = ":8080"

// shutdownTimeout bounds how long in-flight requests may take to finish
// once a shutdown signal arrives.
const shutdownTimeout = 10 * time.Second

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr, listenAddr, nil); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ct-archive-serve: %v\n", err)
		stop()
		os.Exit(1) //nolint:gocritic // exitAfterDefer: stop() is called above
	}
}

// options are the command line flags.
type options struct {
	verbose     bool
	debug       bool
	help        bool
	healthcheck bool
	version     bool
}

// parseFlags parses the command line. Usage errors are written to stderr.
func parseFlags(args []string, stderr io.Writer) (options, *flag.FlagSet, error) {
	var o options
	fs := flag.NewFlagSet("ct-archive-serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	for _, name := range []string{"h", "help"} {
		fs.BoolVar(&o.help, name, false, "Show help")
	}
	for _, name := range []string{"v", "verbose"} {
		fs.BoolVar(&o.verbose, name, false, "Enable verbose logging (log successful HTTP requests)")
	}
	for _, name := range []string{"d", "debug"} {
		fs.BoolVar(&o.debug, name, false, "Enable debug logging")
	}
	fs.BoolVar(&o.version, "version", false, "Print the version and exit")
	fs.BoolVar(&o.healthcheck, "healthcheck", false, "Check that a server on this host's port 8080 serves /logs.v3.json, then exit 0 if it does and 1 if not (for container health checks)")
	if err := fs.Parse(args); err != nil {
		return o, fs, fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() > 0 {
		return o, fs, fmt.Errorf("unexpected arguments: %v", fs.Args())
	}
	return o, fs, nil
}

// printHelp writes the usage, flags and environment variables to w.
func printHelp(w io.Writer, fs *flag.FlagSet) error {
	if _, err := fmt.Fprintf(w, "Usage: %s [flags]\n\nFlags:\n", fs.Name()); err != nil {
		return fmt.Errorf("write help: %w", err)
	}
	fs.SetOutput(w)
	fs.PrintDefaults()
	if _, err := io.WriteString(w, envHelp); err != nil {
		return fmt.Errorf("write help: %w", err)
	}
	return nil
}

// run starts the server on addr and serves until ctx is cancelled, then
// shuts down gracefully. Help goes to stdout and usage errors to stderr. ready, if not nil, is called with the listening
// address once the listener is bound.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, addr string, ready func(net.Addr)) error {
	opts, fs, err := parseFlags(args, stderr)
	if err != nil {
		return err
	}
	if opts.help {
		return printHelp(stdout, fs)
	}
	if opts.version {
		if _, werr := fmt.Fprintf(stdout, "ct-archive-serve %s\n", buildVersion()); werr != nil {
			return fmt.Errorf("write version: %w", werr)
		}
		return nil
	}
	if opts.healthcheck {
		return healthcheck(ctx, healthcheckURL(addr))
	}

	logger := ctarchiveserve.NewLogger(ctarchiveserve.LoggerOptions{Verbose: opts.verbose, Debug: opts.debug})
	logger.Debug("Loading configuration from environment")
	cfg, err := ctarchiveserve.LoadConfig()
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	logger.Debug("Configuration loaded", "archive_path", cfg.ArchivePath, "folder_pattern", cfg.ArchiveFolderPattern)

	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	registerBuildInfo(reg, buildVersion())

	// Background refresh loops stop when ctx is cancelled.
	server, err := newServer(ctx, cfg, logger, reg)
	if err != nil {
		return err
	}
	server.SetVerbose(opts.verbose)

	// With CT_HTTP_METRICS_ADDR set, /metrics moves to its own listener so it
	// need not be reachable wherever the archive is.
	var metricsLn net.Listener
	if cfg.HTTPMetricsAddr != "" {
		metricsLn, err = (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.HTTPMetricsAddr)
		if err != nil {
			return fmt.Errorf("listen on %s (CT_HTTP_METRICS_ADDR): %w", cfg.HTTPMetricsAddr, err)
		}
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		err = fmt.Errorf("listen on %s: %w", addr, err)
		if metricsLn != nil {
			err = errors.Join(err, metricsLn.Close())
		}
		return err
	}
	if ready != nil {
		ready(ln.Addr())
	}
	if metricsLn == nil {
		return serve(ctx, newHTTPServer(cfg, server), ln, logger)
	}

	// Either listener failing stops both.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	metricsErr := make(chan error, 1)
	go func() {
		merr := serve(ctx, newHTTPServer(cfg, server.MetricsHandler()), metricsLn, logger.With("listener", "metrics"))
		cancel()
		metricsErr <- merr
	}()
	err = serve(ctx, newHTTPServer(cfg, server), ln, logger)
	cancel()
	return errors.Join(err, <-metricsErr)
}

// healthcheckTimeout bounds a -healthcheck request.
const healthcheckTimeout = 5 * time.Second

// healthcheckURL is the /logs.v3.json URL on the loopback address for a
// server listening on addr.
func healthcheckURL(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "" {
		port = "8080"
	}
	return "http://" + net.JoinHostPort("127.0.0.1", port) + "/logs.v3.json"
}

// healthcheck GETs url and succeeds if it answers 200 with a log list. It
// replaces curl in the container image's HEALTHCHECK.
func healthcheck(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, healthcheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	// No proxy: the check is for this host's own listener.
	client := &http.Client{Transport: &http.Transport{Proxy: nil}}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("healthcheck: read %s: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck: %s returned %s", url, resp.Status)
	}
	if !bytes.Contains(body, []byte("log_list_timestamp")) {
		return fmt.Errorf("healthcheck: %s is not a log list", url)
	}
	return nil
}

// newServer builds the archive backend, caches and logs.v3.json builder from
// cfg, starts their refresh loops under ctx, and returns the HTTP handler.
func newServer(ctx context.Context, cfg ctarchiveserve.Config, logger *slog.Logger, reg *prometheus.Registry) (*ctarchiveserve.Server, error) {
	metrics := ctarchiveserve.NewMetrics(reg)

	// Select the archive backend: where zip parts are discovered and read.
	var (
		store  ctarchiveserve.PartStore
		lister ctarchiveserve.PartLister
	)
	switch cfg.ArchiveBackend {
	case "s3":
		s3, err := ctarchiveserve.NewS3StoreFromConfig(cfg.S3, metrics)
		if err != nil {
			return nil, fmt.Errorf("initialize S3 archive backend: %w", err)
		}
		store, lister = s3, s3
	default:
		store = ctarchiveserve.NewLocalPartStore()
		lister = ctarchiveserve.NewLocalPartLister(cfg.ArchivePath, cfg.ArchiveFolderPrefix)
	}
	logger.Info("Archive backend", "backend", cfg.ArchiveBackend, "archive", fmt.Sprint(lister))

	archiveIndex, err := ctarchiveserve.NewArchiveIndexWithLister(cfg, lister, logger, metrics)
	if err != nil {
		return nil, fmt.Errorf("initialize archive index: %w", err)
	}
	logger.Debug("Starting archive index refresh loop", "interval", cfg.ArchiveRefreshInterval)
	archiveIndex.Start(ctx)

	// The part cache holds opened zip parts and their central directory
	// indexes. Loading an index is also the zip integrity check.
	logger.Debug("Initializing zip part cache", "max_open", cfg.ZipCacheMaxOpen, "max_concurrent_opens", cfg.ZipCacheMaxConcurrentOpens, "fail_ttl", cfg.ZipIntegrityFailTTL)
	zipReader := ctarchiveserve.NewZipReader(ctarchiveserve.NewPartCache(store, ctarchiveserve.PartCacheOptions{
		MaxOpen:            cfg.ZipCacheMaxOpen,
		MaxConcurrentLoads: cfg.ZipCacheMaxConcurrentOpens,
		FailTTL:            cfg.ZipIntegrityFailTTL,
		Metrics:            metrics,
	}))
	if cfg.EntryContentCacheMaxBytes > 0 {
		logger.Debug("Initializing entry content cache", "max_bytes", cfg.EntryContentCacheMaxBytes)
		zipReader.SetEntryContentCache(ctarchiveserve.NewEntryContentCache(cfg.EntryContentCacheMaxBytes, metrics))
	} else {
		logger.Debug("Entry content cache disabled (CT_ENTRY_CACHE_MAX_BYTES=0)")
	}
	if cfg.DisableDataTileGzip {
		logger.Info("Gzip data tile serving disabled (CT_DATA_TILE_GZIP=false); data tiles will be sent decompressed")
	}

	// The first logs.v3.json refresh runs before Start returns; URLs are set
	// per request.
	logger.Debug("Performing initial logs.v3.json refresh (this may take time with many archives)", "interval", cfg.LogListV3JSONRefreshInterval)
	logListV3JSON := ctarchiveserve.NewLogListV3JSONBuilder(cfg, zipReader, archiveIndex, logger)
	logListV3JSON.Start(ctx)
	logger.Debug("Logs.v3.json initial refresh completed")

	return ctarchiveserve.NewServer(cfg, logger, metrics, archiveIndex, zipReader, logListV3JSON), nil
}

// newHTTPServer configures the timeouts and limits of spec.md FR-012.
func newHTTPServer(cfg ctarchiveserve.Config, handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: cfg.HTTPReadHeaderTimeout,
		IdleTimeout:       cfg.HTTPIdleTimeout,
		MaxHeaderBytes:    cfg.HTTPMaxHeaderBytes,
		WriteTimeout:      cfg.HTTPWriteTimeout,
		ReadTimeout:       cfg.HTTPReadTimeout,
	}
}

// serve serves on ln until ctx is cancelled, then shuts down, giving
// in-flight requests up to shutdownTimeout to finish.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, logger *slog.Logger) error {
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	logger.Info("Starting ct-archive-serve", "version", buildVersion(), "addr", ln.Addr().String())

	select {
	case err := <-errc:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	logger.Info("Shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	logger.Info("Server stopped")
	return nil
}

// envHelp documents the environment variables. Keep it in step with
// internal/ct-archive-serve/config.go; TestHelp_ListsEveryVariable checks
// that every variable read there is listed.
const envHelp = "\nEnvironment Variables:\n\n" +
	"Archive Configuration:\n" +
	"  CT_ARCHIVE_PATH\n" +
	"    Path to the archive directory containing log folders (default: /var/log/ct/archive)\n\n" +
	"  CT_ARCHIVE_FOLDER_PATTERN\n" +
	"    Glob pattern for matching log folders, must end with '*' (default: ct_*)\n" +
	"    Example: ct_* matches folders like ct_digicert_nessie_2022/\n\n" +
	"  CT_ARCHIVE_BACKEND\n" +
	"    Where zip parts live: local (CT_ARCHIVE_PATH) or s3 (default: local)\n\n" +
	"S3 Backend (CT_ARCHIVE_BACKEND=s3), objects <prefix>/<folder>/NNN.zip:\n" +
	"  CT_ARCHIVE_S3_ENDPOINT    Endpoint URL; the scheme selects TLS (e.g. https://s3.example.net)\n" +
	"  CT_ARCHIVE_S3_BUCKET      Bucket name\n" +
	"  CT_ARCHIVE_S3_PREFIX      Key prefix of the archive folders (default: bucket root)\n" +
	"  CT_ARCHIVE_S3_REGION      Region (optional)\n" +
	"  CT_ARCHIVE_S3_ACCESS_KEY_ID, CT_ARCHIVE_S3_SECRET_ACCESS_KEY\n" +
	"                            Credentials; anonymous without them, which usually cannot list the bucket\n" +
	"  CT_ARCHIVE_S3_PATH_STYLE  Path-style addressing (default: true)\n" +
	"  CT_ARCHIVE_S3_MAX_CONNS   Keep-alive connection pool size (default: 256)\n" +
	"  CT_ARCHIVE_S3_TIMEOUT     Per-request timeout, retries included (default: 10s)\n" +
	"  CT_ARCHIVE_S3_MAX_RETRIES Attempts per request, 1 disables retries (default: 3)\n" +
	"  CT_ARCHIVE_S3_LIST_TIMEOUT Timeout for one full bucket listing (default: 5m)\n" +
	"  CT_ARCHIVE_S3_LOG_PREFIX  Prefix added to folder names to form log names (e.g. ipng_)\n" +
	"    Folders are matched by CT_ARCHIVE_FOLDER_PATTERN; set it to * for unprefixed folders.\n\n" +
	"Refresh Intervals:\n" +
	"  CT_LOGLISTV3_JSON_REFRESH_INTERVAL\n" +
	"    Interval for refreshing /logs.v3.json (default: 10m)\n" +
	"    Format: Go duration (e.g., 10m, 5m, 30s, 1h)\n" +
	"    Optimized for large archive sets (100+ logs, 10TB+ data)\n\n" +
	"  CT_ARCHIVE_REFRESH_INTERVAL\n" +
	"    Interval for refreshing archive index (default: 5m)\n" +
	"    Format: Go duration (e.g., 5m, 1m, 30s)\n" +
	"    Optimized for large archive sets to reduce disk I/O\n\n" +
	"Zip Cache Configuration:\n" +
	"  CT_ZIP_CACHE_MAX_OPEN\n" +
	"    Maximum number of open zip parts to cache (default: 2048)\n" +
	"    Higher values improve performance for hot zip parts but increase memory usage\n\n" +
	"  CT_ZIP_CACHE_MAX_CONCURRENT_OPENS\n" +
	"    Maximum concurrent zip part opens and index loads (default: 64)\n" +
	"    Limits I/O storms during cold starts when many zip parts are opened simultaneously\n" +
	"    Must be > 0\n\n" +
	"  CT_ZIP_INTEGRITY_FAIL_TTL\n" +
	"    TTL for failed zip integrity checks (default: 5m)\n" +
	"    Failed zip parts are re-tested after this interval\n" +
	"    Format: Go duration (e.g., 5m, 1m, 10m)\n\n" +
	"  CT_ENTRY_CACHE_MAX_BYTES\n" +
	"    Maximum bytes of decompressed entry content to cache in memory (default: 268435456, 256MiB)\n" +
	"    Set to 0 to disable entry content caching\n" +
	"    Higher values reduce decompression overhead for frequently accessed tiles\n\n" +
	"Data Tiles:\n" +
	"  CT_DATA_TILE_GZIP\n" +
	"    Send deflate-compressed data tiles as stored, with Content-Encoding: gzip (default: true)\n" +
	"    Set to false to send data tiles decompressed\n\n" +
	"HTTP Server Configuration:\n" +
	"  CT_HTTP_READ_HEADER_TIMEOUT\n" +
	"    Maximum time to read request headers (default: 5s)\n" +
	"    Format: Go duration (e.g., 5s, 10s, 0 to disable)\n\n" +
	"  CT_HTTP_IDLE_TIMEOUT\n" +
	"    Maximum idle connection timeout (default: 60s)\n" +
	"    Format: Go duration (e.g., 60s, 2m, 0 to disable)\n\n" +
	"  CT_HTTP_MAX_HEADER_BYTES\n" +
	"    Maximum size of request headers in bytes (default: 8192)\n" +
	"    Must be > 0\n\n" +
	"  CT_HTTP_WRITE_TIMEOUT\n" +
	"    Maximum time to write response (default: 60s)\n" +
	"    Format: Go duration (e.g., 30s, 1m, 0 to disable)\n\n" +
	"  CT_HTTP_READ_TIMEOUT\n" +
	"    Maximum time to read request body (default: 0, disabled)\n" +
	"    Format: Go duration (e.g., 30s, 1m, 0 to disable)\n\n" +
	"  CT_HTTP_TRUSTED_SOURCES\n" +
	"    CSV list of trusted IP addresses or CIDR networks for X-Forwarded-* headers\n" +
	"    If set, X-Forwarded-Host and X-Forwarded-Proto are trusted when request\n" +
	"    source IP matches. If unset or empty, X-Forwarded-* headers are ignored.\n" +
	"    Format: comma-separated IPs or CIDRs (e.g., 127.0.0.1/32,10.0.0.0/8)\n" +
	"    Example: 127.0.0.1/32,10.0.0.0/8,172.16.0.0/12\n\n" +
	"  CT_HTTP_METRICS_ADDR\n" +
	"    Serve /metrics on its own listener at this host:port instead of on :8080 (default: unset)\n" +
	"    When set, /metrics on :8080 returns 404. Example: 127.0.0.1:9090 or :9090\n\n" +
	"For more details, see README.md\n"

// registerBuildInfo registers ct_archive_serve_build_info, a constant 1 whose
// version label says which build is running.
func registerBuildInfo(reg prometheus.Registerer, v string) {
	reg.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name:        "ct_archive_serve_build_info",
		Help:        "Always 1; the version label is the version ct-archive-serve was built as.",
		ConstLabels: prometheus.Labels{"version": v},
	}, func() float64 { return 1 }))
}
