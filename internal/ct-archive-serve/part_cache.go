package ctarchiveserve

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"
)

// ErrZipTemporarilyUnavailable indicates a zip part exists but is not currently usable
// (e.g., still downloading / structurally invalid).
var ErrZipTemporarilyUnavailable = errors.New("zip temporarily unavailable")

// defaultPartCacheShards is the number of internal shards used to reduce lock
// contention: concurrent requests for different parts almost always hit
// different shards.
const defaultPartCacheShards = 64

// PartCacheOptions configures a PartCache.
type PartCacheOptions struct {
	// MaxOpen bounds the number of loaded parts (default 2048).
	MaxOpen int
	// MaxConcurrentLoads bounds concurrent index loads (default 64), to
	// prevent I/O storms on a cold start.
	MaxConcurrentLoads int
	// FailTTL is how long a part whose index failed the integrity checks
	// answers ErrZipTemporarilyUnavailable before it is retried. This lets a
	// part that is still being downloaded become available once it is
	// complete. Errors reading from the store are not remembered: the next
	// request retries them.
	FailTTL time.Duration
	// Now returns the current time (default time.Now).
	Now     func() time.Time
	Metrics *Metrics
}

// PartCache is a sharded LRU of opened ZIP parts and their central directory
// indexes, loaded from a PartStore.
//
// Loading the index is also the integrity check: a part whose central
// directory cannot be parsed is remembered as failed for FailTTL. Concurrent
// loads of one part are coalesced. Parts are reference counted, so evicting a
// part never closes it under a reader.
//
// All methods are safe for concurrent use.
type PartCache struct {
	store   PartStore
	opts    PartCacheOptions
	shards  []partCacheShard
	loadSem *semaphore.Weighted
}

type partCacheShard struct {
	mu      sync.Mutex
	entries map[string]*cachedPart
	lru     *list.List // of *cachedPart, front = most recently used
	failed  map[string]time.Time
	loading map[string]*partLoad
	maxOpen int
}

type cachedPart struct {
	key     string
	part    Part
	index   *PartIndex
	elem    *list.Element
	refs    int  // guarded by the shard mutex
	evicted bool // guarded by the shard mutex
}

// partLoad is an in-flight load that other callers wait for. Every waiter
// counts in refs, so that the loaded part is inserted with all their
// references already taken and cannot be evicted and closed before they get it.
type partLoad struct {
	done chan struct{}
	refs int         // guarded by the shard mutex until done is closed
	cp   *cachedPart // set before done is closed, nil on error
	err  error
}

// PartHandle is a reference to a loaded part. Callers MUST call Release once
// they are done reading from it.
type PartHandle struct {
	Index *PartIndex
	Part  Part

	cache *PartCache
	cp    *cachedPart
	once  sync.Once
}

// Release drops the reference. The part is closed when it has been evicted and
// no references remain.
func (h *PartHandle) Release() {
	h.once.Do(func() { h.cache.release(h.cp) })
}

// NewPartCache constructs a PartCache that loads parts from store.
func NewPartCache(store PartStore, opts PartCacheOptions) *PartCache {
	if opts.MaxOpen <= 0 {
		opts.MaxOpen = 2048
	}
	if opts.MaxConcurrentLoads <= 0 {
		opts.MaxConcurrentLoads = 64
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	perShard := max(opts.MaxOpen/defaultPartCacheShards, 1)

	shards := make([]partCacheShard, defaultPartCacheShards)
	for i := range shards {
		shards[i] = partCacheShard{
			entries: make(map[string]*cachedPart),
			lru:     list.New(),
			failed:  make(map[string]time.Time),
			loading: make(map[string]*partLoad),
			maxOpen: perShard,
		}
	}
	return &PartCache{
		store:   store,
		opts:    opts,
		shards:  shards,
		loadSem: semaphore.NewWeighted(int64(opts.MaxConcurrentLoads)),
	}
}

func (c *PartCache) shardFor(key string) *partCacheShard {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key)) // fnv hash.Write never returns an error
	return &c.shards[h.Sum64()%uint64(len(c.shards))]
}

// Acquire returns a handle on the part named key, loading its index on a miss.
//
// Errors:
//   - ErrNotFound when the part does not exist (404)
//   - ErrZipTemporarilyUnavailable when it cannot be opened or its index cannot
//     be loaded, or did not load within the last FailTTL (503)
func (c *PartCache) Acquire(ctx context.Context, key string) (*PartHandle, error) {
	shard := c.shardFor(key)

	shard.mu.Lock()
	if cp, ok := shard.entries[key]; ok {
		shard.lru.MoveToFront(cp.elem)
		cp.refs++
		shard.mu.Unlock()
		return c.handle(cp), nil
	}
	if exp, ok := shard.failed[key]; ok {
		if c.opts.Now().Before(exp) {
			shard.mu.Unlock()
			return nil, fmt.Errorf("%w: index load failed recently", ErrZipTemporarilyUnavailable)
		}
		delete(shard.failed, key)
	}
	if ld, ok := shard.loading[key]; ok {
		ld.refs++
		shard.mu.Unlock()
		return c.waitLoad(ctx, ld)
	}
	ld := &partLoad{done: make(chan struct{}), refs: 1}
	shard.loading[key] = ld
	shard.mu.Unlock()

	// The load is shared by every waiter, so it must not inherit one caller's
	// cancellation.
	c.runLoad(context.WithoutCancel(ctx), shard, key, ld)
	if ld.err != nil {
		return nil, ld.err
	}
	return c.handle(ld.cp), nil
}

// waitLoad waits for another caller's load of a part, on which a reference
// was already counted for us. If ctx ends first, the reference is released
// once the load completes.
func (c *PartCache) waitLoad(ctx context.Context, ld *partLoad) (*PartHandle, error) {
	select {
	case <-ld.done:
	case <-ctx.Done():
		go func() {
			<-ld.done
			if ld.cp != nil {
				c.release(ld.cp)
			}
		}()
		return nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, ctx.Err())
	}
	if ld.err != nil {
		return nil, ld.err
	}
	return c.handle(ld.cp), nil
}

func (c *PartCache) handle(cp *cachedPart) *PartHandle {
	return &PartHandle{Index: cp.index, Part: cp.part, cache: c, cp: cp}
}

// runLoad loads key and completes ld: on success the part is inserted with
// ld.refs references, all within one critical section.
func (c *PartCache) runLoad(ctx context.Context, shard *partCacheShard, key string, ld *partLoad) {
	defer close(ld.done)

	part, index, err := c.open(ctx, key)

	shard.mu.Lock()
	delete(shard.loading, key)
	if err != nil {
		if errors.Is(err, errBadZip) {
			shard.failed[key] = c.opts.Now().Add(c.opts.FailTTL)
		}
		shard.mu.Unlock()
		ld.err = err
		return
	}
	for len(shard.entries) >= shard.maxOpen && shard.lru.Len() > 0 {
		back, _ := shard.lru.Back().Value.(*cachedPart) //nolint:errcheck // lru only holds *cachedPart
		c.evictLocked(shard, back)
		if c.opts.Metrics != nil {
			c.opts.Metrics.IncZipCacheEvictions()
		}
	}
	cp := &cachedPart{key: key, part: part, index: index, refs: ld.refs}
	cp.elem = shard.lru.PushFront(cp)
	shard.entries[key] = cp
	shard.mu.Unlock()
	c.opts.Metrics.AddPartIndexBytes(index.memoryBytes())

	ld.cp = cp
	c.updateOpenMetric()
}

// open opens key and loads its index, under the load semaphore.
func (c *PartCache) open(ctx context.Context, key string) (Part, *PartIndex, error) {
	if err := c.loadSem.Acquire(ctx, 1); err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, err)
	}
	defer c.loadSem.Release(1)
	start := time.Now()

	part, err := c.store.Open(ctx, key)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, err)
	}
	index, err := loadPartIndex(ctx, part)
	if err != nil {
		_ = part.Close()
		if c.opts.Metrics != nil && errors.Is(err, errBadZip) {
			c.opts.Metrics.IncZipIntegrityFailed()
		}
		return nil, nil, fmt.Errorf("%w: %w", ErrZipTemporarilyUnavailable, err)
	}
	if c.opts.Metrics != nil {
		c.opts.Metrics.IncZipIntegrityPassed()
		c.opts.Metrics.ObservePartIndexLoad(time.Since(start))
	}
	return part, index, nil
}

// Invalidate drops key from the cache, for example after a read of the part
// failed or returned data that does not match its index. The next Acquire
// loads it again.
func (c *PartCache) Invalidate(key string) {
	shard := c.shardFor(key)
	shard.mu.Lock()
	if cp, ok := shard.entries[key]; ok {
		c.evictLocked(shard, cp)
	}
	shard.mu.Unlock()
	c.updateOpenMetric()
}

// evictLocked removes cp from its shard, and closes it if nobody holds it.
// Caller must hold shard.mu.
func (c *PartCache) evictLocked(shard *partCacheShard, cp *cachedPart) {
	shard.lru.Remove(cp.elem)
	delete(shard.entries, cp.key)
	cp.evicted = true
	c.opts.Metrics.AddPartIndexBytes(-cp.index.memoryBytes())
	if cp.refs == 0 {
		_ = cp.part.Close()
	}
}

func (c *PartCache) release(cp *cachedPart) {
	shard := c.shardFor(cp.key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	cp.refs--
	if cp.refs == 0 && cp.evicted {
		_ = cp.part.Close()
	}
}

// Len returns the number of loaded parts.
func (c *PartCache) Len() int {
	n := 0
	for i := range c.shards {
		c.shards[i].mu.Lock()
		n += len(c.shards[i].entries)
		c.shards[i].mu.Unlock()
	}
	return n
}

func (c *PartCache) updateOpenMetric() {
	if c.opts.Metrics != nil {
		c.opts.Metrics.SetZipCacheOpen(c.Len())
	}
}
