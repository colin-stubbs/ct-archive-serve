package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	ctarchiveserve "ct-archive-serve/internal/ct-archive-serve"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

func main() {
	var (
		help        = flag.Bool("h", false, "Show help")
		helpLong    = flag.Bool("help", false, "Show help")
		verbose     = flag.Bool("v", false, "Enable verbose logging (log successful HTTP requests)")
		verboseLong = flag.Bool("verbose", false, "Enable verbose logging (log successful HTTP requests)")
		debug       = flag.Bool("d", false, "Enable debug logging")
		debugLong   = flag.Bool("debug", false, "Enable debug logging")
	)
	flag.Parse()

	if *help || *helpLong {
		// Help output to stdout - if this fails, the program is in a bad state anyway
		_, _ = fmt.Fprintf(os.Stdout, "Usage: %s [flags]\n\n", os.Args[0])
		_, _ = fmt.Fprintf(os.Stdout, "Flags:\n")
		flag.PrintDefaults()
		_, _ = fmt.Fprintf(os.Stdout, "\nEnvironment Variables:\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "Archive Configuration:\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_PATH\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Path to the archive directory containing log folders (default: /var/log/ct/archive)\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_FOLDER_PATTERN\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Glob pattern for matching log folders, must end with '*' (default: ct_*)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Example: ct_* matches folders like ct_digicert_nessie_2022/\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_BACKEND\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Where zip parts live: local (CT_ARCHIVE_PATH) or s3 (default: local)\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "S3 Backend (CT_ARCHIVE_BACKEND=s3), objects <prefix>/<folder>/NNN.zip:\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_ENDPOINT    Endpoint URL; the scheme selects TLS (e.g. https://s3.example.net)\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_BUCKET      Bucket name\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_PREFIX      Key prefix of the archive folders (default: bucket root)\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_REGION      Region (optional)\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_ACCESS_KEY_ID, CT_ARCHIVE_S3_SECRET_ACCESS_KEY\n")
		_, _ = fmt.Fprintf(os.Stdout, "                            Credentials; anonymous without them, which usually cannot list the bucket\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_PATH_STYLE  Path-style addressing (default: true)\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_MAX_CONNS   Keep-alive connection pool size (default: 256)\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_TIMEOUT     Per-request timeout, retries included (default: 10s)\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_MAX_RETRIES Attempts per request, 1 disables retries (default: 3)\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_LIST_TIMEOUT Timeout for one full bucket listing (default: 5m)\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_S3_LOG_PREFIX  Prefix added to folder names to form log names (e.g. ipng_)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Folders are matched by CT_ARCHIVE_FOLDER_PATTERN; set it to * for unprefixed folders.\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "Refresh Intervals:\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_LOGLISTV3_JSON_REFRESH_INTERVAL\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Interval for refreshing /logs.v3.json (default: 10m)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Format: Go duration (e.g., 10m, 5m, 30s, 1h)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Optimized for large archive sets (100+ logs, 10TB+ data)\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ARCHIVE_REFRESH_INTERVAL\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Interval for refreshing archive index (default: 5m)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Format: Go duration (e.g., 5m, 1m, 30s)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Optimized for large archive sets to reduce disk I/O\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "Zip Cache Configuration:\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ZIP_CACHE_MAX_OPEN\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Maximum number of open zip parts to cache (default: 256)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Higher values improve performance for hot zip parts but increase memory usage\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ZIP_CACHE_MAX_CONCURRENT_OPENS\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Maximum concurrent zip.OpenReader calls (default: 8)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Limits I/O storms during cold starts when many zip parts are opened simultaneously\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Must be > 0\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ZIP_INTEGRITY_FAIL_TTL\n")
		_, _ = fmt.Fprintf(os.Stdout, "    TTL for failed zip integrity checks (default: 5m)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Failed zip parts are re-tested after this interval\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Format: Go duration (e.g., 5m, 1m, 10m)\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_ENTRY_CACHE_MAX_BYTES\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Maximum bytes of decompressed entry content to cache in memory (default: 268435456, 256MiB)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Set to 0 to disable entry content caching\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Higher values reduce decompression overhead for frequently accessed tiles\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "HTTP Server Configuration:\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_HTTP_READ_HEADER_TIMEOUT\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Maximum time to read request headers (default: 5s)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Format: Go duration (e.g., 5s, 10s, 0 to disable)\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_HTTP_IDLE_TIMEOUT\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Maximum idle connection timeout (default: 60s)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Format: Go duration (e.g., 60s, 2m, 0 to disable)\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_HTTP_MAX_HEADER_BYTES\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Maximum size of request headers in bytes (default: 8192)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Must be > 0\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_HTTP_WRITE_TIMEOUT\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Maximum time to write response (default: 60s)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Format: Go duration (e.g., 30s, 1m, 0 to disable)\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_HTTP_READ_TIMEOUT\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Maximum time to read request body (default: 0, disabled)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Format: Go duration (e.g., 30s, 1m, 0 to disable)\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "  CT_HTTP_TRUSTED_SOURCES\n")
		_, _ = fmt.Fprintf(os.Stdout, "    CSV list of trusted IP addresses or CIDR networks for X-Forwarded-* headers\n")
		_, _ = fmt.Fprintf(os.Stdout, "    If set, X-Forwarded-Host and X-Forwarded-Proto are trusted when request\n")
		_, _ = fmt.Fprintf(os.Stdout, "    source IP matches. If unset or empty, X-Forwarded-* headers are ignored.\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Format: comma-separated IPs or CIDRs (e.g., 127.0.0.1/32,10.0.0.0/8)\n")
		_, _ = fmt.Fprintf(os.Stdout, "    Example: 127.0.0.1/32,10.0.0.0/8,172.16.0.0/12\n\n")
		_, _ = fmt.Fprintf(os.Stdout, "For more details, see README.md\n")
		os.Exit(0)
	}

	verboseEnabled := *verbose || *verboseLong
	debugEnabled := *debug || *debugLong

	// Load configuration from environment
	logger := ctarchiveserve.NewLogger(ctarchiveserve.LoggerOptions{
		Verbose: verboseEnabled,
		Debug:   debugEnabled,
	})
	logger.Debug("Loading configuration from environment")
	cfg, err := ctarchiveserve.LoadConfig()
	if err != nil {
		log.Fatalf("Failed to load configuration: %v", err)
	}
	logger.Debug("Configuration loaded", "archive_path", cfg.ArchivePath, "folder_pattern", cfg.ArchiveFolderPattern)

	// Initialize metrics
	logger.Debug("Initializing metrics")
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := ctarchiveserve.NewMetrics(reg)

	// Select the archive backend: where zip parts are discovered and read.
	var (
		store  ctarchiveserve.PartStore
		lister ctarchiveserve.PartLister
	)
	switch cfg.ArchiveBackend {
	case "s3":
		s3, s3Err := ctarchiveserve.NewS3StoreFromConfig(cfg.S3, metrics)
		if s3Err != nil {
			logger.Error("Failed to initialize S3 archive backend", "error", s3Err)
			os.Exit(1)
		}
		store, lister = s3, s3
	default:
		store = ctarchiveserve.NewLocalPartStore()
		lister = ctarchiveserve.NewLocalPartLister(cfg.ArchivePath, cfg.ArchiveFolderPrefix)
	}
	logger.Info("Archive backend", "backend", cfg.ArchiveBackend, "archive", fmt.Sprint(lister))

	// Initialize archive index
	archiveIndex, err := ctarchiveserve.NewArchiveIndexWithLister(cfg, lister, logger, metrics)
	if err != nil {
		logger.Error("Failed to initialize archive index", "error", err)
		os.Exit(1)
	}
	logger.Debug("Archive index initialized")

	// Start archive index refresh loop
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger.Debug("Starting archive index refresh loop", "interval", cfg.ArchiveRefreshInterval)
	archiveIndex.Start(ctx)

	// Initialize the part cache: opened zip parts and their central directory
	// indexes. Loading an index is also the zip integrity check.
	logger.Debug("Initializing zip part cache", "max_open", cfg.ZipCacheMaxOpen, "max_concurrent_opens", cfg.ZipCacheMaxConcurrentOpens, "fail_ttl", cfg.ZipIntegrityFailTTL)
	partCache := ctarchiveserve.NewPartCache(store, ctarchiveserve.PartCacheOptions{
		MaxOpen:            cfg.ZipCacheMaxOpen,
		MaxConcurrentLoads: cfg.ZipCacheMaxConcurrentOpens,
		FailTTL:            cfg.ZipIntegrityFailTTL,
		Metrics:            metrics,
	})

	// Initialize entry content cache (decompressed tile data cache)
	var entryCache *ctarchiveserve.EntryContentCache
	if cfg.EntryContentCacheMaxBytes > 0 {
		logger.Debug("Initializing entry content cache", "max_bytes", cfg.EntryContentCacheMaxBytes)
		entryCache = ctarchiveserve.NewEntryContentCache(cfg.EntryContentCacheMaxBytes, metrics)
	} else {
		logger.Debug("Entry content cache disabled (CT_ENTRY_CACHE_MAX_BYTES=0)")
	}

	if cfg.DisableDataTileGzip {
		logger.Info("Gzip data tile serving disabled (CT_DATA_TILE_GZIP=false); data tiles will be sent decompressed")
	}

	// Initialize zip reader
	logger.Debug("Initializing zip reader")
	zipReader := ctarchiveserve.NewZipReader(partCache)
	if entryCache != nil {
		zipReader.SetEntryContentCache(entryCache)
	}

	// Initialize logs.v3.json builder
	logger.Debug("Initializing logs.v3.json builder")
	logListV3JSON := ctarchiveserve.NewLogListV3JSONBuilder(cfg, zipReader, archiveIndex, logger)

	// Start logs.v3.json refresh loop (URLs set per-request)
	logger.Debug("Starting logs.v3.json refresh loop", "interval", cfg.LogListV3JSONRefreshInterval)
	logger.Debug("Performing initial logs.v3.json refresh (this may take time with many archives)")
	logListV3JSON.Start(ctx)
	logger.Debug("Logs.v3.json initial refresh completed")

	// Create HTTP server
	logger.Debug("Creating HTTP server")
	server := ctarchiveserve.NewServer(cfg, logger, metrics, archiveIndex, zipReader, logListV3JSON)
	server.SetVerbose(verboseEnabled)

	// Configure http.Server with timeouts and limits per spec.md FR-012
	httpServer := &http.Server{
		Addr:              ":8080",
		Handler:           server,
		ReadHeaderTimeout: cfg.HTTPReadHeaderTimeout,
		IdleTimeout:       cfg.HTTPIdleTimeout,
		MaxHeaderBytes:    cfg.HTTPMaxHeaderBytes,
		WriteTimeout:      cfg.HTTPWriteTimeout,
		ReadTimeout:       cfg.HTTPReadTimeout,
	}
	logger.Debug("HTTP server configured", "addr", httpServer.Addr)

	// Handle graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		sig := <-sigChan
		logger.Info("Received signal, shutting down", "signal", sig.String())
		cancel() // Stop archive index refresh

		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()

		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			logger.Error("Error during server shutdown", "error", err)
		}
	}()

	logger.Info("Starting ct-archive-serve", "addr", httpServer.Addr)
	logger.Debug("Attempting to bind HTTP listener", "addr", httpServer.Addr)

	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("Server error", "error", err)
		//nolint:gocritic // exitAfterDefer: os.Exit is intentional here for fatal server errors
		// The defer cancel() above is for graceful shutdown, but if ListenAndServe fails
		// during startup, we exit immediately rather than attempting shutdown.
		os.Exit(1)
	}

	logger.Info("Server stopped")
}
