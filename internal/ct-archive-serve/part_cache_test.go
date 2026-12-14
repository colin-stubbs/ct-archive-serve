package ctarchiveserve

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingStore wraps a PartStore and counts opens and closes.
type countingStore struct {
	inner  PartStore
	opens  atomic.Int64
	closes atomic.Int64
}

func (s *countingStore) Open(ctx context.Context, key string) (Part, error) {
	s.opens.Add(1)
	p, err := s.inner.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	return &countingPart{Part: p, closes: &s.closes}, nil
}

type countingPart struct {
	Part
	closes *atomic.Int64
	closed atomic.Bool
}

func (p *countingPart) Close() error {
	if p.closed.Swap(true) {
		panic("part closed twice")
	}
	p.closes.Add(1)
	return p.Part.Close()
}

// fakeClock is a settable clock for fail-TTL tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// makeParts creates n single-entry zip parts in dir and returns their paths.
func makeParts(t testing.TB, dir string, n int) []string {
	t.Helper()
	paths := make([]string, n)
	for i := range paths {
		paths[i] = filepath.Join(dir, fmt.Sprintf("%03d.zip", i))
		mustCreateZip(t, paths[i], map[string][]byte{"entry": []byte(paths[i])})
	}
	return paths
}

func TestPartCache_LoadsOnceAndCaches(t *testing.T) {
	t.Parallel()
	paths := makeParts(t, t.TempDir(), 1)
	store := &countingStore{inner: NewLocalPartStore()}
	c := NewPartCache(store, PartCacheOptions{})

	for range 3 {
		h, err := c.Acquire(t.Context(), paths[0])
		if err != nil {
			t.Fatalf("Acquire() error = %v", err)
		}
		if _, ok := h.Index.lookup("entry"); !ok {
			t.Fatalf("index has no entry")
		}
		h.Release()
		h.Release() // idempotent
	}
	if got := store.opens.Load(); got != 1 {
		t.Errorf("opens = %d, want 1", got)
	}
	if got := store.closes.Load(); got != 0 {
		t.Errorf("closes = %d, want 0 while cached", got)
	}
}

func TestPartCache_ConcurrentMissesLoadOnce(t *testing.T) {
	t.Parallel()
	paths := makeParts(t, t.TempDir(), 1)
	store := &countingStore{inner: NewLocalPartStore()}
	c := NewPartCache(store, PartCacheOptions{})

	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 64 {
		wg.Go(func() {
			<-start
			h, err := c.Acquire(t.Context(), paths[0])
			if err != nil {
				t.Errorf("Acquire() error = %v", err)
				return
			}
			h.Release()
		})
	}
	close(start)
	wg.Wait()
	if got := store.opens.Load(); got != 1 {
		t.Errorf("opens = %d, want 1", got)
	}
}

func TestPartCache_NotFoundIsNotRemembered(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "000.zip")
	c := NewPartCache(NewLocalPartStore(), PartCacheOptions{FailTTL: time.Hour})

	if _, err := c.Acquire(t.Context(), path); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Acquire(missing) error = %v, want ErrNotFound", err)
	}
	mustCreateZip(t, path, map[string][]byte{"entry": []byte("x")})
	h, err := c.Acquire(t.Context(), path)
	if err != nil {
		t.Fatalf("Acquire() after creating the part error = %v", err)
	}
	h.Release()
}

// TestPartCache_FailTTL covers a part that is still downloading: it answers
// 503 without being reopened until FailTTL has passed, then loads once complete.
func TestPartCache_FailTTL(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "000.zip")
	if err := os.WriteFile(path, []byte("still downloading"), 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	store := &countingStore{inner: NewLocalPartStore()}
	c := NewPartCache(store, PartCacheOptions{FailTTL: 5 * time.Minute, Now: clock.Now})

	for range 2 {
		if _, err := c.Acquire(t.Context(), path); !errors.Is(err, ErrZipTemporarilyUnavailable) {
			t.Fatalf("Acquire(bad) error = %v, want ErrZipTemporarilyUnavailable", err)
		}
	}
	if got := store.opens.Load(); got != 1 {
		t.Fatalf("opens = %d, want 1 within FailTTL", got)
	}
	if got := store.closes.Load(); got != 1 {
		t.Fatalf("closes = %d, want 1: a failed part must be closed", got)
	}

	mustCreateZip(t, path, map[string][]byte{"entry": []byte("x")})
	clock.Advance(6 * time.Minute)
	h, err := c.Acquire(t.Context(), path)
	if err != nil {
		t.Fatalf("Acquire() after FailTTL error = %v", err)
	}
	h.Release()
	if got := store.opens.Load(); got != 2 {
		t.Errorf("opens = %d, want 2", got)
	}
}

// flakyStore fails Open with a transient error until ok is set.
type flakyStore struct {
	countingStore
	ok atomic.Bool
}

func (s *flakyStore) Open(ctx context.Context, key string) (Part, error) {
	if !s.ok.Load() {
		s.opens.Add(1)
		return nil, errors.New("connection reset by peer")
	}
	return s.countingStore.Open(ctx, key)
}

// TestPartCache_StoreErrorsAreNotRemembered checks that an error reading from
// the store, unlike a failed integrity check, gives 503 for that request only.
func TestPartCache_StoreErrorsAreNotRemembered(t *testing.T) {
	t.Parallel()
	paths := makeParts(t, t.TempDir(), 1)
	store := &flakyStore{countingStore: countingStore{inner: NewLocalPartStore()}}
	c := NewPartCache(store, PartCacheOptions{FailTTL: time.Hour})

	if _, err := c.Acquire(t.Context(), paths[0]); !errors.Is(err, ErrZipTemporarilyUnavailable) {
		t.Fatalf("Acquire() error = %v, want ErrZipTemporarilyUnavailable", err)
	}
	store.ok.Store(true)
	h, err := c.Acquire(t.Context(), paths[0])
	if err != nil {
		t.Fatalf("Acquire() after the store recovered error = %v, want nil", err)
	}
	h.Release()
	if got := store.opens.Load(); got != 2 {
		t.Errorf("opens = %d, want 2", got)
	}
}

// TestPartCache_EvictionWaitsForRelease checks that a part evicted or
// invalidated while a request holds it is closed only after Release.
func TestPartCache_EvictionWaitsForRelease(t *testing.T) {
	t.Parallel()
	paths := makeParts(t, t.TempDir(), 1)
	store := &countingStore{inner: NewLocalPartStore()}
	c := NewPartCache(store, PartCacheOptions{})

	h, err := c.Acquire(t.Context(), paths[0])
	if err != nil {
		t.Fatal(err)
	}
	c.Invalidate(paths[0])
	if got := store.closes.Load(); got != 0 {
		t.Fatalf("closes = %d, want 0 while held", got)
	}
	// The held part is still readable.
	buf := make([]byte, 4)
	if err = h.Part.ReadAt(t.Context(), buf, 0); err != nil {
		t.Fatalf("ReadAt() on held part error = %v", err)
	}
	h.Release()
	if got := store.closes.Load(); got != 1 {
		t.Fatalf("closes = %d, want 1 after release", got)
	}

	// The next Acquire loads it again.
	h, err = c.Acquire(t.Context(), paths[0])
	if err != nil {
		t.Fatal(err)
	}
	h.Release()
	if got := store.opens.Load(); got != 2 {
		t.Errorf("opens = %d, want 2", got)
	}
}

func TestPartCache_LRUBound(t *testing.T) {
	t.Parallel()
	paths := makeParts(t, t.TempDir(), 200)
	store := &countingStore{inner: NewLocalPartStore()}
	// One part per shard.
	c := NewPartCache(store, PartCacheOptions{MaxOpen: defaultPartCacheShards})

	for _, p := range paths {
		h, err := c.Acquire(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		h.Release()
	}
	if got := c.Len(); got > defaultPartCacheShards {
		t.Errorf("Len() = %d, want <= %d", got, defaultPartCacheShards)
	}
	if opens, closes := store.opens.Load(), store.closes.Load(); opens-closes != int64(c.Len()) {
		t.Errorf("opens %d - closes %d != Len() %d: leaked or double-closed parts", opens, closes, c.Len())
	}
}

// TestPartCache_ConcurrentStress reads entries from many parts through a
// cache much smaller than the working set, so parts are evicted while other
// goroutines read them. Run with -race.
func TestPartCache_ConcurrentStress(t *testing.T) {
	t.Parallel()
	paths := makeParts(t, t.TempDir(), 135)
	store := &countingStore{inner: NewLocalPartStore()}
	zr := NewZipReader(NewPartCache(store, PartCacheOptions{MaxOpen: defaultPartCacheShards}))

	var wg sync.WaitGroup
	for g := range 32 {
		wg.Go(func() {
			for i := range 200 {
				p := paths[(g*7+i*13)%len(paths)]
				rc, err := zr.OpenEntry(t.Context(), p, "entry")
				if err != nil {
					t.Errorf("OpenEntry(%s) error = %v", p, err)
					return
				}
				got, err := io.ReadAll(rc)
				_ = rc.Close()
				if err != nil || string(got) != p {
					t.Errorf("OpenEntry(%s) = %q, %v", p, got, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if opens, closes := store.opens.Load(), store.closes.Load(); opens-closes != int64(zr.parts.Len()) {
		t.Errorf("opens %d - closes %d != Len() %d: leaked or double-closed parts", opens, closes, zr.parts.Len())
	}
}

// gatedStore blocks Open until gate is closed.
type gatedStore struct {
	PartStore
	gate    chan struct{}
	started chan struct{}
}

func (s *gatedStore) Open(ctx context.Context, key string) (Part, error) {
	close(s.started)
	<-s.gate
	return s.PartStore.Open(ctx, key)
}

// TestPartCache_WaiterCancelReleasesRef checks that a caller who gives up
// waiting for another caller's load does not leak its reference: once the
// last holder releases, invalidating the part closes it.
func TestPartCache_WaiterCancelReleasesRef(t *testing.T) {
	t.Parallel()
	paths := makeParts(t, t.TempDir(), 1)
	counting := &countingStore{inner: NewLocalPartStore()}
	store := &gatedStore{PartStore: counting, gate: make(chan struct{}), started: make(chan struct{})}
	c := NewPartCache(store, PartCacheOptions{})

	leader := make(chan *PartHandle)
	go func() {
		h, err := c.Acquire(t.Context(), paths[0])
		if err != nil {
			t.Errorf("leader Acquire() error = %v", err)
		}
		leader <- h
	}()
	<-store.started

	ctx, cancel := context.WithCancel(t.Context())
	waiterErr := make(chan error)
	go func() {
		_, err := c.Acquire(ctx, paths[0])
		waiterErr <- err
	}()
	// Wait until the waiter has joined the load, then cancel it.
	for {
		shard := c.shardFor(paths[0])
		shard.mu.Lock()
		refs := shard.loading[paths[0]].refs
		shard.mu.Unlock()
		if refs == 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-waiterErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter Acquire() error = %v, want context.Canceled", err)
	}

	close(store.gate)
	h := <-leader
	h.Release()
	// The waiter's reference is released in the background once the load ends.
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.Invalidate(paths[0])
		if counting.closes.Load() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("part never closed: the cancelled waiter leaked its reference")
		}
		time.Sleep(time.Millisecond)
	}
}

// failingReadsStore opens parts whose reads fail with err while it is set.
type failingReadsStore struct {
	countingStore
	err atomic.Pointer[error]
}

func (s *failingReadsStore) Open(ctx context.Context, key string) (Part, error) {
	p, err := s.countingStore.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	return &failingReadsPart{Part: p, err: &s.err}, nil
}

type failingReadsPart struct {
	Part
	err *atomic.Pointer[error]
}

func (p *failingReadsPart) ReadAt(ctx context.Context, b []byte, off int64) error {
	if e := p.err.Load(); e != nil {
		return *e
	}
	return p.Part.ReadAt(ctx, b, off)
}

func (p *failingReadsPart) OpenRange(ctx context.Context, off, n int64) (io.ReadCloser, error) {
	if e := p.err.Load(); e != nil {
		return nil, *e
	}
	return p.Part.OpenRange(ctx, off, n)
}

// TestZipReader_ReadErrors checks that a transient read error answers 503 and
// keeps the part's index, while a read showing the part changed drops it.
func TestZipReader_ReadErrors(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		err       error
		wantOpens int64
	}{
		{"transient", errors.New("i/o timeout"), 1},
		{"changed", fmt.Errorf("precondition failed: %w", ErrPartChanged), 2},
		{"truncated", io.ErrUnexpectedEOF, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "000.zip")
			mustCreateZipWithMethod(t, path, zip.Deflate, map[string][]byte{"tile/data/000": tileLikePayload(10_000)})
			store := &failingReadsStore{countingStore: countingStore{inner: NewLocalPartStore()}}
			zr := NewZipReader(NewPartCache(store, PartCacheOptions{FailTTL: time.Hour}))

			if _, _, err := zr.StatEntryGzip(t.Context(), path, "tile/data/000"); err != nil {
				t.Fatal(err) // loads the index
			}
			store.err.Store(&tc.err)
			if _, err := zr.OpenEntryGzip(t.Context(), path, "tile/data/000"); !errors.Is(err, ErrZipTemporarilyUnavailable) {
				t.Fatalf("OpenEntryGzip() error = %v, want ErrZipTemporarilyUnavailable", err)
			}
			store.err.Store(nil)
			e, err := zr.OpenEntryGzip(t.Context(), path, "tile/data/000")
			if err != nil {
				t.Fatalf("OpenEntryGzip() after recovery error = %v", err)
			}
			_ = e.Close()
			if got := store.opens.Load(); got != tc.wantOpens {
				t.Errorf("opens = %d, want %d", got, tc.wantOpens)
			}
		})
	}
}
