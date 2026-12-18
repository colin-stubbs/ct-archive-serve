package main

import (
	"bytes"
	"context"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestResolveVersion(t *testing.T) {
	info := func(bi *debug.BuildInfo, ok bool) func() (*debug.BuildInfo, bool) {
		return func() (*debug.BuildInfo, bool) { return bi, ok }
	}
	vcs := func(rev, modified string) *debug.BuildInfo {
		return &debug.BuildInfo{Main: debug.Module{Version: "(devel)"}, Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: rev}, {Key: "vcs.modified", Value: modified},
		}}
	}
	tests := []struct {
		name   string
		ldflag string
		read   func() (*debug.BuildInfo, bool)
		want   string
	}{
		{"ldflag wins", " v1.2.3 ", info(&debug.BuildInfo{Main: debug.Module{Version: "v9.9.9"}}, true), "v1.2.3"},
		{"module version from go install", "", info(&debug.BuildInfo{Main: debug.Module{Version: "v1.0.0"}}, true), "v1.0.0"},
		{"vcs revision", "", info(vcs("0123456789abcdef0123", "false"), true), "devel-0123456789ab"},
		{"vcs revision dirty", "", info(vcs("abc", "true"), true), "devel-abc-dirty"},
		{"devel without vcs", "", info(&debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, true), "unknown"},
		{"no build info", "", info(nil, false), "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := resolveVersion(tt.ldflag, tt.read); got != tt.want {
				t.Errorf("resolveVersion() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRunVersionFlag(t *testing.T) {
	old := version
	version = "v1.2.3"
	t.Cleanup(func() { version = old })
	for _, arg := range []string{"-version", "--version"} {
		var stdout, stderr bytes.Buffer
		if err := run(context.Background(), []string{arg}, &stdout, &stderr, "127.0.0.1:0", nil); err != nil {
			t.Fatalf("run(%s) error: %v", arg, err)
		}
		if got := strings.TrimSpace(stdout.String()); got != "ct-archive-serve v1.2.3" {
			t.Errorf("run(%s) stdout = %q", arg, got)
		}
	}
}

func TestRegisterBuildInfo(t *testing.T) {
	reg := prometheus.NewRegistry()
	registerBuildInfo(reg, "v1.2.3")
	want := `# HELP ct_archive_serve_build_info Always 1; the version label is the version ct-archive-serve was built as.
# TYPE ct_archive_serve_build_info gauge
ct_archive_serve_build_info{version="v1.2.3"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "ct_archive_serve_build_info"); err != nil {
		t.Error(err)
	}
}
