package ctarchiveserve

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// mustCreateZipWithMethod writes a zip at path whose entries all use method
// (zip.Store or zip.Deflate). Entries are written with data descriptors, as
// photocamera-archiver does.
func mustCreateZipWithMethod(t *testing.T, path string, method uint16, files map[string][]byte) {
	t.Helper()

	//nolint:gosec // G304: path is validated and comes from test helpers, not user input
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create(%q) error = %v", path, err)
	}
	defer func() { _ = f.Close() }()

	w := zip.NewWriter(f)
	for name, contents := range files {
		fw, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: method})
		if err != nil {
			t.Fatalf("zip.CreateHeader(%q) error = %v", name, err)
		}
		if _, err := fw.Write(contents); err != nil {
			t.Fatalf("zip write %q error = %v", name, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("zip.Close() error = %v", err)
	}
}

// tileLikePayload returns n bytes that compress roughly like a data tile:
// repetitive structure with random content mixed in, spanning many DEFLATE blocks.
func tileLikePayload(n int) []byte {
	r := rand.NewChaCha8([32]byte{1, 2}) // deterministic test data, not crypto
	noise := make([]byte, 60)
	out := make([]byte, 0, n)
	for len(out) < n {
		out = append(out, 0x00, 0x00, 0x01, 0x98)
		_, _ = r.Read(noise) //nolint:errcheck // ChaCha8.Read always returns len(p), nil
		out = append(out, noise...)
		out = append(out, bytes.Repeat([]byte{0x30, 0x82}, 20)...)
	}
	return out[:n]
}

// newTestPartCache builds a PartCache over local files, as main.go does.
func newTestPartCache(metrics *Metrics) *PartCache {
	return NewPartCache(NewLocalPartStore(), PartCacheOptions{FailTTL: 5 * time.Minute, Metrics: metrics})
}

// newTestZipReader builds a ZipReader with an optional entry content cache.
func newTestZipReader(entryCache bool) *ZipReader {
	zr := NewZipReader(newTestPartCache(nil))
	if entryCache {
		zr.SetEntryContentCache(NewEntryContentCache(64<<20, nil))
	}
	return zr
}

func readEntry(t *testing.T, e *Entry) []byte {
	t.Helper()
	defer func() { _ = e.Close() }()
	got, err := io.ReadAll(e)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if int64(len(got)) != e.Size {
		t.Fatalf("read %d bytes, Entry.Size = %d", len(got), e.Size)
	}
	return got
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("gzip.NewReader() error = %v", err)
	}
	// Reading to EOF makes compress/gzip verify the CRC-32 and ISIZE trailer.
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip error = %v", err)
	}
	return out
}

func TestZipReader_OpenEntryGzip(t *testing.T) {
	t.Parallel()

	payloads := map[string][]byte{
		"empty": {},
		"small": []byte("data tile data"),
		"tile":  tileLikePayload(350_000),
	}
	caches := []struct {
		name   string
		entryC bool
	}{
		{"no_entry_cache", false},
		{"entry_cache", true},
	}
	methods := []struct {
		name     string
		method   uint16
		wantGzip bool
	}{
		{"deflate", zip.Deflate, true},
		{"store", zip.Store, false},
	}

	for _, m := range methods {
		for _, c := range caches {
			t.Run(m.name+"/"+c.name, func(t *testing.T) {
				t.Parallel()

				zipPath := filepath.Join(t.TempDir(), "000.zip")
				files := make(map[string][]byte, len(payloads))
				for name, p := range payloads {
					files["tile/data/"+name] = p
				}
				mustCreateZipWithMethod(t, zipPath, m.method, files)
				zr := newTestZipReader(c.entryC)

				for name, want := range payloads {
					// Twice: the second open is served from the entry cache when enabled.
					for pass := range 2 {
						e, err := zr.OpenEntryGzip(t.Context(), zipPath, "tile/data/"+name)
						if err != nil {
							t.Fatalf("%s pass %d: OpenEntryGzip() error = %v", name, pass, err)
						}
						if e.Gzip != m.wantGzip {
							t.Fatalf("%s pass %d: Gzip = %v, want %v", name, pass, e.Gzip, m.wantGzip)
						}
						got := readEntry(t, e)
						if e.Gzip {
							got = gunzip(t, got)
						}
						if !bytes.Equal(got, want) {
							t.Fatalf("%s pass %d: content mismatch (%d bytes, want %d)", name, pass, len(got), len(want))
						}
					}
				}
			})
		}
	}
}

// TestZipReader_OpenEntryGzip_Framing checks the gzip member byte for byte:
// header, the stored DEFLATE stream untouched, then CRC-32 and ISIZE.
func TestZipReader_OpenEntryGzip_Framing(t *testing.T) {
	t.Parallel()

	payload := tileLikePayload(100_000)
	zipPath := filepath.Join(t.TempDir(), "000.zip")
	mustCreateZipWithMethod(t, zipPath, zip.Deflate, map[string][]byte{"tile/data/x000": payload})

	zrdr, err := zip.OpenReader(zipPath)
	if err != nil {
		t.Fatalf("zip.OpenReader() error = %v", err)
	}
	defer func() { _ = zrdr.Close() }()
	raw, err := zrdr.File[0].OpenRaw()
	if err != nil {
		t.Fatalf("OpenRaw() error = %v", err)
	}
	stored, err := io.ReadAll(raw)
	if err != nil {
		t.Fatalf("ReadAll(raw) error = %v", err)
	}

	e, err := newTestZipReader(false).OpenEntryGzip(t.Context(), zipPath, "tile/data/x000")
	if err != nil {
		t.Fatalf("OpenEntryGzip() error = %v", err)
	}
	got := readEntry(t, e)

	if len(got) != len(stored)+gzipFramingSize {
		t.Fatalf("len = %d, want %d", len(got), len(stored)+gzipFramingSize)
	}
	if !bytes.Equal(got[:10], gzipHeader[:]) {
		t.Errorf("header = % x, want % x", got[:10], gzipHeader[:])
	}
	if !bytes.Equal(got[10:10+len(stored)], stored) {
		t.Errorf("DEFLATE stream differs from the stored entry bytes")
	}
	trailer := got[len(got)-8:]
	if crc := binary.LittleEndian.Uint32(trailer[:4]); crc != crc32.ChecksumIEEE(payload) {
		t.Errorf("trailer CRC-32 = %08x, want %08x", crc, crc32.ChecksumIEEE(payload))
	}
	if isize := binary.LittleEndian.Uint32(trailer[4:]); int(isize) != len(payload) {
		t.Errorf("trailer ISIZE = %d, want %d", isize, len(payload))
	}
}

func TestZipReader_OpenEntryGzip_Errors(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	goodZip := filepath.Join(root, "000.zip")
	mustCreateZip(t, goodZip, map[string][]byte{"tile/data/x000": []byte("x")})
	badZip := filepath.Join(root, "001.zip")
	if err := os.WriteFile(badZip, []byte("not-a-zip"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}

	tests := []struct {
		name      string
		zipPath   string
		entryName string
		want      error
	}{
		{"missing entry", goodZip, "tile/data/x001", ErrNotFound},
		{"missing zip", filepath.Join(root, "002.zip"), "tile/data/x000", ErrNotFound},
		{"corrupt zip", badZip, "tile/data/x000", ErrZipTemporarilyUnavailable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := newTestZipReader(true).OpenEntryGzip(t.Context(), tt.zipPath, tt.entryName)
			if !errors.Is(err, tt.want) {
				t.Fatalf("OpenEntryGzip() error = %v, want %v", err, tt.want)
			}
		})
	}
}

// TestZipReader_GzipAndPlainCachedSeparately ensures the entry cache never
// returns gzip bytes to OpenEntry, or decompressed bytes to OpenEntryGzip.
func TestZipReader_GzipAndPlainCachedSeparately(t *testing.T) {
	t.Parallel()

	want := []byte("data tile data")
	zipPath := filepath.Join(t.TempDir(), "000.zip")
	mustCreateZipWithMethod(t, zipPath, zip.Deflate, map[string][]byte{"tile/data/x000": want})
	zr := newTestZipReader(true)

	for range 2 {
		e, err := zr.OpenEntryGzip(t.Context(), zipPath, "tile/data/x000")
		if err != nil {
			t.Fatalf("OpenEntryGzip() error = %v", err)
		}
		if got := gunzip(t, readEntry(t, e)); !bytes.Equal(got, want) {
			t.Fatalf("OpenEntryGzip content = %q, want %q", got, want)
		}

		rc, err := zr.OpenEntry(t.Context(), zipPath, "tile/data/x000")
		if err != nil {
			t.Fatalf("OpenEntry() error = %v", err)
		}
		got, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("OpenEntry content = %q (err %v), want %q", got, err, want)
		}
	}
}

func BenchmarkZipReader_DataTile(b *testing.B) {
	payload := tileLikePayload(350_000)
	zipPath := filepath.Join(b.TempDir(), "000.zip")
	createZipForBench(b, zipPath, map[string][]byte{"tile/data/x000": payload})

	zr := newTestZipReader(false)
	bufp, _ := copyBufPool.Get().(*[]byte) //nolint:errcheck // pool New always returns *[]byte

	b.Run("inflate", func(b *testing.B) {
		for b.Loop() {
			rc, err := zr.OpenEntry(b.Context(), zipPath, "tile/data/x000")
			if err != nil {
				b.Fatal(err)
			}
			if _, err := io.CopyBuffer(io.Discard, rc, *bufp); err != nil {
				b.Fatal(err)
			}
			_ = rc.Close()
		}
	})
	b.Run("gzip_passthrough", func(b *testing.B) {
		for b.Loop() {
			e, err := zr.OpenEntryGzip(b.Context(), zipPath, "tile/data/x000")
			if err != nil {
				b.Fatal(err)
			}
			if _, err := io.CopyBuffer(io.Discard, e, *bufp); err != nil {
				b.Fatal(err)
			}
			_ = e.Close()
		}
	})
}
