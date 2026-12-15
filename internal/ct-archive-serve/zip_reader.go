package ctarchiveserve

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// ErrNotFound indicates the requested content does not exist (404).
var ErrNotFound = errors.New("not found")

// gzipHeader is the fixed 10-byte gzip member header (RFC 1952) placed in front
// of a raw DEFLATE stream: ID1 ID2 CM=8 FLG=0 MTIME=0 XFL=0 OS=255 (unknown).
var gzipHeader = [10]byte{0x1f, 0x8b, 0x08, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xff}

// gzipFramingSize is the number of bytes gzip framing adds around a raw DEFLATE
// stream: the 10-byte header plus the 8-byte trailer (CRC-32 and ISIZE).
const gzipFramingSize = 18

// gzipCacheKeySuffix distinguishes gzip-framed content from decompressed content
// in the entry content cache. It is appended to the entry name, so the cache key
// still starts with zipPath + "\x00" and EntryContentCache.Invalidate covers it.
const gzipCacheKeySuffix = "\x00gzip"

// Entry is an opened zip entry ready to be written to an HTTP response.
type Entry struct {
	io.ReadCloser

	// Size is the exact number of bytes the ReadCloser yields, or -1 if unknown.
	Size int64
	// Gzip is true when the bytes are a gzip member (Content-Encoding: gzip)
	// rather than the entry's decompressed content.
	Gzip bool
}

// ZipReader opens and streams entries from zip parts.
type ZipReader struct {
	integrity  *ZipIntegrityCache
	cache      *ZipPartCache      // Optional: zip part handle cache
	entryCache *EntryContentCache // Optional: entry content cache
}

// NewZipReader constructs a ZipReader that uses the provided integrity cache.
func NewZipReader(integrity *ZipIntegrityCache) *ZipReader {
	return &ZipReader{
		integrity: integrity,
		cache:     nil, // Cache is optional (Phase 5 optimization)
	}
}

// SetZipPartCache sets the optional zip part cache for performance optimization.
func (zr *ZipReader) SetZipPartCache(cache *ZipPartCache) {
	zr.cache = cache
}

// SetEntryContentCache sets the optional entry content cache.
func (zr *ZipReader) SetEntryContentCache(cache *EntryContentCache) {
	zr.entryCache = cache
}

// OpenEntry opens a zip entry by name and returns its decompressed content.
//
// The lookup order is optimized to minimize syscalls and I/O on the hot path:
//  1. Entry content cache (zero I/O: returns cached []byte via bytes.NewReader)
//  2. Zip part cache (no stat/integrity: entry already validated when cached)
//  3. Slow path: os.Stat -> integrity check -> populate cache -> open entry
//  4. Fallback: on-demand zip.OpenReader (when cache is nil or cache.Get failed)
//
// Errors:
// - ErrNotFound for missing zip parts or missing entries (404)
// - ErrZipTemporarilyUnavailable for zip integrity failures (503)
func (zr *ZipReader) OpenEntry(zipPath, entryName string) (io.ReadCloser, error) {
	if zr == nil {
		return nil, errors.New("zip reader is nil")
	}

	if data, ok := zr.entryCache.Get(zipPath, entryName); ok {
		return io.NopCloser(bytes.NewReader(data)), nil
	}

	f, release, err := zr.lookupFile(zipPath, entryName)
	if err != nil {
		return nil, err
	}
	return zr.openDecompressed(zipPath, entryName, f, release)
}

// OpenEntryGzip opens a zip entry for serving with Content-Encoding: gzip when
// that is possible without recompression.
//
// For a Deflate entry the stored DEFLATE stream is framed as a gzip member
// (RFC 1952): a fixed header, the raw bytes from (*zip.File).OpenRaw, and a
// trailer holding the CRC-32 and uncompressed size from the central directory.
// Nothing is inflated or deflated; the client's gzip reader verifies the CRC.
//
// Any other entry (e.g. Stored) is returned decompressed with Gzip=false, as
// OpenEntry would return it.
//
// Errors are as for OpenEntry.
func (zr *ZipReader) OpenEntryGzip(zipPath, entryName string) (*Entry, error) {
	if zr == nil {
		return nil, errors.New("zip reader is nil")
	}

	gzKey := entryName + gzipCacheKeySuffix
	if data, ok := zr.entryCache.Get(zipPath, gzKey); ok {
		return &Entry{ReadCloser: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data)), Gzip: true}, nil
	}

	f, release, err := zr.lookupFile(zipPath, entryName)
	if err != nil {
		return nil, err
	}

	if f.Method != zip.Deflate {
		size := int64(f.UncompressedSize64) //nolint:gosec // tile entries are far below 2^63 bytes
		if data, ok := zr.entryCache.Get(zipPath, entryName); ok {
			_ = release.Close()
			return &Entry{ReadCloser: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data))}, nil
		}
		rc, openErr := zr.openDecompressed(zipPath, entryName, f, release)
		if openErr != nil {
			return nil, openErr
		}
		return &Entry{ReadCloser: rc, Size: size}, nil
	}

	raw, err := f.OpenRaw()
	if err != nil {
		_ = release.Close()
		zr.invalidate(zipPath)
		return nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, err)
	}

	size := int64(f.CompressedSize64) + gzipFramingSize //nolint:gosec // tile entries are far below 2^63 bytes
	body := io.MultiReader(bytes.NewReader(gzipHeader[:]), raw, bytes.NewReader(gzipTrailer(f)))
	rc, err := zr.finish(zipPath, gzKey, body, nil, release)
	if err != nil {
		return nil, err
	}
	return &Entry{ReadCloser: rc, Size: size, Gzip: true}, nil
}

// gzipTrailer returns the 8-byte gzip member trailer for f: CRC-32 and ISIZE
// (uncompressed size mod 2^32), both little-endian.
func gzipTrailer(f *zip.File) []byte {
	var t [8]byte
	binary.LittleEndian.PutUint32(t[0:4], f.CRC32)
	binary.LittleEndian.PutUint32(t[4:8], uint32(f.UncompressedSize64)) //nolint:gosec // ISIZE is defined mod 2^32
	return t[:]
}

// openDecompressed opens f's decompressing reader and hands it to finish.
// On failure it calls release and invalidates zipPath.
func (zr *ZipReader) openDecompressed(zipPath, entryName string, f *zip.File, release io.Closer) (io.ReadCloser, error) {
	rc, err := f.Open()
	if err != nil {
		_ = release.Close()
		zr.invalidate(zipPath)
		return nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, err)
	}
	return zr.finish(zipPath, entryName, rc, rc, release)
}

// finish turns an entry reader into the ReadCloser handed to callers.
//
// With an entry content cache, the content is read fully, stored under
// cacheName, and returned from memory; otherwise it is streamed. closer (may be
// nil) and release are called once the content is no longer needed.
func (zr *ZipReader) finish(zipPath, cacheName string, r io.Reader, closer, release io.Closer) (io.ReadCloser, error) {
	if zr.entryCache == nil {
		return &entryReadCloser{Reader: r, closer: closer, release: release}, nil
	}

	data, readErr := io.ReadAll(r)
	if closer != nil {
		_ = closer.Close()
	}
	_ = release.Close()
	if readErr != nil {
		zr.invalidate(zipPath)
		return nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, readErr)
	}
	zr.entryCache.Put(zipPath, cacheName, data)
	return io.NopCloser(bytes.NewReader(data)), nil
}

// lookupFile finds entryName in zipPath and returns its *zip.File, plus a
// release the caller MUST close once it is done reading from the file.
//
// It tries the zip part cache first (no stat or integrity check: the part was
// validated when it was cached), then stats and integrity-checks the part, and
// finally falls back to an on-demand zip.OpenReader when there is no cache.
func (zr *ZipReader) lookupFile(zipPath, entryName string) (*zip.File, io.Closer, error) {
	if zr.cache != nil {
		if cacheEntry, err := zr.cache.Get(zipPath); err == nil {
			return lookupInIndex(cacheEntry, entryName)
		}
		// Cache miss: fall through to full validation path.
	}

	if _, err := os.Stat(zipPath); err != nil {
		if zr.integrity != nil {
			zr.integrity.InvalidatePassed(zipPath)
		}
		if os.IsNotExist(err) {
			return nil, nil, fmt.Errorf("%w: zip part missing", ErrNotFound)
		}
		return nil, nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, err)
	}

	if zr.integrity != nil {
		if err := zr.integrity.Check(zipPath); err != nil {
			return nil, nil, err
		}
	}

	// After validation, try to populate the cache instead of doing a
	// redundant on-demand open.
	if zr.cache != nil {
		if cacheEntry, err := zr.cache.Get(zipPath); err == nil {
			return lookupInIndex(cacheEntry, entryName)
		}
	}

	return zr.lookupOnDemand(zipPath, entryName)
}

// lookupInIndex finds entryName in a cached zip part. The cached zip reader is
// owned by ZipPartCache, so release does nothing.
func lookupInIndex(cacheEntry *ZipPartCacheEntry, entryName string) (*zip.File, io.Closer, error) {
	f := cacheEntry.index.Lookup(entryName)
	if f == nil {
		return nil, nil, fmt.Errorf("%w: zip entry missing", ErrNotFound)
	}
	return f, nopCloser{}, nil
}

// lookupOnDemand opens zipPath without the cache (baseline behavior). The
// returned release is the zip reader itself.
func (zr *ZipReader) lookupOnDemand(zipPath, entryName string) (*zip.File, io.Closer, error) {
	//nolint:gosec // G304: path is validated internally from archive index, not user input
	zrdr, err := zip.OpenReader(zipPath)
	if err != nil {
		if zr.integrity != nil {
			zr.integrity.InvalidatePassed(zipPath)
		}
		return nil, nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, err)
	}

	for _, f := range zrdr.File {
		if f.Name == entryName {
			return f, zrdr, nil
		}
	}

	_ = zrdr.Close()
	return nil, nil, fmt.Errorf("%w: zip entry missing", ErrNotFound)
}

// invalidate drops zipPath from the zip part cache and the integrity "passed"
// set after a read failure, so the next request re-validates it.
func (zr *ZipReader) invalidate(zipPath string) {
	if zr.cache != nil {
		zr.cache.Remove(zipPath)
	}
	if zr.integrity != nil {
		zr.integrity.InvalidatePassed(zipPath)
	}
}

// entryReadCloser streams an entry and, on Close, closes the entry reader (if
// any) and releases the zip reader it came from.
type entryReadCloser struct {
	io.Reader
	closer  io.Closer
	release io.Closer
}

func (e *entryReadCloser) Close() error {
	var err1 error
	if e.closer != nil {
		err1 = e.closer.Close()
	}
	err2 := e.release.Close()
	if err1 != nil {
		return fmt.Errorf("close zip entry: %w", err1)
	}
	if err2 != nil {
		return fmt.Errorf("close zip file: %w", err2)
	}
	return nil
}

// nopCloser is the release for entries of a cached zip part, whose zip reader
// is owned and closed by ZipPartCache.
type nopCloser struct{}

func (nopCloser) Close() error { return nil }

var _ io.ReadCloser = (*entryReadCloser)(nil)
