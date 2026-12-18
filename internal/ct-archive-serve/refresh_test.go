package ctarchiveserve

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// switchableLister fails ListFolders while fail is set.
type switchableLister struct {
	PartLister
	fail atomic.Bool
}

func (l *switchableLister) ListFolders(ctx context.Context) ([]ArchiveFolder, error) {
	if l.fail.Load() {
		return nil, errors.New("listing unavailable")
	}
	return l.PartLister.ListFolders(ctx)
}

func newArchiveRoot(t *testing.T, logs ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, l := range logs {
		addLogPart(t, root, l, "000.zip", `{"description":"`+l+`"}`)
	}
	return root
}

// addLogPart writes part name of log folder ct_<log> holding a log.v3.json.
func addLogPart(t *testing.T, root, log, name, logV3 string) {
	t.Helper()
	dir := filepath.Join(root, "ct_"+log)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mustCreateZip(t, filepath.Join(dir, name), map[string][]byte{"log.v3.json": []byte(logV3)})
}

func testArchiveConfig(root string) Config {
	return Config{
		ArchivePath:                  root,
		ArchiveFolderPattern:         "ct_*",
		ArchiveFolderPrefix:          "ct_",
		ArchiveRefreshInterval:       10 * time.Millisecond,
		LogListV3JSONRefreshInterval: 10 * time.Millisecond,
	}
}

// eventually polls cond until it holds or a deadline passes.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestArchiveIndex_Refresh checks that a refresh picks up added and removed
// logs and parts, keeps each log's first discovery time, and updates the
// discovery gauges; and that a failed refresh keeps the last good snapshot.
func TestArchiveIndex_Refresh(t *testing.T) {
	t.Parallel()
	root := newArchiveRoot(t, "a", "b")
	cfg := testArchiveConfig(root)
	lister := &switchableLister{PartLister: NewLocalPartLister(root, "ct_")}
	var logged bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logged, nil))
	m := NewMetrics(prometheus.NewRegistry())
	ai, err := NewArchiveIndexWithLister(cfg, lister, logger, m)
	if err != nil {
		t.Fatal(err)
	}
	a0, _ := ai.LookupLog("a")
	if a0.FirstDiscovered.IsZero() {
		t.Fatal("log a with 000.zip has no FirstDiscovered")
	}

	// A log with only a later part has no discovery time until 000.zip appears.
	addLogPart(t, root, "c", "001.zip", "{}")
	addLogPart(t, root, "a", "001.zip", "{}")
	if err := os.RemoveAll(filepath.Join(root, "ct_b")); err != nil {
		t.Fatal(err)
	}
	ai.refreshOnce()

	if _, ok := ai.LookupLog("b"); ok {
		t.Error("removed log b is still listed")
	}
	a1, _ := ai.LookupLog("a")
	if !a1.FirstDiscovered.Equal(a0.FirstDiscovered) || !intSlicesEqual(a1.ZipParts, []int{0, 1}) {
		t.Errorf("log a = %+v, want parts [0 1] and FirstDiscovered %v kept", a1, a0.FirstDiscovered)
	}
	c, ok := ai.LookupLog("c")
	if !ok || !c.FirstDiscovered.IsZero() {
		t.Errorf("log c = %+v (found %v), want found with no FirstDiscovered", c, ok)
	}
	assertGauge(t, "logs discovered", m.archiveLogsDiscovered, 2)
	assertGauge(t, "parts discovered", m.archiveZipPartsDiscovered, 3)

	addLogPart(t, root, "c", "000.zip", "{}")
	ai.refreshOnce()
	if c, _ := ai.LookupLog("c"); c.FirstDiscovered.IsZero() {
		t.Error("log c has no FirstDiscovered once 000.zip exists")
	}

	// A failed listing is logged and leaves the last snapshot in place.
	lister.fail.Store(true)
	addLogPart(t, root, "d", "000.zip", "{}")
	ai.refreshOnce()
	if _, ok := ai.LookupLog("d"); ok {
		t.Error("log d appeared although the listing failed")
	}
	if _, ok := ai.LookupLog("a"); !ok {
		t.Error("log a vanished after a failed refresh")
	}
	if !strings.Contains(logged.String(), "archive refresh failed") {
		t.Errorf("failed refresh not logged: %s", logged.String())
	}
	lister.fail.Store(false)
	ai.refreshOnce()
	if _, ok := ai.LookupLog("d"); !ok {
		t.Error("log d missing once the listing recovered")
	}
}

// TestArchiveIndex_Start checks that the refresh loop discovers new logs and
// stops when its context is cancelled.
func TestArchiveIndex_Start(t *testing.T) {
	t.Parallel()
	root := newArchiveRoot(t, "a")
	ai, err := NewArchiveIndex(testArchiveConfig(root), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	ai.Start(ctx)
	addLogPart(t, root, "b", "000.zip", "{}")
	eventually(t, "log b to be discovered", func() bool {
		_, ok := ai.LookupLog("b")
		return ok
	})
	cancel()
}

// TestArchiveIndex_NilAndFailedInit checks the nil receiver and that
// construction fails when the first listing fails.
func TestArchiveIndex_NilAndFailedInit(t *testing.T) {
	t.Parallel()
	var ai *ArchiveIndex
	ai.Start(t.Context())
	if _, ok := ai.LookupLog("a"); ok {
		t.Error("nil index found a log")
	}
	if _, ok := ai.SelectZipPart("a", 0, 0, true); ok {
		t.Error("nil index selected a part")
	}
	if n := len(ai.GetAllLogs().Logs); n != 0 {
		t.Errorf("nil index has %d logs", n)
	}

	lister := &switchableLister{PartLister: NewLocalPartLister(t.TempDir(), "ct_")}
	lister.fail.Store(true)
	if _, err := NewArchiveIndexWithLister(Config{ArchiveFolderPrefix: "ct_"}, lister, nil, nil); err == nil {
		t.Error("NewArchiveIndexWithLister() with a failing lister: error = nil")
	}
}

// TestLogListV3JSONBuilder_Start checks the initial synchronous refresh and
// that the refresh loop picks up logs the archive index discovers later.
func TestLogListV3JSONBuilder_Start(t *testing.T) {
	t.Parallel()
	root := newArchiveRoot(t, "a")
	cfg := testArchiveConfig(root)
	ai, err := NewArchiveIndex(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := NewLogListV3JSONBuilder(cfg, NewZipReader(newTestPartCache(nil)), ai, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.Start(ctx)
	if got := tiledLogNames(b.GetSnapshotForRequest("http://h")); !slicesEqual(got, []string{"a"}) {
		t.Fatalf("after Start: logs %v, want [a]", got)
	}

	addLogPart(t, root, "b", "000.zip", `{"description":"b"}`)
	ai.refreshOnce()
	eventually(t, "log b in logs.v3.json", func() bool {
		return slicesEqual(tiledLogNames(b.GetSnapshotForRequest("http://h")), []string{"a", "b"})
	})
}

// TestLogListV3JSONBuilder_SkipsAndCaches checks that logs whose 000.zip is
// unusable are left out, that log.v3.json is re-read only when its part
// changes, and that cache entries of removed logs are dropped.
func TestLogListV3JSONBuilder_SkipsAndCaches(t *testing.T) {
	t.Parallel()
	root := newArchiveRoot(t, "good")
	addLogPart(t, root, "badjson", "000.zip", `{"description":`)
	addLogPart(t, root, "nolog", "001.zip", "{}") // no 000.zip
	if err := os.MkdirAll(filepath.Join(root, "ct_notzip"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ct_notzip", "000.zip"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "ct_nov3")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	mustCreateZip(t, filepath.Join(dir, "000.zip"), map[string][]byte{"checkpoint": []byte("x")})

	cfg := testArchiveConfig(root)
	ai, err := NewArchiveIndex(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	zr := NewZipReader(newTestPartCache(nil))
	b := NewLogListV3JSONBuilder(cfg, zr, ai, slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))

	snap, err := b.BuildSnapshot("http://h")
	if err != nil {
		t.Fatal(err)
	}
	if got := tiledLogNames(snap); !slicesEqual(got, []string{"good"}) {
		t.Fatalf("logs %v, want only [good]", got)
	}
	for _, l := range []string{"badjson", "nolog", "notzip", "nov3"} {
		if !strings.Contains(logged.String(), `"log":"`+l+`"`) {
			t.Errorf("skipping log %s was not logged", l)
		}
	}

	// Unchanged part: answered from the cache.
	logged.Reset()
	if _, err = b.BuildSnapshot("http://h"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "Using cached log.v3.json data") {
		t.Error("unchanged part was read again")
	}

	// Changed part: read again once the part cache reopens it. (An open
	// local part keeps the version it was opened with until it is evicted
	// or a read fails, so drop it as an eviction would.)
	addLogPart(t, root, "good", "000.zip", `{"description":"good, rewritten"}`)
	zr.parts.Invalidate(filepath.Join(root, "ct_good", "000.zip"))
	snap, err = b.BuildSnapshot("http://h")
	if err != nil {
		t.Fatal(err)
	}
	if d := snap.Operators[0].TiledLogs[0].Description; d != "good, rewritten" {
		t.Errorf("description after rewrite = %q, want the new one", d)
	}

	// Removed log: its cache entry goes.
	if err = os.RemoveAll(filepath.Join(root, "ct_good")); err != nil {
		t.Fatal(err)
	}
	ai.refreshOnce()
	if _, err = b.BuildSnapshot("http://h"); err != nil {
		t.Fatal(err)
	}
	if len(b.zipCache) != 0 {
		t.Errorf("zip cache still holds %d entries after the log was removed", len(b.zipCache))
	}
}

// TestLogListV3JSONBuilder_StateFromLogV3 checks that a log with no discovery
// time keeps the state from its log.v3.json, and one with a discovery time is
// marked retired at that time.
func TestLogListV3JSONBuilder_StateFromLogV3(t *testing.T) {
	t.Parallel()
	root := newArchiveRoot(t)
	addLogPart(t, root, "a", "000.zip", `{"description":"a","state":{"usable":{"timestamp":"2024-01-01T00:00:00Z"}}}`)
	cfg := testArchiveConfig(root)
	ai, err := NewArchiveIndex(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := NewLogListV3JSONBuilder(cfg, NewZipReader(newTestPartCache(nil)), ai, nil)

	snap, err := b.BuildSnapshot("http://h")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snap.Operators[0].TiledLogs[0].State["retired"]; !ok {
		t.Errorf("state = %v, want retired", snap.Operators[0].TiledLogs[0].State)
	}

	all := ai.GetAllLogs()
	l := all.Logs["a"]
	l.FirstDiscovered = time.Time{}
	ai.snap.Store(ArchiveSnapshot{Logs: map[string]ArchiveLog{"a": l}})
	snap, err = b.BuildSnapshot("http://h")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snap.Operators[0].TiledLogs[0].State["usable"]; !ok {
		t.Errorf("state = %v, want usable from log.v3.json", snap.Operators[0].TiledLogs[0].State)
	}
}

// TestLogListV3JSONBuilder_Nil checks the nil receiver and a builder without
// a zip reader.
func TestLogListV3JSONBuilder_Nil(t *testing.T) {
	t.Parallel()
	var b *LogListV3JSONBuilder
	b.Start(t.Context())
	if b.GetSnapshot() != nil || b.GetSnapshotForRequest("http://h") != nil {
		t.Error("nil builder returned a snapshot")
	}

	root := newArchiveRoot(t, "a")
	ai, err := NewArchiveIndex(testArchiveConfig(root), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	nb := NewLogListV3JSONBuilder(testArchiveConfig(root), nil, ai, nil)
	snap, err := nb.BuildSnapshot("http://h")
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tiledLogNames(snap)); n != 0 {
		t.Errorf("builder without a zip reader listed %d logs", n)
	}
}

func tiledLogNames(s *LogListV3JSONSnapshot) []string {
	if s == nil || len(s.Operators) == 0 {
		return nil
	}
	var out []string
	for _, l := range s.Operators[0].TiledLogs {
		out = append(out, l.LogName)
	}
	return out
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
