package ctarchiveserve

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// ZIP record signatures and fixed sizes (APPNOTE.TXT 4.3).
const (
	sigLocalHeader    = 0x04034b50
	sigCentralDir     = 0x02014b50
	sigEOCD           = 0x06054b50
	sigZip64EOCD      = 0x06064b50
	sigZip64Locator   = 0x07064b50
	localHeaderLen    = 30
	centralDirLen     = 46
	eocdLen           = 22
	zip64LocatorLen   = 20
	zip64EOCDLen      = 56
	zip64ExtraID      = 0x0001
	methodStore       = 0 // ZIP compression method: stored
	methodDeflate     = 8 // ZIP compression method: Deflate
	maxEOCDCommentLen = 0xffff

	// tailReadLen covers the EOCD with the longest possible comment, the
	// ZIP64 locator, and a ZIP64 EOCD record without extensible data.
	tailReadLen = eocdLen + maxEOCDCommentLen + zip64LocatorLen + zip64EOCDLen

	// maxCentralDirBytes bounds the central directory we are willing to load.
	// A full photocamera-archiver part (132k entries) has about 9 MB.
	maxCentralDirBytes = 1 << 30
)

// errBadZip marks structural problems in a ZIP part. Callers map it to 503.
var errBadZip = errors.New("invalid zip")

// entryMeta is what the index keeps per ZIP entry: enough to find and frame
// the entry's data with one ranged read, and nothing else.
type entryMeta struct {
	headerOffset     uint64 // offset of the local file header
	compressedSize   uint64
	uncompressedSize uint64
	crc32            uint32
	nameOff          uint32 // offset of the name in PartIndex.names
	nameLen          uint16
	method           uint16
	flags            uint16
}

// PartIndex is a compact, immutable index of one ZIP part's central directory.
//
// Entries are sorted by name and looked up by binary search. Names are stored
// back to back in one string, so the index costs about 40 bytes plus the name
// per entry, with no per-entry allocations.
type PartIndex struct {
	names   string
	entries []entryMeta
	size    int64  // size of the part
	version string // Part.Version at load time
}

func (ix *PartIndex) name(e *entryMeta) string {
	return ix.names[e.nameOff : e.nameOff+uint32(e.nameLen)]
}

// Len returns the number of entries in the index.
func (ix *PartIndex) Len() int { return len(ix.entries) }

// lookup returns the entry with the given name.
func (ix *PartIndex) lookup(name string) (entryMeta, bool) {
	i := ix.search(name)
	if i < len(ix.entries) && ix.name(&ix.entries[i]) == name {
		return ix.entries[i], true
	}
	return entryMeta{}, false
}

// HasPrefix reports whether any entry name starts with prefix.
func (ix *PartIndex) HasPrefix(prefix string) bool {
	i := ix.search(prefix)
	return i < len(ix.entries) && strings.HasPrefix(ix.name(&ix.entries[i]), prefix)
}

// search returns the index of the first entry whose name is >= name.
func (ix *PartIndex) search(name string) int {
	return sort.Search(len(ix.entries), func(i int) bool { return ix.name(&ix.entries[i]) >= name })
}

// memoryBytes approximates the heap held by the index.
func (ix *PartIndex) memoryBytes() int64 {
	const metaSize = 40 // the size of entryMeta, including padding
	return int64(len(ix.names)) + int64(cap(ix.entries))*metaSize
}

// loadPartIndex reads the central directory of p and builds its index. It
// reads the tail of the part once, and the central directory once more if it
// does not fit in the tail.
func loadPartIndex(ctx context.Context, p Part) (*PartIndex, error) {
	size := p.Size()
	tailLen := min(size, int64(tailReadLen))
	if tailLen < eocdLen {
		return nil, fmt.Errorf("%w: %d bytes is too small", errBadZip, size)
	}
	tail := make([]byte, tailLen)
	tailOff := size - tailLen
	if err := p.ReadAt(ctx, tail, tailOff); err != nil {
		return nil, err
	}

	cdOff, cdSize, count, err := findCentralDirectory(ctx, p, tail, tailOff)
	if err != nil {
		return nil, err
	}

	var cd []byte
	if cdOff >= tailOff {
		cd = tail[cdOff-tailOff : cdOff-tailOff+cdSize]
	} else {
		cd = make([]byte, cdSize)
		if readErr := p.ReadAt(ctx, cd, cdOff); readErr != nil {
			return nil, readErr
		}
	}

	ix, err := parseCentralDirectory(cd, count, uint64(cdOff)) //nolint:gosec // cdOff is non-negative
	if err != nil {
		return nil, err
	}
	ix.size = size
	ix.version = p.Version()
	return ix, nil
}

// findCentralDirectory locates the end of central directory record in tail
// (which ends at the end of the part, at offset tailOff) and returns the
// central directory's offset, size and entry count, following the ZIP64
// records when present.
func findCentralDirectory(ctx context.Context, p Part, tail []byte, tailOff int64) (off, size int64, count uint64, err error) {
	pos := -1
	for i := len(tail) - eocdLen; i >= 0; i-- {
		if binary.LittleEndian.Uint32(tail[i:]) == sigEOCD &&
			i+eocdLen+int(binary.LittleEndian.Uint16(tail[i+20:])) <= len(tail) {
			pos = i
			break
		}
	}
	if pos < 0 {
		return 0, 0, 0, fmt.Errorf("%w: end of central directory not found", errBadZip)
	}
	eocd := tail[pos:]
	if binary.LittleEndian.Uint16(eocd[4:]) != 0 || binary.LittleEndian.Uint16(eocd[6:]) != 0 {
		return 0, 0, 0, fmt.Errorf("%w: multi-disk archives are not supported", errBadZip)
	}
	count = uint64(binary.LittleEndian.Uint16(eocd[10:]))
	u64Size := uint64(binary.LittleEndian.Uint32(eocd[12:]))
	u64Off := uint64(binary.LittleEndian.Uint32(eocd[16:]))
	eocdOff := tailOff + int64(pos)

	if pos >= zip64LocatorLen && binary.LittleEndian.Uint32(tail[pos-zip64LocatorLen:]) == sigZip64Locator {
		var recOff int64
		count, u64Size, u64Off, recOff, err = readZip64EOCD(ctx, p, tail, tailOff, tail[pos-zip64LocatorLen:pos])
		if err != nil {
			return 0, 0, 0, err
		}
		eocdOff = recOff
	}

	if u64Size > maxCentralDirBytes || u64Off > uint64(eocdOff) || u64Off+u64Size > uint64(eocdOff) { //nolint:gosec // eocdOff is non-negative
		return 0, 0, 0, fmt.Errorf("%w: central directory at %d+%d is out of bounds", errBadZip, u64Off, u64Size)
	}
	if count == 0 {
		// As the old integrity check did: an empty part is not a usable one.
		return 0, 0, 0, fmt.Errorf("%w: zip has no entries", errBadZip)
	}
	if count > u64Size/centralDirLen {
		return 0, 0, 0, fmt.Errorf("%w: %d entries do not fit in %d bytes", errBadZip, count, u64Size)
	}
	return int64(u64Off), int64(u64Size), count, nil //nolint:gosec // bounded by eocdOff above
}

// readZip64EOCD reads the ZIP64 end of central directory record that loc (the
// ZIP64 locator) points at, from tail when it is there and from p otherwise.
// It also returns the record's offset, which bounds the central directory.
func readZip64EOCD(ctx context.Context, p Part, tail []byte, tailOff int64, loc []byte) (count, size, off uint64, recOff int64, err error) {
	if binary.LittleEndian.Uint32(loc[16:]) > 1 {
		return 0, 0, 0, 0, fmt.Errorf("%w: multi-disk archives are not supported", errBadZip)
	}
	u := binary.LittleEndian.Uint64(loc[8:])
	if p.Size() < zip64EOCDLen || u > uint64(p.Size()-zip64EOCDLen) { //nolint:gosec // p.Size() >= zip64EOCDLen checked first
		return 0, 0, 0, 0, fmt.Errorf("%w: ZIP64 end of central directory out of bounds", errBadZip)
	}
	recOff = int64(u) //nolint:gosec // bounded by p.Size() above
	var rec []byte
	if recOff >= tailOff && recOff-tailOff+zip64EOCDLen <= int64(len(tail)) {
		rec = tail[recOff-tailOff:]
	} else {
		rec = make([]byte, zip64EOCDLen)
		if err := p.ReadAt(ctx, rec, recOff); err != nil {
			return 0, 0, 0, 0, err
		}
	}
	if binary.LittleEndian.Uint32(rec) != sigZip64EOCD {
		return 0, 0, 0, 0, fmt.Errorf("%w: bad ZIP64 end of central directory signature", errBadZip)
	}
	return binary.LittleEndian.Uint64(rec[32:]), binary.LittleEndian.Uint64(rec[40:]), binary.LittleEndian.Uint64(rec[48:]), recOff, nil
}

// parseCentralDirectory parses count central directory records from cd. If
// a name occurs more than once, the last record wins (as a map keyed by
// zip.File.Name would have it).
func parseCentralDirectory(cd []byte, count, cdOff uint64) (*PartIndex, error) {
	entries := make([]entryMeta, 0, count)
	var names strings.Builder
	names.Grow(len(cd) - int(count)*centralDirLen) //nolint:gosec // count*46 <= len(cd) checked by caller

	for rest := cd; len(entries) < int(count); { //nolint:gosec // count is bounded by len(cd)/46
		if len(rest) < centralDirLen || binary.LittleEndian.Uint32(rest) != sigCentralDir {
			return nil, fmt.Errorf("%w: bad central directory record %d", errBadZip, len(entries))
		}
		nameLen := int(binary.LittleEndian.Uint16(rest[28:]))
		extraLen := int(binary.LittleEndian.Uint16(rest[30:]))
		commentLen := int(binary.LittleEndian.Uint16(rest[32:]))
		recLen := centralDirLen + nameLen + extraLen + commentLen
		if len(rest) < recLen {
			return nil, fmt.Errorf("%w: truncated central directory record %d", errBadZip, len(entries))
		}

		e := entryMeta{
			flags:            binary.LittleEndian.Uint16(rest[8:]),
			method:           binary.LittleEndian.Uint16(rest[10:]),
			crc32:            binary.LittleEndian.Uint32(rest[16:]),
			compressedSize:   uint64(binary.LittleEndian.Uint32(rest[20:])),
			uncompressedSize: uint64(binary.LittleEndian.Uint32(rest[24:])),
			headerOffset:     uint64(binary.LittleEndian.Uint32(rest[42:])),
			nameOff:          uint32(names.Len()), //nolint:gosec // names is at most len(cd) <= 1 GiB
			nameLen:          uint16(nameLen),     //nolint:gosec // read from a uint16 field
		}
		if err := applyZip64Extra(&e, rest[centralDirLen+nameLen:centralDirLen+nameLen+extraLen]); err != nil {
			return nil, fmt.Errorf("entry %d: %w", len(entries), err)
		}
		if e.headerOffset >= cdOff {
			return nil, fmt.Errorf("%w: entry %d local header at %d is past the central directory", errBadZip, len(entries), e.headerOffset)
		}
		names.Write(rest[centralDirLen : centralDirLen+nameLen])
		entries = append(entries, e)
		rest = rest[recLen:]
	}

	ix := &PartIndex{names: names.String(), entries: entries}
	sort.SliceStable(ix.entries, func(i, j int) bool { return ix.name(&ix.entries[i]) < ix.name(&ix.entries[j]) })
	ix.entries = dedupeLastWins(ix)
	return ix, nil
}

// applyZip64Extra replaces the 32-bit fields of e that are 0xffffffff with
// their 64-bit values from the ZIP64 extended information extra field, in the
// order APPNOTE 4.5.3 defines: uncompressed size, compressed size, offset.
func applyZip64Extra(e *entryMeta, extra []byte) error {
	needU := e.uncompressedSize == 0xffffffff
	needC := e.compressedSize == 0xffffffff
	needO := e.headerOffset == 0xffffffff
	if !needU && !needC && !needO {
		return nil
	}
	for len(extra) >= 4 {
		id := binary.LittleEndian.Uint16(extra)
		n := int(binary.LittleEndian.Uint16(extra[2:]))
		if len(extra) < 4+n {
			break
		}
		field := extra[4 : 4+n]
		extra = extra[4+n:]
		if id != zip64ExtraID {
			continue
		}
		for _, f := range []struct {
			need bool
			dst  *uint64
		}{{needU, &e.uncompressedSize}, {needC, &e.compressedSize}, {needO, &e.headerOffset}} {
			if !f.need {
				continue
			}
			if len(field) < 8 {
				return fmt.Errorf("%w: short ZIP64 extra field", errBadZip)
			}
			*f.dst = binary.LittleEndian.Uint64(field)
			field = field[8:]
		}
		return nil
	}
	return fmt.Errorf("%w: ZIP64 extra field missing", errBadZip)
}

// dedupeLastWins drops all but the last of each run of equal names. Entries
// must be stably sorted by name, so the last of a run is the last in the
// central directory.
func dedupeLastWins(ix *PartIndex) []entryMeta {
	out := ix.entries[:0]
	for i := range ix.entries {
		if i+1 < len(ix.entries) && ix.name(&ix.entries[i]) == ix.name(&ix.entries[i+1]) {
			continue
		}
		out = append(out, ix.entries[i])
	}
	return out
}
