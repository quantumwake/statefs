// snapshot.go — publishing point-in-time snapshots: SnapshotPlan (manifest-only
// planning) and Snapshot (copying ACTIVE blocks to a destination prefix on the
// snapshot/S3 tier). In WAL mode planning first force-rotates the unsealed tail
// (forceRotate, wal_engine.go) so a snapshot always includes the freshest rows.

package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
)

// snapshotJob is one block to copy into the snapshot prefix.
type snapshotJob struct {
	namespace string
	block     *types.Block
	dstPath   string
}

// snapshotDest resolves the snapshot destination tier (dedicated snapshot tier,
// else the S3 block tier) or errors if neither is configured.
func (e *Engine) snapshotDest() (types.TierStorage, error) {
	dst := e.snapshotTier
	if dst == nil {
		dst = e.s3
	}
	if dst == nil {
		return nil, fmt.Errorf("snapshot requires the S3 tier (or a snapshot tier) to be configured")
	}
	return dst, nil
}

// SnapshotPlan lists the ACTIVE blocks for each namespace and returns the
// snapshot result (parquet keys + row counts + location) WITHOUT copying any
// bytes — manifest reads only, so it is fast. The returned keys are the final
// destination paths; callers can record them and return a share link
// immediately, then run the copy (Snapshot) in the background.
func (e *Engine) SnapshotPlan(ctx context.Context, namespaces []string, destPrefix string) (*types.SnapshotResult, error) {
	res, _, err := e.snapshotPlan(ctx, namespaces, destPrefix)
	return res, err
}

// snapshotPlan builds the SnapshotResult (keys, row/byte counts, location) plus
// the per-block copy jobs — the shared body of SnapshotPlan and Snapshot. No
// bytes are copied: manifest reads and per-block Size stats only (sizing is
// best-effort and records 0 on failure). In WAL mode each namespace's unsealed
// tail is sealed inline first (forceRotate) so the plan covers it.
func (e *Engine) snapshotPlan(ctx context.Context, namespaces []string, destPrefix string) (*types.SnapshotResult, []snapshotJob, error) {
	if _, err := e.snapshotDest(); err != nil {
		return nil, nil, err
	}
	if n := len(destPrefix); n > 0 && destPrefix[n-1] != '/' {
		destPrefix += "/"
	}

	result := &types.SnapshotResult{Location: destPrefix}
	var jobs []snapshotJob
	for _, ns := range namespaces {
		// Seal the active segment first (WAL mode) so the snapshot includes the
		// unsealed tail. Snapshots are infrequent; correctness beats one extra block.
		if e.config.WALEnabled {
			if err := e.forceRotate(ctx, ns); err != nil {
				return nil, nil, fmt.Errorf("seal active segment for %s: %w", ns, err)
			}
		}
		blocks, err := e.manifest.ListBlocks(ctx, ns)
		if err != nil {
			return nil, nil, fmt.Errorf("list blocks for %s: %w", ns, err)
		}
		if len(blocks) == 0 {
			continue // no ACTIVE data for this namespace
		}
		st := types.SnapshotState{Namespace: ns}
		for _, block := range blocks {
			dstPath := fmt.Sprintf("%s%s/%s.parquet", destPrefix, ns, block.ID)
			st.ParquetKeys = append(st.ParquetKeys, dstPath)
			st.RowCounts = append(st.RowCounts, int64(block.RowCount))
			st.RowCount += int64(block.RowCount)

			// Size the source block (stat / HeadObject) so the published manifest
			// carries per-file + total bytes. Best-effort: a sizing hiccup records
			// 0 rather than failing the whole plan.
			tierStore := types.TierStorage(e.local)
			if block.Tier == types.TierS3 && e.s3 != nil {
				tierStore = e.s3
			}
			size, err := tierStore.Size(ctx, block.Path)
			if err != nil {
				e.logger.Warn("snapshot plan: size block failed",
					"namespace", ns, "block_id", block.ID, "tier", block.Tier, "error", err)
				size = 0
			}
			st.ByteCounts = append(st.ByteCounts, size)
			st.ByteSize += size

			jobs = append(jobs, snapshotJob{namespace: ns, block: block, dstPath: dstPath})
		}
		result.States = append(result.States, st)
	}
	return result, jobs, nil
}

// Snapshot copies the ACTIVE blocks of each namespace into an immutable,
// read-only set of parquet files under destPrefix in the S3 tier. Live blocks
// are never mutated (copy-to-prefix). For an S3-tier source block it uses a
// server-side CopyObject (TierCopier) when available; LOCAL-tier blocks are
// read and uploaded. A state may comprise MULTIPLE parquet files (one per
// ACTIVE block); readers must union all of them. The returned keys are
// tier-relative (the S3 tier's own prefix is applied on top when keys resolve
// to a bucket). Requires the S3 tier (or a snapshot tier) to be configured.
//
// It plans (fast) then copies every block, logging progress so a long copy is
// observable. Safe to run in a background goroutine with a detached context
// (the HTTP handler does exactly that for async snapshots).
func (e *Engine) Snapshot(ctx context.Context, namespaces []string, destPrefix string) (*types.SnapshotResult, error) {
	dst, err := e.snapshotDest()
	if err != nil {
		return nil, err
	}
	result, jobs, err := e.snapshotPlan(ctx, namespaces, destPrefix)
	if err != nil {
		return nil, err
	}

	// Prefer a server-side S3 CopyObject (no bytes through the node) whenever a
	// block already lives on S3 and the snapshot dest is also S3 — even across
	// prefixes/buckets (block tier "statefs/" → snapshot tier "snapshot/").
	// Blocks still on local disk must be streamed (read PVC → upload).
	srcS3, _ := e.s3.(*tier.S3Storage)
	dstS3, _ := dst.(*tier.S3Storage)

	start := time.Now()
	total := len(jobs)
	e.logger.Info("snapshot copy started", "namespaces", len(namespaces), "blocks", total, "dest", result.Location)

	for i, job := range jobs {
		block := job.block
		mode := "stream"

		// S3-resident block + S3 snapshot dest → server-side CopyObject.
		if block.Tier == types.TierS3 && srcS3 != nil && dstS3 != nil {
			if err := dstS3.CopyObjectFrom(ctx, srcS3.Bucket(), srcS3.FullKey(block.Path), job.dstPath); err != nil {
				return nil, fmt.Errorf("copy block %s: %w", block.ID, err)
			}
			mode = "server-copy"
		} else {
			// Stream the block from its source tier straight to the snapshot tier.
			// Do NOT use readBlockData here: it io.ReadAll's the whole block AND
			// caches it in the LRU, so snapshotting would fill the cache with large
			// blocks and OOM. Streaming into dst.Write (S3 multipart) keeps peak
			// memory at one upload part, not one (or ten cached) whole blocks.
			srcTier := e.local
			if block.Tier == types.TierS3 && e.s3 != nil {
				srcTier = e.s3
			}
			rc, err := srcTier.Read(ctx, block.Path)
			if err != nil {
				return nil, fmt.Errorf("read block %s: %w", block.ID, err)
			}
			_, werr := dst.Write(ctx, job.dstPath, rc)
			rc.Close()
			if werr != nil {
				return nil, fmt.Errorf("write snapshot block %s: %w", block.ID, werr)
			}
		}

		e.logger.Info("snapshot block copied",
			"namespace", job.namespace, "block", fmt.Sprintf("%d/%d", i+1, total),
			"mode", mode, "rows", block.RowCount, "dst", job.dstPath)
	}

	e.logger.Info("snapshot copy complete",
		"namespaces", len(namespaces), "states", len(result.States),
		"blocks", total, "dest", result.Location, "elapsed", time.Since(start))
	return result, nil
}
