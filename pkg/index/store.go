package index

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
)

// Cache is block cache memory shared by every store on a member, so that
// a node carrying thousands of namespaces has one bound on what their
// indexes hold in memory rather than one per namespace.
type Cache struct {
	inner *pebble.Cache
}

// NewCache answers a cache of bytes to share across stores. Close it after
// the last store that uses it has closed.
func NewCache(bytes int64) *Cache {
	return &Cache{inner: pebble.NewCache(bytes)}
}

// Close releases the cache.
func (cache *Cache) Close() {
	cache.inner.Unref()
}

// Options tunes one namespace's store. The zero value is usable.
type Options struct {
	// Cache is the block cache shared across namespaces; nil gives the
	// store a small cache of its own.
	Cache *Cache

	// MemTableBytes is the steady-state size of one namespace's memtable.
	// Pebble starts a memtable at 256 KB and doubles it up to this size as
	// the namespace writes, so an idle or small namespace never pays for
	// it; a busy one grows into it, and a memtable too small for the
	// append rate turns every append into flushes and compactions (a 1 MB
	// memtable cost three times the append rate in the index benchmark).
	// Zero takes DefaultMemTableBytes.
	MemTableBytes int

	// QueueLimit, when set, is the member-wide bound on queued rows across
	// every namespace, the throttle on the append path (see QueueLimit).
	// MaxQueuedRows below is the per-namespace bound; both apply.
	QueueLimit *QueueLimit

	// MaxQueuedRows bounds the rows an append may leave for the namespace's
	// apply worker before the next append waits for it. It is the
	// backpressure that turns a sustained overload back into the store's
	// own rate; below it, an append pays only an enqueue. Zero takes
	// DefaultMaxQueuedRows.
	MaxQueuedRows int

	// MaxRangePostings caps how many positions one Range may materialize.
	// A range walks the store in VALUE order and must sort before it
	// answers, so it cannot page inside the iterator the way a lookup can;
	// without a cap a range over 2M rows allocated ~80 MiB per call and
	// nothing refused twenty of them at once (PERF-5, code review
	// 2026-09-21). Past the cap the range is refused with ErrRangeTooWide:
	// the caller narrows it. Zero takes DefaultMaxRangePostings.
	MaxRangePostings int

	// SyncBuildRows is the largest backlog (rows between an index's mark
	// and the head) that Open replays before it returns. A larger one is
	// built in the background (build.go) and the index reports
	// StateBuilding until it reaches the head. Zero takes
	// DefaultSyncBuildRows; a negative value builds every backlog in the
	// background. It applies only to a scanner that is an ExtentScanner.
	SyncBuildRows int

	// BuildLimit, when set, is the member-wide throttle every background
	// build shares: how many run at once and how many rows per second they
	// read together. Nil leaves builds unthrottled.
	BuildLimit *BuildLimit

	// fileSystem is where the store lives; nil is the real disk. Tests set
	// it to a memory file system that can simulate a crash.
	fileSystem vfs.FS

	// tune is the last word on the Pebble options, called after openStore
	// has built them. Only the tuning sweep in tuning_test.go sets it, to
	// compare options that are not worth a knob of their own; it is how
	// the constants below were chosen and how a proposal to change one is
	// checked.
	tune func(*pebble.Options)
}

// DefaultMemTableBytes is the steady-state memtable size when Options
// leaves it unset: eight megabytes, reached only by a namespace that
// writes enough to grow into it, and enough to keep a busy namespace's
// index off the flush-and-compact treadmill.
const DefaultMemTableBytes = 8 << 20

// DefaultMaxQueuedRows is the apply queue bound when Options leaves it
// unset: sixteen batches of a thousand rows, a few milliseconds of work
// for the worker and a few megabytes of references.
const DefaultMaxQueuedRows = 16384

// How much level zero the store lets pile up before it compacts, and the
// hard limit past which it stops the writer. Pebble's defaults are 4 and
// 12, tuned for a store whose own write-ahead log is on and whose writes
// arrive one at a time. Ours arrive a thousand rows at a time from a
// namespace that has already paid for durability, and its postings scatter
// across the whole key range, so every level-zero table overlaps every
// other: compacting after four of them rewrites the base level from end to
// end, over and over. Letting sixteen pile up merges sixteen tables into
// one such rewrite instead of four, which is where the appended rows'
// throughput comes from — in the tuning sweep over two million rows with
// three indexes, level zero at four compacted 127 MB to hold 46 MB of
// postings and stalled the appender for 1.2 s of a 4.1 s run, where at
// sixteen it compacted 37 MB and never stalled once (485k rows/s to 790k).
//
// The cost is read amplification: a lookup merges every level-zero table
// that overlaps its bounds, so it may touch sixteen rather than four. That
// is the trade this store wants, because it is fed by a tap on every write
// and read only when a query asks.
//
// Neither is memory: they are scheduling thresholds, so a member holding
// thousands of idle namespaces pays nothing for them. That is why the
// memtable stays at DefaultMemTableBytes — a 32 MiB memtable measured the
// same throughput as this, and would have pinned four times the memory per
// busy namespace to get it.
const (
	level0CompactionThreshold = 16
	level0StopWritesThreshold = 48
)

// Compaction concurrency stays at Pebble's default of one compactor per
// store, deliberately. Raising it is the obvious answer to a store that
// cannot keep up, and it works — at Pebble's level-zero defaults a second
// compactor took the sweep from 437k to 641k rows/s by absorbing the
// stalls. But it buys with threads what the level-zero threshold above
// buys by not doing the work: with that threshold in place, one compactor
// measured 989k rows/s against 946k for three, and left half as much
// uncompacted behind it. A member holding thousands of stores should not
// hand each of them a second core to make up for a scheduling choice.

// store is the Pebble store of one namespace. Pebble's WAL is off (see
// the package comment), so nothing here is durable until a flush, and
// close flushes.
type store struct {
	db     *pebble.DB
	stalls *stallCounter

	// maxRangePostings is Options.MaxRangePostings, resolved.
	maxRangePostings int
}

// DefaultMaxRangePostings is a million positions: 8 MiB of int64s, the
// most one range answer may hold before it is refused as too wide.
const DefaultMaxRangePostings = 1 << 20

// ErrRangeTooWide is a Range whose value bounds match more than the
// store's MaxRangePostings positions. It is not transient: the caller
// narrows the range (or pages by value) rather than retrying.
var ErrRangeTooWide = errors.New("index: range matches more positions than one call may hold; narrow it")

func openStore(directory string, options Options) (*store, error) {
	stalls := &stallCounter{}
	pebbleOptions := &pebble.Options{
		DisableWAL:            true,
		MemTableSize:          uint64(options.MemTableBytes),
		FS:                    options.fileSystem,
		L0CompactionThreshold: level0CompactionThreshold,
		L0StopWritesThreshold: level0StopWritesThreshold,
		EventListener: &pebble.EventListener{
			WriteStallBegin: stalls.begin,
			WriteStallEnd:   stalls.end,
		},
	}

	if options.MemTableBytes == 0 {
		pebbleOptions.MemTableSize = DefaultMemTableBytes
	}

	if options.Cache != nil {
		pebbleOptions.Cache = options.Cache.inner
	}

	if options.tune != nil {
		options.tune(pebbleOptions)
	}

	db, err := pebble.Open(directory, pebbleOptions)
	if err != nil {
		return nil, fmt.Errorf("index store %s: %w", directory, err)
	}

	return &store{db: db, stalls: stalls, maxRangePostings: rangeCap(options)}, nil
}

// close flushes what is in memory and closes the store. Without the flush,
// a clean unload would lose the unflushed tail the same way a crash does,
// and the next open would replay it for nothing.
func (store *store) close() error {
	if err := store.db.Flush(); err != nil {
		return err
	}

	return store.db.Close()
}

// apply commits one batch to the memtable. NoSync is the whole point: our
// WAL already paid the fsync for these rows.
func (store *store) apply(batch *pebble.Batch) error {
	return store.db.Apply(batch, pebble.NoSync)
}

// StoreMetrics is what one namespace's store reports about the work behind
// the tap. It exists so a slow append can be attributed: a stall count
// above zero says the appender waited on the store's own flushes and
// compactions rather than on the encoding of its postings, and the level
// zero counts say whether compaction is keeping up with the flushes.
type StoreMetrics struct {
	// WriteStalls is how many times a writer was held back because the
	// memtables or level zero were too full to accept more, and
	// WriteStallDuration is how long those waits added up to. Both are
	// since the store opened. Pebble reports a stall only through its
	// event listener, so the store counts them itself.
	WriteStalls        int64
	WriteStallDuration time.Duration
	WriteStallReason   string

	// MemTableCount is how many memtables are live (the mutable one plus
	// any queued for flush) and MemTableBytes what they hold.
	MemTableCount int64
	MemTableBytes uint64

	// Level0Files and Level0Sublevels are the backlog compaction has to
	// work through; a lookup reads every sublevel that may hold its key.
	Level0Files     int64
	Level0Sublevels int32

	// Flushes and FlushedBytes count memtables written out; Compactions
	// and CompactedBytes count the rewriting that follows, and
	// CompactionDuration is how much wall time those compactions took
	// (summed across workers, so it may exceed the run). CompactedBytes
	// over FlushedBytes is the write amplification the appender's own
	// cores are paying for.
	Flushes            int64
	FlushedBytes       uint64
	Compactions        int64
	CompactedBytes     uint64
	CompactionDuration time.Duration

	// DiskBytes is what the store occupies on disk.
	DiskBytes uint64
}

// stallCounter accumulates the write stalls Pebble reports through its
// event listener, which is the only place it reports them: Metrics has no
// stall counter. A stall is rare by construction, so the mutex on the
// event path costs nothing, and the counters answer the one question a
// slow append raises — did the appender wait on the store?
type stallCounter struct {
	mutex    sync.Mutex
	count    int64
	total    time.Duration
	reason   string
	begunAt  time.Time
	stalling bool
}

func (counter *stallCounter) begin(info pebble.WriteStallBeginInfo) {
	counter.mutex.Lock()
	defer counter.mutex.Unlock()

	counter.count++
	counter.reason = info.Reason
	counter.begunAt = time.Now()
	counter.stalling = true
}

func (counter *stallCounter) end() {
	counter.mutex.Lock()
	defer counter.mutex.Unlock()

	if !counter.stalling {
		return
	}

	counter.total += time.Since(counter.begunAt)
	counter.stalling = false
}

func (counter *stallCounter) read() (count int64, total time.Duration, reason string) {
	counter.mutex.Lock()
	defer counter.mutex.Unlock()

	return counter.count, counter.total, counter.reason
}

// metrics reads the store's counters. Pebble builds the answer by walking
// its levels, so this is for a report or a heartbeat, not for the append
// path.
func (store *store) metrics() StoreMetrics {
	reported := store.db.Metrics()
	stalls, stalled, reason := store.stalls.read()
	metrics := StoreMetrics{
		WriteStalls:        stalls,
		WriteStallDuration: stalled,
		WriteStallReason:   reason,
		MemTableCount:      reported.MemTable.Count,
		MemTableBytes:      reported.MemTable.Size,
		Level0Files:        reported.Levels[0].TablesCount,
		Level0Sublevels:    reported.Levels[0].Sublevels,
		Flushes:            reported.Flush.Count,
		Compactions:        reported.Compact.Count,
		CompactionDuration: reported.Compact.Duration,
		DiskBytes:          reported.DiskSpaceUsage(),
	}

	for level := range reported.Levels {
		metrics.FlushedBytes += reported.Levels[level].TableBytesFlushed
		metrics.CompactedBytes += reported.Levels[level].TableBytesCompacted
	}

	return metrics
}

// mark answers the position indexName is built through, or -1 when the
// store has never flushed a marker for it.
func (store *store) mark(indexName string) (int64, error) {
	value, closer, err := store.db.Get(markerKey(indexName))
	if errors.Is(err, pebble.ErrNotFound) {
		return -1, nil
	}

	if err != nil {
		return 0, err
	}

	defer closer.Close()
	return int64(binary.BigEndian.Uint64(value)), nil
}

// setMark records the position indexName is built through, in the batch
// that carries the postings up to it.
func setMark(batch *pebble.Batch, indexName string, position int64) error {
	return batch.Set(markerKey(indexName), binary.BigEndian.AppendUint64(nil, uint64(position)), nil)
}

// definitions answers every index definition the store was built with,
// keyed by name, as the JSON it was declared with.
func (store *store) definitions() (map[string][]byte, error) {
	iterator, err := store.db.NewIter(&pebble.IterOptions{LowerBound: definitionPrefix, UpperBound: upperBound(definitionPrefix)})
	if err != nil {
		return nil, err
	}

	stored := map[string][]byte{}
	for valid := iterator.First(); valid; valid = iterator.Next() {
		name := string(iterator.Key()[len(definitionPrefix):])
		stored[name] = append([]byte(nil), iterator.Value()...)
	}

	if err := iterator.Close(); err != nil {
		return nil, err
	}

	return stored, nil
}

// rangeCap resolves Options.MaxRangePostings.
func rangeCap(options Options) int {
	if options.MaxRangePostings > 0 {
		return options.MaxRangePostings
	}

	return DefaultMaxRangePostings
}

// positionsPage answers at most limit positions of the posting keys in
// [lower, upper) whose position is greater than after (every one when
// after is nil), in key order — which for the keys of ONE value is
// position order. It pages INSIDE the iterator: an exact seek to the key
// past after, then at most limit keys, so a lookup that pages through a
// posting list of any length holds one page at a time (PERF-5). A limit
// of zero or less answers nothing.
func (store *store) positionsPage(lower, upper []byte, after *int64, limit int) ([]int64, error) {
	if limit <= 0 {
		return nil, nil
	}

	iterator, err := store.db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return nil, err
	}

	var valid bool
	if after != nil {
		// The keys of one value are that value's bytes plus the position,
		// so the first key past after is exactly this one.
		valid = iterator.SeekGE(appendPosition(append([]byte(nil), lower...), *after+1))
	} else {
		valid = iterator.First()
	}

	// Sized to what is there, not to limit: a caller naming an enormous
	// limit (the routes pass through a clamped-or-unbounded int64) must
	// cost an enormous page only if the list is that long.
	found := make([]int64, 0, min(limit, 256))
	for ; valid && len(found) < limit; valid = iterator.Next() {
		found = append(found, positionOf(iterator.Key()))
	}

	if err := iterator.Close(); err != nil {
		return nil, err
	}

	return found, nil
}

// positionsCapped answers every posting key in [lower, upper), in key
// order, unless there are more than cap of them — then ErrRangeTooWide,
// having held at most cap+1 positions.
func (store *store) positionsCapped(lower, upper []byte, cap int) ([]int64, error) {
	iterator, err := store.db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return nil, err
	}

	var found []int64
	for valid := iterator.First(); valid; valid = iterator.Next() {
		if len(found) == cap {
			_ = iterator.Close()
			return nil, ErrRangeTooWide
		}

		found = append(found, positionOf(iterator.Key()))
	}

	if err := iterator.Close(); err != nil {
		return nil, err
	}

	return found, nil
}

// positions answers the position of every posting key in [lower, upper),
// in key order.
func (store *store) positions(lower, upper []byte) ([]int64, error) {
	iterator, err := store.db.NewIter(&pebble.IterOptions{LowerBound: lower, UpperBound: upper})
	if err != nil {
		return nil, err
	}

	var found []int64
	for valid := iterator.First(); valid; valid = iterator.Next() {
		found = append(found, positionOf(iterator.Key()))
	}

	if err := iterator.Close(); err != nil {
		return nil, err
	}

	return found, nil
}

// deletePositionsFrom removes every posting of one index at or above fork.
// Postings are keyed by value first, so this walks the index rather than
// deleting a range, and it is exact: nothing below the fork moves.
func (store *store) deletePositionsFrom(batch *pebble.Batch, indexName string, fork int64) error {
	prefix := indexPrefix(indexName)
	iterator, err := store.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: upperBound(prefix)})
	if err != nil {
		return err
	}

	for valid := iterator.First(); valid; valid = iterator.Next() {
		if positionOf(iterator.Key()) < fork {
			continue
		}

		if err := batch.Delete(iterator.Key(), nil); err != nil {
			iterator.Close()
			return err
		}
	}

	return iterator.Close()
}

// QueueLimit bounds the rows every namespace's apply queue on a member may
// hold, added together. A per-namespace bound is not a bound on the
// member: thousands of namespaces each a few batches behind is a member
// far behind. An append on any namespace waits while the member is over
// this limit, which is the throttle on the WAL append path: the tap runs
// inside the append, so a producer that outruns the workers is slowed to
// their rate rather than allowed to pile up work.
//
// The unit is rows because a queued batch holds only references to
// records the memtable already retains; what the queue holds is deferred
// work and time to visibility, and rows are what the engine counts.
type QueueLimit struct {
	mutex sync.Mutex
	cond  *sync.Cond
	held  int
	max   int
}

// NewQueueLimit answers a limit shared by every store that is opened with
// it in Options.
func NewQueueLimit(maxRows int) *QueueLimit {
	limit := &QueueLimit{max: maxRows}
	limit.cond = sync.NewCond(&limit.mutex)
	return limit
}

// acquire waits until rows fit under the limit and holds them. A batch
// larger than the whole limit is admitted alone, so it cannot wait
// forever.
func (limit *QueueLimit) acquire(rows int) {
	limit.mutex.Lock()
	defer limit.mutex.Unlock()

	for limit.held > 0 && limit.held+rows > limit.max {
		limit.cond.Wait()
	}

	limit.held += rows
}

// release gives rows back once they are applied.
func (limit *QueueLimit) release(rows int) {
	limit.mutex.Lock()
	defer limit.mutex.Unlock()

	limit.held -= rows
	limit.cond.Broadcast()
}

// Held answers how many rows the member's apply queues hold right now.
func (limit *QueueLimit) Held() int {
	limit.mutex.Lock()
	defer limit.mutex.Unlock()

	return limit.held
}
