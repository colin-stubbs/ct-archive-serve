package main

import (
	"runtime/debug"
	"strings"
)

// version is set at build time with
//
//	-ldflags "-X main.version=<version>"
//
// The container image passes the release tag (e.g. v1.0.0) for tagged builds
// and <branch>-<commit> for branch builds; `make build` passes
// `git describe --tags --always --dirty`.
var version = ""

// buildVersion returns the version this binary was built as. Without the
// ldflag it falls back to the module version (set by `go install ...@vX.Y.Z`)
// or the VCS revision Go embeds when building from a git checkout, and
// finally to "unknown".
func buildVersion() string {
	return resolveVersion(version, debug.ReadBuildInfo)
}

func resolveVersion(ldflag string, readBuildInfo func() (*debug.BuildInfo, bool)) string {
	if v := strings.TrimSpace(ldflag); v != "" {
		return v
	}
	info, ok := readBuildInfo()
	if !ok || info == nil {
		return "unknown"
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	var rev, modified string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" {
		return "unknown"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if modified == "true" {
		rev += "-dirty"
	}
	return "devel-" + rev
}
