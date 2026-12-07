// Package diskcache uses local disk as a bounded, read-through cache of remote
// (S3-tier) blocks. Fetched blocks are kept on disk until free space on the
// cache filesystem falls below a watermark, at which point the least-recently-
// used entries are evicted. Blocks a live query depends on can be pinned so they
// are never evicted out from under an in-flight read.
//
// It deliberately does NOT own authoritative LOCAL-tier blocks: only paths that
// are explicitly Add()ed (copies of S3-tier blocks) are eligible for eviction.
// Deleting an authoritative local block would be data loss, so the engine only
// ever registers S3-block copies here.
package diskcache

import (
	"container/list"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
)

// entry tracks one cached block file on local disk.
type entry struct {
	path string // tier-relative block path (the manifest block.Path)
	size int64
}

// Config configures a DiskCache.
type Config struct {
	// Root is the filesystem directory that block paths are joined onto (the
	// engine's LocalPath). Free space is measured against this directory's
	// filesystem.
	Root string

	// MinFreeBytes is an absolute free-space floor; eviction runs while free
	// space is below it. Zero disables the absolute floor.
	MinFreeBytes uint64

	// MinFreePercent is a free-space floor expressed as a percent of the
	// filesystem's total size. The effective watermark is the larger of the two
	// floors. Zero disables the percentage floor.
	MinFreePercent float64

	Logger *slog.Logger
}

// DiskCache is a disk-backed LRU of S3-block copies with capacity-based
// (free-space watermark) eviction.
type DiskCache struct {
	root           string
	minFreeBytes   uint64
	minFreePercent float64
	logger         *slog.Logger

	mu    sync.Mutex
	items map[string]*list.Element // block.Path -> *list.Element holding *entry
	lru   *list.List               // front = most recently used, back = LRU victim
	pins  map[string]int           // block.Path -> active query refs; pinned entries are never evicted

	// statfs reports (free, total) bytes for dir. Overridable in tests.
	statfs func(dir string) (free, total uint64, err error)
}

// defaultMinFreePercent is the watermark used when a DiskCache is created
// without any free-space floor configured, so a zero-value config is still safe
// (the cache won't grow until the disk is completely full).
const defaultMinFreePercent = 10.0

// New creates a DiskCache. Logger may be nil. If neither MinFreeBytes nor
// MinFreePercent is set, a default 10%-free watermark is applied.
func New(cfg Config) *DiskCache {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.MinFreeBytes == 0 && cfg.MinFreePercent == 0 {
		cfg.MinFreePercent = defaultMinFreePercent
	}
	return &DiskCache{
		root:           cfg.Root,
		minFreeBytes:   cfg.MinFreeBytes,
		minFreePercent: cfg.MinFreePercent,
		logger:         logger,
		items:          make(map[string]*list.Element),
		lru:            list.New(),
		pins:           make(map[string]int),
		statfs:         statfsBytes,
	}
}

// Has reports whether path is currently tracked as a cached block.
func (d *DiskCache) Has(path string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	_, ok := d.items[path]
	return ok
}

// Touch marks path as most-recently-used. No-op if not tracked.
func (d *DiskCache) Touch(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if elem, ok := d.items[path]; ok {
		d.lru.MoveToFront(elem)
	}
}

// Add registers a freshly-written cache file at path (size bytes) as
// most-recently-used, then evicts LRU entries if the watermark is breached.
func (d *DiskCache) Add(path string, size int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if elem, ok := d.items[path]; ok {
		elem.Value.(*entry).size = size
		d.lru.MoveToFront(elem)
	} else {
		d.items[path] = d.lru.PushFront(&entry{path: path, size: size})
	}
	d.evictLocked()
}

// Pin increments the active-reference count for path so it is never evicted
// while in use. Pinning a not-yet-cached path is valid (the matching entry may
// be Add()ed afterwards) — the pin still protects it. Always pair with Unpin.
func (d *DiskCache) Pin(path string) {
	d.mu.Lock()
	d.pins[path]++
	d.mu.Unlock()
}

// Unpin decrements the active-reference count for path.
func (d *DiskCache) Unpin(path string) {
	d.mu.Lock()
	if d.pins[path] > 0 {
		d.pins[path]--
		if d.pins[path] == 0 {
			delete(d.pins, path)
		}
	}
	d.mu.Unlock()
}

// Drop removes a tracked cache entry and deletes its local file. It is a no-op
// for paths that are NOT tracked cache entries, so it can never delete an
// authoritative LOCAL-tier block. Used when a namespace is deleted.
func (d *DiskCache) Drop(path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	elem, ok := d.items[path]
	if !ok {
		return
	}
	d.removeLocked(elem)
	if err := os.Remove(filepath.Join(d.root, path)); err != nil && !os.IsNotExist(err) {
		d.logger.Warn("disk cache: drop file failed", "path", path, "error", err)
	}
}

// Load seeds the index from cache files discovered on disk at startup. Entries
// are inserted oldest-first (by the caller-supplied order) so the
// least-recently-modified blocks become the first eviction victims, then a
// single eviction pass enforces the watermark. The caller is expected to pass
// entries already sorted oldest -> newest; SortByModUnix does the sorting.
func (d *DiskCache) Load(pathsOldestFirst []string, sizes []int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, p := range pathsOldestFirst {
		if _, ok := d.items[p]; ok {
			continue
		}
		var size int64
		if i < len(sizes) {
			size = sizes[i]
		}
		// Iterating oldest-first with PushFront leaves the oldest entry at the LRU
		// tail (evicted first) and the newest at the front (MRU).
		d.items[p] = d.lru.PushFront(&entry{path: p, size: size})
	}
	d.evictLocked()
}

// evictLocked deletes least-recently-used, unpinned entries while free space is
// below the watermark. Caller must hold d.mu.
func (d *DiskCache) evictLocked() {
	free, total, err := d.statfs(d.root)
	if err != nil {
		d.logger.Warn("disk cache: statfs failed, skipping eviction", "root", d.root, "error", err)
		return
	}
	target := d.watermark(total)
	if free >= target {
		return
	}

	evicted := 0
	for free < target {
		victim := d.backUnpinnedLocked()
		if victim == nil {
			// Everything cached is currently pinned (in use); nothing to reclaim.
			d.logger.Warn("disk cache: over watermark but all entries pinned",
				"free", free, "target", target, "pinned", len(d.pins))
			break
		}
		e := victim.Value.(*entry)
		d.removeLocked(victim)
		if err := os.Remove(filepath.Join(d.root, e.path)); err != nil && !os.IsNotExist(err) {
			d.logger.Warn("disk cache: evict file failed", "path", e.path, "error", err)
		}
		evicted++

		free, _, err = d.statfs(d.root)
		if err != nil {
			d.logger.Warn("disk cache: statfs failed mid-eviction", "error", err)
			break
		}
	}
	if evicted > 0 {
		d.logger.Info("disk cache evicted blocks", "count", evicted, "free", free, "target", target)
	}
}

// backUnpinnedLocked returns the least-recently-used element whose path is not
// pinned, scanning from the LRU tail forward. Caller must hold d.mu.
func (d *DiskCache) backUnpinnedLocked() *list.Element {
	for elem := d.lru.Back(); elem != nil; elem = elem.Prev() {
		if d.pins[elem.Value.(*entry).path] == 0 {
			return elem
		}
	}
	return nil
}

// removeLocked drops an element from both the list and the index. Caller must hold d.mu.
func (d *DiskCache) removeLocked(elem *list.Element) {
	delete(d.items, elem.Value.(*entry).path)
	d.lru.Remove(elem)
}

// Headroom answers how many bytes may still be written to the cache's
// filesystem before free space falls below the watermark (0 when it is
// already below). A caller that writes files of its own beside the cache
// (the query service's exports) checks it first.
func (d *DiskCache) Headroom() (uint64, error) {
	free, total, err := d.statfs(d.root)
	if err != nil {
		return 0, err
	}

	floor := d.watermark(total)
	if free <= floor {
		return 0, nil
	}

	return free - floor, nil
}

// watermark resolves the effective free-space floor in bytes given the
// filesystem total.
func (d *DiskCache) watermark(total uint64) uint64 {
	w := d.minFreeBytes
	if d.minFreePercent > 0 {
		if p := uint64(float64(total) * d.minFreePercent / 100.0); p > w {
			w = p
		}
	}
	return w
}

// statfsBytes returns free and total bytes for the filesystem containing dir.
// Works on both linux and darwin (Bsize differs in type, hence the cast).
func statfsBytes(dir string) (free, total uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize)
	return st.Bavail * bsize, st.Blocks * bsize, nil
}

// SortByModUnix orders startup entries oldest-first (by modification time,
// Unix seconds) for Load. Kept here so the ordering contract lives next to Load.
func SortByModUnix(paths []string, sizes []int64, modUnix []int64) (sortedPaths []string, sortedSizes []int64) {
	idx := make([]int, len(paths))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return modUnix[idx[a]] < modUnix[idx[b]] })
	sortedPaths = make([]string, len(paths))
	sortedSizes = make([]int64, len(paths))
	for i, j := range idx {
		sortedPaths[i] = paths[j]
		sortedSizes[i] = sizes[j]
	}
	return sortedPaths, sortedSizes
}
