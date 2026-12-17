package ctarchiveserve

import (
	"archive/zip"
	"compress/gzip"
	"context"
	"io"
	"strings"
	"testing"
)

// FuzzParseRoute checks that ParseRoute never panics on a request path, and
// that what it accepts cannot name anything outside the log's zip parts.
func FuzzParseRoute(f *testing.F) {
	for _, s := range []string{
		"/logs.v3.json", "/metrics", "/ct_x/checkpoint", "/ct_x/log.v3.json",
		"/ct_x/tile/0/000", "/ct_x/tile/3/x001/x234/567.p/89",
		"/ct_x/tile/data/x000/001", "/ct_x/tile/data/000.p/255",
		"/ct_x/issuer/" + strings.Repeat("ab", 32),
		"/ct_x/../etc/passwd", "/ct_x/tile/%2e%2e/000", "//", "/ct_x//checkpoint",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, path string) {
		r, ok := ParseRoute(path)
		if !ok {
			if r != (Route{}) {
				t.Fatalf("ParseRoute(%q) rejected but returned %+v", path, r)
			}
			return
		}
		for _, s := range []string{r.Log, r.EntryPath} {
			if strings.Contains(s, "..") || strings.Contains(s, "%") || strings.Contains(s, "\x00") || strings.HasPrefix(s, "/") {
				t.Fatalf("ParseRoute(%q) accepted unsafe component %q in %+v", path, s, r)
			}
		}
		if strings.Contains(r.Log, "/") {
			t.Fatalf("ParseRoute(%q) log %q contains a slash", path, r.Log)
		}
		if r2, ok2 := ParseRoute(path); !ok2 || r2 != r {
			t.Fatalf("ParseRoute(%q) not deterministic: %+v then %+v", path, r, r2)
		}
	})
}

// memStore serves one in-memory part under every key.
type memStore struct{ b []byte }

func (s memStore) Open(context.Context, string) (Part, error) { return memPart(s), nil }

// FuzzZipReaderEntries reads every entry of a hostile zip part (parts come
// from torrents) through the ZipReader paths the server uses: stat, stored
// or inflated reads, and gzip passthrough of Deflate entries. None may panic,
// return more than maxEntryBytes, or return a different length than it
// declared.
func FuzzZipReaderEntries(f *testing.F) {
	f.Add(buildZip(f, zipSpec{comment: "c", entries: []zipEntrySpec{
		{name: "tile/data/x000", method: zip.Deflate, data: []byte(strings.Repeat("data ", 50))},
		{name: "checkpoint", method: zip.Store, data: []byte("x")},
		{name: "empty", method: zip.Deflate, data: nil},
	}}))
	f.Add(buildZip64ExtraZip(3, []byte("zip64")))
	f.Fuzz(func(t *testing.T, b []byte) {
		ctx := context.Background()
		ix, err := loadPartIndex(ctx, memPart{b})
		if err != nil {
			return
		}
		// A fresh reader per input: the part cache keys on the path.
		zr := NewZipReader(NewPartCache(memStore{b}, PartCacheOptions{}))
		zr.SetEntryContentCache(NewEntryContentCache(1<<20, nil))
		const part = "fuzz/000.zip"
		for i := range ix.entries {
			if i >= 16 {
				break
			}
			name := ix.name(&ix.entries[i])

			if size, err := zr.StatEntry(ctx, part, name); err == nil && (size < 0 || size > maxEntryBytes) {
				t.Fatalf("StatEntry(%q) = %d, outside [0, %d]", name, size, maxEntryBytes)
			}

			if rc, err := zr.OpenEntry(ctx, part, name); err == nil {
				n, cerr := io.Copy(io.Discard, io.LimitReader(rc, maxEntryBytes+1))
				_ = rc.Close()
				if cerr == nil && n > maxEntryBytes {
					t.Fatalf("OpenEntry(%q) yielded more than %d bytes", name, maxEntryBytes)
				}
			}

			e, err := zr.OpenEntryGzip(ctx, part, name)
			if err != nil {
				continue
			}
			got, rerr := io.ReadAll(io.LimitReader(e, maxEntryBytes+gzipFramingSize+1))
			_ = e.Close()
			if rerr != nil {
				continue // a corrupt entry may fail while streaming
			}
			if e.Size >= 0 && int64(len(got)) != e.Size {
				t.Fatalf("OpenEntryGzip(%q) yielded %d bytes, declared %d", name, len(got), e.Size)
			}
			if e.Gzip {
				// The gzip framing must parse; the payload may still be corrupt.
				if _, err := gzip.NewReader(strings.NewReader(string(got))); err != nil {
					t.Fatalf("OpenEntryGzip(%q) gzip header invalid: %v", name, err)
				}
			}
		}
	})
}
