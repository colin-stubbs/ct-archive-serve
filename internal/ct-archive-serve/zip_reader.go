package ctarchiveserve

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
)

// ErrNotFound indicates the requested content does not exist (404).
var ErrNotFound = errors.New("not found")

// ErrPartChanged is returned by Part reads when the stored part is no longer
// the one that was opened, for example an S3 object replaced since.
var ErrPartChanged = errors.New("part changed since it was opened")

// gzipHeader is the fixed 10-byte gzip member header (RFC 1952) placed in front
// of a raw DEFLATE stream: ID1 ID2 CM=8 FLG=0 MTIME=0 XFL=0 OS=255 (unknown).
var gzipHeader = [10]byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff}

const (
	gzipHeaderLen  = 10 // len(gzipHeader)
	gzipTrailerLen = 8
	// gzipFramingSize is the number of bytes gzip framing adds around a raw
	// DEFLATE stream: the 10-byte header plus the 8-byte trailer (CRC-32 and ISIZE).
	gzipFramingSize = gzipHeaderLen + gzipTrailerLen

	// gzipCacheKeySuffix distinguishes gzip-framed content from decompressed
	// content in the entry content cache. It is appended to the entry name, so
	// the cache key still starts with zipPath + "\x00" and
	// EntryContentCache.Invalidate covers it.
	gzipCacheKeySuffix = "\x00gzip"

	// localHeaderSlack is read past the entry name in the same request as the
	// entry data, to cover a local extra field. The archives we serve have
	// none; a longer one costs one more read.
	localHeaderSlack = 256

	// maxEntryBytes bounds the compressed and uncompressed size of an entry we
	// buffer. Tiles are well under 1 MiB.
	maxEntryBytes = 64 << 20
)

// Entry is an opened zip entry ready to be written to an HTTP response.
type Entry struct {
	io.ReadCloser

	// Size is the exact number of bytes the ReadCloser yields, or -1 if unknown.
	Size int64
	// Gzip is true when the bytes are a gzip member (Content-Encoding: gzip)
	// rather than the entry's decompressed content.
	Gzip bool
}

// ZipReader reads entries of ZIP parts through a PartCache, with an optional
// cache of entry content.
type ZipReader struct {
	parts      *PartCache
	entryCache *EntryContentCache // Optional
}

// NewZipReader constructs a ZipReader that loads parts through parts.
func NewZipReader(parts *PartCache) *ZipReader {
	return &ZipReader{parts: parts}
}

// SetEntryContentCache sets the optional entry content cache.
func (zr *ZipReader) SetEntryContentCache(cache *EntryContentCache) {
	zr.entryCache = cache
}

// OpenEntry returns the decompressed content of entry entryName in zipPath.
//
// Errors:
//   - ErrNotFound for missing zip parts or missing entries (404)
//   - ErrZipTemporarilyUnavailable for unusable parts or unreadable entries (503)
func (zr *ZipReader) OpenEntry(ctx context.Context, zipPath, entryName string) (io.ReadCloser, error) {
	if zr == nil {
		return nil, errors.New("zip reader is nil")
	}
	if data, ok := zr.entryCache.Get(zipPath, entryName); ok {
		return io.NopCloser(bytes.NewReader(data)), nil
	}

	h, meta, err := zr.acquireEntry(ctx, zipPath, entryName)
	if err != nil {
		return nil, err
	}
	defer h.Release()

	data, err := zr.readDecompressed(ctx, h, zipPath, entryName, meta)
	if err != nil {
		return nil, err
	}
	zr.entryCache.Put(zipPath, entryName, data)
	return io.NopCloser(bytes.NewReader(data)), nil
}

// OpenEntryGzip opens a zip entry for serving with Content-Encoding: gzip when
// that is possible without recompression.
//
// For a Deflate entry the stored DEFLATE stream is framed as a gzip member
// (RFC 1952): a fixed header, the raw bytes as stored, and a trailer holding
// the CRC-32 and uncompressed size from the central directory. Nothing is
// inflated or deflated; the client's gzip reader verifies the CRC.
//
// Any other entry (e.g. Stored) is returned decompressed with Gzip=false, as
// OpenEntry would return it.
//
// Errors are as for OpenEntry.
func (zr *ZipReader) OpenEntryGzip(ctx context.Context, zipPath, entryName string) (*Entry, error) {
	if zr == nil {
		return nil, errors.New("zip reader is nil")
	}
	gzKey := entryName + gzipCacheKeySuffix
	if data, ok := zr.entryCache.Get(zipPath, gzKey); ok {
		return bytesEntry(data, true), nil
	}

	h, meta, err := zr.acquireEntry(ctx, zipPath, entryName)
	if err != nil {
		return nil, err
	}
	if meta.method == methodDeflate && zr.entryCache == nil {
		// Nothing to cache: stream the entry from the part instead of
		// buffering it. The entry holds the part until it is closed.
		return zr.streamGzip(ctx, h, zipPath, entryName, meta)
	}
	defer h.Release()

	if meta.method != methodDeflate {
		if data, ok := zr.entryCache.Get(zipPath, entryName); ok {
			return bytesEntry(data, false), nil
		}
		data, readErr := zr.readDecompressed(ctx, h, zipPath, entryName, meta)
		if readErr != nil {
			return nil, readErr
		}
		zr.entryCache.Put(zipPath, entryName, data)
		return bytesEntry(data, false), nil
	}

	framed, err := zr.readRaw(ctx, h, zipPath, entryName, meta, gzipHeaderLen, gzipTrailerLen)
	if err != nil {
		return nil, err
	}
	copy(framed, gzipHeader[:])
	t := framed[len(framed)-gzipTrailerLen:]
	binary.LittleEndian.PutUint32(t[0:4], meta.crc32)
	binary.LittleEndian.PutUint32(t[4:8], uint32(meta.uncompressedSize)) //nolint:gosec // ISIZE is defined mod 2^32

	zr.entryCache.Put(zipPath, gzKey, framed)
	return bytesEntry(framed, true), nil
}

// streamGzip returns the gzip-framed entry as a stream that reads the stored
// data from the part as it is consumed. It takes over h, which is released
// when the returned entry is closed (or on error).
func (zr *ZipReader) streamGzip(ctx context.Context, h *PartHandle, zipPath, entryName string, meta entryMeta) (*Entry, error) {
	data, err := zr.openData(ctx, h, zipPath, entryName, meta)
	if err != nil {
		h.Release()
		return nil, err
	}
	var trailer [gzipTrailerLen]byte
	binary.LittleEndian.PutUint32(trailer[0:4], meta.crc32)
	binary.LittleEndian.PutUint32(trailer[4:8], uint32(meta.uncompressedSize)) //nolint:gosec // ISIZE is defined mod 2^32

	csize := int64(meta.compressedSize) //nolint:gosec // bounded by maxEntryBytes in acquireEntry
	body := io.MultiReader(bytes.NewReader(gzipHeader[:]), data, bytes.NewReader(trailer[:]))
	return &Entry{ReadCloser: &handleReader{Reader: body, data: data, h: h}, Size: csize + gzipFramingSize, Gzip: true}, nil
}

// openData returns the stored data of the entry as a stream. Like readRaw, it
// reads the local header and the data in one ranged read, with
// localHeaderSlack bytes to cover a local extra field: on S3 every read is a
// request, and its cost in the store does not shrink with its size. Only a
// longer extra field costs a second read.
func (zr *ZipReader) openData(ctx context.Context, h *PartHandle, zipPath, entryName string, meta entryMeta) (io.ReadCloser, error) {
	off := int64(meta.headerOffset)     //nolint:gosec // bounded by the central directory offset when indexed
	csize := int64(meta.compressedSize) //nolint:gosec // bounded by maxEntryBytes in acquireEntry
	hdr := make([]byte, localHeaderLen+int(meta.nameLen))
	rc, err := h.Part.OpenRange(ctx, off, min(int64(len(hdr)+localHeaderSlack)+csize, h.Index.size-off))
	if err != nil {
		return nil, zr.readFailed(zipPath, entryName, err)
	}
	fail := func(err error) (io.ReadCloser, error) {
		_ = rc.Close() //nolint:errcheck // the read already failed
		return nil, err
	}
	if _, err := io.ReadFull(rc, hdr); err != nil {
		return fail(zr.readFailed(zipPath, entryName, err))
	}
	if err := checkLocalHeader(hdr, entryName); err != nil {
		return fail(zr.corrupt(zipPath, entryName, err))
	}
	extra := int64(binary.LittleEndian.Uint16(hdr[28:]))
	dataOff := off + int64(len(hdr)) + extra
	if dataOff+csize > h.Index.size {
		return fail(zr.corrupt(zipPath, entryName, errors.New("entry data runs past the end of the part")))
	}
	if extra > localHeaderSlack {
		_ = rc.Close() //nolint:errcheck // nothing was read past the header
		data, err := h.Part.OpenRange(ctx, dataOff, csize)
		if err != nil {
			return nil, zr.readFailed(zipPath, entryName, err)
		}
		return data, nil
	}
	if _, err := io.CopyN(io.Discard, rc, extra); err != nil {
		return fail(zr.readFailed(zipPath, entryName, err))
	}
	return &rangeTail{Reader: io.LimitReader(rc, csize), rc: rc}, nil
}

// rangeTail reads the entry data out of a ranged read that runs up to
// localHeaderSlack bytes past it. Close reads those bytes first, so that the
// connection under an S3 read can be reused.
type rangeTail struct {
	io.Reader
	rc io.ReadCloser
}

func (r *rangeTail) Close() error {
	_, _ = io.CopyN(io.Discard, r.rc, localHeaderSlack) //nolint:errcheck // best effort: draining only helps reuse
	return r.rc.Close()                                 //nolint:wrapcheck // handleReader.Close wraps it
}

// checkLocalHeader checks that buf starts with a local file header for name.
func checkLocalHeader(buf []byte, name string) error {
	if len(buf) < localHeaderLen+len(name) ||
		binary.LittleEndian.Uint32(buf) != sigLocalHeader ||
		int(binary.LittleEndian.Uint16(buf[26:])) != len(name) ||
		string(buf[localHeaderLen:localHeaderLen+len(name)]) != name {
		return errors.New("local file header does not match the central directory")
	}
	return nil
}

// handleReader is a response body streaming from a part. It holds the part
// until it is closed.
type handleReader struct {
	io.Reader
	data io.Closer
	h    *PartHandle
}

func (r *handleReader) Close() error {
	err := r.data.Close()
	r.h.Release()
	if err != nil {
		return fmt.Errorf("close entry stream: %w", err)
	}
	return nil
}

// StatEntryGzip returns what OpenEntryGzip would return for Size and Gzip,
// from the part index alone, without reading the entry. It serves HEAD.
func (zr *ZipReader) StatEntryGzip(ctx context.Context, zipPath, entryName string) (size int64, gzip bool, err error) {
	if zr == nil {
		return 0, false, errors.New("zip reader is nil")
	}
	h, meta, err := zr.acquireEntry(ctx, zipPath, entryName)
	if err != nil {
		return 0, false, err
	}
	defer h.Release()

	if meta.method == methodDeflate {
		return int64(meta.compressedSize) + gzipFramingSize, true, nil //nolint:gosec // bounded by maxEntryBytes in acquireEntry
	}
	return int64(meta.uncompressedSize), false, nil //nolint:gosec // bounded by maxEntryBytes in acquireEntry
}

// StatEntry returns the decompressed size of entryName in zipPath, from the
// part index alone. It is the Content-Length OpenEntry's data would have.
func (zr *ZipReader) StatEntry(ctx context.Context, zipPath, entryName string) (int64, error) {
	if zr == nil {
		return 0, errors.New("zip reader is nil")
	}
	h, meta, err := zr.acquireEntry(ctx, zipPath, entryName)
	if err != nil {
		return 0, err
	}
	defer h.Release()
	return int64(meta.uncompressedSize), nil //nolint:gosec // bounded by maxEntryBytes in acquireEntry
}

// PartInfo returns the version of zipPath and whether it has an entry whose
// name starts with prefix, from the part index alone.
func (zr *ZipReader) PartInfo(ctx context.Context, zipPath, prefix string) (version string, hasPrefix bool, err error) {
	if zr == nil {
		return "", false, errors.New("zip reader is nil")
	}
	h, err := zr.parts.Acquire(ctx, zipPath)
	if err != nil {
		return "", false, err
	}
	defer h.Release()
	return h.Index.version, h.Index.HasPrefix(prefix), nil
}

func bytesEntry(data []byte, gzip bool) *Entry {
	return &Entry{ReadCloser: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data)), Gzip: gzip}
}

// acquireEntry acquires zipPath and looks up entryName in its index. On
// success the caller MUST release the handle.
func (zr *ZipReader) acquireEntry(ctx context.Context, zipPath, entryName string) (*PartHandle, entryMeta, error) {
	h, err := zr.parts.Acquire(ctx, zipPath)
	if err != nil {
		return nil, entryMeta{}, err
	}
	meta, ok := h.Index.lookup(entryName)
	if !ok {
		h.Release()
		return nil, entryMeta{}, fmt.Errorf("%w: zip entry missing", ErrNotFound)
	}
	switch {
	case meta.flags&0x1 != 0:
		err = errors.New("encrypted entry")
	case meta.method != methodStore && meta.method != methodDeflate:
		err = fmt.Errorf("unsupported compression method %d", meta.method)
	case meta.compressedSize > maxEntryBytes || meta.uncompressedSize > maxEntryBytes:
		err = fmt.Errorf("entry of %d bytes exceeds the %d byte limit", max(meta.compressedSize, meta.uncompressedSize), maxEntryBytes)
	}
	if err != nil {
		h.Release()
		return nil, entryMeta{}, fmt.Errorf("%w: %s: %w", ErrZipTemporarilyUnavailable, entryName, err)
	}
	return h, meta, nil
}

// readDecompressed reads the entry and returns its decompressed content,
// verifying the CRC-32 and size against the central directory.
func (zr *ZipReader) readDecompressed(ctx context.Context, h *PartHandle, zipPath, entryName string, meta entryMeta) ([]byte, error) {
	raw, err := zr.readRaw(ctx, h, zipPath, entryName, meta, 0, 0)
	if err != nil {
		return nil, err
	}
	data := raw
	if meta.method == methodDeflate {
		data = make([]byte, meta.uncompressedSize)
		fr := flate.NewReader(bytes.NewReader(raw))
		_, err := io.ReadFull(fr, data)
		if err == nil {
			// The stream must end exactly here.
			var one [1]byte
			if n, extraErr := fr.Read(one[:]); n != 0 || !errors.Is(extraErr, io.EOF) {
				err = errors.New("decompressed size exceeds the central directory's")
			}
		}
		_ = fr.Close()
		if err != nil {
			return nil, zr.corrupt(zipPath, entryName, fmt.Errorf("inflate: %w", err))
		}
	}
	if uint64(len(data)) != meta.uncompressedSize {
		return nil, zr.corrupt(zipPath, entryName, errors.New("size does not match the central directory"))
	}
	if crc32.ChecksumIEEE(data) != meta.crc32 {
		return nil, zr.corrupt(zipPath, entryName, errors.New("CRC-32 does not match the central directory"))
	}
	return data, nil
}

// readRaw returns the entry's stored bytes, with head bytes of free space in
// front and tail bytes behind (for gzip framing), using a single read when the
// local extra field fits in localHeaderSlack.
//
// The local file header is checked against the index; a mismatch means the
// part changed under us, so the part is dropped from the cache.
func (zr *ZipReader) readRaw(ctx context.Context, h *PartHandle, zipPath, entryName string, meta entryMeta, head, tail int) ([]byte, error) {
	off := int64(meta.headerOffset)   //nolint:gosec // bounded by the central directory offset when indexed
	csize := int(meta.compressedSize) //nolint:gosec // bounded by maxEntryBytes in acquireEntry
	nameLen := int(meta.nameLen)

	// The local header (30 + name + extra bytes) sits right in front of the
	// data, so as long as head <= 30, the free space in front of the data is
	// taken from the header bytes after they have been checked.
	if head > localHeaderLen {
		return nil, fmt.Errorf("readRaw: head %d exceeds %d", head, localHeaderLen)
	}
	want := min(int64(localHeaderLen+nameLen+localHeaderSlack+csize), h.Index.size-off)
	buf := make([]byte, int(want)+tail)
	if err := h.Part.ReadAt(ctx, buf[:want], off); err != nil {
		return nil, zr.readFailed(zipPath, entryName, err)
	}
	if err := checkLocalHeader(buf[:want], entryName); err != nil {
		return nil, zr.corrupt(zipPath, entryName, err)
	}

	start := localHeaderLen + nameLen + int(binary.LittleEndian.Uint16(buf[28:]))
	end := start + csize
	if int64(end) <= want {
		return buf[start-head : end+tail], nil
	}

	// Long local extra field: read the data on its own.
	if off+int64(end) > h.Index.size {
		return nil, zr.corrupt(zipPath, entryName, errors.New("entry data runs past the end of the part"))
	}
	out := make([]byte, head+csize+tail)
	if err := h.Part.ReadAt(ctx, out[head:head+csize], off+int64(start)); err != nil {
		return nil, zr.readFailed(zipPath, entryName, err)
	}
	return out, nil
}

// corrupt drops zipPath from the part cache and its entries from the entry
// cache, and returns err as ErrZipTemporarilyUnavailable.
// readFailed maps an error reading from a part to 503. Only a read that shows
// the part changed (replaced, or truncated) invalidates it; a transient error
// such as a timeout keeps its index, which can take seconds to reload.
func (zr *ZipReader) readFailed(zipPath, entryName string, err error) error {
	if errors.Is(err, ErrPartChanged) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return zr.corrupt(zipPath, entryName, err)
	}
	return fmt.Errorf("%w: %s: %w", ErrZipTemporarilyUnavailable, entryName, err)
}

func (zr *ZipReader) corrupt(zipPath, entryName string, err error) error {
	zr.parts.Invalidate(zipPath)
	zr.entryCache.Invalidate(zipPath)
	return fmt.Errorf("%w: %s: %w", ErrZipTemporarilyUnavailable, entryName, err)
}
