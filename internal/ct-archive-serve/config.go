package ctarchiveserve

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config holds all runtime configuration for ct-archive-serve.
//
// Source of truth: specs/001-ct-archive-serve/spec.md.
type Config struct {
	ArchivePath          string
	ArchiveFolderPattern string
	ArchiveFolderPrefix  string
	// LogNamePrefix is prepended to a folder name (after ArchiveFolderPrefix
	// is removed) to form the log name in URLs (CT_ARCHIVE_S3_LOG_PREFIX).
	LogNamePrefix string

	// ArchiveBackend is "local" (CT_ARCHIVE_PATH) or "s3".
	ArchiveBackend string
	S3             S3Config

	LogListV3JSONRefreshInterval time.Duration
	ArchiveRefreshInterval     time.Duration

	ZipCacheMaxOpen            int
	ZipCacheMaxConcurrentOpens int
	ZipIntegrityFailTTL        time.Duration
	EntryContentCacheMaxBytes  int64

	// DisableDataTileGzip turns off serving Deflate-stored data tiles as
	// Content-Encoding: gzip; they are then inflated and sent uncompressed.
	// Set from CT_DATA_TILE_GZIP=false. The zero value keeps gzip on, which is
	// the default.
	DisableDataTileGzip bool

	HTTPReadHeaderTimeout time.Duration
	HTTPIdleTimeout       time.Duration
	HTTPMaxHeaderBytes    int
	HTTPWriteTimeout      time.Duration
	HTTPReadTimeout       time.Duration

	HTTPTrustedSources []netip.Prefix

	// HTTPMetricsAddr, when set (CT_HTTP_METRICS_ADDR, e.g. 127.0.0.1:9090),
	// moves /metrics off the main listener onto its own listener at this
	// address. Empty keeps /metrics on the main listener.
	HTTPMetricsAddr string
}

// S3Config configures the s3 archive backend.
type S3Config struct {
	Endpoint  string
	Bucket    string
	Prefix    string
	Region    string
	AccessKey string
	SecretKey Secret
	PathStyle bool
	MaxConns  int
	Timeout   time.Duration
	// MaxRetries is the most attempts per request, including the first
	// (CT_ARCHIVE_S3_MAX_RETRIES). 1 disables retries.
	MaxRetries int
	// ListTimeout bounds one full listing of the bucket, all pages
	// (CT_ARCHIVE_S3_LIST_TIMEOUT).
	ListTimeout time.Duration
}

// Secret is a string that is redacted when formatted or logged, so a config
// printed with %+v or passed to slog does not leak it. Use string(s) to read it.
type Secret string

const redacted = "<redacted>"

func (s Secret) String() string   { return redacted }
func (s Secret) GoString() string { return redacted }

// LogValue implements slog.LogValuer.
func (s Secret) LogValue() slog.Value { return slog.StringValue(redacted) }

// MarshalText implements encoding.TextMarshaler, for JSON and other encoders.
func (s Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

type envLookup func(key string) (string, bool)

// LoadConfig loads configuration from environment variables.
//
// This is the production entry point for loading configuration. It reads all
// configuration values from the process environment using os.LookupEnv.
//
// Usage pattern:
//
//	cfg, err := ctarchiveserve.LoadConfig()
//	if err != nil {
//		log.Fatalf("failed to load configuration: %v", err)
//	}
//	// Use cfg to initialize server components
//
// For testing, use parseConfigFromMap instead to provide explicit test values
// without relying on environment variables.
//
// Returns an error if any required configuration value is invalid (e.g., invalid
// duration format, invalid IP/CIDR in CT_HTTP_TRUSTED_SOURCES, or invalid
// numeric values). All configuration values have sensible defaults if not set.
func LoadConfig() (Config, error) {
	return parseConfigFromLookup(os.LookupEnv)
}

func parseConfigFromMap(env map[string]string) (Config, error) {
	return parseConfigFromLookup(func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	})
}

func parseConfigFromLookup(lookup envLookup) (Config, error) {
	cfg := Config{
		ArchivePath:          "/var/log/ct/archive",
		ArchiveFolderPattern: "ct_*",
		LogListV3JSONRefreshInterval: 10 * time.Minute,
		ArchiveRefreshInterval:     5 * time.Minute,
		ZipCacheMaxOpen:            2048,
		ZipCacheMaxConcurrentOpens: 64,
		ZipIntegrityFailTTL:        5 * time.Minute,
		EntryContentCacheMaxBytes:  256 * 1024 * 1024, // 256 MiB default
		ArchiveBackend:             "local",
		S3:                         S3Config{PathStyle: true, MaxConns: 256, Timeout: 10 * time.Second, MaxRetries: 3, ListTimeout: 5 * time.Minute},
		HTTPReadHeaderTimeout:      5 * time.Second,
		HTTPIdleTimeout:            60 * time.Second,
		HTTPMaxHeaderBytes:         8192,
		HTTPWriteTimeout:           60 * time.Second,
		HTTPReadTimeout:            0,
	}

	if v, ok := lookup("CT_ARCHIVE_PATH"); ok && v != "" {
		cfg.ArchivePath = v
	}

	if v, ok := lookup("CT_ARCHIVE_FOLDER_PATTERN"); ok {
		if v == "" {
			return Config{}, errors.New("CT_ARCHIVE_FOLDER_PATTERN: empty value is invalid")
		}
		cfg.ArchiveFolderPattern = v
	}

	prefix, err := parseArchiveFolderPrefix(cfg.ArchiveFolderPattern)
	if err != nil {
		return Config{}, fmt.Errorf("CT_ARCHIVE_FOLDER_PATTERN: %w", err)
	}
	cfg.ArchiveFolderPrefix = prefix

	if v, ok := lookup("CT_LOGLISTV3_JSON_REFRESH_INTERVAL"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_LOGLISTV3_JSON_REFRESH_INTERVAL: %w", err)
		}
		if d <= 0 {
			return Config{}, errors.New("CT_LOGLISTV3_JSON_REFRESH_INTERVAL: must be > 0")
		}
		cfg.LogListV3JSONRefreshInterval = d
	}

	if v, ok := lookup("CT_ARCHIVE_REFRESH_INTERVAL"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_ARCHIVE_REFRESH_INTERVAL: %w", err)
		}
		if d <= 0 {
			return Config{}, errors.New("CT_ARCHIVE_REFRESH_INTERVAL: must be > 0")
		}
		cfg.ArchiveRefreshInterval = d
	}

	if v, ok := lookup("CT_ZIP_CACHE_MAX_OPEN"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_ZIP_CACHE_MAX_OPEN: %w", err)
		}
		if n <= 0 {
			return Config{}, errors.New("CT_ZIP_CACHE_MAX_OPEN: must be > 0")
		}
		cfg.ZipCacheMaxOpen = n
	}

	if v, ok := lookup("CT_ZIP_CACHE_MAX_CONCURRENT_OPENS"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_ZIP_CACHE_MAX_CONCURRENT_OPENS: %w", err)
		}
		if n <= 0 {
			return Config{}, errors.New("CT_ZIP_CACHE_MAX_CONCURRENT_OPENS: must be > 0")
		}
		cfg.ZipCacheMaxConcurrentOpens = n
	}

	if v, ok := lookup("CT_ENTRY_CACHE_MAX_BYTES"); ok && v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return Config{}, fmt.Errorf("CT_ENTRY_CACHE_MAX_BYTES: %w", err)
		}
		if n < 0 {
			return Config{}, errors.New("CT_ENTRY_CACHE_MAX_BYTES: must be >= 0 (0 disables)")
		}
		cfg.EntryContentCacheMaxBytes = n
	}

	if v, ok := lookup("CT_DATA_TILE_GZIP"); ok && v != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return Config{}, fmt.Errorf("CT_DATA_TILE_GZIP: %w", err)
		}
		cfg.DisableDataTileGzip = !b
	}

	if v, ok := lookup("CT_ZIP_INTEGRITY_FAIL_TTL"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_ZIP_INTEGRITY_FAIL_TTL: %w", err)
		}
		if d <= 0 {
			return Config{}, errors.New("CT_ZIP_INTEGRITY_FAIL_TTL: must be > 0")
		}
		cfg.ZipIntegrityFailTTL = d
	}

	if v, ok := lookup("CT_HTTP_READ_HEADER_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_HTTP_READ_HEADER_TIMEOUT: %w", err)
		}
		if d < 0 {
			return Config{}, errors.New("CT_HTTP_READ_HEADER_TIMEOUT: must be >= 0")
		}
		cfg.HTTPReadHeaderTimeout = d
	}

	if v, ok := lookup("CT_HTTP_IDLE_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_HTTP_IDLE_TIMEOUT: %w", err)
		}
		if d < 0 {
			return Config{}, errors.New("CT_HTTP_IDLE_TIMEOUT: must be >= 0")
		}
		cfg.HTTPIdleTimeout = d
	}

	if v, ok := lookup("CT_HTTP_MAX_HEADER_BYTES"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_HTTP_MAX_HEADER_BYTES: %w", err)
		}
		if n <= 0 {
			return Config{}, errors.New("CT_HTTP_MAX_HEADER_BYTES: must be > 0")
		}
		cfg.HTTPMaxHeaderBytes = n
	}

	if v, ok := lookup("CT_HTTP_WRITE_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_HTTP_WRITE_TIMEOUT: %w", err)
		}
		if d < 0 {
			return Config{}, errors.New("CT_HTTP_WRITE_TIMEOUT: must be >= 0")
		}
		cfg.HTTPWriteTimeout = d
	}

	if v, ok := lookup("CT_HTTP_READ_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_HTTP_READ_TIMEOUT: %w", err)
		}
		if d < 0 {
			return Config{}, errors.New("CT_HTTP_READ_TIMEOUT: must be >= 0")
		}
		cfg.HTTPReadTimeout = d
	}

	if err := parseS3Config(lookup, &cfg); err != nil {
		return Config{}, err
	}

	if v, ok := lookup("CT_HTTP_METRICS_ADDR"); ok && v != "" {
		if _, _, err := net.SplitHostPort(v); err != nil {
			return Config{}, fmt.Errorf("CT_HTTP_METRICS_ADDR: %w", err)
		}
		cfg.HTTPMetricsAddr = v
	}

	if v, ok := lookup("CT_HTTP_TRUSTED_SOURCES"); ok {
		ps, err := parseTrustedSourcesCSV(v)
		if err != nil {
			return Config{}, fmt.Errorf("CT_HTTP_TRUSTED_SOURCES: %w", err)
		}
		cfg.HTTPTrustedSources = ps
	}

	return cfg, nil
}

// parseS3Config reads CT_ARCHIVE_BACKEND and, for the s3 backend, the
// CT_ARCHIVE_S3_* variables.
func parseS3Config(lookup envLookup, cfg *Config) error {
	if v, ok := lookup("CT_ARCHIVE_BACKEND"); ok && v != "" {
		if v != "local" && v != "s3" {
			return fmt.Errorf("CT_ARCHIVE_BACKEND: %q is not one of local, s3", v)
		}
		cfg.ArchiveBackend = v
	}
	if cfg.ArchiveBackend != "s3" {
		return nil
	}

	str := map[string]*string{
		"CT_ARCHIVE_S3_ENDPOINT":      &cfg.S3.Endpoint,
		"CT_ARCHIVE_S3_BUCKET":        &cfg.S3.Bucket,
		"CT_ARCHIVE_S3_PREFIX":        &cfg.S3.Prefix,
		"CT_ARCHIVE_S3_REGION":        &cfg.S3.Region,
		"CT_ARCHIVE_S3_ACCESS_KEY_ID": &cfg.S3.AccessKey,
		"CT_ARCHIVE_S3_LOG_PREFIX":    &cfg.LogNamePrefix,
	}
	for k, dst := range str {
		if v, ok := lookup(k); ok {
			*dst = v
		}
	}
	if v, ok := lookup("CT_ARCHIVE_S3_SECRET_ACCESS_KEY"); ok {
		cfg.S3.SecretKey = Secret(v)
	}
	if cfg.S3.Endpoint == "" || cfg.S3.Bucket == "" {
		return errors.New("CT_ARCHIVE_BACKEND=s3 requires CT_ARCHIVE_S3_ENDPOINT and CT_ARCHIVE_S3_BUCKET")
	}
	if (cfg.S3.AccessKey == "") != (cfg.S3.SecretKey == "") {
		return errors.New("CT_ARCHIVE_S3_ACCESS_KEY_ID and CT_ARCHIVE_S3_SECRET_ACCESS_KEY must be set together")
	}
	if v, ok := lookup("CT_ARCHIVE_S3_PATH_STYLE"); ok && v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("CT_ARCHIVE_S3_PATH_STYLE: %w", err)
		}
		cfg.S3.PathStyle = b
	}
	if v, ok := lookup("CT_ARCHIVE_S3_MAX_CONNS"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("CT_ARCHIVE_S3_MAX_CONNS: must be an integer > 0, got %q", v)
		}
		cfg.S3.MaxConns = n
	}
	if v, ok := lookup("CT_ARCHIVE_S3_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("CT_ARCHIVE_S3_TIMEOUT: must be a duration > 0, got %q", v)
		}
		cfg.S3.Timeout = d
	}
	if v, ok := lookup("CT_ARCHIVE_S3_MAX_RETRIES"); ok && v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return fmt.Errorf("CT_ARCHIVE_S3_MAX_RETRIES: must be an integer > 0, got %q", v)
		}
		cfg.S3.MaxRetries = n
	}
	if v, ok := lookup("CT_ARCHIVE_S3_LIST_TIMEOUT"); ok && v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return fmt.Errorf("CT_ARCHIVE_S3_LIST_TIMEOUT: must be a duration > 0, got %q", v)
		}
		cfg.S3.ListTimeout = d
	}
	return nil
}

func parseArchiveFolderPrefix(pattern string) (string, error) {
	if !strings.HasSuffix(pattern, "*") {
		return "", errors.New("pattern must be of the form <prefix>* (missing trailing '*')")
	}
	if strings.Count(pattern, "*") != 1 {
		return "", errors.New("pattern must contain exactly one '*' and it must be the final character")
	}
	return strings.TrimSuffix(pattern, "*"), nil
}

func parseTrustedSourcesCSV(csv string) ([]netip.Prefix, error) {
	csv = strings.TrimSpace(csv)
	if csv == "" {
		return nil, nil
	}

	parts := strings.Split(csv, ",")
	out := make([]netip.Prefix, 0, len(parts))
	for _, raw := range parts {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}

		if strings.Contains(s, "/") {
			p, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("invalid CIDR %q: %w", s, err)
			}
			out = append(out, p)
			continue
		}

		a, err := netip.ParseAddr(s)
		if err != nil {
			return nil, fmt.Errorf("invalid IP %q: %w", s, err)
		}
		out = append(out, netip.PrefixFrom(a, a.BitLen()))
	}

	return out, nil
}

