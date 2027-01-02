// Package compaction merges small blocks into larger ones and offloads data
// from local disk to S3. It respects a maximum row count per file, and
// (RFC-0022 D-M10) a maximum byte count per file.
package compaction

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/cache"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/profile"
	"github.com/quantumwake/statefs/pkg/types"
)

// Config controls compaction behavior.
type Config struct {
	// MaxRowsPerFile is the maximum number of rows in a compacted file.
	MaxRowsPerFile int

	// MinBlocksToCompact is the minimum number of blocks before compaction triggers.
	MinBlocksToCompact int

	// MaxBlockAge is the maximum time a block can remain uncompacted.
	// If any block in a namespace is older than this, compaction triggers
	// regardless of MinBlocksToCompact. Zero disables age-based compaction.
	MaxBlockAge time.Duration

	// TombstoneTTL is how long tombstoned blocks remain before cleanup.
	TombstoneTTL time.Duration

	// OffloadToS3 controls whether compacted blocks are written to S3.
	OffloadToS3 bool

	// Interval is the SCHEDULER cadence: every Interval the engine runs one
	// pass over every namespace (each pass still honours MinBlocksToCompact
	// and MaxBlockAge). Zero = manual only (Engine.Compact), the library
	// default — an embedding application decides whether it wants a
	// background maintainer.
	Interval time.Duration

	// ProfileSampleMaxBytes caps the bytes of records retained for the namespace
	// profile sample during a merge (<= 0 → defaultProfileSampleMaxBytes). This
	// sample is held for the whole batch, ON TOP of the per-source-block decode
	// and the node baseline, so it must stay well under the compaction memory
	// budget — bigger does not improve profiling, it just risks OOM.
	ProfileSampleMaxBytes int

	// RowGroupMaxBytes is the byte target streamMerge flushes a Parquet row
	// group at, in addition to the streaming writer's own row-count trigger
	// (parquet.WithMaxRowGroupBytes; <= 0 → defaultRowGroupMaxBytes). The
	// row-count trigger alone (5,000 rows) bounds memory for narrow rows but
	// not wide ones: at ~250 KiB/row it buffers over 1 GiB before the first
	// flush — the same defect RFC-0022 D-M7 fixes on the seal path, and this
	// is its compaction-side twin (both go through the ONE shared
	// StreamingWriter, pkg/parquet/streaming_writer.go). RFC-0022 D-M10
	// reuses this same number as the SOURCE READ batch's byte bound too
	// (streamMerge's readBatchMaxBytes local, passed to
	// streamBlockSource/BlockBatchReader.Next), so a merge's peak is about
	// one read batch plus one output row group, both bounded by the same
	// knob.
	RowGroupMaxBytes int64

	// MaxBytesPerFile is the maximum size, in source block bytes, a merged
	// file may account for (<= 0 → defaultMaxBytesPerFile). planMerge closes
	// a batch once adding the next block would cross either MaxRowsPerFile
	// or MaxBytesPerFile, and skips a block already at either target — the
	// byte counterpart RFC-0022 D-M10 / an internal gap list (the compaction byte-
	// target row, raised to High 2026-09-18) asks for: rows alone are a poor
	// proxy for file size (a 250 KiB row makes MaxRowsPerFile's default
	// 500,000 allow a ~119 GiB merged file), and without a byte cap a
	// namespace of large-row blocks never reaches a steady state — every
	// pass re-merges the same ever-growing file. Block sizes are read via
	// each tier's Size (a stat/HEAD call, never a read), so planning a merge
	// costs no data transfer.
	MaxBytesPerFile int64
}

// DefaultConfig returns sensible defaults.
func DefaultConfig() Config {
	return Config{
		// Must exceed the engine's segment rotation (50k rows since
		// 2026-09-13): planMerge skips blocks already at this size, so a cap
		// equal to the rotation could never merge a full block. 500k = ten
		// rotation-sized blocks per merged file, well under maxBlocksPerBatch.
		MaxRowsPerFile:        500_000,
		MinBlocksToCompact:    5,
		MaxBlockAge:           1 * time.Hour,
		TombstoneTTL:          60 * time.Second,
		OffloadToS3:           false,
		ProfileSampleMaxBytes: defaultProfileSampleMaxBytes,
		RowGroupMaxBytes:      defaultRowGroupMaxBytes,
		MaxBytesPerFile:       defaultMaxBytesPerFile,
	}
}

// defaultRowGroupMaxBytes is streamMerge's row-group byte flush target when
// Config.RowGroupMaxBytes is <= 0 — the same 8 MiB default the WAL seal
// path uses (RFC-0022 D-M7's defaultSealRowGroupBytes, pkg/engine/wal_view.go).
const defaultRowGroupMaxBytes = 8 << 20

// defaultMaxBytesPerFile is planMerge's merged-file byte target when
// Config.MaxBytesPerFile is <= 0 (RFC-0022 D-M10).
const defaultMaxBytesPerFile = 256 << 20

// compactionBatchRows bounds a source-block read batch by row count — the
// compaction-side twin of pkg/engine/read.go's boundedReadBatchRows, same
// value. It is the ROW half of streamBlockSource's bytes-or-rows-whichever-
// first batch bound; the BYTE half (streamMerge's readBatchMaxBytes local,
// Config.RowGroupMaxBytes) is what actually matters at large row sizes (256
// rows of 250 KiB is 64 MiB, which this row cap alone would happily buffer).
const compactionBatchRows = 256

// Compactor merges small blocks into larger ones.
type Compactor struct {
	manifest types.Manifest
	local    types.TierStorage
	s3       types.TierStorage // nil if S3 not configured
	reader   *parquet.Reader
	writer   *parquet.Writer
	profiler *profile.Computer
	cache    *cache.LRU // block-bytes cache consulted by readBlockData; may be nil
	config   Config
	idGen    func() string // produces IDs for merged blocks (the engine passes a UUID generator)
	logger   *slog.Logger

	// mixedColumns counts noteMixedColumns' columns; mixedLogged holds the
	// keys it and logOnce have logged.
	mixedColumns atomic.Int64
	mixedLogged  sync.Map

	// tierDeleteFailed is told of each S3 object that a delete left behind
	// (OnTierDeleteFailed); nil when nobody listens.
	tierDeleteFailed func(namespace string, paths []string)

	// beforeCommit is a test seam, called with the merged block written and
	// the manifest swap about to run — the window in which a delete or
	// truncate can remove the sources a merge was planned against.
	beforeCommit func()
}

// NewCompactor creates a new compactor.
func NewCompactor(
	manifest types.Manifest,
	local types.TierStorage,
	s3Tier types.TierStorage,
	blockCache *cache.LRU,
	idGen func() string,
	config Config,
	logger *slog.Logger,
) *Compactor {
	return &Compactor{
		manifest: manifest,
		local:    local,
		s3:       s3Tier,
		reader:   parquet.NewReader(),
		writer:   parquet.NewWriter(),
		profiler: profile.NewComputer(),
		cache:    blockCache,
		config:   config,
		idGen:    idGen,
		logger:   logger,
	}
}

// OnTierDeleteFailed sets the function that takes the S3 objects that
// compaction no longer needs and could not delete. By then no manifest row
// names them, so a caller that does not keep the paths loses them. Each call
// is for one namespace. Call it before the first Compact.
//
// It is for S3 objects only. A local path can come into use again: a block
// that a member fetches from its group has the same id and the same path.
func (c *Compactor) OnTierDeleteFailed(report func(namespace string, paths []string)) {
	c.tierDeleteFailed = report
}

// Compact runs compaction for a single namespace: it triggers when the
// namespace has at least MinBlocksToCompact active blocks OR any block is
// older than MaxBlockAge, merges the planned batches, then cleans up
// tombstoned blocks past their TTL. Below both thresholds it is a no-op.
func (c *Compactor) Compact(ctx context.Context, namespace string) error {
	c.sweepStagedBlocks(ctx)

	blocks, err := c.manifest.ListBlocks(ctx, namespace)
	if err != nil {
		return fmt.Errorf("list blocks: %w", err)
	}

	totalRows := 0
	for _, b := range blocks {
		totalRows += b.RowCount
	}

	c.logger.Debug("compaction start",
		"namespace", namespace,
		"blocks", len(blocks),
		"total_rows", totalRows,
	)

	// Check if any block exceeds MaxBlockAge — forces compaction regardless of block count.
	aged := false
	if c.config.MaxBlockAge > 0 {
		cutoff := time.Now().UTC().Add(-c.config.MaxBlockAge)
		for _, b := range blocks {
			if b.CreatedAt.Before(cutoff) {
				aged = true
				break
			}
		}
	}

	if !aged && len(blocks) < c.config.MinBlocksToCompact {
		c.logger.Debug("compaction skipped, not enough blocks",
			"namespace", namespace, "blocks", len(blocks))
		return nil
	}

	start := time.Now()
	c.reportUnmergeable(namespace, blocks)
	batches := c.planMerge(ctx, blocks)

	c.logger.Debug("compaction planned",
		"namespace", namespace,
		"batches", len(batches),
	)

	for i, batch := range batches {
		batchRows := 0
		for _, b := range batch {
			batchRows += b.RowCount
		}
		c.logger.Debug("compaction batch start",
			"namespace", namespace,
			"batch", i+1,
			"batch_blocks", len(batch),
			"batch_rows", batchRows,
		)

		if err := c.mergeBatch(ctx, namespace, batch); err != nil {
			return fmt.Errorf("merge batch %d: %w", i+1, err)
		}
	}

	elapsed := time.Since(start)
	c.logger.Debug("compaction end",
		"namespace", namespace,
		"batches", len(batches),
		"elapsed", elapsed,
	)

	return c.cleanup(ctx)
}

// maxBlocksPerBatch caps how many blocks can be merged in a single batch
// to limit memory usage during compaction. Each block must be read into memory
// for schema discovery and data streaming.
const maxBlocksPerBatch = 100

// planMerge groups blocks into batches that can be merged without exceeding
// MaxRowsPerFile or MaxBytesPerFile (RFC-0022 D-M10). Batches are also capped
// at maxBlocksPerBatch to limit memory usage.
//
// A merged block has one row for each position from its first source's start
// to its last source's end. So a batch holds only blocks that follow each
// other with no gap and no overlap, and only blocks that have one row for each
// of their positions. Anything else would move the rows behind it to other
// positions, and nothing could find that later.
func (c *Compactor) planMerge(ctx context.Context, blocks []*types.Block) [][]*types.Block {
	var batches [][]*types.Block
	var current []*types.Block
	currentRows := 0
	var currentBytes int64

	maxBytes := c.config.MaxBytesPerFile
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytesPerFile
	}

	for _, block := range blocks {
		if !rowsPerPosition(block) {
			continue // the next block does not follow the batch, so the batch ends here too
		}

		size := c.blockBytes(ctx, block)
		follows := len(current) == 0 || block.RowStart == current[len(current)-1].RowEnd+1

		exceedsRows := currentRows+block.RowCount > c.config.MaxRowsPerFile
		exceedsBytes := currentBytes+size > maxBytes
		if (!follows || exceedsRows || exceedsBytes || len(current) >= maxBlocksPerBatch) && len(current) > 0 {
			if len(current) > 1 {
				batches = append(batches, current)
			}
			current = nil
			currentRows = 0
			currentBytes = 0
		}

		// Skip blocks already at either target size: merging one again would
		// just reproduce the same file, and a block below MaxRowsPerFile but
		// already at MaxBytesPerFile (large rows) must stop growing here too,
		// or a namespace of such blocks never reaches a steady state.
		if block.RowCount >= c.config.MaxRowsPerFile || size >= maxBytes {
			continue
		}

		current = append(current, block)
		currentRows += block.RowCount
		currentBytes += size
	}

	if len(current) > 1 {
		batches = append(batches, current)
	}

	return batches
}

// blockBytes answers block's on-tier size for planMerge's byte budget:
// the size the manifest recorded when the block was written, or — for a
// block recorded before the manifest kept sizes — a metadata call (os.Stat
// for LOCAL, HeadObject for S3; never a read). Before PERF-6 every planning
// pass, no-op or not, made that call for every block: one serial S3 round
// trip per block every compaction interval. A size that cannot be
// determined (a transient tier error, or no owning tier configured)
// answers 0: the block is then bounded by the ROW budget alone for this
// planning pass, exactly the pre-D-M10 behavior for that block.
func (c *Compactor) blockBytes(ctx context.Context, block *types.Block) int64 {
	if block.ByteSize > 0 {
		return block.ByteSize
	}

	tierStorage := c.local
	if block.Tier == types.TierS3 && c.s3 != nil {
		tierStorage = c.s3
	}
	if tierStorage == nil {
		return 0
	}

	size, err := tierStorage.Size(ctx, block.Path)
	if err != nil {
		return 0
	}
	return size
}

// mergeBatch streams records from source blocks through a single output writer,
// processing one block at a time to avoid loading all data into memory.
// Schema is discovered incrementally: each block's schema is read from its metadata
// (parquet footer, no row data), and the union is accumulated as we go. Once all
// schemas are known, the streaming writer is created and the SAME resolved
// sources (opened once here, not re-fetched) are streamed for their row data
// in phase 2 (RFC-0022 D-M10).
func (c *Compactor) mergeBatch(ctx context.Context, namespace string, blocks []*types.Block) error {
	// Phase 1: resolve each block to a file-backed (or, on the fallback
	// path, byte-backed) source ONCE — see resolveBlockSource — and read its
	// schema from ONLY the parquet footer (ReadSchemaAt), never its row
	// data. Each source stays open/staged for phase 2 below, which is what
	// lets a block be fetched (from S3) or opened (locally) exactly once per
	// merge instead of once for schema and again for data.
	sources := make([]blockSource, 0, len(blocks))
	defer func() {
		for _, src := range sources {
			src.cleanup()
		}
	}()

	var allSchemas [][]types.ColumnInfo
	for _, block := range blocks {
		src, err := c.resolveBlockSource(ctx, block)
		if err != nil {
			return fmt.Errorf("resolve block %s for schema: %w", block.ID, err)
		}
		sources = append(sources, src)

		ra, size := src.readerAt()
		schema, err := c.reader.ReadSchemaAt(ra, size)
		if err != nil {
			return fmt.Errorf("read schema %s: %w", block.ID, err)
		}
		allSchemas = append(allSchemas, schema)
	}

	// The column rule across blocks (pkg/parquet UnionSchema): every value of
	// every source keeps its value in the merged block. The probe reads only
	// a column whose blocks disagree, and only a block whose footer does not
	// already answer (parquet.NumberColumnsKey).
	probe := make(parquet.FileProbe, len(sources))
	for i, src := range sources {
		ra, size := src.readerAt()
		probe[i] = parquet.FileSource{ReaderAt: ra, Size: size}
	}

	unionCols, report, err := parquet.UnionSchema(ctx, probe, allSchemas...)
	if err != nil {
		return fmt.Errorf("merge schemas: %w", err)
	}

	if len(unionCols) == 0 {
		return nil
	}

	c.noteMixedColumns(namespace, report)

	targetTier := types.TierLocal
	targetStorage := c.local
	if c.config.OffloadToS3 && c.s3 != nil {
		targetTier = types.TierS3
		targetStorage = c.s3
	}

	blockID := c.idGen()
	path := fmt.Sprintf("%s/compacted/%s.parquet", namespace, blockID)

	// Phase 2+3: stream the merged parquet straight to the target tier through a
	// pipe. The streaming writer reads one source block at a time, in bounded
	// row batches, and flushes row groups as it goes, while the tier consumes
	// the pipe (local: io.Copy to disk; S3: multipart upload in 5MB parts).
	// The whole merged file, and the whole of any one source block, is never
	// held in memory — peak is one read batch + one row group + a bounded
	// profile sample — so a namespace of any size, and any block size,
	// compacts within a tight, near-constant budget (RFC-0022 D-M10).
	pr, pw := io.Pipe()
	resc := make(chan mergeResult, 1)
	go c.streamMerge(ctx, pw, unionCols, sources, resc)

	written, werr := targetStorage.Write(ctx, path, pr)
	// Close the read end once the tier is done. If Write returned early without
	// draining (e.g. an upload error), this makes the writer's pending pw.Write
	// return so streamMerge unblocks and reports on resc — otherwise the writer
	// goroutine (and the <-resc below) would deadlock.
	pr.CloseWithError(werr)
	res := <-resc

	if res.err != nil {
		// Writer failed; the tier write saw the pipe error too. Best-effort
		// cleanup of any partial object, then surface the root cause. A failed
		// delete is not reported here or below: a failed upload completes no
		// S3 object, and an S3 outage would fill the list with such paths.
		_ = targetStorage.Delete(ctx, path)
		return fmt.Errorf("stream merged block: %w", res.err)
	}
	if werr != nil {
		_ = targetStorage.Delete(ctx, path)
		return fmt.Errorf("write to %s: %w", targetTier, werr)
	}

	totalRows := res.rows
	if totalRows == 0 {
		// Nothing to keep (all source blocks were empty); drop the footer-only
		// object we just wrote.
		c.discardMerged(ctx, namespace, targetTier, path)
		return nil
	}

	first, last := blocks[0].RowStart, blocks[len(blocks)-1].RowEnd
	if int64(totalRows) != last-first+1 {
		// The files do not hold what the manifest says of them.
		c.discardMerged(ctx, namespace, targetTier, path)
		return fmt.Errorf("the blocks of rows %d to %d have %d rows in their files; they stay as they are", first, last, totalRows)
	}

	newBlock := &types.Block{
		ID:        blockID,
		Namespace: namespace,
		Tier:      targetTier,
		Path:      path,
		RowStart:  first,
		RowEnd:    last,
		RowCount:  totalRows,
		Status:    types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
		ByteSize:  written,
	}
	oldIDs := make([]string, len(blocks))
	for i, b := range blocks {
		oldIDs[i] = b.ID
	}
	if c.beforeCommit != nil {
		c.beforeCommit()
	}

	// Atomic swap: insert the merged block and tombstone its sources in one
	// manifest transaction so a concurrent Snapshot/MaterializeLocal never sees
	// both the merged block and its sources ACTIVE (which would duplicate rows).
	// The swap is conditional on the sources still being ACTIVE: a namespace
	// delete or a truncate during the merge makes this plan stale, and the
	// merged output — rows that namespace no longer has — is discarded, not
	// committed (STAB-ENG-5). That is not a failure of the pass.
	if err := c.manifest.ReplaceBlocks(ctx, newBlock, oldIDs); err != nil {
		if errors.Is(err, types.ErrCompactionSourcesGone) {
			c.discardMerged(ctx, namespace, targetTier, path)
			c.logger.Info("compaction plan stale: a source block was removed during the merge; merged output discarded",
				"namespace", namespace, "source_blocks", len(blocks), "error", err)
			return nil
		}

		return fmt.Errorf("commit compacted block (insert merged + tombstone sources): %w", err)
	}

	c.logger.Info("compacted blocks",
		"namespace", namespace,
		"source_blocks", len(blocks),
		"total_rows", totalRows,
		"target_tier", targetTier,
		"block_id", blockID,
	)

	// Profile update from the bounded sample captured during the stream — we
	// never hold the full merged output (or all source records) in memory.
	c.updateProfileFromSample(ctx, namespace, unionCols, res.sample, totalRows)

	return nil
}

// discardMerged deletes a merged block that was written and will not be
// committed.
func (c *Compactor) discardMerged(ctx context.Context, namespace string, tier types.Tier, path string) {
	if tier != types.TierS3 {
		_ = c.local.Delete(ctx, path)
		return
	}

	err := c.s3.Delete(ctx, path)
	if err == nil {
		return
	}

	c.logger.Warn("failed to delete a merged block that was not committed",
		"namespace", namespace, "path", path, "err", err)
	c.reportTierDeletes(namespace, []string{path})
}

// reportTierDeletes hands the S3 objects that a delete left behind to the
// OnTierDeleteFailed function, if there is one.
func (c *Compactor) reportTierDeletes(namespace string, paths []string) {
	if c.tierDeleteFailed == nil || len(paths) == 0 {
		return
	}

	c.tierDeleteFailed(namespace, paths)
}

// noteMixedColumns counts, at each merge, each merged column that the
// column rule typed because its blocks held different kinds
// (parquet.Report): a string or JSON column that no source block held that
// way, and a float64 column that rounds an integer with no exact float64
// (the one value change the rule allows). It logs each (namespace, column,
// case) once per process.
func (c *Compactor) noteMixedColumns(namespace string, report parquet.Report) {
	for _, column := range report.Mixed {
		c.mixedColumns.Add(1)
		if _, logged := c.mixedLogged.LoadOrStore(namespace+"\x00mixed\x00"+column, true); !logged {
			c.logger.Warn("compaction: a column holds values of different kinds across blocks; a string column keeps each other value as its JSON text, otherwise a JSON column keeps every value",
				"namespace", namespace, "column", column)
		}
	}

	for _, column := range report.Rounded {
		c.mixedColumns.Add(1)
		if _, logged := c.mixedLogged.LoadOrStore(namespace+"\x00rounded\x00"+column, true); !logged {
			c.logger.Warn("compaction: a column holds fractions and integers beyond 2^53; the merged float64 column rounds those integers",
				"namespace", namespace, "column", column)
		}
	}
}

// rowsPerPosition says that a block has one row for each of its positions.
func rowsPerPosition(b *types.Block) bool {
	return int64(b.RowCount) == b.RowEnd-b.RowStart+1
}

// reportUnmergeable logs, once for each block and process, what planMerge
// passes over: a block whose rows do not match its positions, and two blocks
// with a gap or an overlap between them.
func (c *Compactor) reportUnmergeable(namespace string, blocks []*types.Block) {
	next := int64(0)
	for i, b := range blocks {
		if !rowsPerPosition(b) {
			c.logOnce(namespace, "rows", b.ID, "compaction: a block does not have one row for each position; it is not merged",
				"row_start", b.RowStart, "row_end", b.RowEnd, "row_count", b.RowCount)
		}

		if i > 0 && b.RowStart != next {
			c.logOnce(namespace, "gap", b.ID, "compaction: two blocks do not follow each other; they are not merged",
				"block_starts_at", b.RowStart, "blocks_before_end_at", next)
		}

		next = max(next, b.RowEnd+1)
	}
}

func (c *Compactor) logOnce(namespace, kind, blockID, message string, args ...any) {
	if _, logged := c.mixedLogged.LoadOrStore(namespace+"\x00"+kind+"\x00"+blockID, true); logged {
		return
	}

	c.logger.Error(message, append([]any{"namespace", namespace, "block_id", blockID}, args...)...)
}

// ForgetNamespace drops the namespace's log-once keys (the engine calls it
// when the namespace is deleted), so a namespace made again under the same
// name logs its mixed columns again and the map does not keep keys of
// namespaces that are gone.
func (c *Compactor) ForgetNamespace(namespace string) {
	prefix := namespace + "\x00"
	c.mixedLogged.Range(func(key, _ any) bool {
		if strings.HasPrefix(key.(string), prefix) {
			c.mixedLogged.Delete(key)
		}
		return true
	})
}

// MixedColumns answers how many merged columns noteMixedColumns has
// counted since the compactor started.
func (c *Compactor) MixedColumns() int64 { return c.mixedColumns.Load() }

// mergeResult carries the outcome of streamMerge back to mergeBatch: the total
// rows written, a bounded sample of records for profiling, and the first error
// encountered (nil on success).
type mergeResult struct {
	rows   int
	sample []types.Record
	err    error
}

// profileSampleRows / defaultProfileSampleMaxBytes bound the records streamMerge
// keeps for profiling — by COUNT and by BYTES. The byte cap is the one that
// matters for states with hundreds of columns of large LLM text: a row-count-
// only cap let the sample grow to gigabytes and OOM the compactor, because the
// sample is held for the whole batch merge. The byte cap is overridable via
// Config.ProfileSampleMaxBytes; keep it small.
const (
	profileSampleRows            = 2000
	defaultProfileSampleMaxBytes = 8 << 20 // 8 MiB
)

// recordBytes is a cheap estimate of a record's in-memory payload (key + string
// value lengths), used to cap the profiling sample by bytes.
func recordBytes(rec types.Record) int {
	n := 0
	for k, v := range rec {
		n += len(k)
		if s, ok := v.(string); ok {
			n += len(s)
		} else {
			n += 8 // non-string scalar, rough fixed cost
		}
	}
	return n
}

// streamMerge reads each source in sources start to finish, in bounded
// batches (RFC-0022 D-M10 — see readBatchMaxBytes and BlockBatchReader),
// writes each batch to a streaming parquet writer over pw as it is decoded,
// and reports the row count + a bounded profiling sample on resc. It never
// holds a source block's full row set in memory, regardless of the block's
// size: peak is one read batch plus whatever the writer itself is holding
// for its current, not-yet-flushed row group. It always closes pw (with the
// error, if any) so the tier reader on the other end unblocks. Runs in its
// own goroutine.
func (c *Compactor) streamMerge(ctx context.Context, pw *io.PipeWriter, unionCols []types.ColumnInfo, sources []blockSource, resc chan<- mergeResult) {
	var res mergeResult

	fail := func(err error) {
		res.err = err
		pw.CloseWithError(err)
		resc <- res
	}

	// rowGroupSize 0 → the writer's bounded row-count default (5,000).
	// MaxRowsPerFile governs the total merged file size (set by planMerge
	// batching), NOT the in-memory row group; using it here would buffer the
	// whole file and defeat streaming. WithMaxRowGroupBytes adds the byte
	// trigger (whichever comes first) so wide rows flush well before 5,000
	// of them accumulate.
	rowGroupMaxBytes := c.config.RowGroupMaxBytes
	if rowGroupMaxBytes <= 0 {
		rowGroupMaxBytes = defaultRowGroupMaxBytes
	}
	sw, err := parquet.NewStreamingWriter(pw, unionCols, 0, parquet.WithMaxRowGroupBytes(rowGroupMaxBytes))
	if err != nil {
		fail(fmt.Errorf("create streaming writer: %w", err))
		return
	}

	sampleMaxBytes := c.config.ProfileSampleMaxBytes
	if sampleMaxBytes <= 0 {
		sampleMaxBytes = defaultProfileSampleMaxBytes
	}
	// The read-batch byte bound reuses the SAME number as the row-group
	// flush trigger (see Config.RowGroupMaxBytes's doc comment): peak stays
	// about "one read batch + one row group", both sized off one knob,
	// rather than growing a second one an operator would also have to
	// reason about.
	readBatchMaxBytes := rowGroupMaxBytes
	sampleBytes := 0

	for _, src := range sources {
		if err := c.streamBlockSource(src, sw, readBatchMaxBytes, sampleMaxBytes, &sampleBytes, &res); err != nil {
			fail(fmt.Errorf("stream block %s: %w", src.block.ID, err))
			return
		}
	}

	if err := sw.Close(); err != nil {
		fail(fmt.Errorf("finalize merged block: %w", err))
		return
	}
	res.err = pw.Close()
	resc <- res
}

// streamBlockSource decodes src in bounded batches (compactionBatchRows rows
// or readBatchMaxBytes estimated bytes, whichever comes first — whole rows
// only) and writes each batch to sw as soon as it is decoded, so a source
// block's full row set is never held in memory. It also feeds the bounded
// profiling sample res.sample exactly as the pre-D-M10 code did, just from
// each batch instead of from a whole-block decode.
func (c *Compactor) streamBlockSource(src blockSource, sw *parquet.StreamingWriter, readBatchMaxBytes int64, sampleMaxBytes int, sampleBytes *int, res *mergeResult) error {
	ra, size := src.readerAt()
	br, err := parquet.NewBlockBatchReader(ra, size)
	if err != nil {
		return err
	}
	defer br.Close()

	for {
		batch, err := br.Next(compactionBatchRows, readBatchMaxBytes)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		if err := sw.WriteRecords(batch); err != nil {
			return fmt.Errorf("write records: %w", err)
		}
		for _, rec := range batch {
			if len(res.sample) >= profileSampleRows || *sampleBytes >= sampleMaxBytes {
				break
			}
			res.sample = append(res.sample, rec)
			*sampleBytes += recordBytes(rec)
		}
		res.rows += len(batch)
		// batch is GC-eligible before the next one is decoded.
	}

	return nil
}

// readBlockData returns the raw bytes of a block, using cache when
// available. Deliberately NOT under the engine's block-load memory budget
// (pkg/engine's readBlockData is): compaction is a background job the
// member itself schedules and controls, not a client-driven request, and a
// refused compaction pass would simply retry forever on the next tick
// rather than answer a caller — refusing it buys nothing. It DOES get the
// same right-sized allocation as the budgeted path, though: when
// tierStorage.Size succeeds, the read is one io.ReadFull into a
// precisely-sized buffer instead of io.ReadAll's geometrically-growing one
// (which, ending at N bytes, has allocated some multiple of N along the
// way).
func (c *Compactor) readBlockData(ctx context.Context, block *types.Block) ([]byte, error) {
	if c.cache != nil {
		if data := c.cache.Get(block.Path); data != nil {
			return data, nil
		}
	}

	tierStorage := c.local
	if block.Tier == types.TierS3 && c.s3 != nil {
		tierStorage = c.s3
	}

	rc, err := tierStorage.Read(ctx, block.Path)
	if err != nil {
		return nil, fmt.Errorf("read from %s: %w", block.Tier, err)
	}
	defer rc.Close()

	if size, sizeErr := tierStorage.Size(ctx, block.Path); sizeErr == nil {
		data := make([]byte, size)
		if _, err := io.ReadFull(rc, data); err != nil {
			return nil, fmt.Errorf("read data: %w", err)
		}
		return data, nil
	}

	// Size unavailable (transient tier error) — fall back to the
	// unbounded-allocation read, exactly the pre-existing behavior.
	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, fmt.Errorf("read data: %w", err)
	}
	return data, nil
}

// updateProfileFromSample computes a namespace profile from the bounded sample
// of records captured during the streaming merge, using the union schema we
// already discovered. This avoids re-reading the merged output (or holding all
// source records) in memory. Failures are logged as warnings but do not fail
// the compaction.
func (c *Compactor) updateProfileFromSample(ctx context.Context, namespace string, schema []types.ColumnInfo, sample []types.Record, rowCount int) {
	if len(sample) == 0 {
		return
	}

	totalRows, err := c.manifest.GetNamespaceRowCount(ctx, namespace)
	if err != nil {
		c.logger.Warn("profile: failed to get row count", "namespace", namespace, "err", err)
		totalRows = int64(rowCount)
	}

	prof := c.profiler.Compute(sample, schema)
	prof.Namespace = namespace
	prof.TotalRows = totalRows
	prof.UpdatedAt = time.Now().UTC()

	profileJSON, err := json.Marshal(prof)
	if err != nil {
		c.logger.Warn("profile: failed to marshal", "namespace", namespace, "err", err)
		return
	}

	if err := c.manifest.UpsertProfile(ctx, namespace, string(profileJSON)); err != nil {
		c.logger.Warn("profile: failed to upsert", "namespace", namespace, "err", err)
	}
}

// readBlock reads a block's full set of records — resolveBlockSource plus a
// BlockBatchReader loop that collects every batch, so it is file-backed and
// batch-decoded internally (RFC-0022 D-M10) but still answers the whole
// block, matching its pre-D-M10 contract exactly. Kept for callers (tests,
// today) that want a whole block's records; streamMerge itself never calls
// this — it must not collect a source block's rows into one slice.
func (c *Compactor) readBlock(ctx context.Context, block *types.Block) ([]types.Record, error) {
	src, err := c.resolveBlockSource(ctx, block)
	if err != nil {
		return nil, err
	}
	defer src.cleanup()

	ra, size := src.readerAt()
	br, err := parquet.NewBlockBatchReader(ra, size)
	if err != nil {
		return nil, err
	}
	defer br.Close()

	c.logger.Debug("readBlock",
		"block_id", block.ID,
		"tier", block.Tier,
		"rows", block.RowCount,
		"bytes", size,
	)

	records := make([]types.Record, 0, block.RowCount)
	for {
		batch, err := br.Next(compactionBatchRows, 0)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		records = append(records, batch...)
	}
	return records, nil
}

// blockSource is a source block resolved to a readable form, ONCE, shared by
// mergeBatch's schema-discovery phase and its streaming phase (RFC-0022
// D-M10) so a merge never fetches (from S3) or opens (locally) the same
// block twice. data is set for the byte-loading fallback (a cache hit, or a
// tier whose Read is not file-backed — see resolveBlockSource); file is set
// otherwise. cleanup must always be called exactly once, even on an error
// path: it is a no-op for a cache hit or a resident file, and it closes (and
// for a staged S3 copy, deletes) the file otherwise.
type blockSource struct {
	block   *types.Block
	data    []byte
	file    *os.File
	size    int64
	cleanup func()
}

// readerAt answers src's contents as an io.ReaderAt plus its size, for
// ReadSchemaAt / NewBlockBatchReader — both accept either an *os.File or a
// *bytes.Reader identically.
func (s blockSource) readerAt() (io.ReaderAt, int64) {
	if s.file != nil {
		return s.file, s.size
	}
	return bytes.NewReader(s.data), int64(len(s.data))
}

// resolveBlockSource resolves block to a blockSource: the in-memory byte
// cache first (unchanged from pre-D-M10 — see Config's MemCacheEnabled
// discussion in pkg/engine; kept working, but never the path a member's own
// LocalStorage takes), then a file-backed reader via openBlockFile, and
// finally — only for a tier whose Read does not hand back a real file, e.g.
// a test double, or a genuine read failure — the pre-D-M10 whole-byte-load
// path (readBlockData), which also surfaces the real error for a block that
// cannot be read at all.
func (c *Compactor) resolveBlockSource(ctx context.Context, block *types.Block) (blockSource, error) {
	if c.cache != nil {
		if data := c.cache.Get(block.Path); data != nil {
			return blockSource{block: block, data: data, cleanup: func() {}}, nil
		}
	}

	if f, size, cleanup, ok := c.openBlockFile(ctx, block); ok {
		return blockSource{block: block, file: f, size: size, cleanup: cleanup}, nil
	}

	data, err := c.readBlockData(ctx, block)
	if err != nil {
		return blockSource{}, err
	}
	return blockSource{block: block, data: data, cleanup: func() {}}, nil
}

// openBlockFile tries to resolve block to a real, file-backed *os.File,
// walking from cheapest to most expensive: a file already resident on
// c.local (openResidentBlockFile) — which covers both an authoritative
// LOCAL-tier block AND an S3-tier block the disk cache has already staged,
// because c.local IS the same local-disk tier instance the engine's disk
// cache (pkg/diskcache) stages S3 blocks into, at the block's own path
// (pkg/engine/read.go's fetchBlockToDisk: e.local.Write(ctx, block.Path,
// rc)) — then, only for an S3-tier block not yet resident, staging it to a
// private temp file under c.local (stageS3BlockFile).
//
// ok=false means nothing here panned out — a test double whose Read is not
// file-backed, a block genuinely missing, a staging failure — and is NEVER
// accompanied by an error of its own: resolveBlockSource's byte-loading
// fallback (readBlockData) is what surfaces a real read failure, so this
// function only needs to know whether the fast path worked.
//
// For an S3-tier block the resident copy is the DISK CACHE's, and the disk
// cache writes it in place, unsynced, with no rename (pkg/engine/read.go's
// fetchBlockToDisk): a member killed mid-fetch — the OOM this whole branch
// exists to stop — leaves a TRUNCATED file at block.Path. Reading a source
// block from it would fail the merge, and fail it again on every pass, on a
// member that is otherwise healthy. So a resident copy is only accepted for
// an S3-tier block if it actually opens as parquet; if it does not, the
// authoritative object is still in S3 and staging fetches it. A LOCAL-tier
// block has no such second copy: an unreadable one is a genuine error and
// must surface, which it does when the batch reader opens it.
func (c *Compactor) openBlockFile(ctx context.Context, block *types.Block) (f *os.File, size int64, cleanup func(), ok bool) {
	stageable := block.Tier == types.TierS3 && c.s3 != nil

	if f, size, cleanup, ok := c.openResidentBlockFile(ctx, block.Path, stageable); ok {
		return f, size, cleanup, true
	}

	if !stageable {
		return nil, 0, nil, false
	}

	return c.stageS3BlockFile(ctx, block)
}

// openResidentBlockFile opens path on c.local and answers ok=true only if
// the tier's Read is actually backed by a real file (pkg/tier.LocalStorage's
// Read returns the *os.File it opened, so this is always true in
// production; a test double returning some other io.ReadCloser answers
// ok=false so the caller falls back). mustParse additionally requires the
// file to open as parquet — see openBlockFile for why only a re-fetchable
// (S3-tier) block asks for that.
func (c *Compactor) openResidentBlockFile(ctx context.Context, path string, mustParse bool) (*os.File, int64, func(), bool) {
	if c.local == nil {
		return nil, 0, nil, false
	}

	rc, err := c.local.Read(ctx, path)
	if err != nil {
		return nil, 0, nil, false
	}

	f, isFile := rc.(*os.File)
	if !isFile {
		rc.Close()
		return nil, 0, nil, false
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, nil, false
	}

	if mustParse && !parquetReadable(f, info.Size()) {
		c.logger.Warn("compaction: local copy of an S3 block is not readable as parquet; re-staging from S3",
			"path", path, "bytes", info.Size())
		f.Close()
		return nil, 0, nil, false
	}

	return f, info.Size(), func() { f.Close() }, true
}

// parquetReadable reports whether size bytes of f open as a parquet file.
// It reads the footer only — never row data — so it costs a couple of
// small reads at the end of the file, whatever the block's size.
func parquetReadable(f *os.File, size int64) bool {
	_, err := parquet.NewReader().ReadSchemaAt(f, size)
	return err == nil
}

// stageS3BlockFile fetches block's S3 object into a private temp file under
// c.local (never block.Path itself, which belongs to the disk cache's own
// bookkeeping — staging under a different path means this merge's copy can
// never be mistaken for, evicted as, or left behind for, a disk-cache
// entry) and opens it as a file, so the same bounded-batch reader the
// resident-file path uses can read it too, instead of holding the object
// whole in memory. The returned cleanup deletes the temp file — via
// context.Background(), not ctx, so it still runs after ctx is done, the
// same reasoning pkg/engine/read.go's fetchBlockToDisk uses for its own
// partial-file cleanup.
func (c *Compactor) stageS3BlockFile(ctx context.Context, block *types.Block) (*os.File, int64, func(), bool) {
	rc, err := c.s3.Read(ctx, block.Path)
	if err != nil {
		return nil, 0, nil, false
	}
	defer rc.Close()

	stagePath := compactionStagePath(block.ID)
	if _, err := c.local.Write(ctx, stagePath, rc); err != nil {
		return nil, 0, nil, false
	}
	dropStage := func() { _ = c.local.Delete(context.Background(), stagePath) }

	f, size, closeFile, ok := c.openResidentBlockFile(ctx, stagePath, false)
	if !ok {
		dropStage()
		return nil, 0, nil, false
	}

	return f, size, func() { closeFile(); dropStage() }, true
}

// compactionStageDir is the directory on the LOCAL tier that compaction —
// and nothing else — owns: it holds one temp copy of an S3 source block for
// the duration of one merge, and is empty at every other moment. The
// leading dot keeps it out of the namespace/<uuid>.parquet shape every real
// block path takes, so nothing under it can ever be mistaken for a block.
const compactionStageDir = ".compaction-tmp"

// compactionStagePath is where an S3 source block is staged locally for the
// duration of one merge (stageS3BlockFile).
func compactionStagePath(blockID string) string {
	return fmt.Sprintf("%s/%s.parquet", compactionStageDir, blockID)
}

// sweepStagedBlocks deletes whatever an earlier run left under
// compactionStageDir. A merge cleans up its own staged copies on every exit
// path, but a member that is KILLED mid-merge — the OOM this branch exists
// to stop, or any pod eviction — never runs that cleanup, and the temp copy
// then sits on the member's volume forever; a crash-looping member would
// accumulate one per merge it never finished. Deleting is safe because the
// directory holds nothing but this member's own temp copies, and because
// only one merge runs at a time per member (pkg/engine/compact.go's Compact
// holds e.compactGate's write side for a whole pass). Even without that
// serialization the worst case is benign: a swept-away copy either is still
// open on a file descriptor, which keeps reading fine, or has not been
// opened yet, in which case resolveBlockSource falls back to reading the
// block from its own tier.
//
// Failures are logged, never fatal: a pass that cannot tidy up must still
// compact.
func (c *Compactor) sweepStagedBlocks(ctx context.Context) {
	if c.local == nil {
		return
	}

	lister, ok := c.local.(types.TierLister)
	if !ok {
		return
	}

	paths, err := lister.List(ctx, compactionStageDir)
	if err != nil {
		c.logger.Warn("compaction: could not list the staging directory", "dir", compactionStageDir, "err", err)
		return
	}

	for _, path := range paths {
		if err := c.local.Delete(ctx, path); err != nil {
			c.logger.Warn("compaction: could not delete a leftover staged block", "path", path, "err", err)
			continue
		}
		c.logger.Info("compaction: deleted a staged block left by an earlier run", "path", path)
	}
}

// cleanup removes blocks tombstoned longer than TombstoneTTL ago: their
// manifest rows are deleted and their files removed from the owning tier
// (file-delete failures are logged, not fatal; an S3 object that stays goes to
// OnTierDeleteFailed). One pass does this for the blocks of every namespace.
func (c *Compactor) cleanup(ctx context.Context) error {
	cutoff := time.Now().UTC().Add(-c.config.TombstoneTTL)
	blocks, err := c.manifest.DeleteTombstoned(ctx, cutoff)
	if err != nil {
		return fmt.Errorf("delete tombstoned: %w", err)
	}

	left := map[string][]string{} // namespace → S3 objects still there
	for _, block := range blocks {
		tierStorage := c.local
		onS3 := block.Tier == types.TierS3 && c.s3 != nil
		if onS3 {
			tierStorage = c.s3
		}

		err := tierStorage.Delete(ctx, block.Path)
		if err == nil {
			continue
		}

		c.logger.Warn("failed to delete block file",
			"block_id", block.ID, "path", block.Path, "err", err)
		if onS3 {
			left[block.Namespace] = append(left[block.Namespace], block.Path)
		}
	}

	for namespace, paths := range left {
		c.reportTierDeletes(namespace, paths)
	}

	if len(blocks) > 0 {
		c.logger.Info("cleaned up tombstoned blocks", "count", len(blocks))
	}

	return nil
}
