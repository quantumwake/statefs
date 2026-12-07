// materialize.go — MaterializeLocal: resolving a namespace's blocks (plus the
// unsealed WAL tail) into local Parquet files an external query engine (DuckDB)
// can read, with bounded-concurrency S3 prefetch and a single tail/block
// watermark so every row is covered exactly once.

package engine

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
	"golang.org/x/sync/errgroup"
)

// defaultMaterializePrefetchConcurrency bounds parallel S3->disk block fetches in
// MaterializeLocal when Config.MaterializePrefetchConcurrency is unset. Also the
// seed value DefaultConfig (config.go) starts from.
const defaultMaterializePrefetchConcurrency = 8

// MaterializeLocal resolves all live (ACTIVE) blocks for a namespace into local
// parquet files readable by an external query engine such as DuckDB. LOCAL-tier
// blocks are returned by their on-disk path with no copy; S3-tier blocks are
// streamed to a temp directory (bounded memory, no whole-block buffering).
//
// The data is scoped to a single namespace, which is the unit of isolation for
// downstream queries. The returned cleanup removes any temp files created; it is
// always non-nil and safe to call even on error.
func (e *Engine) MaterializeLocal(ctx context.Context, namespace string) ([]string, func() error, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, nil, err
	}

	var tmpDir string
	var pinned []string
	var tailSnap string // R3: temp Parquet snapshot of the unsealed active tail
	cleanup := func() error {
		// Release pins so the disk cache may evict these blocks once no query needs
		// them. Done before removing the temp dir so it always runs.
		for _, p := range pinned {
			e.diskCache.Unpin(p)
		}
		if tailSnap != "" {
			_ = os.Remove(tailSnap)
		}
		if tmpDir == "" {
			return nil
		}
		return os.RemoveAll(tmpDir)
	}

	// Snapshot the unsealed tail FIRST and capture the watermark (first unsealed
	// row). Reading the manifest blocks and the tail against ONE watermark closes
	// the window where a segment sealing+retiring mid-call would fall through the
	// gap between the two reads (rows in neither) or be counted in both (rows
	// duplicated). With WAL off or the tail excluded, watermark stays rowMax so
	// every block is included, exactly as before.
	var watermark int64 = rowMax
	if e.config.WALEnabled && e.config.MaterializeIncludeTail {
		snap, n, wm, terr := e.materializeTailSnapshot(namespace)
		if terr != nil {
			return nil, cleanup, fmt.Errorf("materialize tail: %w", terr)
		}
		watermark = wm
		if snap != "" {
			tailSnap = snap
			e.logger.Info("materialize: included active tail", "namespace", namespace, "tail_rows", n)
		}
	}

	if e.beforeListBlocks != nil {
		e.beforeListBlocks() // test seam: commit a seal in the tail→list window
	}
	blocks, err := e.manifest.ListBlocks(ctx, namespace)
	if err != nil {
		return nil, cleanup, fmt.Errorf("list blocks: %w", err)
	}
	// Keep only blocks strictly below the tail watermark. A block at/above it
	// belongs to a segment the tail snapshot already captured (it sealed during
	// this call), so including it would duplicate those rows.
	if watermark != rowMax {
		var kept []*types.Block
		for _, b := range blocks {
			if b.RowStart < watermark {
				kept = append(kept, b)
			}
		}
		blocks = kept
	}

	start := time.Now()
	var localN, hitN, missN int
	if e.diskCache != nil {
		for _, b := range blocks {
			if b.Tier == types.TierS3 {
				if e.diskCache.Has(b.Path) {
					hitN++
				} else {
					missN++
				}
			}
		}
	}
	e.logger.Info("materialize: resolving blocks",
		"namespace", namespace, "blocks", len(blocks), "s3_cache_hit", hitN, "s3_to_fetch", missN)

	// Resolve every block to a local Parquet path. Local-tier blocks resolve with
	// no I/O; each S3-tier block is staged to local disk (the disk cache, or a
	// per-request temp dir when the cache is disabled). The S3 fetches run
	// CONCURRENTLY (bounded) so a query needing many cold blocks overlaps their
	// download latency instead of paying the sum — a seek-based query engine reads
	// the staged files in parallel regardless, so only readiness matters, not order.
	// paths[i] is written by exactly one goroutine, so the indexed writes are
	// race-free and the result preserves manifest (block) order.
	paths := make([]string, len(blocks))

	// Pin all S3 blocks up front (refcount; released in cleanup) so a concurrent
	// eviction cannot drop a file between staging and the query opening it, and so
	// pin bookkeeping stays single-threaded. Decide the fallback temp dir here too,
	// before any concurrent staging needs it.
	needTmp := false
	for _, block := range blocks {
		switch {
		case block.Tier == types.TierLocal:
			localN++
		case e.s3 != nil && e.diskCache != nil:
			e.diskCache.Pin(block.Path)
			pinned = append(pinned, block.Path)
		default:
			needTmp = true
		}
	}
	if needTmp {
		tmpDir, err = os.MkdirTemp("", "statefs-query-")
		if err != nil {
			return nil, cleanup, fmt.Errorf("create temp dir: %w", err)
		}
	}

	limit := e.config.MaterializePrefetchConcurrency
	if limit <= 0 {
		limit = defaultMaterializePrefetchConcurrency
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(limit)
	for i, block := range blocks {
		switch {
		case block.Tier == types.TierLocal:
			paths[i] = e.localBlockPath(block)
		case e.s3 != nil && e.diskCache != nil:
			// S3-tier block served by the disk cache: resolve it to its on-disk
			// path with no copy (the block is already pinned above).
			g.Go(func() error {
				p, err := e.ensureLocal(gctx, block)
				if err != nil {
					return fmt.Errorf("stage block %s: %w", block.ID, err)
				}
				paths[i] = p
				return nil
			})
		default:
			// Fallback (disk cache disabled): pull the bytes into the temp dir.
			// Record paths[i] only on success (like the other branches) so an
			// aborted run never leaves a path to a partial file in the slice.
			p := filepath.Join(tmpDir, block.ID+".parquet")
			g.Go(func() error {
				if err := e.stageBlockToFile(gctx, block, p); err != nil {
					return fmt.Errorf("stage block %s: %w", block.ID, err)
				}
				paths[i] = p
				return nil
			})
		}
	}
	if err := g.Wait(); err != nil {
		e.logger.Warn("materialize: block staging aborted",
			"namespace", namespace,
			"elapsed_ms", time.Since(start).Milliseconds(), "error", err)
		return nil, cleanup, err
	}

	// The tail snapshot was captured up front (before listing blocks) so the two
	// reads share one watermark; append it last so the query engine reads the
	// freshest unsealed rows after the sealed blocks. cleanup removes it.
	if tailSnap != "" {
		paths = append(paths, tailSnap)
	}

	e.logger.Info("materialize: ready",
		"namespace", namespace, "blocks", len(blocks),
		"local", localN, "s3_cache_hit", hitN, "s3_fetched", missN,
		"elapsed_ms", time.Since(start).Milliseconds())
	return paths, cleanup, nil
}

// materializeTailSnapshot writes the unsealed tail (all pending + active segment
// memtables, pread'ing any evicted ones) to a temporary Parquet file for an
// external query engine (R3). Returns ("", 0, watermark, nil) if there is no tail.
// The file is the caller's to remove (via cleanup).
//
// It also returns the view's WATERMARK (the first unsealed row) captured from the
// SAME view it snapshots. The caller (MaterializeLocal) lists manifest blocks and
// keeps only those strictly below this watermark, so the two reads share one
// boundary: a segment that seals+retires during the call is either in this tail
// snapshot (rows ≥ watermark) or, once committed, a block below a LATER watermark
// the caller filters out — never lost (gap) and never counted twice (duplicate).
// On no-tail / error the watermark is rowMax so every block is included.
func (e *Engine) materializeTailSnapshot(namespace string) (string, int, int64, error) {
	view := e.loadView(namespace)
	if view == nil {
		return "", 0, rowMax, nil
	}
	wm := view.watermark()
	var records []types.Record
	for _, s := range view.allSegments() {
		recs, _, _, err := s.snapshotRecords()
		if err != nil {
			return "", 0, rowMax, fmt.Errorf("snapshot tail segment: %w", err)
		}
		records = append(records, recs...)
	}
	rowCount := len(records)
	if rowCount == 0 {
		return "", 0, wm, nil
	}
	data, err := e.writer.WriteBlock(records)
	if err != nil {
		return "", 0, rowMax, fmt.Errorf("write tail block: %w", err)
	}
	f, err := os.CreateTemp("", "statefs-tail-*.parquet")
	if err != nil {
		return "", 0, rowMax, fmt.Errorf("create tail temp: %w", err)
	}
	path := f.Name()
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(path)
		return "", 0, rowMax, fmt.Errorf("write tail temp: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", 0, rowMax, fmt.Errorf("flush tail temp: %w", err)
	}
	return path, rowCount, wm, nil
}

// stageBlockToFile streams a block's parquet bytes from its tier straight to a
// local temp file, bounded to an io.Copy buffer. Unlike readBlockData it does
// NOT io.ReadAll the whole block into memory or populate the LRU cache:
// MaterializeLocal stages one file per ACTIVE block, so for a large state that
// path would otherwise pull every block — potentially the entire state — into
// RAM before DuckDB even applies the query's LIMIT, OOMing the node (a count-
// bounded LRU of large-cell blocks is itself an OOM vector). The query engine
// then reads the staged files at parquet row-group/page granularity, so a small
// LIMIT touches only the first file's first row group.
func (e *Engine) stageBlockToFile(ctx context.Context, block *types.Block, destPath string) error {
	tierStorage := e.local
	if block.Tier == types.TierS3 && e.s3 != nil {
		tierStorage = e.s3
	}
	rc, err := tierStorage.Read(ctx, block.Path)
	if err != nil {
		return fmt.Errorf("read from %s: %w", block.Tier, err)
	}
	defer rc.Close()

	f, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("create temp block: %w", err)
	}
	_, copyErr := io.Copy(f, rc)
	closeErr := f.Close()
	if copyErr != nil {
		return fmt.Errorf("copy block: %w", copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("flush temp block: %w", closeErr)
	}
	return nil
}
