package ctarchiveserve

import (
	"strings"
	"testing"
)

func TestSanitizeLogValue(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, in, want string
	}{
		{"plain", "/ct_foo/tile/0/001?x=1", "/ct_foo/tile/0/001?x=1"},
		{"percent kept", "/%2e%2e/etc/passwd", "/%2e%2e/etc/passwd"},
		{"newline", "/a\nINFO fake entry", `/a\x0aINFO fake entry`},
		{"carriage return", "/a\r\n", `/a\x0d\x0a`},
		{"terminal escape", "/\x1b[2J\x1b]0;title\x07", `/\x1b[2J\x1b]0;title\x07`},
		{"nul and del", "/\x00\x7f", `/\x00\x7f`},
		{"tab", "/a\tb", `/a\x09b`},
		{"non-ascii utf8", "/é", `/\xc3\xa9`},
		{"c1 control as utf8", "/\u009b", `/\xc2\x9b`},
		{"invalid utf8", "/\xff\xfe", `/\xff\xfe`},
		{"backslash", `/a\x41`, `/a\\x41`},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := sanitizeLogValue(tt.in); got != tt.want {
				t.Errorf("sanitizeLogValue(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestSanitizeLogValue_OnlyPrintableASCII(t *testing.T) {
	t.Parallel()
	var all strings.Builder
	for c := 0; c < 256; c++ {
		all.WriteByte(byte(c))
	}
	got := sanitizeLogValue(all.String())
	for i := 0; i < len(got); i++ {
		if got[i] < 0x20 || got[i] > 0x7e {
			t.Fatalf("output byte %d = %#x is not printable ASCII", i, got[i])
		}
	}
}

func TestSanitizeLogValue_Truncates(t *testing.T) {
	t.Parallel()
	in := strings.Repeat("a", maxLoggedValueBytes+10)
	got := sanitizeLogValue(in)
	want := strings.Repeat("a", maxLoggedValueBytes) + "...[truncated, 2058 bytes]"
	if got != want {
		t.Errorf("got %d bytes ending %q, want ending %q", len(got), got[len(got)-30:], want[len(want)-30:])
	}
}
