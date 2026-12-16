package ctarchiveserve

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// memPart is an in-memory Part.
type memPart struct{ b []byte }

func (m memPart) ReadAt(_ context.Context, p []byte, off int64) error {
	if off < 0 || off+int64(len(p)) > int64(len(m.b)) {
		return io.ErrUnexpectedEOF
	}
	copy(p, m.b[off:])
	return nil
}
func (m memPart) OpenRange(_ context.Context, off, n int64) (io.ReadCloser, error) {
	return io.NopCloser(io.NewSectionReader(bytes.NewReader(m.b), off, n)), nil
}
func (m memPart) Size() int64     { return int64(len(m.b)) }
func (m memPart) Version() string { return "mem" }
func (m memPart) Close() error    { return nil }

// zipSpec describes one archive built with archive/zip.
type zipSpec struct {
	entries []zipEntrySpec
	comment string
}

type zipEntrySpec struct {
	name, comment string
	method        uint16
	extra         []byte
	data          []byte
}

func buildZip(t testing.TB, spec zipSpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, e := range spec.entries {
		fw, err := w.CreateHeader(&zip.FileHeader{Name: e.name, Comment: e.comment, Method: e.method, Extra: e.extra})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if spec.comment != "" {
		if err := w.SetComment(spec.comment); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// checkIndexMatchesArchiveZip loads b with loadPartIndex and with archive/zip
// and checks that every entry agrees, including where its data starts.
func checkIndexMatchesArchiveZip(t testing.TB, b []byte) *PartIndex {
	t.Helper()
	ix, err := loadPartIndex(context.Background(), memPart{b})
	if err != nil {
		t.Fatalf("loadPartIndex() error = %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatalf("zip.NewReader() error = %v", err)
	}
	last := map[string]*zip.File{}
	for _, f := range zr.File {
		last[f.Name] = f
	}
	if ix.Len() != len(last) {
		t.Fatalf("index has %d entries, archive/zip %d distinct names", ix.Len(), len(last))
	}
	for name, f := range last {
		m, ok := ix.lookup(name)
		if !ok {
			t.Fatalf("lookup(%q) missing", name)
		}
		dataOff, err := f.DataOffset()
		if err != nil {
			t.Fatal(err)
		}
		localExtra := int64(binary.LittleEndian.Uint16(b[m.headerOffset+28:]))
		switch {
		case m.method != f.Method, m.flags != f.Flags, m.crc32 != f.CRC32,
			m.compressedSize != f.CompressedSize64, m.uncompressedSize != f.UncompressedSize64:
			t.Fatalf("%q: index %+v disagrees with archive/zip %+v", name, m, f.FileHeader)
		case int64(m.headerOffset)+localHeaderLen+int64(m.nameLen)+localExtra != dataOff: //nolint:gosec // offsets in small test archives
			t.Fatalf("%q: header offset %d does not lead to data offset %d", name, m.headerOffset, dataOff)
		}
	}
	return ix
}

func TestLoadPartIndex_MatchesArchiveZip(t *testing.T) {
	t.Parallel()

	payload := tileLikePayload(100_000)
	tests := []struct {
		name string
		spec zipSpec
	}{
		{"deflate and store", zipSpec{entries: []zipEntrySpec{
			{name: "tile/data/x000", method: zip.Deflate, data: payload},
			{name: "tile/0/x000", method: zip.Store, data: payload[:8192]},
			{name: "checkpoint", method: zip.Store, data: []byte("cp\n")},
		}}},
		{"archive comment", zipSpec{
			comment: "Created by ct-archive-serve tests (photocamera-archiver)",
			entries: []zipEntrySpec{{name: "checkpoint", method: zip.Store, data: []byte("x")}},
		}},
		{"longest archive comment", zipSpec{
			comment: string(bytes.Repeat([]byte("c"), maxEOCDCommentLen)),
			entries: []zipEntrySpec{{name: "checkpoint", method: zip.Store, data: []byte("x")}},
		}},
		{"comment containing an EOCD signature", zipSpec{
			comment: "PK\x05\x06 is in here",
			entries: []zipEntrySpec{{name: "checkpoint", method: zip.Store, data: []byte("x")}},
		}},
		{"file comments and extra fields", zipSpec{entries: []zipEntrySpec{
			{name: "a", comment: "first", extra: []byte{0xfe, 0xca, 4, 0, 1, 2, 3, 4}, method: zip.Deflate, data: []byte("aaaa")},
			{name: "b", comment: "second", method: zip.Store, data: []byte("bb")},
		}}},
		{"duplicate names, last wins", zipSpec{entries: []zipEntrySpec{
			{name: "dup", method: zip.Store, data: []byte("first")},
			{name: "other", method: zip.Store, data: []byte("o")},
			{name: "dup", method: zip.Store, data: []byte("second")},
		}}},
		{"empty entry", zipSpec{entries: []zipEntrySpec{{name: "empty", method: zip.Deflate}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			checkIndexMatchesArchiveZip(t, buildZip(t, tt.spec))
		})
	}
}

// TestLoadPartIndex_Zip64EOCD uses more than 65535 entries, which makes
// archive/zip write ZIP64 end of central directory records, as full
// photocamera-archiver parts have.
func TestLoadPartIndex_Zip64EOCD(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds a 70,000-entry zip")
	}
	spec := zipSpec{comment: "zip64"}
	for i := range 70_000 {
		spec.entries = append(spec.entries, zipEntrySpec{name: fmt.Sprintf("tile/data/x%03d/%03d", i/1000, i%1000), method: zip.Store, data: []byte{byte(i)}})
	}
	b := buildZip(t, spec)
	if !bytes.Contains(b[len(b)-200:], []byte("PK\x06\x07")) {
		t.Fatal("test archive has no ZIP64 locator")
	}
	ix := checkIndexMatchesArchiveZip(t, b)
	if !ix.HasPrefix("tile/data/x069/") || ix.HasPrefix("tile/data/x070/") {
		t.Error("HasPrefix gives wrong answers")
	}
}

// buildZip64ExtraZip hand-builds a one-entry archive whose central directory
// record stores its sizes and offset in a ZIP64 extra field, as entries over
// 4 GiB or at offsets past 4 GiB have. lead bytes of padding come first.
//
//nolint:gosec,makezero // a test fixture: lengths are small constants, and the padding is meant to be there
func buildZip64ExtraZip(lead int, data []byte) []byte {
	le16 := binary.LittleEndian.AppendUint16
	le32 := binary.LittleEndian.AppendUint32
	le64 := binary.LittleEndian.AppendUint64
	name := []byte("tile/data/x000")
	crc := crc32.ChecksumIEEE(data)

	b := make([]byte, lead)
	hdr := uint64(len(b))
	b = le32(b, sigLocalHeader)
	b = le16(le16(le16(b, 45), 0), methodStore) // version, flags, method
	b = le32(b, 0)                              // time, date
	b = le32(le32(le32(b, crc), uint32(len(data))), uint32(len(data)))
	b = le16(le16(b, uint16(len(name))), 0)
	b = append(append(b, name...), data...)

	cdOff := uint64(len(b))
	b = le32(b, sigCentralDir)
	b = le16(le16(le16(le16(b, 45), 45), 0), methodStore) // made by, needed, flags, method
	b = le32(b, 0)                                        // time, date
	b = le32(le32(le32(b, crc), 0xffffffff), 0xffffffff)  // crc, csize, usize
	b = le16(le16(le16(b, uint16(len(name))), 28), 0)     // name, extra, comment lengths
	b = le16(le16(b, 0), 0)                               // disk, internal attributes
	b = le32(le32(b, 0), 0xffffffff)                      // external attributes, offset
	b = append(b, name...)
	b = le16(le16(b, zip64ExtraID), 24)
	b = le64(le64(le64(b, uint64(len(data))), uint64(len(data))), hdr) // usize, csize, offset
	cdSize := uint64(len(b)) - cdOff

	b = le32(b, sigEOCD)
	b = le16(le16(le16(le16(b, 0), 0), 1), 1)
	b = le32(le32(b, uint32(cdSize)), uint32(cdOff))
	return le16(b, 0)
}

func TestLoadPartIndex_Zip64ExtraField(t *testing.T) {
	t.Parallel()
	data := []byte("hash tile bytes")
	b := buildZip64ExtraZip(0, data)
	ix := checkIndexMatchesArchiveZip(t, b)
	m, _ := ix.lookup("tile/data/x000")
	if m.headerOffset != 0 || m.compressedSize != uint64(len(data)) {
		t.Errorf("entry = %+v, want offset 0 and size %d from the ZIP64 extra field", m, len(data))
	}
}

func TestLoadPartIndex_Invalid(t *testing.T) {
	t.Parallel()
	good := buildZip(t, zipSpec{comment: "c", entries: []zipEntrySpec{{name: "checkpoint", method: zip.Store, data: []byte("x")}}})
	eocd := bytes.LastIndex(good, []byte("PK\x05\x06"))
	cd := bytes.LastIndex(good, []byte("PK\x01\x02"))

	//nolint:gosec // offsets in a small test archive
	patch := func(off, v int) []byte {
		b := bytes.Clone(good)
		binary.LittleEndian.PutUint32(b[off:], uint32(v))
		return b
	}
	tests := []struct {
		name string
		b    []byte
	}{
		{"empty file", nil},
		{"not a zip", []byte("this is not a zip file, just some text that is long enough")},
		{"truncated (download in progress)", good[:len(good)/2]},
		{"no entries", buildZip(t, zipSpec{})},
		{"central directory offset past EOCD", patch(eocd+16, eocd+1)},
		{"central directory size past EOCD", patch(eocd+12, len(good))},
		{"entry count larger than the directory", func() []byte {
			b := bytes.Clone(good)
			binary.LittleEndian.PutUint16(b[eocd+8:], 5000)
			binary.LittleEndian.PutUint16(b[eocd+10:], 5000)
			return b
		}()},
		{"bad central directory signature", patch(cd, 0x12345678)},
		{"local header offset inside the directory", patch(cd+42, cd)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := loadPartIndex(context.Background(), memPart{tt.b}); !errors.Is(err, errBadZip) {
				t.Fatalf("loadPartIndex() error = %v, want errBadZip", err)
			}
		})
	}
}

// FuzzLoadPartIndex checks that hostile input (zip parts come from torrents)
// never panics, and that whatever parses only points inside the part.
func FuzzLoadPartIndex(f *testing.F) {
	f.Add(buildZip(f, zipSpec{comment: "c", entries: []zipEntrySpec{
		{name: "tile/data/x000", method: zip.Deflate, data: []byte("data")},
		{name: "checkpoint", method: zip.Store, data: []byte("x")},
	}}))
	f.Add(buildZip64ExtraZip(3, []byte("zip64")))
	f.Fuzz(func(t *testing.T, b []byte) {
		ix, err := loadPartIndex(context.Background(), memPart{b})
		if err != nil {
			return
		}
		for i := range ix.entries {
			if ix.entries[i].headerOffset >= uint64(len(b)) {
				t.Fatalf("entry %d header offset %d outside %d-byte part", i, ix.entries[i].headerOffset, len(b))
			}
			_ = ix.name(&ix.entries[i])
		}
	})
}

func BenchmarkPartIndex_Lookup(b *testing.B) {
	spec := zipSpec{}
	for i := range 65_536 {
		spec.entries = append(spec.entries, zipEntrySpec{name: fmt.Sprintf("tile/data/x%03d/%03d", i/1000, i%1000), method: zip.Store})
	}
	ix, err := loadPartIndex(b.Context(), memPart{buildZip(b, spec)})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(ix.memoryBytes())/float64(ix.Len()), "index-B/entry")
	i := 0
	for b.Loop() {
		if _, ok := ix.lookup(fmt.Sprintf("tile/data/x%03d/%03d", i%65/1, i%1000)); !ok {
			b.Fatal("miss")
		}
		i++
	}
}

// TestLoadPartIndex_RealArchive compares loadPartIndex with archive/zip on
// every *.zip under $CT_TEST_ARCHIVE_DIR (e.g. a production archive). Every
// entry's metadata is compared; data offsets are checked for a sample. It is
// skipped unless the variable is set.
func TestLoadPartIndex_RealArchive(t *testing.T) {
	dir := os.Getenv("CT_TEST_ARCHIVE_DIR")
	if dir == "" {
		t.Skip("CT_TEST_ARCHIVE_DIR not set")
	}
	parts, err := filepath.Glob(filepath.Join(dir, "*", "*.zip"))
	if err != nil || len(parts) == 0 {
		t.Fatalf("no parts under %s: %v", dir, err)
	}
	var entries, indexBytes int64
	var loadTime time.Duration
	for _, path := range parts {
		p, err := NewLocalPartStore().Open(t.Context(), path)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		ix, err := loadPartIndex(t.Context(), p)
		loadTime += time.Since(start)
		if err != nil {
			t.Fatalf("%s: loadPartIndex() error = %v", path, err)
		}
		zr, err := zip.OpenReader(path)
		if err != nil {
			t.Fatal(err)
		}
		if ix.Len() != len(zr.File) {
			t.Errorf("%s: %d entries, archive/zip has %d", path, ix.Len(), len(zr.File))
		}
		for i, f := range zr.File {
			m, ok := ix.lookup(f.Name)
			if !ok || m.method != f.Method || m.crc32 != f.CRC32 || m.flags != f.Flags ||
				m.compressedSize != f.CompressedSize64 || m.uncompressedSize != f.UncompressedSize64 {
				t.Fatalf("%s: %q: index %+v disagrees with archive/zip %+v", path, f.Name, m, f.FileHeader)
			}
			if i%997 != 0 {
				continue
			}
			dataOff, err := f.DataOffset()
			if err != nil {
				t.Fatal(err)
			}
			var hdr [localHeaderLen]byte
			if err := p.ReadAt(t.Context(), hdr[:], int64(m.headerOffset)); err != nil { //nolint:gosec // offset inside the part
				t.Fatal(err)
			}
			if got := int64(m.headerOffset) + localHeaderLen + int64(m.nameLen) + int64(binary.LittleEndian.Uint16(hdr[28:])); got != dataOff { //nolint:gosec // offset inside the part
				t.Fatalf("%s: %q: data offset %d, archive/zip %d", path, f.Name, got, dataOff)
			}
		}
		entries += int64(ix.Len())
		indexBytes += ix.memoryBytes()
		_ = zr.Close()
		_ = p.Close()
	}
	t.Logf("%d parts, %d entries: index %.1f MB in total (%.1f B/entry), loaded in %s",
		len(parts), entries, float64(indexBytes)/1e6, float64(indexBytes)/float64(entries), loadTime)
}
