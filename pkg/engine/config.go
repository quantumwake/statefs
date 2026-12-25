package engine

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/quantumwake/statefs/pkg/compaction"
)

// Config holds all configuration for the storage engine.
type Config struct {
	// LocalPath is the root directory for local block storage.
	LocalPath string

	// ManifestPath is the path to the SQLite manifest database.
	ManifestPath string

	// PendingTierDeletesPath is the file that records S3 deletes that
	// failed, so a loop retries them once the tier answers (RFC-0029 C3
	// step 8). Empty turns the feature off: a failed tier delete is logged
	// and forgotten, as before. It must lie OUTSIDE LocalPath: a namespace
	// may be named ".pending-tier-deletes", and deleting it removes its
	// directory under LocalPath, file and all. Validate
	// refuses a path inside LocalPath. The member sets it to
	// <data>/pending-tier-deletes, beside LocalPath (<data>/blocks).
	PendingTierDeletesPath string

	// FlushThreshold is the minimum number of buffered rows before a time-triggered
	// (SegmentMaxAge) rotation will bother to seal an active segment. It stops a
	// near-idle namespace from sealing 1-row Parquet blocks on every age tick. The
	// row-count seal threshold is MaxRowsPerFile; byte/memory thresholds are
	// SegmentMaxBytes/MemtableMaxBytes. Only consulted when WALEnabled. A full
	// write budget overrides it (WriteBudgetBytes).
	FlushThreshold int

	// MaxRowsPerFile is the hard cap on rows per parquet file. With WALEnabled it
	// is also the row-count rotation threshold for the active segment: at this
	// many rows the segment freezes, a new WAL segment is created (its header
	// fsynced, on the append path), and the frozen segment seals to one block.
	// Fewer rotations mean more ingest; more rows per block mean a larger
	// unsealed tail per busy namespace and a wider WAL replay after a crash.
	// See DefaultConfig for the measured trade.
	MaxRowsPerFile int

	// --- Active-segment WAL (RFC-0001). All ignored unless WALEnabled. ---

	// WALEnabled turns on the active-segment WAL: Append accumulates rows in a
	// durable per-namespace WAL + in-memory memtable and seals them into one
	// Parquet block per rotation, instead of writing one block per Append call.
	// Default false ⇒ identical behavior to the one-block-per-append path.
	WALEnabled bool

	// WALSync selects the durability policy for the WAL: "always" (fsync before
	// Append returns; default), "interval" (fsync every WALSyncInterval),
	// "rotate" (ride the OS page cache within a segment, fsync ONCE when the
	// segment rotates — loss window bounded to the active segment), or
	// "off" (rely on the OS; fastest, weakest). Empty ⇒ "always".
	WALSync string

	// WALSyncInterval is the fsync cadence when WALSync=="interval".
	WALSyncInterval time.Duration

	// WALRetainUnacked, when true, retains sealed WAL files even BEFORE any
	// replication floor exists — the replicated-primary posture: a namespace
	// born moments ago must keep its history until the first replica
	// registers and acks, or a late subscriber is forced to bootstrap.
	// Off by default (single-node engines delete sealed WAL promptly).
	WALRetainUnacked bool

	// SegmentMaxBytes rotates the active segment once its WAL payload reaches this
	// many bytes, independent of row count. Zero disables byte-based rotation.
	SegmentMaxBytes int64

	// SegmentMaxAge rotates the active segment this long after it was opened, so a
	// low-traffic namespace still seals (bounding the unsealed tail and recovery
	// time). Combined with FlushThreshold to avoid tiny age-triggered blocks.
	// Zero disables age-based rotation.
	SegmentMaxAge time.Duration

	// MemtableMaxBytes rotates early if the in-memory memtable's estimated size
	// exceeds this many bytes, guarding against OOM from large cells before the
	// row cap is reached. Zero disables the memory guard.
	MemtableMaxBytes int64

	// MaxPendingSegments caps how many frozen (SEALING) segments may await the
	// background sealer per namespace. At the cap, a rotating Append blocks until the
	// sealer drains one (backpressure) — bounding unsealed memory and recovery time
	// without ever sealing under the write lock. Zero ⇒ defaultMaxPendingSegments.
	MaxPendingSegments int

	// SealWorkers selects the background seal scheduler (see sealer.go):
	//   <= 1 (default): a single serial sealer goroutine.
	//   >  1:           a pool of N workers that seal DIFFERENT namespaces
	//                   concurrently (FIFO preserved per namespace).
	// The pool is an opt-in alternative; benchmarks show no gain over serial
	// because the high-concurrency ceiling is the WAL write path to the local
	// filesystem, not sealer CPU (docs/evals/throughput-attribution-2026-06-27.md,
	// which also cleared the manifest). Leave at the default unless profiling
	// shows parquet encoding dominates.
	SealWorkers int

	// AppendQueueDepth reserves the per-namespace writer-goroutine channel buffer
	// (group-commit depth) for a future channel/actor write path. Unused in the
	// current per-namespace-lock write path.
	AppendQueueDepth int

	// MemtableMode selects how the unsealed tail is held in memory (RFC §6.13):
	//   "memory"    — keep every unsealed row resident (default; fastest reads).
	//   "wal-floor" — bound resident bytes by InMemTailMaxBytes; spill the coldest
	//                 frozen segments to WAL-backed pread reads (swap-free memory
	//                 ceiling for k8s, which has no swap). Empty ⇒ "memory".
	MemtableMode string

	// InMemTailMaxBytes is the resident-memory floor for the unsealed tail when
	// MemtableMode=="wal-floor": once Σ(resident pending+active) memtable bytes
	// exceed it, the coldest frozen segments are evicted to pread. Zero ⇒ no floor.
	InMemTailMaxBytes int64

	// InMemTailMaxRows is an optional row-count companion to InMemTailMaxBytes:
	// evict once Σ resident unsealed rows exceed it (whichever floor trips first).
	// Zero ⇒ only the byte floor applies (bytes is the primary memory bound).
	InMemTailMaxRows int64

	// WALIndexStride is the sparse offset-index density for WAL-backed reads: one
	// row→byte checkpoint per this many records. Zero ⇒ a package default (1024).
	// Denser = faster seeks, more memory; sparser = less memory, longer scans.
	WALIndexStride int

	// MaterializeIncludeTail controls whether MaterializeLocal includes the
	// unsealed active tail as a temporary Parquet snapshot (R3) so an external
	// query engine (DuckDB) sees the freshest rows. Default true when WALEnabled;
	// set false for bounded-staleness queries that prefer minimal per-query work.
	MaterializeIncludeTail bool

	// MemCacheEnabled turns on the in-memory block LRU (a small hot tier in front
	// of the disk cache). Default off: the disk cache is the primary cache and
	// holding whole blocks in RAM is an OOM risk for large states.
	MemCacheEnabled bool

	// MemCacheMaxSize is the maximum number of blocks in the in-memory LRU cache.
	// Only used when MemCacheEnabled is true.
	MemCacheMaxSize int

	// MemCacheTTL is how long in-memory cached blocks live before expiration.
	// Only used when MemCacheEnabled is true.
	MemCacheTTL time.Duration

	// DiskCacheDisabled turns OFF the local-disk read-through cache for S3-tier
	// blocks (see pkg/diskcache). The cache is ON by default (zero value) so a
	// config that does not set this field gets it; only takes effect once an S3
	// tier is configured via WithS3. When disabled, S3 blocks are read directly
	// and query materialization stages them to a per-request temp dir.
	DiskCacheDisabled bool

	// DiskCacheMinFreeBytes is the absolute free-space floor (bytes) on the local
	// filesystem; cached S3 blocks are evicted LRU-first while free space is below
	// it. Zero disables the absolute floor (see DiskCacheMinFreePercent).
	DiskCacheMinFreeBytes uint64

	// DiskCacheMinFreePercent is the free-space floor as a percent of the local
	// filesystem's total size. The effective watermark is the larger of the two
	// floors.
	DiskCacheMinFreePercent float64

	// DiskCacheFetchTimeout caps a single detached S3->disk block fetch. The
	// fetch runs under its own background context (not the requesting query's),
	// so a client/gateway timeout can't abort it — this bounds how long it may
	// run instead. Falls back to 10m when unset.
	DiskCacheFetchTimeout time.Duration

	// MaterializePrefetchConcurrency bounds how many S3-tier blocks
	// MaterializeLocal fetches to local disk in parallel. Materialize stages every
	// block a query needs; running the S3->disk fetches concurrently overlaps their
	// latency instead of paying the sum (a seek-based query engine like DuckDB reads
	// the staged files in parallel regardless). Falls back to 8 when unset (<= 0).
	MaterializePrefetchConcurrency int

	// IndexCacheBytes is the block cache shared by every namespace's index
	// store (pkg/index); 0 gives each store a small cache of its own.
	IndexCacheBytes int64
	// IndexMemTableBytes is the steady-state memtable size of one
	// namespace's index store, grown into from 256 KB as the namespace
	// writes; 0 takes index.DefaultMemTableBytes (8 MiB).
	IndexMemTableBytes int
	// IndexMaxQueuedRows bounds the rows one namespace's index apply queue
	// may hold before an append on it waits; 0 takes
	// index.DefaultMaxQueuedRows (16,384).
	IndexMaxQueuedRows int
	// IndexMaxHeldRows bounds the rows every namespace's index apply queue
	// on this engine may hold, added together; an append on any namespace
	// waits while the engine is over it. This is the throttle on the WAL
	// append path when producers outrun the index workers. 0 disables the
	// shared bound.
	IndexMaxHeldRows int

	// IndexMaxRangePostings caps how many positions one index Range may
	// materialize before it is refused as too wide (index.ErrRangeTooWide;
	// the member answers 400, code range_too_wide). Its bytes (8 per
	// position) are charged against the block-load budget BEFORE the range
	// runs, so a burst of wide ranges is refused the way a burst of block
	// loads is (PERF-5). Zero takes index.DefaultMaxRangePostings (1M).
	IndexMaxRangePostings int

	// IndexIdleClose is how long a namespace's index store may go unused —
	// no append, no lookup/range/search — before the background janitor
	// closes it (RFC-0018 §12), freeing its Pebble memtable, goroutines
	// and file descriptors: the whole per-namespace cost measured
	// 2026-09-20, about 262 KiB heap, 23 goroutines and 8 fds for one
	// hash index, held for the member's whole life without this. A later
	// append or read reopens the store exactly as the first touch after a
	// restart does: it replays from its mark and catches up, at a cost of
	// about 30-45 ms on that first touch (RFC-0018 §12.2.1). 0 takes DefaultIndexIdleClose (10m); a NEGATIVE value disables
	// the janitor (never close, today's behaviour) — unlike this Config's
	// other "0 ⇒ default/disabled" knobs, zero here means "unset", not
	// "disabled", matching node.Config.FeedIdleEvict's own convention,
	// which is why Validate does not reject a negative value here.
	IndexIdleClose time.Duration

	// IndexOpenConcurrency bounds how many namespaces' index stores may be
	// OPENING at once (a Pebble open plus a replay from each index's mark).
	// Opens used to serialise on one engine-wide mutex, held across the
	// whole open, on the append path: 199 concurrent first-touch appends
	// measured a 9.9 s wall and a 4 s median (PERF-4, code review
	// 2026-09-21), and IndexIdleClose makes reopening routine. Now opens of
	// DIFFERENT namespaces run in parallel up to this many, and a first
	// touch that finds every slot taken is REFUSED with ErrIndexOpenBusy —
	// the member answers 503 + Retry-After — never queued (the 2026-09-18
	// rule). Zero means DefaultIndexOpenConcurrency.
	IndexOpenConcurrency int

	// IndexSyncBuildRows is the largest backlog an index open replays
	// before it returns (under the namespace write lock, when a declaration
	// changes). A larger backlog — an index declared over a namespace that
	// already holds many rows — is built in the background, in throttled
	// steps, while appends go on; the index reports "building" and refuses
	// reads until it reaches the head. Zero takes
	// index.DefaultSyncBuildRows (16,384); a negative value builds every
	// backlog in the background.
	IndexSyncBuildRows int

	// IndexBuildConcurrency bounds how many background index builds run
	// at once on this engine. A build over the limit waits for a slot
	// holding no rows. Zero takes DefaultIndexBuildConcurrency.
	IndexBuildConcurrency int

	// IndexBuildRowsPerSecond is the pace every background build on this
	// engine shares, so a build cannot take the disk and CPU the append
	// path needs. Zero takes DefaultIndexBuildRowsPerSecond; a negative
	// value removes the pace.
	IndexBuildRowsPerSecond int

	// Compaction controls compaction behavior.
	Compaction compaction.Config

	// BlockLoadBudgetBytes bounds the bytes of block data allowed to be
	// resident in memory at once, summed across every in-flight
	// readBlockData load on this engine (2026-09-18 OOM incident: an
	// unbounded client read loaded a namespace's entire 117 MB sealed
	// block per request). 0 (default) DISABLES the budget — today's
	// unbounded behavior, exactly. A load whose own size exceeds the
	// budget answers ErrBlockExceedsBudget (can never succeed here); a
	// load that would fit but finds the budget already spent by other
	// in-flight loads answers ErrOverMemoryBudget (transient — refused,
	// never queued). Applies only to the engine's
	// own readBlockData (the client-driven read/schema/bootstrap paths);
	// the compactor has its own unbudgeted reader (pkg/compaction) since a
	// refused compaction would just retry forever and it is a background
	// job the member itself controls, not a client.
	BlockLoadBudgetBytes int64

	// WriteBudgetBytes bounds the total UNSEALED bytes this engine may hold
	// across every namespace's active + pending segments at once (RFC-0022
	// D-M8, security ledger SR-25: perfectly legal large-row appends could
	// otherwise grow the unsealed tail without bound and drive a member out
	// of memory). An append that would take the running total over the
	// budget is refused with ErrOverWriteBudget BEFORE anything is written
	// to the WAL. 0 (default) DISABLES the budget — today's unbounded
	// behavior, exactly, matching BlockLoadBudgetBytes' own "0 disables"
	// convention at this (library) layer; a member's env wiring instead
	// treats an operator-set 0 as "use the computed default", the way it
	// already does for APPEND_MAX_BYTES (see node/cmd/statefs-member/main.go)
	// — this field's zero value must stay meaningful as "disabled" for any
	// other embedder that never sets it. See write_budget.go.
	//
	// Under pressure (3/4 of the budget is held, or an append was refused)
	// the engine seals small segments early, the largest first, until 1/2 is
	// held, so quiet namespaces cannot keep the budget. FlushThreshold does
	// not hold a segment back then, and after a refusal SegmentMaxAge does
	// not either. See budget_relief.go.
	WriteBudgetBytes int64

	// BlockLoadIdentityShareBytes is the most of the block-load budget one
	// identity may hold in live-tail batches at once. 0 means one eighth of
	// BlockLoadBudgetBytes. Block loads and index ranges do not count
	// against it. The first charge is still admitted when the identity holds
	// nothing, so one oversized row can move. The next charge waits.
	BlockLoadIdentityShareBytes int64

	// BlockLoadTenantShareBytes is the same bound for one tenant. 0 means
	// one quarter of BlockLoadBudgetBytes.
	BlockLoadTenantShareBytes int64

	// WriteIdentityShareBytes is the most unsealed bytes one identity may
	// hold. 0 means one half of WriteBudgetBytes at this layer. The member
	// sets two segment maxima plus one append, clamped to the write budget,
	// so a writer can fill the next segment while the previous one is still
	// sealing. A recovered tail and a replica apply are not in this share.
	WriteIdentityShareBytes int64

	// WriteTenantShareBytes is the same bound for one tenant. 0 means one
	// half of WriteBudgetBytes. The bound applies while another tenant
	// holds unsealed bytes. One tenant alone may use the whole write
	// budget. A recovered tail and a replica apply count on the member
	// total only. They have no live ticket to charge.
	WriteTenantShareBytes int64

	// SealRowGroupBytes is the byte target streamSealBlock (wal_view.go,
	// RFC-0022 D-M7) flushes a Parquet row group at while sealing a frozen
	// segment, in addition to the streaming writer's own row-count trigger.
	// 0 (default) takes defaultSealRowGroupBytes (8 MiB) — unlike
	// BlockLoadBudgetBytes/WriteBudgetBytes, there is no "unbounded" setting
	// to fall back to: sealing a whole segment as one row group is exactly
	// the defect this knob fixes.
	SealRowGroupBytes int64
}

// DefaultIndexIdleClose is Config.IndexIdleClose's default: how long an
// index store may go unused before the janitor closes it. Ten minutes is
// far past any single request or heartbeat interval, so only a namespace
// nobody has queried or appended to in a while pays anything (RFC-0018
// §12).
const DefaultIndexIdleClose = 10 * time.Minute

// DefaultConfig returns the defaults for a single-node engine on local disk.
// Each value says what it governs and why it is what it is; the field
// comments on Config say what each setting means.
func DefaultConfig() Config {
	return Config{
		// Where blocks and per-namespace state live, and the SQLite table
		// of contents. Relative paths suit the CLI and tests; a member sets
		// both from its volume.
		LocalPath:    "./data/blocks",
		ManifestPath: "./data/statefs.db",

		// An age-triggered rotation seals only when at least this many rows
		// are buffered, so a near-idle namespace does not seal one-row
		// blocks every SegmentMaxAge tick.
		FlushThreshold: 1000,

		// Rotation every 50,000 rows. Each rotation creates a WAL segment,
		// fsyncs its header on the append path, and seals a block; at
		// 10,000 the rotation cost held single-writer ingest to 347k
		// rows/s against 600k at 50,000 (2M rows, 64-dim vectors, no
		// fsync, 2026-09-13; the 2026-06-27 attribution measured the same
		// lever at eight namespaces). The price is a five times larger
		// unsealed tail per busy namespace and a five times wider WAL
		// replay window after a crash; an idle namespace never fills a
		// block and pays nothing.
		MaxRowsPerFile: 50_000,

		// The in-memory block cache is off unless MemCacheEnabled is set;
		// these two only shape it when it is on: at most 100 whole blocks,
		// each dropped five minutes after it was cached.
		MemCacheMaxSize: 100,
		MemCacheTTL:     5 * time.Minute,

		// DiskCacheDisabled stays false (the S3 read-through cache is on
		// once an S3 tier is configured), and the free-space watermark
		// falls back to ten percent in diskcache.New when neither floor is
		// set, so neither is named here.

		// Up to eight S3 blocks are staged to local disk concurrently by a
		// materialization, so their latencies overlap rather than add.
		MaterializePrefetchConcurrency: defaultMaterializePrefetchConcurrency,

		// Indexes (pkg/index): one 64 MiB block cache shared by every
		// namespace's index store, and at most 262,144 rows queued for the
		// index workers across the whole engine before an append waits.
		// The per-namespace store memtable and queue bound take the
		// package defaults (8 MiB, 16,384 rows) when left at zero.
		IndexCacheBytes:  64 << 20,
		IndexMaxHeldRows: 262_144,

		// Compaction merges small blocks into files of up to 500,000 rows
		// once at least five are eligible, and runs only when Interval is
		// set (the library default is manual; a member sets it). See
		// compaction.DefaultConfig.
		Compaction: compaction.DefaultConfig(),

		// The active-segment WAL (RFC-0001). Off by default so the library
		// behaves as one block per Append; a member turns it on. Every
		// setting below applies only when WALEnabled is true.
		WALEnabled: false,

		// Durability: fsync before every Append returns. The safest
		// setting and the slowest (about 19k rows/s at 100-row batches,
		// 84k at 1,000-row batches on a laptop); a member typically runs
		// "interval". WALSyncInterval is left zero and only read under
		// "interval".
		WALSync: "always",

		// A segment also rotates at 64 MiB of WAL payload, whatever its row
		// count, so wide rows cannot grow one block without bound.
		SegmentMaxBytes: 64 << 20,

		// A segment rotates thirty seconds after it opened, so a quiet
		// namespace still seals and its unsealed tail and replay stay
		// short; FlushThreshold above keeps that from making tiny blocks.
		SegmentMaxAge: 30 * time.Second,

		// The memtable behind a segment may reach 128 MiB before the
		// segment rotates early, a guard against wide cells filling memory
		// before the row cap is reached.
		MemtableMaxBytes: 128 << 20,

		// At most four frozen segments may wait for the background sealer
		// per namespace; a rotating Append then blocks until one drains,
		// which bounds unsealed memory without sealing under the write
		// lock.
		MaxPendingSegments: defaultMaxPendingSegments,

		// Every unsealed row stays resident. "wal-floor" instead evicts the
		// coldest frozen segments to WAL-backed reads once the resident
		// tail passes InMemTailMaxBytes; that floor is 64 MiB here but is
		// only enforced under "wal-floor".
		MemtableMode:      "memory",
		InMemTailMaxBytes: 64 << 20,

		// One row-to-byte checkpoint per 1,024 records in the sparse WAL
		// index that WAL-backed reads seek by.
		WALIndexStride: 1024,

		// A materialization includes the unsealed tail as a temporary
		// snapshot, so an external engine sees the freshest rows.
		MaterializeIncludeTail: true,
	}
}

// Validate reports every invalid or contradictory setting (joined into one error),
// or nil if the config is usable. NewEngine calls it so a misconfiguration fails
// fast at startup instead of being silently coerced to a default. For the knobs
// documented as "0 ⇒ default/disabled", zero is accepted and only a negative value
// is rejected.
func (c Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.LocalPath == "" {
		add("LocalPath must be set")
	}
	if c.ManifestPath == "" {
		add("ManifestPath must be set")
	}
	if c.PendingTierDeletesPath != "" && c.LocalPath != "" {
		if err := outsideDir(c.PendingTierDeletesPath, c.LocalPath); err != nil {
			add("PendingTierDeletesPath %v", err)
		}
	}

	switch c.WALSync {
	case "", "always", "interval", "rotate", "off":
	default:
		add("WALSync %q is invalid (want one of: always, interval, rotate, off)", c.WALSync)
	}
	switch c.MemtableMode {
	case "", "memory", "wal-floor":
	default:
		add("MemtableMode %q is invalid (want one of: memory, wal-floor)", c.MemtableMode)
	}
	if c.MemtableMode == "wal-floor" && !c.WALEnabled {
		add(`MemtableMode "wal-floor" requires WALEnabled (it bounds the WAL-backed tail)`)
	}

	// "0 ⇒ default/disabled" knobs: reject only negative values.
	negInt := []struct {
		name string
		v    int
	}{
		{"FlushThreshold", c.FlushThreshold},
		{"MaxRowsPerFile", c.MaxRowsPerFile},
		{"MaxPendingSegments", c.MaxPendingSegments},
		{"SealWorkers", c.SealWorkers},
		{"AppendQueueDepth", c.AppendQueueDepth},
		{"WALIndexStride", c.WALIndexStride},
		{"MaterializePrefetchConcurrency", c.MaterializePrefetchConcurrency},
		{"MemCacheMaxSize", c.MemCacheMaxSize},
	}
	for _, f := range negInt {
		if f.v < 0 {
			add("%s must be >= 0, got %d", f.name, f.v)
		}
	}
	negI64 := []struct {
		name string
		v    int64
	}{
		{"SegmentMaxBytes", c.SegmentMaxBytes},
		{"MemtableMaxBytes", c.MemtableMaxBytes},
		{"InMemTailMaxBytes", c.InMemTailMaxBytes},
		{"InMemTailMaxRows", c.InMemTailMaxRows},
		{"BlockLoadBudgetBytes", c.BlockLoadBudgetBytes},
		{"BlockLoadIdentityShareBytes", c.BlockLoadIdentityShareBytes},
		{"BlockLoadTenantShareBytes", c.BlockLoadTenantShareBytes},
		{"WriteBudgetBytes", c.WriteBudgetBytes},
		{"WriteIdentityShareBytes", c.WriteIdentityShareBytes},
		{"WriteTenantShareBytes", c.WriteTenantShareBytes},
		{"SealRowGroupBytes", c.SealRowGroupBytes},
	}
	for _, f := range negI64 {
		if f.v < 0 {
			add("%s must be >= 0, got %d", f.name, f.v)
		}
	}
	negDur := []struct {
		name string
		v    time.Duration
	}{
		{"WALSyncInterval", c.WALSyncInterval},
		{"SegmentMaxAge", c.SegmentMaxAge},
		{"MemCacheTTL", c.MemCacheTTL},
		{"DiskCacheFetchTimeout", c.DiskCacheFetchTimeout},
	}
	for _, f := range negDur {
		if f.v < 0 {
			add("%s must be >= 0, got %s", f.name, f.v)
		}
	}

	if c.DiskCacheMinFreePercent < 0 || c.DiskCacheMinFreePercent > 100 {
		add("DiskCacheMinFreePercent must be in [0,100], got %v", c.DiskCacheMinFreePercent)
	}

	return errors.Join(errs...)
}

// DefaultIndexOpenConcurrency: eight index stores opening at once. An open
// is disk-bound (Pebble open + replay), so a small multiple of the disks
// in play; a bigger member sets IndexOpenConcurrency.
const DefaultIndexOpenConcurrency = 8

// DefaultIndexBuildConcurrency: two background index builds at once. A
// build holds one step of rows (index build.go) at a time, so this bounds
// the memory builds take together.
const DefaultIndexBuildConcurrency = 2

// DefaultIndexBuildRowsPerSecond: the pace background builds share. It is
// well under what one namespace appends at (the index benchmark), so a
// build leaves the append path most of the disk.
const DefaultIndexBuildRowsPerSecond = 50000

// outsideDir refuses a file path that is the directory or inside it. It
// compares absolute, cleaned paths; it does not resolve symlinks, so a link
// that leads into the directory is not caught.
func outsideDir(file, dir string) error {
	absFile, err := filepath.Abs(file)
	if err != nil {
		return err
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}

	rel, err := filepath.Rel(absDir, absFile)
	if err != nil {
		return nil // different roots: certainly outside
	}

	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil
	}

	return fmt.Errorf("%q must be outside LocalPath %q (a namespace delete would remove it)", file, dir)
}
