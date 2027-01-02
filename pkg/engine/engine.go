// Package engine implements the statefs storage engine: an append-only,
// namespace-partitioned record log persisted as immutable Parquet blocks across
// local and S3 tiers, with an optional active-segment WAL (RFC-0001) for
// durable batched ingest, background sealing, replication feeds, and query
// materialization.
//
// engine.go holds the Engine type plus construction/option wiring and shutdown.
// Each operational concern lives in its own file: append.go (write path),
// read.go (read path + block resolution), materialize.go, snapshot.go,
// namespace.go, compact.go, the WAL internals (wal_engine.go, wal_view.go,
// segment.go, sealer.go), replication (replica_*.go), and metrics.go.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	"github.com/quantumwake/statefs/pkg/cache"
	"github.com/quantumwake/statefs/pkg/compaction"
	"github.com/quantumwake/statefs/pkg/diskcache"
	"github.com/quantumwake/statefs/pkg/engine/metrics"
	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/manifest"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
	"golang.org/x/sync/singleflight"
)

// Engine is the main statefs storage engine.
// It coordinates writing records to local parquet files, reading across tiers,
// and triggering compaction.
type Engine struct {
	// closeMu is the LIFECYCLE GATE (defense in depth below the node's
	// door and the member's HTTP surface): every public data-plane call
	// holds it as a reader for its whole duration; Close takes the write
	// side, so it WAITS for in-flight operations and everything arriving
	// after answers ErrClosed. See enter()/Close for the ordered workflow.
	closeMu sync.RWMutex
	closed  bool

	// frozen holds the namespaces a transfer froze (SealTail with freeze).
	// Appends refuse them under the namespace lock. In memory only; see
	// SealTail for why that is enough.
	frozen sync.Map

	// importing holds the namespaces an import copies into (MarkImporting).
	// Compaction skips them, like the frozen ones.
	importing sync.Map

	manifest types.Manifest
	local    types.TierStorage
	s3       types.TierStorage // nil if not configured
	// snapshotTier is the destination for Snapshot copies. It is a separate tier
	// (typically the same bucket with an empty/own prefix) so published snapshots
	// land in their own top-level directory, NOT nested under the block tier's
	// prefix (e.g. "statefs/"). Falls back to s3 when unset.
	snapshotTier types.TierStorage
	writer       *parquet.Writer
	reader       *parquet.Reader
	// cache is the optional in-memory block LRU (nil unless MemCacheEnabled).
	cache *cache.LRU
	// diskCache uses local disk as a read-through cache for S3-tier blocks (nil
	// unless an S3 tier is configured and the disk cache is not disabled).
	diskCache *diskcache.DiskCache
	// inflight collapses concurrent S3->disk fetches of the same block (keyed by
	// block.ID) into a single download.
	inflight  singleflight.Group
	compactor *compaction.Compactor

	// The compaction scheduler (compact.go): stop/done follow the sweeper's
	// pattern; the gates hold compaction off while blocks are in flight —
	// the P10 "compaction-pause lock" that becomes required the moment
	// compaction is scheduled. compactGate is for every namespace (the
	// installing side); fetchGates has one gate per namespace (the serving
	// side). The lock order is at lockGates.
	compactStop  chan struct{}
	compactDone  chan struct{}
	compactGate  sync.RWMutex
	fetchGates   sync.Map // namespace → *sync.RWMutex
	compactMu    sync.Mutex
	compactStats CompactionStats
	config       Config
	logger       *slog.Logger

	// Per-namespace write locks to ensure single-writer semantics.
	nsLocks sync.Map

	// segments holds the per-namespace WAL handle (*nsHandle: an RCU nsView of the
	// pending + active unsealed segments). Populated only when config.WALEnabled.
	// Reads load the view lock-free; appends + view swaps serialize per the handle.
	segments sync.Map

	// seal is the background seal scheduler (serial or pooled — see sealer.go and
	// Config.SealWorkers); it migrates frozen segments into Parquet blocks.
	seal sealer

	// metrics accumulates WAL/engine observability signals (RFC §6.15); nil when the
	// WAL is disabled.
	metrics *metrics.State

	// mixedLogged holds the (namespace, column, case) keys noteMixedColumns
	// has logged, so each is logged once per process.
	mixedLogged sync.Map

	// beforeSeal, when set (tests only), is invoked at the start of each seal so a
	// test can deterministically hold segments in the SEALING/pending state.
	beforeSeal func()
	// sealErr, when set (tests only), injects a seal failure to exercise the
	// sealer's retry / give-up paths.
	sealErr func() error
	// wrapWAL, when set (tests only), wraps the file of each WAL segment the
	// engine opens, so a test can fail a write, a sync or a close.
	wrapWAL func(wal.File) wal.File
	// beforeListBlocks, when set (tests only), is invoked in MaterializeLocal after
	// the tail snapshot + watermark capture and before ListBlocks, so a test can
	// deterministically commit a seal in that window and assert the watermark
	// bounding still yields each row exactly once (no gap, no duplicate).
	beforeListBlocks func()

	// walStop signals the background age-rotation sweeper to exit (nil when the
	// sweeper is not running); walDone is closed by the sweeper goroutine when
	// it has exited.
	walStop chan struct{}
	walDone chan struct{}

	// reliefStop ends the write-budget relief (budget_relief.go); nil when
	// it is not running. reliefDone is closed when its goroutine has exited.
	reliefStop context.CancelFunc
	reliefDone chan struct{}

	// nsSizes holds the per-namespace running size counters (sizes.go):
	// seeded once from the manifest, then fed by seals, invalidated by
	// compaction. Never touched on the write path.
	nsSizes sync.Map

	// manifestHeadReads counts the per-namespace manifest reads sealedHead
	// had to make — a test seam: after a restart with seedHeads, a cold
	// namespace's Head must cost none (PERF-3).
	manifestHeadReads atomic.Int64

	// indexes holds the per-namespace index Maintainers and the block cache
	// they share (index.go).
	indexes indexes

	// loadBudget bounds the bytes of block data resident in memory across
	// every in-flight readBlockData load (budget.go); nil when
	// Config.BlockLoadBudgetBytes is 0 (disabled — today's unbounded
	// behavior, exactly).
	loadBudget *loadBudget

	// writeBudget bounds the total unsealed bytes held across every
	// namespace's active + pending segments (write_budget.go, RFC-0022
	// D-M8); nil when Config.WriteBudgetBytes is 0 (disabled — today's
	// unbounded behavior, exactly).
	writeBudget *writeBudget

	// rowFaults holds what CheckRows found wrong, by namespace.
	rowFaults sync.Map

	// deleteGens holds each namespace's delete generation (deletegen.go,
	// RFC-0029 C3 step 9). Never wiped by a delete.
	deleteGens sync.Map

	// damaged holds, for each namespace with a WAL file that recovery could
	// not read, those files (wal_damage.go). The namespace takes no new rows.
	damaged sync.Map

	// tierRetry is the durable list of failed tier deletes and its retry
	// loop (tierretry.go, RFC-0029 C3 step 8); nil when
	// Config.PendingTierDeletesPath is empty (the feature is off).
	tierRetry *tierRetry

	// beforeCommit, when set (tests only), runs between an install's, a
	// fill's or an AppendAt's start and its commit, naming the site
	// ("install", "fill", "append-at"), so a test can run DeleteNamespace
	// in exactly the window the delete generation guards.
	beforeCommit func(site string)

	// installStep, when set (tests only), runs behind each step of an install
	// that changes a file or the manifest (coverage.go).
	installStep func(step string)
}

// NewEngine creates a new storage engine with local disk storage.
//
//	config paths (LocalPath for blocks, ManifestPath for the SQLite table
//	       of contents), WAL posture (WALEnabled, WALRetainUnacked for
//	       group members), and seal thresholds (MaxRowsPerFile,
//	       SegmentMaxAge). Start from DefaultConfig and override.
//	logger may be nil (falls back to slog.Default).
//
// WAL recovery (replaying segments a prior run left behind) happens here,
// before the constructor returns.
func NewEngine(
	config Config,
	logger *slog.Logger) (*Engine, error) {
	if logger == nil {
		logger = slog.Default()
	}

	// Fail fast on a misconfiguration rather than silently coercing it.
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	m, err := manifest.NewSQLiteManifest(config.ManifestPath)
	if err != nil {
		return nil, fmt.Errorf("init manifest: %w", err)
	}

	local, err := tier.NewLocalStorage(config.LocalPath)
	if err != nil {
		return nil, fmt.Errorf("init local storage: %w", err)
	}

	return newEngineWithDeps(config, logger, m, local)
}

// newEngineWithDeps builds an Engine over explicit manifest + local-tier
// implementations, bypassing the SQLite/LocalStorage defaults. It is a
// bench/test-only seam (see docs/rfcs/engine/RFC-0002-throughput-architecture.md, Appendix
// B): injecting an in-memory manifest or a discard tier isolates one subsystem's
// cost for attribution while the rest of the engine runs unchanged. Production
// goes through NewEngine; config is assumed already validated and logger non-nil.
func newEngineWithDeps(config Config, logger *slog.Logger, m types.Manifest, local types.TierStorage) (*Engine, error) {
	// The in-memory block LRU is opt-in (default off): the disk cache is the
	// primary cache and a count-bounded LRU of whole blocks is itself an OOM risk.
	var blockCache *cache.LRU
	if config.MemCacheEnabled {
		blockCache = cache.NewLRU(config.MemCacheMaxSize, config.MemCacheTTL)
	}
	idGen := func() string { return uuid.New().String() }
	comp := compaction.NewCompactor(m, local, nil, blockCache, idGen, config.Compaction, logger)

	e := &Engine{
		manifest:    m,
		local:       local,
		writer:      parquet.NewWriter(),
		reader:      parquet.NewReader(),
		cache:       blockCache,
		compactor:   comp,
		config:      config,
		logger:      logger,
		loadBudget:  newLoadBudget(config.BlockLoadBudgetBytes, config.BlockLoadIdentityShareBytes, config.BlockLoadTenantShareBytes),
		writeBudget: newWriteBudgetWithShares(config.WriteBudgetBytes, config.WriteIdentityShareBytes, config.WriteTenantShareBytes),
	}
	if config.PendingTierDeletesPath != "" {
		retry, err := e.openTierRetry(config.PendingTierDeletesPath)
		if err != nil {
			return nil, err
		}

		e.tierRetry = retry
		if n := len(retry.entries); n > 0 {
			logger.Warn("pending tier deletes loaded; they retry once the S3 tier is up", "count", n)
		}
	}
	if config.IndexCacheBytes > 0 {
		e.indexes.cache = index.NewCache(config.IndexCacheBytes)
	}
	if config.IndexMaxHeldRows > 0 {
		e.indexes.queueLimit = index.NewQueueLimit(config.IndexMaxHeldRows)
	}
	slots := config.IndexOpenConcurrency
	if slots <= 0 {
		slots = DefaultIndexOpenConcurrency
	}
	e.indexes.openSlots = make(chan struct{}, slots)
	e.indexes.buildLimit = newIndexBuildLimit(config)
	e.indexes.pendingBuilds = loadPendingBuilds(config.ManifestPath)

	// Start the background sealer, recover any active-segment WALs left by a prior
	// run (which may re-enqueue frozen segments for sealing) BEFORE serving traffic,
	// then start the age-rotation sweeper. No-ops unless WALEnabled.
	if config.WALEnabled {
		e.startMetrics()
		e.startSealer()
		if err := e.recoverWAL(context.Background()); err != nil {
			return nil, fmt.Errorf("wal recovery: %w", err)
		}
		e.startWALSweeper()
		e.startBudgetRelief()
	}

	// PERF-3: every namespace's sealed head in one query, so a cold
	// namespace's Head is a memory read from the first heartbeat on.
	if err := e.seedHeads(context.Background()); err != nil {
		e.logger.Warn("seed namespace heads failed; heads will be read on first touch", "error", err)
	}

	if err := e.checkAllRows(context.Background()); err != nil {
		e.logger.Warn("check of the block positions failed; the next start does it again", "error", err)
	}

	// The index janitor starts only once nothing above can fail: a failed
	// WAL recovery returns no Engine, so nothing would ever Close it and
	// stop the janitor.
	e.startIndexJanitor()
	e.resumeIndexBuilds()
	e.startCompactor()
	return e, nil
}

// WithSnapshotTier configures the destination tier for Snapshot. Use a tier on
// the same bucket but with an empty (or distinct) prefix so snapshots are written
// to their own top-level directory rather than under the block tier's prefix.
func (e *Engine) WithSnapshotTier(tier types.TierStorage) {
	e.snapshotTier = tier
}

// WithS3 configures the S3 tier for the engine. Unless the disk cache is
// disabled, it also brings up the local-disk read-through cache for S3 blocks
// and recovers its index from any block files already on disk.
func (e *Engine) WithS3(s3Tier types.TierStorage) {
	e.s3 = s3Tier

	if !e.config.DiskCacheDisabled {
		e.diskCache = diskcache.New(diskcache.Config{
			Root:           e.config.LocalPath,
			MinFreeBytes:   e.config.DiskCacheMinFreeBytes,
			MinFreePercent: e.config.DiskCacheMinFreePercent,
			Logger:         e.logger,
		})
		e.recoverDiskCache(context.Background())
	}

	// Swap the compactor with the scheduler stopped: a tick must never
	// observe a half-built compactor, and the restart logs the tier on.
	e.stopCompactor()
	cfg := e.config.Compaction
	cfg.OffloadToS3 = true
	idGen := func() string { return uuid.New().String() }
	e.compactor = compaction.NewCompactor(
		e.manifest, e.local, s3Tier, e.cache, idGen, cfg, e.logger,
	)
	e.compactor.OnTierDeleteFailed(e.recordCompactedTierFailures)
	e.startCompactor()
	e.startTierRetry() // the tier is up: retry the deletes it refused (RFC-0029 C3 step 8)
}

// recoverDiskCache rebuilds the disk-cache index at startup by scanning the
// manifest for S3-tier blocks whose parquet file is already present on local
// disk (left by a prior run). Such files are cache copies — authoritative
// LOCAL-tier blocks are skipped so they can never be evicted. Entries are seeded
// oldest-first (by file mtime) so stale blocks are the first eviction victims.
func (e *Engine) recoverDiskCache(ctx context.Context) {
	namespaces, err := e.manifest.ListNamespaces(ctx)
	if err != nil {
		e.logger.Warn("disk cache: recovery skipped, list namespaces failed", "error", err)
		return
	}

	var paths []string
	var sizes, modUnix []int64
	for _, ns := range namespaces {
		blocks, err := e.manifest.ListBlocks(ctx, ns)
		if err != nil {
			e.logger.Warn("disk cache: recovery skipping namespace", "namespace", ns, "error", err)
			continue
		}
		for _, b := range blocks {
			if b.Tier != types.TierS3 {
				continue // only S3-block copies are cache entries
			}
			fi, err := os.Stat(e.localBlockPath(b))
			if err != nil {
				continue // not cached locally
			}
			paths = append(paths, b.Path)
			sizes = append(sizes, fi.Size())
			modUnix = append(modUnix, fi.ModTime().UnixNano())
		}
	}

	sortedPaths, sortedSizes := diskcache.SortByModUnix(paths, sizes, modUnix)
	e.diskCache.Load(sortedPaths, sortedSizes)
	e.logger.Info("disk cache recovered", "entries", len(sortedPaths))
}

// Close shuts the engine down cleanly. In WAL mode it stops the age sweeper and
// the sealer, synchronously seals every remaining unsealed segment (so no tail
// is left for the next start's recovery), stops the metrics sampler, and
// releases retained-WAL readers. It then closes the in-memory cache and the
// manifest. The engine must not be used after Close.
// ErrClosed answers every operation that arrives at or after Close.
var ErrClosed = errors.New("statefs: engine is closed")

// enter admits one public operation: it holds the lifecycle gate as a
// reader until the returned release runs. Refuses with ErrClosed once
// Close has begun — the engine-level backstop beneath the node's door
// (role/drain refusals) and the member's HTTP shutdown, so a straggler
// that slipped past both still cannot touch closing storage.
func (e *Engine) enter() (func(), error) {
	e.closeMu.RLock()
	if e.closed {
		e.closeMu.RUnlock()
		return nil, ErrClosed
	}

	return e.closeMu.RUnlock, nil
}

// Close shuts the engine down through an ORDERED workflow (the mirror of
// NewEngine's start order: open manifest/tiers -> recoverWAL -> start
// sealer, age sweeper, metrics):
//
//  1. GATE: mark closed under the write lock — this waits for every
//     in-flight public operation to finish and refuses (ErrClosed) all
//     that follow. Idempotent: a second Close returns nil immediately.
//  2. Stop the age sweeper and the write-budget relief (no new
//     rotation-driven seals).
//  3. Stop the sealer. What it had queued is sealed in step 4.
//  4. Synchronously seal remaining ACTIVE segments — no unsealed tail is
//     left for the next start's recovery.
//  5. Stop the metrics sampler; release retained-WAL readers (files stay
//     on disk; recovery reconciles them).
//  6. Close the block cache, then the manifest (last — every earlier
//     step may still commit through it).
func (e *Engine) Close() error {
	e.closeMu.Lock()
	if e.closed {
		e.closeMu.Unlock()
		return nil
	}

	e.closed = true
	e.closeMu.Unlock()
	e.writeBudget.close()

	e.stopCompactor()
	e.stopTierRetry()
	if e.config.WALEnabled {
		// Orderly shutdown: stop the age sweeper, stop the sealer (no drain:
		// sealAllSegments covers every pending list), then seal every
		// namespace's tail concurrently. A crash before this is still safe via
		// the WAL + recovery. Stopping the sealer before sealAllSegments avoids
		// a double-seal race.
		e.stopWALSweeper()
		e.stopBudgetRelief()
		e.stopSealer()
		e.sealAllSegments(context.Background())
		e.stopMetrics()
		// Release retained-WAL readers (files stay on disk; the next start's
		// recovery reconciles them — v1: sealed WAL is treated as stale there).
		e.segments.Range(func(_, v any) bool {
			v.(*nsHandle).closeRetained()
			return true
		})
	}
	// Indexes close after the last seal has reported to them and before
	// the caches they share go away. The janitor stops first so nothing
	// races closeAllIndexes to close the same store.
	e.stopIndexJanitor()
	e.closeAllIndexes()
	if e.cache != nil {
		e.cache.Close()
	}
	return e.manifest.Close()
}

// Config returns a COPY of the engine's effective configuration —
// read-only introspection (tests, tooling); mutating it changes nothing.
func (e *Engine) Config() Config { return e.config }
