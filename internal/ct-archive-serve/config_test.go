package ctarchiveserve

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestParseConfig_Defaults(t *testing.T) {
	t.Parallel()

	cfg, err := parseConfigFromMap(map[string]string{})
	if err != nil {
		t.Fatalf("parseConfigFromMap() error = %v", err)
	}

	if got, want := cfg.ArchivePath, "/var/log/ct/archive"; got != want {
		t.Fatalf("ArchivePath = %q, want %q", got, want)
	}
	if got, want := cfg.ArchiveFolderPattern, "ct_*"; got != want {
		t.Fatalf("ArchiveFolderPattern = %q, want %q", got, want)
	}
	if got, want := cfg.ArchiveFolderPrefix, "ct_"; got != want {
		t.Fatalf("ArchiveFolderPrefix = %q, want %q", got, want)
	}

	if got, want := cfg.LogListV3JSONRefreshInterval, 10*time.Minute; got != want {
		t.Fatalf("LogListV3JSONRefreshInterval = %v, want %v", got, want)
	}
	if got, want := cfg.ArchiveRefreshInterval, 5*time.Minute; got != want {
		t.Fatalf("ArchiveRefreshInterval = %v, want %v", got, want)
	}
	if got, want := cfg.ZipCacheMaxOpen, 2048; got != want {
		t.Fatalf("ZipCacheMaxOpen = %d, want %d", got, want)
	}
	if got, want := cfg.ZipIntegrityFailTTL, 5*time.Minute; got != want {
		t.Fatalf("ZipIntegrityFailTTL = %v, want %v", got, want)
	}

	if got, want := cfg.HTTPReadHeaderTimeout, 5*time.Second; got != want {
		t.Fatalf("HTTPReadHeaderTimeout = %v, want %v", got, want)
	}
	if got, want := cfg.HTTPIdleTimeout, 60*time.Second; got != want {
		t.Fatalf("HTTPIdleTimeout = %v, want %v", got, want)
	}
	if got, want := cfg.HTTPMaxHeaderBytes, 8192; got != want {
		t.Fatalf("HTTPMaxHeaderBytes = %d, want %d", got, want)
	}
	if got, want := cfg.HTTPWriteTimeout, 60*time.Second; got != want {
		t.Fatalf("HTTPWriteTimeout = %v, want %v", got, want)
	}
	if got, want := cfg.HTTPReadTimeout, time.Duration(0); got != want {
		t.Fatalf("HTTPReadTimeout = %v, want %v", got, want)
	}

	if len(cfg.HTTPTrustedSources) != 0 {
		t.Fatalf("HTTPTrustedSources length = %d, want 0", len(cfg.HTTPTrustedSources))
	}
	if cfg.DisableDataTileGzip {
		t.Fatalf("DisableDataTileGzip = true, want false (gzip on by default)")
	}
}

func TestParseConfig_DataTileGzip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		value       string
		wantDisable bool
	}{
		{"", false},
		{"true", false},
		{"1", false},
		{"TRUE", false},
		{"false", true},
		{"0", true},
		{" false ", true},
	}
	for _, tc := range tests {
		t.Run(tc.value, func(t *testing.T) {
			t.Parallel()
			cfg, err := parseConfigFromMap(map[string]string{"CT_DATA_TILE_GZIP": tc.value})
			if err != nil {
				t.Fatalf("parseConfigFromMap() error = %v", err)
			}
			if cfg.DisableDataTileGzip != tc.wantDisable {
				t.Fatalf("DisableDataTileGzip = %v, want %v", cfg.DisableDataTileGzip, tc.wantDisable)
			}
		})
	}
}

func TestParseConfig_InvalidValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		env  map[string]string
	}{
		{
			name: "invalid folder pattern missing star",
			env:  map[string]string{"CT_ARCHIVE_FOLDER_PATTERN": "ct_"},
		},
		{
			name: "invalid folder pattern star not last",
			env:  map[string]string{"CT_ARCHIVE_FOLDER_PATTERN": "ct_*_oops"},
		},
		{
			name: "invalid folder pattern multiple stars",
			env:  map[string]string{"CT_ARCHIVE_FOLDER_PATTERN": "ct_**"},
		},
		{
			name: "invalid loglist v3 json refresh duration",
			env:  map[string]string{"CT_LOGLISTV3_JSON_REFRESH_INTERVAL": "nope"},
		},
		{
			name: "invalid archive refresh duration",
			env:  map[string]string{"CT_ARCHIVE_REFRESH_INTERVAL": "nope"},
		},
		{
			name: "invalid zip cache max open",
			env:  map[string]string{"CT_ZIP_CACHE_MAX_OPEN": "nope"},
		},
		{
			name: "invalid zip cache max open zero",
			env:  map[string]string{"CT_ZIP_CACHE_MAX_OPEN": "0"},
		},
		{
			name: "invalid zip integrity fail ttl",
			env:  map[string]string{"CT_ZIP_INTEGRITY_FAIL_TTL": "nope"},
		},
		{
			name: "invalid http max header bytes",
			env:  map[string]string{"CT_HTTP_MAX_HEADER_BYTES": "nope"},
		},
		{
			name: "invalid http max header bytes zero",
			env:  map[string]string{"CT_HTTP_MAX_HEADER_BYTES": "0"},
		},
		{
			name: "invalid data tile gzip",
			env:  map[string]string{"CT_DATA_TILE_GZIP": "maybe"},
		},
		{
			name: "invalid trusted sources entry",
			env:  map[string]string{"CT_HTTP_TRUSTED_SOURCES": "not-an-ip"},
		},
		{
			name: "invalid trusted sources prefix",
			env:  map[string]string{"CT_HTTP_TRUSTED_SOURCES": "10.0.0.0/not-a-prefix"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := parseConfigFromMap(tc.env)
			if err == nil {
				t.Fatalf("parseConfigFromMap() error = nil, want non-nil")
			}
		})
	}
}

func TestParseConfig_TrustedSources(t *testing.T) {
	t.Parallel()

	cfg, err := parseConfigFromMap(map[string]string{
		"CT_HTTP_TRUSTED_SOURCES": "127.0.0.1, 10.0.0.0/8, ,192.168.1.10/32",
	})
	if err != nil {
		t.Fatalf("parseConfigFromMap() error = %v", err)
	}
	if got, want := len(cfg.HTTPTrustedSources), 3; got != want {
		t.Fatalf("HTTPTrustedSources length = %d, want %d", got, want)
	}
}

func TestParseConfig_S3Backend(t *testing.T) {
	t.Parallel()
	base := map[string]string{
		"CT_ARCHIVE_BACKEND":     "s3",
		"CT_ARCHIVE_S3_ENDPOINT": "http://weed0.example.net:8333",
		"CT_ARCHIVE_S3_BUCKET":   "ctlog-ro",
	}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}

	cfg, err := parseConfigFromMap(with("CT_ARCHIVE_S3_LOG_PREFIX", "ipng_", "CT_ARCHIVE_S3_TIMEOUT", "30s"))
	if err != nil {
		t.Fatalf("parseConfigFromMap() error = %v", err)
	}
	want := S3Config{Endpoint: "http://weed0.example.net:8333", Bucket: "ctlog-ro", PathStyle: true, MaxConns: 256, Timeout: 30 * time.Second, MaxRetries: 3, ListTimeout: 5 * time.Minute}
	if cfg.ArchiveBackend != "s3" || cfg.S3 != want || cfg.LogNamePrefix != "ipng_" {
		t.Errorf("cfg = backend %q, S3 %+v, LogNamePrefix %q", cfg.ArchiveBackend, cfg.S3, cfg.LogNamePrefix)
	}

	cfg, err = parseConfigFromMap(with("CT_ARCHIVE_S3_ACCESS_KEY_ID", "AKID", "CT_ARCHIVE_S3_SECRET_ACCESS_KEY", "hunter2"))
	if err != nil {
		t.Fatalf("parseConfigFromMap() with credentials error = %v", err)
	}
	if cfg.S3.AccessKey != "AKID" || string(cfg.S3.SecretKey) != "hunter2" {
		t.Errorf("credentials = %q, %q", cfg.S3.AccessKey, string(cfg.S3.SecretKey))
	}
	// The secret must not leak when the config is printed or logged.
	var logged bytes.Buffer
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("config", "s3", cfg.S3, "secret", cfg.S3.SecretKey)
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s", cfg, cfg, cfg, cfg.S3.SecretKey), logged.String()} {
		if strings.Contains(out, "hunter2") {
			t.Errorf("secret leaked: %s", out)
		}
	}

	// The S3 variables are ignored for the local backend.
	if cfg, err := parseConfigFromMap(map[string]string{"CT_ARCHIVE_S3_LOG_PREFIX": "ipng_"}); err != nil || cfg.LogNamePrefix != "" || cfg.ArchiveBackend != "local" {
		t.Errorf("local backend: cfg %+v, err %v", cfg, err)
	}

	for name, env := range map[string]map[string]string{
		"unknown backend":  {"CT_ARCHIVE_BACKEND": "ftp"},
		"missing endpoint": with("CT_ARCHIVE_S3_ENDPOINT", ""),
		"missing bucket":   with("CT_ARCHIVE_S3_BUCKET", ""),
		"only key id":      with("CT_ARCHIVE_S3_ACCESS_KEY_ID", "AKID"),
		"bad path style":   with("CT_ARCHIVE_S3_PATH_STYLE", "maybe"),
		"bad max conns":    with("CT_ARCHIVE_S3_MAX_CONNS", "0"),
		"bad timeout":      with("CT_ARCHIVE_S3_TIMEOUT", "-1s"),
		"bad max retries":  with("CT_ARCHIVE_S3_MAX_RETRIES", "0"),
		"bad list timeout": with("CT_ARCHIVE_S3_LIST_TIMEOUT", "soon"),
	} {
		if _, err := parseConfigFromMap(env); err == nil {
			t.Errorf("%s: parseConfigFromMap() error = nil, want an error", name)
		}
	}
}
