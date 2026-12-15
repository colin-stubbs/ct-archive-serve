package ctarchiveserve

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestZipReader_OpenEntry_OK(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	zipPath := filepath.Join(root, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"checkpoint": []byte("hello"),
		"tile/0/001": []byte{0x01, 0x02, 0x03},
	})

	zic := newTestPartCache(nil)
	zr := NewZipReader(zic)

	rc, err := zr.OpenEntry(t.Context(), zipPath, "checkpoint")
	if err != nil {
		t.Fatalf("OpenEntry() error = %v", err)
	}
	defer func() { _ = rc.Close() }()

	got, err := io.ReadAll(rc)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if !bytes.Equal(got, []byte("hello")) {
		t.Fatalf("entry bytes = %q, want %q", got, "hello")
	}
}

func TestZipReader_OpenEntry_NotFound(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	zipPath := filepath.Join(root, "000.zip")
	mustCreateZip(t, zipPath, map[string][]byte{
		"checkpoint": []byte("hello"),
	})

	zic := newTestPartCache(nil)
	zr := NewZipReader(zic)

	_, err := zr.OpenEntry(t.Context(), zipPath, "nope")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("OpenEntry() error = %v, want ErrNotFound", err)
	}
}

func TestZipReader_OpenEntry_TemporarilyUnavailable(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	zipPath := filepath.Join(root, "000.zip")
	//nolint:errcheck // Test helper: intentionally creating invalid zip for testing
	_ = os.WriteFile(zipPath, []byte("not-a-zip"), 0o600)

	zic := newTestPartCache(nil)
	zr := NewZipReader(zic)

	_, err := zr.OpenEntry(t.Context(), zipPath, "checkpoint")
	if !errors.Is(err, ErrZipTemporarilyUnavailable) {
		t.Fatalf("OpenEntry() error = %v, want ErrZipTemporarilyUnavailable", err)
	}
}

func mustCreateZip(t testing.TB, path string, files map[string][]byte) {
	t.Helper()

	//nolint:gosec // G304: path is validated and comes from test helpers, not user input
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("Create(%q) error = %v", path, err)
	}
	defer func() { _ = f.Close() }()

	w := zip.NewWriter(f)
	for name, contents := range files {
		fw, err := w.Create(name)
		if err != nil {
			t.Fatalf("zip.Create(%q) error = %v", name, err)
		}
		if _, err := fw.Write(contents); err != nil {
			t.Fatalf("zip write %q error = %v", name, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("zip.Close() error = %v", err)
	}
}

// TestZipReader_LocalHeaderMismatch checks that an index that no longer
// matches the part (the file was replaced) gives 503 and drops the part.
func TestZipReader_LocalHeaderMismatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "000.zip")
	mustCreateZip(t, path, map[string][]byte{"tile/data/x000": []byte("old")})
	zr := newTestZipReader(false)
	if _, err := zr.OpenEntryGzip(t.Context(), path, "tile/data/x000"); err != nil {
		t.Fatal(err)
	}

	// Overwrite the local header in place, keeping the cached index.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	copy(b, "XXXX")
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: path is under t.TempDir()
		t.Fatal(err)
	}
	if _, err := zr.OpenEntryGzip(t.Context(), path, "tile/data/x000"); !errors.Is(err, ErrZipTemporarilyUnavailable) {
		t.Fatalf("OpenEntryGzip() error = %v, want ErrZipTemporarilyUnavailable", err)
	}
	if zr.parts.Len() != 0 {
		t.Errorf("part still cached after a header mismatch")
	}
}

// TestZipReader_CRCMismatch checks that OpenEntry verifies the CRC-32 now
// that it no longer goes through archive/zip.
func TestZipReader_CRCMismatch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "000.zip")
	mustCreateZipWithMethod(t, path, zip.Store, map[string][]byte{"checkpoint": []byte("checkpoint body")})
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(b, []byte("checkpoint body"))
	b[i] ^= 0xff
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: path is under t.TempDir()
		t.Fatal(err)
	}
	if _, err := newTestZipReader(false).OpenEntry(t.Context(), path, "checkpoint"); !errors.Is(err, ErrZipTemporarilyUnavailable) {
		t.Fatalf("OpenEntry() error = %v, want ErrZipTemporarilyUnavailable", err)
	}
}

// TestZipReader_StreamHoldsPart checks that a streamed data tile (no entry
// cache) keeps its part open until the response body is closed, even if the
// part is evicted meanwhile.
func TestZipReader_StreamHoldsPart(t *testing.T) {
	t.Parallel()
	want := tileLikePayload(200_000)
	path := filepath.Join(t.TempDir(), "000.zip")
	mustCreateZipWithMethod(t, path, zip.Deflate, map[string][]byte{"tile/data/x000": want})
	store := &countingStore{inner: NewLocalPartStore()}
	zr := NewZipReader(NewPartCache(store, PartCacheOptions{}))

	e, err := zr.OpenEntryGzip(t.Context(), path, "tile/data/x000")
	if err != nil {
		t.Fatal(err)
	}
	zr.parts.Invalidate(path)
	if store.closes.Load() != 0 {
		t.Fatal("part closed while a response was streaming from it")
	}
	if got := gunzip(t, readEntry(t, e)); !bytes.Equal(got, want) { // readEntry closes e
		t.Fatalf("streamed content mismatch: %d bytes, want %d", len(got), len(want))
	}
	if store.closes.Load() != 1 {
		t.Fatalf("closes = %d after the body was closed, want 1", store.closes.Load())
	}
}

// readCountingStore counts the range reads (ReadAt and OpenRange) made on the
// parts it opens.
type readCountingStore struct {
	inner PartStore
	reads atomic.Int64
}

func (s *readCountingStore) Open(ctx context.Context, key string) (Part, error) {
	p, err := s.inner.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	return &readCountingPart{Part: p, reads: &s.reads}, nil
}

type readCountingPart struct {
	Part
	reads *atomic.Int64
}

func (p *readCountingPart) ReadAt(ctx context.Context, b []byte, off int64) error {
	p.reads.Add(1)
	return p.Part.ReadAt(ctx, b, off) //nolint:wrapcheck // test wrapper
}

func (p *readCountingPart) OpenRange(ctx context.Context, off, n int64) (io.ReadCloser, error) {
	p.reads.Add(1)
	return p.Part.OpenRange(ctx, off, n) //nolint:wrapcheck // test wrapper
}

// TestZipReader_StreamOneRead checks that a streamed data tile costs one range
// read on an indexed part (on S3, one request), and a second one only when its
// local extra field is longer than localHeaderSlack.
func TestZipReader_StreamOneRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		extra     int
		wantReads int64
	}{
		{"no extra field", 0, 1},
		{"short extra field", 40, 1},
		{"extra field filling the slack", localHeaderSlack, 1},
		{"extra field past the slack", localHeaderSlack + 4, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			want := tileLikePayload(100_000)
			path := filepath.Join(t.TempDir(), "000.zip")
			mustCreateZipWithExtra(t, path, "tile/data/x000", want, tc.extra)
			store := &readCountingStore{inner: NewLocalPartStore()}
			zr := NewZipReader(NewPartCache(store, PartCacheOptions{}))
			if _, _, err := zr.StatEntryGzip(t.Context(), path, "tile/data/x000"); err != nil { // loads the index
				t.Fatal(err)
			}

			before := store.reads.Load()
			e, err := zr.OpenEntryGzip(t.Context(), path, "tile/data/x000")
			if err != nil {
				t.Fatal(err)
			}
			if got := gunzip(t, readEntry(t, e)); !bytes.Equal(got, want) { // readEntry closes e
				t.Fatalf("streamed content mismatch: %d bytes, want %d", len(got), len(want))
			}
			if got := store.reads.Load() - before; got != tc.wantReads {
				t.Errorf("range reads = %d, want %d", got, tc.wantReads)
			}
		})
	}
}

// mustCreateZipWithExtra writes a zip at path with one Deflate entry whose
// local and central headers carry an extra field of extraLen bytes (an
// unknown block, which readers skip).
func mustCreateZipWithExtra(t *testing.T, path, name string, contents []byte, extraLen int) {
	t.Helper()
	var extra []byte
	if extraLen > 0 {
		extra = make([]byte, extraLen)
		binary.LittleEndian.PutUint16(extra[0:], 0xcafe)
		binary.LittleEndian.PutUint16(extra[2:], uint16(extraLen-4)) //nolint:gosec // test sizes are small
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	fw, err := w.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Extra: extra})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(contents); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}
