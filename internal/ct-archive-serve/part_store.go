package ctarchiveserve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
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
	// OpenRange streams the n bytes at off, in one request for remote stores.
	// The caller MUST close the returned reader.
	OpenRange(ctx context.Context, off, n int64) (io.ReadCloser, error)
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

// OpenRange streams n bytes at off from the file.
func (p *localPart) OpenRange(_ context.Context, off, n int64) (io.ReadCloser, error) {
	return io.NopCloser(io.NewSectionReader(p.f, off, n)), nil
}

func (p *localPart) Size() int64     { return p.size }
func (p *localPart) Version() string { return p.version }

func (p *localPart) Close() error {
	if err := p.f.Close(); err != nil {
		return fmt.Errorf("close zip part: %w", err)
	}
	return nil
}

// ArchiveFolder is one log folder of the archive and the NNN.zip parts in it.
type ArchiveFolder struct {
	// Name is the folder name, e.g. "ct_ipng_gouda2025h2".
	Name string
	// Path is the folder's path or key prefix: part N has key
	// Path + fmt.Sprintf("/%03d.zip", N).
	Path string
	// Parts are the part numbers found, sorted ascending.
	Parts []int
}

// PartLister discovers the folders and parts of an archive.
type PartLister interface {
	ListFolders(ctx context.Context) ([]ArchiveFolder, error)
}

// LocalPartLister discovers folders and parts under a local directory.
type LocalPartLister struct {
	root, folderPrefix string
}

// NewLocalPartLister returns a PartLister for the directories under root
// whose names start with folderPrefix. Other directories are not read, so an
// unrelated unreadable one (such as lost+found) does no harm.
func NewLocalPartLister(root, folderPrefix string) *LocalPartLister {
	return &LocalPartLister{root: root, folderPrefix: folderPrefix}
}

// String describes the lister in logs.
func (l *LocalPartLister) String() string { return "local:" + l.root }

// ListFolders returns every matching directory under the root, with its NNN.zip parts.
func (l *LocalPartLister) ListFolders(_ context.Context) ([]ArchiveFolder, error) {
	ents, err := os.ReadDir(l.root)
	if err != nil {
		return nil, fmt.Errorf("read archive path: %w", err)
	}
	var out []ArchiveFolder
	for _, ent := range ents {
		if !ent.IsDir() || !strings.HasPrefix(ent.Name(), l.folderPrefix) {
			continue
		}
		path := filepath.Join(l.root, ent.Name())
		files, err := os.ReadDir(path)
		if err != nil {
			return nil, fmt.Errorf("read zip parts directory %q: %w", ent.Name(), err)
		}
		f := ArchiveFolder{Name: ent.Name(), Path: path}
		for _, file := range files {
			if n, ok := parsePartName(file.Name()); ok && !file.IsDir() {
				f.Parts = append(f.Parts, n)
			}
		}
		sort.Ints(f.Parts)
		out = append(out, f)
	}
	return out, nil
}

// parsePartName parses a part file name of the form NNN.zip (exactly three
// decimal digits).
func parsePartName(name string) (int, bool) {
	if len(name) != len("000.zip") || name[3:] != ".zip" {
		return 0, false
	}
	for _, c := range name[:3] {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(name[:3])
	return n, err == nil
}

var (
	_ PartStore  = LocalPartStore{}
	_ Part       = (*localPart)(nil)
	_ PartLister = (*LocalPartLister)(nil)
)
