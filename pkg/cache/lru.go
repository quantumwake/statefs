// Package cache provides an LRU cache for block data.
// It serves two purposes:
//   - Read consistency during compaction (tombstoned blocks remain readable briefly)
//   - S3 read caching (avoid repeated round-trips for hot blocks)
//
// Synchronization uses a single owner goroutine that processes all operations
// via a channel — no locks needed since only one goroutine touches internal state.
package cache

import (
	"container/list"
	"time"
)

// entry is a single cache item.
type entry struct {
	key       string
	value     []byte
	expiresAt time.Time
}

// LRU is a thread-safe LRU cache with TTL-based expiration.
// All internal state is owned by a single goroutine — callers communicate
// via the ops channel, which serializes access without locks.
type LRU struct {
	ops  chan func()   // operations queue drained by the run goroutine
	done chan struct{} // closed when the run goroutine exits

	// internal state — only accessed by the run goroutine
	maxSize  int
	ttl      time.Duration
	items    map[string]*list.Element
	eviction *list.List
}

// NewLRU creates a new LRU cache.
// maxSize is the maximum number of entries. ttl is how long entries live.
// Starts a background goroutine — call Close() when done.
func NewLRU(maxSize int, ttl time.Duration) *LRU {
	c := &LRU{
		ops:      make(chan func(), 64),
		done:     make(chan struct{}),
		maxSize:  maxSize,
		ttl:      ttl,
		items:    make(map[string]*list.Element),
		eviction: list.New(),
	}
	go c.run()
	return c
}

// run is the single owner goroutine. It drains the ops channel,
// executing each closure with exclusive access to internal state.
func (c *LRU) run() {
	defer close(c.done)
	for op := range c.ops {
		op()
	}
}

// Get retrieves a value from the cache. Returns nil if not found or expired.
func (c *LRU) Get(key string) []byte {
	ch := make(chan []byte, 1)
	c.ops <- func() {
		elem, ok := c.items[key]
		if !ok {
			ch <- nil
			return
		}

		e := elem.Value.(*entry)
		if time.Now().After(e.expiresAt) {
			c.removeElement(elem)
			ch <- nil
			return
		}

		// Move to front (most recently used).
		c.eviction.MoveToFront(elem)
		ch <- e.value
	}
	return <-ch
}

// Put adds or updates a value in the cache, evicting the least recently used if full.
func (c *LRU) Put(key string, value []byte) {
	ch := make(chan struct{}, 1)
	c.ops <- func() {
		// Update existing entry.
		if elem, ok := c.items[key]; ok {
			e := elem.Value.(*entry)
			e.value = value
			e.expiresAt = time.Now().Add(c.ttl)
			c.eviction.MoveToFront(elem)
			ch <- struct{}{}
			return
		}

		// Evict if at capacity.
		for c.eviction.Len() >= c.maxSize {
			c.removeLRU()
		}

		// Add new entry.
		e := &entry{
			key:       key,
			value:     value,
			expiresAt: time.Now().Add(c.ttl),
		}
		elem := c.eviction.PushFront(e)
		c.items[key] = elem
		ch <- struct{}{}
	}
	<-ch
}

// Remove explicitly removes an entry from the cache.
func (c *LRU) Remove(key string) {
	ch := make(chan struct{}, 1)
	c.ops <- func() {
		if elem, ok := c.items[key]; ok {
			c.removeElement(elem)
		}
		ch <- struct{}{}
	}
	<-ch
}

// Len returns the number of entries in the cache.
func (c *LRU) Len() int {
	ch := make(chan int, 1)
	c.ops <- func() {
		ch <- c.eviction.Len()
	}
	return <-ch
}

// Close shuts down the background goroutine and waits for it to finish.
func (c *LRU) Close() {
	close(c.ops)
	<-c.done
}

// removeLRU evicts the least-recently-used entry (list back). Run-goroutine only.
func (c *LRU) removeLRU() {
	back := c.eviction.Back()
	if back != nil {
		c.removeElement(back)
	}
}

// removeElement drops an element from both the map and the eviction list.
// Run-goroutine only.
func (c *LRU) removeElement(elem *list.Element) {
	e := elem.Value.(*entry)
	delete(c.items, e.key)
	c.eviction.Remove(elem)
}
