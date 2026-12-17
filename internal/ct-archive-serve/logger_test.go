package ctarchiveserve

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
)

// newSplitTestLogger builds the handler NewLogger uses, over buffers.
func newSplitTestLogger(level slog.Level) (logger *slog.Logger, stdout, stderr *bytes.Buffer) {
	stdout, stderr = &bytes.Buffer{}, &bytes.Buffer{}
	h := &splitLevelHandler{
		stdout: slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: level}),
		stderr: slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: slog.LevelError}),
	}
	return slog.New(h), stdout, stderr
}

// TestSplitLevelHandler_Routing checks that ERROR goes to stderr only and
// everything else to stdout only, subject to the stdout level.
func TestSplitLevelHandler_Routing(t *testing.T) {
	t.Parallel()
	logger, stdout, stderr := newSplitTestLogger(slog.LevelInfo)

	logger.Debug("hidden")
	logger.Info("info line")
	logger.Warn("warn line")
	logger.Error("error line")

	outLines := decodeLines(t, stdout)
	errLines := decodeLines(t, stderr)
	if got := msgs(outLines); !slicesEqual(got, []string{"info line", "warn line"}) {
		t.Errorf("stdout messages = %v, want [info line warn line]", got)
	}
	if got := msgs(errLines); !slicesEqual(got, []string{"error line"}) {
		t.Errorf("stderr messages = %v, want [error line]", got)
	}

	if logger.Enabled(context.Background(), slog.LevelDebug) {
		t.Error("DEBUG enabled at INFO level")
	}
	if !logger.Enabled(context.Background(), slog.LevelError) {
		t.Error("ERROR not enabled")
	}
}

// TestSplitLevelHandler_WithAttrsAndGroup checks that attributes and groups
// apply on both outputs.
func TestSplitLevelHandler_WithAttrsAndGroup(t *testing.T) {
	t.Parallel()
	logger, stdout, stderr := newSplitTestLogger(slog.LevelDebug)
	l := logger.With("component", "test").WithGroup("req")

	l.Debug("debug line", "id", 1)
	l.Error("error line", "id", 2)

	for name, lines := range map[string][]map[string]any{"stdout": decodeLines(t, stdout), "stderr": decodeLines(t, stderr)} {
		if len(lines) != 1 {
			t.Fatalf("%s: %d lines, want 1", name, len(lines))
		}
		line := lines[0]
		if line["component"] != "test" {
			t.Errorf("%s: component = %v, want test", name, line["component"])
		}
		req, ok := line["req"].(map[string]any)
		if !ok || req["id"] == nil {
			t.Errorf("%s: req group = %v, want it to hold id", name, line["req"])
		}
	}
}

// TestNewLogger_Levels checks the level NewLogger enables for each option.
func TestNewLogger_Levels(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if NewLogger(LoggerOptions{}).Enabled(ctx, slog.LevelDebug) {
		t.Error("DEBUG enabled without Debug")
	}
	if !NewLogger(LoggerOptions{Debug: true}).Enabled(ctx, slog.LevelDebug) {
		t.Error("DEBUG not enabled with Debug")
	}
	if n, err := (discardWriter{}).Write([]byte("abc")); n != 3 || err != nil {
		t.Errorf("discardWriter.Write() = %d, %v; want 3, nil", n, err)
	}
}

func decodeLines(t *testing.T, b *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	dec := json.NewDecoder(b)
	for dec.More() {
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("log output is not JSON lines: %v", err)
		}
		out = append(out, m)
	}
	return out
}

func msgs(lines []map[string]any) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		s, ok := l["msg"].(string)
		if !ok {
			s = "<no msg>"
		}
		out = append(out, s)
	}
	return out
}
