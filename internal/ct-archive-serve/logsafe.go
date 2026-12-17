package ctarchiveserve

import (
	"strconv"
	"strings"
)

// maxLoggedValueBytes caps how much of one client-supplied value is logged,
// so a single request cannot flood the logs.
const maxLoggedValueBytes = 2048

// sanitizeLogValue makes a client-supplied value (request URI, path, header)
// safe to write to logs and to view in a terminal. Printable ASCII
// (0x20-0x7E) is kept as is; every other byte, including control characters
// (newlines, ESC and other terminal escapes), DEL, and each byte of non-ASCII
// or invalid UTF-8 text, is written as \xHH. A backslash is written as \\, so
// the output is unambiguous: \xHH in a log always means an escaped byte.
// Values longer than maxLoggedValueBytes are cut, with a note of the full size.
func sanitizeLogValue(s string) string {
	truncated := len(s) > maxLoggedValueBytes
	in := s
	if truncated {
		in = s[:maxLoggedValueBytes]
	}

	if !truncated && isLogSafe(in) {
		return s
	}

	const hex = "0123456789abcdef"
	var b strings.Builder
	b.Grow(len(in) + 16)
	for i := 0; i < len(in); i++ {
		c := in[i]
		switch {
		case c == '\\':
			b.WriteString(`\\`)
		case c >= 0x20 && c <= 0x7e:
			b.WriteByte(c)
		default:
			b.WriteString(`\x`)
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0x0f])
		}
	}
	if truncated {
		b.WriteString("...[truncated, ")
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteString(" bytes]")
	}
	return b.String()
}

func isLogSafe(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c > 0x7e || c == '\\' {
			return false
		}
	}
	return true
}
