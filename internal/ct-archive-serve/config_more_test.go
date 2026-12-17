package ctarchiveserve

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestParseConfig_Overrides checks that every non-S3 variable, when valid,
// replaces its default.
func TestParseConfig_Overrides(t *testing.T) {
	t.Parallel()

	cfg, err := parseConfigFromMap(map[string]string{
		"CT_ARCHIVE_PATH":                    "/srv/ct",
		"CT_ARCHIVE_FOLDER_PATTERN":          "log_*",
		"CT_LOGLISTV3_JSON_REFRESH_INTERVAL": "1m",
		"CT_ARCHIVE_REFRESH_INTERVAL":        "2m",
		"CT_ZIP_CACHE_MAX_OPEN":              "10",
		"CT_ZIP_CACHE_MAX_CONCURRENT_OPENS":  "3",
		"CT_ENTRY_CACHE_MAX_BYTES":           "0",
		"CT_DATA_TILE_GZIP":                  " false ",
		"CT_ZIP_INTEGRITY_FAIL_TTL":          "30s",
		"CT_HTTP_READ_HEADER_TIMEOUT":        "0",
		"CT_HTTP_IDLE_TIMEOUT":               "2m",
		"CT_HTTP_MAX_HEADER_BYTES":           "16384",
		"CT_HTTP_WRITE_TIMEOUT":              "0s",
		"CT_HTTP_READ_TIMEOUT":               "15s",
		"CT_HTTP_TRUSTED_SOURCES":            "::1",
	})
	if err != nil {
		t.Fatalf("parseConfigFromMap() error = %v", err)
	}

	checks := []struct {
		name      string
		got, want any
	}{
		{"ArchivePath", cfg.ArchivePath, "/srv/ct"},
		{"ArchiveFolderPattern", cfg.ArchiveFolderPattern, "log_*"},
		{"ArchiveFolderPrefix", cfg.ArchiveFolderPrefix, "log_"},
		{"LogListV3JSONRefreshInterval", cfg.LogListV3JSONRefreshInterval, time.Minute},
		{"ArchiveRefreshInterval", cfg.ArchiveRefreshInterval, 2 * time.Minute},
		{"ZipCacheMaxOpen", cfg.ZipCacheMaxOpen, 10},
		{"ZipCacheMaxConcurrentOpens", cfg.ZipCacheMaxConcurrentOpens, 3},
		{"EntryContentCacheMaxBytes", cfg.EntryContentCacheMaxBytes, int64(0)},
		{"DisableDataTileGzip", cfg.DisableDataTileGzip, true},
		{"ZipIntegrityFailTTL", cfg.ZipIntegrityFailTTL, 30 * time.Second},
		{"HTTPReadHeaderTimeout", cfg.HTTPReadHeaderTimeout, time.Duration(0)},
		{"HTTPIdleTimeout", cfg.HTTPIdleTimeout, 2 * time.Minute},
		{"HTTPMaxHeaderBytes", cfg.HTTPMaxHeaderBytes, 16384},
		{"HTTPWriteTimeout", cfg.HTTPWriteTimeout, time.Duration(0)},
		{"HTTPReadTimeout", cfg.HTTPReadTimeout, 15 * time.Second},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if want := []netip.Prefix{netip.MustParsePrefix("::1/128")}; len(cfg.HTTPTrustedSources) != 1 || cfg.HTTPTrustedSources[0] != want[0] {
		t.Errorf("HTTPTrustedSources = %v, want %v", cfg.HTTPTrustedSources, want)
	}
}

// TestParseConfig_EmptyValuesKeepDefaults checks that a variable set to the
// empty string is treated as unset, except CT_ARCHIVE_FOLDER_PATTERN.
func TestParseConfig_EmptyValuesKeepDefaults(t *testing.T) {
	t.Parallel()

	env := map[string]string{}
	for _, k := range []string{
		"CT_ARCHIVE_PATH", "CT_LOGLISTV3_JSON_REFRESH_INTERVAL", "CT_ARCHIVE_REFRESH_INTERVAL",
		"CT_ZIP_CACHE_MAX_OPEN", "CT_ZIP_CACHE_MAX_CONCURRENT_OPENS", "CT_ENTRY_CACHE_MAX_BYTES",
		"CT_DATA_TILE_GZIP", "CT_ZIP_INTEGRITY_FAIL_TTL", "CT_HTTP_READ_HEADER_TIMEOUT",
		"CT_HTTP_IDLE_TIMEOUT", "CT_HTTP_MAX_HEADER_BYTES", "CT_HTTP_WRITE_TIMEOUT",
		"CT_HTTP_READ_TIMEOUT", "CT_HTTP_TRUSTED_SOURCES", "CT_ARCHIVE_BACKEND",
	} {
		env[k] = ""
	}
	got, err := parseConfigFromMap(env)
	if err != nil {
		t.Fatalf("parseConfigFromMap() error = %v", err)
	}
	want, err := parseConfigFromMap(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("empty values changed the config:\n got  %+v\n want %+v", got, want)
	}

	if _, err := parseConfigFromMap(map[string]string{"CT_ARCHIVE_FOLDER_PATTERN": ""}); err == nil {
		t.Error("empty CT_ARCHIVE_FOLDER_PATTERN: error = nil, want an error")
	}
}

// TestParseConfig_RejectsOutOfRange checks every bounds check, and that the
// error names the variable at fault so a misconfiguration is easy to find.
func TestParseConfig_RejectsOutOfRange(t *testing.T) {
	t.Parallel()

	tests := []struct{ key, value string }{
		{"CT_LOGLISTV3_JSON_REFRESH_INTERVAL", "0s"},
		{"CT_LOGLISTV3_JSON_REFRESH_INTERVAL", "-1m"},
		{"CT_ARCHIVE_REFRESH_INTERVAL", "0"},
		{"CT_ARCHIVE_REFRESH_INTERVAL", "-5m"},
		{"CT_ZIP_CACHE_MAX_OPEN", "-1"},
		{"CT_ZIP_CACHE_MAX_CONCURRENT_OPENS", "nope"},
		{"CT_ZIP_CACHE_MAX_CONCURRENT_OPENS", "0"},
		{"CT_ZIP_CACHE_MAX_CONCURRENT_OPENS", "-2"},
		{"CT_ENTRY_CACHE_MAX_BYTES", "lots"},
		{"CT_ENTRY_CACHE_MAX_BYTES", "-1"},
		{"CT_ENTRY_CACHE_MAX_BYTES", "1.5"},
		{"CT_ZIP_INTEGRITY_FAIL_TTL", "0s"},
		{"CT_ZIP_INTEGRITY_FAIL_TTL", "-1s"},
		{"CT_HTTP_READ_HEADER_TIMEOUT", "soon"},
		{"CT_HTTP_READ_HEADER_TIMEOUT", "-1s"},
		{"CT_HTTP_IDLE_TIMEOUT", "soon"},
		{"CT_HTTP_IDLE_TIMEOUT", "-1s"},
		{"CT_HTTP_MAX_HEADER_BYTES", "-1"},
		{"CT_HTTP_WRITE_TIMEOUT", "soon"},
		{"CT_HTTP_WRITE_TIMEOUT", "-1s"},
		{"CT_HTTP_READ_TIMEOUT", "soon"},
		{"CT_HTTP_READ_TIMEOUT", "-1s"},
		{"CT_HTTP_TRUSTED_SOURCES", "10.0.0.1,999.0.0.1"},
		{"CT_ARCHIVE_BACKEND", "gcs"},
	}
	for _, tc := range tests {
		t.Run(tc.key+"="+tc.value, func(t *testing.T) {
			t.Parallel()
			_, err := parseConfigFromMap(map[string]string{tc.key: tc.value})
			if err == nil {
				t.Fatalf("parseConfigFromMap(%s=%q) error = nil, want an error", tc.key, tc.value)
			}
			if !strings.Contains(err.Error(), tc.key) {
				t.Errorf("error %q does not name %s", err, tc.key)
			}
		})
	}
}

// TestLoadConfig_ReadsEnvironment checks that LoadConfig reads the process
// environment. It cannot run in parallel because it sets variables.
func TestLoadConfig_ReadsEnvironment(t *testing.T) {
	t.Setenv("CT_ARCHIVE_PATH", "/from/env")
	t.Setenv("CT_ZIP_CACHE_MAX_OPEN", "7")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig() error = %v", err)
	}
	if cfg.ArchivePath != "/from/env" || cfg.ZipCacheMaxOpen != 7 {
		t.Errorf("LoadConfig() = ArchivePath %q, ZipCacheMaxOpen %d; want /from/env, 7", cfg.ArchivePath, cfg.ZipCacheMaxOpen)
	}

	t.Setenv("CT_ZIP_CACHE_MAX_OPEN", "zero")
	if _, err := LoadConfig(); err == nil {
		t.Error("LoadConfig() with an invalid value: error = nil, want an error")
	}
}
