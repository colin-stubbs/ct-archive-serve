package ctarchiveserve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// PartStore opens ZIP parts by key. A key names one NNN.zip part; for the
// local store it is a file path.
//
// Implementations MUST return an error wrapping ErrNotFound when the part does
// not exist, so callers can answer 404 rather than 503.
type PartStore interface {
	Open(ctx context.Context, key string) (Part, error)
}

// Part is an opened ZIP part that supports random-access reads.
//
// ReadAt fills p entirely from offset off or returns an error; a short read is
// an error (io.ErrUnexpectedEOF). It is safe for concurrent use.
type Part interface {
	ReadAt(ctx context.Context, p []byte, off int64) error
	// Size is the part's size in bytes.
	Size() int64
	// Version identifies this version of the part's content (S3 ETag, or
	// size and modification time for local files).
	Version() string
	io.Closer
}

// LocalPartStore serves ZIP parts from the local filesystem.
type LocalPartStore struct{}

// NewLocalPartStore returns a PartStore for local files.
func NewLocalPartStore() *LocalPartStore {
	return &LocalPartStore{}
}

// Open opens the ZIP part at path key.
func (LocalPartStore) Open(_ context.Context, key string) (Part, error) {
	//nolint:gosec // G304: key is built from the archive index, not from user input
	f, err := os.Open(key)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("%w: zip part missing", ErrNotFound)
		}
		return nil, fmt.Errorf("open zip part: %w", err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat zip part: %w", err)
	}
	return &localPart{
		f:       f,
		size:    st.Size(),
		version: fmt.Sprintf("%d-%d", st.Size(), st.ModTime().UnixNano()),
	}, nil
}

type localPart struct {
	f       *os.File
	size    int64
	version string
}

// ReadAt reads len(p) bytes at off with pread. ctx is not consulted: a local
// read is not interruptible.
func (p *localPart) ReadAt(_ context.Context, b []byte, off int64) error {
	n, err := p.f.ReadAt(b, off)
	if n == len(b) {
		return nil
	}
	if err == nil || errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return fmt.Errorf("read zip part at %d: %w", off, err)
}

func (p *localPart) Size() int64     { return p.size }
func (p *localPart) Version() string { return p.version }

func (p *localPart) Close() error {
	if err := p.f.Close(); err != nil {
		return fmt.Errorf("close zip part: %w", err)
	}
	return nil
}

var (
	_ PartStore = LocalPartStore{}
	_ Part      = (*localPart)(nil)
)
