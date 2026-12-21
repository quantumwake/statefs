// coverage.go holds one rule: a row that is only in the WAL stays until an
// ACTIVE block of this member has the same position.
//
// The rule asks the blocks, position by position. It does not ask the head or
// the sealed count (the last block's end), because neither says that the rows
// below it are in a block: a bootstrap can install a block above rows that
// are only in the WAL.
package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/quantumwake/statefs/pkg/internal/durable"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// RowRange is the positions Start to End-1 of a namespace.
type RowRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// rowsPerPosition says that a block has one row for each of its positions. In
// a block where that is not so, the position of a row is not known.
func rowsPerPosition(b *types.Block) bool {
	return int64(b.RowCount) == b.RowEnd-b.RowStart+1
}

// uncovered answers the parts of rows [start, end) that no range holds. held
// is ordered by Start; its ranges may overlap.
func uncovered(held []RowRange, start, end int64) []RowRange {
	var out []RowRange
	for _, r := range held {
		if r.End <= start {
			continue
		}

		if r.Start >= end {
			break
		}

		if r.Start > start {
			out = append(out, RowRange{start, r.Start})
		}

		start = r.End
	}

	if start < end {
		out = append(out, RowRange{start, end})
	}

	return out
}

// blockRanges is the positions of the blocks, in their order.
func blockRanges(blocks []*types.Block) []RowRange {
	out := make([]RowRange, len(blocks))
	for i, b := range blocks {
		out[i] = RowRange{b.RowStart, b.RowEnd + 1}
	}

	return out
}

// rowsInNoBlock answers the parts of rows [start, end) that no ACTIVE block of
// this member has at the same position. A block with an unknown position for
// its rows does not count: a row that only such a block may have stays.
func (e *Engine) rowsInNoBlock(ctx context.Context, namespace string, start, end int64) ([]RowRange, error) {
	blocks, err := e.manifest.ListBlocksInRange(ctx, namespace, start, end-1)
	if err != nil {
		return nil, fmt.Errorf("blocks of rows %d to %d: %w", start, end-1, err)
	}

	var known []*types.Block
	for _, b := range blocks {
		if rowsPerPosition(b) {
			known = append(known, b)
		}
	}

	return uncovered(blockRanges(known), start, end), nil
}

// tailInNoBlock answers the rows of the namespace's unsealed tail that no
// block has.
func (e *Engine) tailInNoBlock(ctx context.Context, namespace string) ([]RowRange, error) {
	var out []RowRange
	for _, s := range e.loadView(namespace).allSegments() {
		if s.rows() == 0 {
			continue
		}

		rows, err := e.rowsInNoBlock(ctx, namespace, s.startRow(), s.nextRow())
		if err != nil {
			return nil, err
		}

		out = append(out, rows...)
	}

	return out, nil
}

// commitInstall puts a staged block of the leader (tmp, with the bytes data)
// into the namespace. It runs under the namespace lock, and under held seals
// from the moment it reads the blocks, so no seal, apply or second bootstrap
// changes them before the commit.
//
//   - Only positions that no block of this member holds are added. A block
//     that starts below rows that are sealed here is cut to the rest: two
//     blocks with the same position would count its row two times in a query,
//     and compaction cannot merge them.
//   - Rows that are only in the WAL and stand in front of the block are sealed
//     first. Later code takes the last block's end as the end of the sealed
//     rows, so no block may stand above a row that is in no block.
//   - Then the live tail goes, if blocks now hold all of its rows.
//
// A crash between two of these steps leaves both the WAL file and the block.
// Recovery removes the file only if blocks have each of its rows.
func (e *Engine) commitInstall(ctx context.Context, token uint64, install *types.Block, tmp string, data []byte) error {
	defer e.discardLocalFile(tmp) // no-op once it is renamed
	if e.deletedSince(install.Namespace, token) {
		return ErrNamespaceDeleted // no need to wait for the delete that runs
	}

	lock := e.getNamespaceLock(install.Namespace)
	lock.Lock()
	defer lock.Unlock()
	if e.deletedSince(install.Namespace, token) {
		return ErrNamespaceDeleted
	}

	if err := e.sealInFrontOf(ctx, install); err != nil {
		return err
	}

	e.installed("front sealed")
	h, releaseSeals := e.holdSeals(install.Namespace)
	defer releaseSeals()
	blocks, err := e.manifest.ListBlocks(ctx, install.Namespace)
	if err != nil {
		return err
	}

	e.installed("blocks listed")
	added := uncovered(blockRanges(blocks), install.RowStart, install.RowEnd+1)
	switch {
	case !rowsPerPosition(install):
		// The leader answers these rows, so the group has them. Without the
		// block this member would ask for it again and again, and its other
		// namespaces would wait. CheckRows reports it.
		added = []RowRange{{install.RowStart, install.RowEnd + 1}}
		err = e.installWhole(ctx, token, install, tmp)
	case len(added) == 1 && added[0] == RowRange{install.RowStart, install.RowEnd + 1}:
		err = e.installWhole(ctx, token, install, tmp)
	default:
		err = e.installParts(ctx, install, data, added)
	}
	if err != nil {
		return err
	}

	e.installed("blocks committed")
	e.invalidateSizes(install.Namespace) // a block in a gap is not counted by addSealedBlock
	if len(added) > 0 {
		e.indexesMissRowsFrom(ctx, install.Namespace, added[0].Start, blocks)
	}

	return e.dropCoveredTail(ctx, install.Namespace, h)
}

// sealInFrontOf seals the unsealed tail if it has a row in front of the block
// that no block has. The caller holds the namespace lock.
func (e *Engine) sealInFrontOf(ctx context.Context, install *types.Block) error {
	rows, err := e.tailInNoBlock(ctx, install.Namespace)
	if err != nil || len(rows) == 0 {
		return err
	}

	limit := install.RowStart
	if !rowsPerPosition(install) {
		limit = install.RowEnd + 1 // the block does not replace the rows in its range either
	}

	if rows[0].Start >= limit {
		return nil
	}

	if err := e.forceRotateLocked(ctx, install.Namespace); err != nil {
		return fmt.Errorf("seal the rows in front of the block: %w", err)
	}

	return nil
}

// installWhole commits the staged file as it is, with the leader's block id.
func (e *Engine) installWhole(ctx context.Context, token uint64, install *types.Block, tmp string) error {
	return e.commitIfUnchanged(install.Namespace, token, func() error {
		if err := e.renameIntoPlace(tmp, install.Path); err != nil {
			return err
		}

		// The rename gave the block a new name, and the manifest names it
		// next: that name must be durable first.
		if err := durable.SyncDir(filepath.Dir(filepath.Join(e.config.LocalPath, install.Path))); err != nil {
			return err
		}

		return e.manifest.InsertBlock(ctx, install)
	})
}

// installParts writes the rows of parts from the leader's block as blocks of
// this member. Each one is complete, so a stop between two of them leaves
// nothing to clean: the next bootstrap adds the rest.
func (e *Engine) installParts(ctx context.Context, install *types.Block, data []byte, parts []RowRange) error {
	for _, part := range parts {
		want := part.End - part.Start
		records, err := e.reader.ReadBlock(data, part.Start-install.RowStart, want)
		if err != nil {
			return fmt.Errorf("read rows %d to %d: %w", part.Start, part.End-1, err)
		}

		if int64(len(records)) != want {
			return fmt.Errorf("read rows %d to %d: the file has %d of them", part.Start, part.End-1, len(records))
		}

		if err := e.sealRows(ctx, install.Namespace, part.Start, records); err != nil {
			return err
		}
		e.installed("part committed")
	}

	return nil
}

// indexesMissRowsFrom cuts the namespace's indexes back to row when rows came
// in below the end that the blocks had before: an index that is past them
// has no entry for them. The next use reads them again from the cut.
func (e *Engine) indexesMissRowsFrom(ctx context.Context, namespace string, row int64, before []*types.Block) {
	past := false
	for _, b := range before {
		past = past || b.RowStart > row
	}

	if !past {
		return
	}

	maintainer, release, err := e.acquireOpenIndex(ctx, namespace)
	if err != nil || maintainer == nil {
		release()
		e.logIndexFailure("index open for the added rows", namespace, err)
		return
	}

	err = maintainer.OnTruncate(ctx, row)
	release()
	e.logIndexFailure("index cut to the added rows", namespace, err)
	e.closeIndexes(namespace)
}

// dropCoveredTail removes the live WAL state of the namespace, if blocks hold
// each of its rows. Reads then go from (blocks and tail) to blocks that hold
// the same positions, and the next apply opens a segment at the sealed end.
// The caller holds the namespace lock, and h from holdSeals (nil: no state).
//
// dropLiveState also returns the segments' write budget (RFC-0022 D-M8): no
// seal will do it for a tail that is dropped.
//
// Only the files that the engine knows go. Any other file in the directory
// has rows that nobody checked.
func (e *Engine) dropCoveredTail(ctx context.Context, namespace string, h *nsHandle) error {
	segments := e.loadView(namespace).allSegments()
	if h == nil || len(segments) == 0 {
		return nil
	}

	rows, err := e.tailInNoBlock(ctx, namespace)
	if err != nil || len(rows) > 0 {
		return err
	}

	files := h.retainedPaths()
	for _, s := range segments {
		files = append(files, s.path())
	}

	e.dropLiveState(namespace, h)
	for _, path := range files {
		e.installed("wal file next")
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			e.logger.Warn("bootstrap: remove a wal file whose rows are in blocks failed", "namespace", namespace, "path", path, "error", err)
		}
	}

	_ = os.Remove(e.walDir(namespace)) // only if it is empty
	return nil
}

// sealUnderBlocks seals a recovered tail that blocks overlap or stand above.
// A crash inside a bootstrap leaves that, and so does an older version. The
// caller holds the namespace lock, or runs before the engine serves.
func (e *Engine) sealUnderBlocks(ctx context.Context, namespace string) {
	first := e.loadView(namespace).watermark()
	sealed, err := e.manifest.GetNamespaceRowCount(ctx, namespace)
	if err == nil && sealed <= first {
		tail := e.tailRanges(namespace)
		if len(uncovered(tail, sealed, tail[len(tail)-1].End)) > 0 { // in front of the tail, or between two WAL files
			_, err = e.CheckRows(ctx, namespace)
			e.logCheck(namespace, err)
		}
		return
	}

	if err == nil {
		err = e.forceRotateLocked(ctx, namespace)
	}

	if err != nil {
		e.logger.Error("wal recovery: rows that are only in the WAL stand below sealed blocks, and their seal failed; the files stay",
			"namespace", namespace, "first_row", first, "error", err)
		if h, ok := e.nsHandleFor(namespace, false); ok && e.seal != nil {
			e.seal.enqueue(ctx, namespace, h) // the sealer tries again
		}
		return
	}

	e.logger.Warn("wal recovery: sealed rows that were only in the WAL and stood below sealed blocks",
		"namespace", namespace, "first_row", first)
}

func (e *Engine) installed(step string) {
	if e.installStep != nil {
		e.installStep(step)
	}
}

// installStaged writes data beside the block's path and commits it.
func (e *Engine) installStaged(ctx context.Context, token uint64, install *types.Block, data []byte) error {
	tmp, _, err := e.stageLocalFile(ctx, install.Path, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("write: %w", err)
	}

	if e.beforeCommit != nil {
		e.beforeCommit("install")
	}

	return e.commitInstall(ctx, token, install, tmp, data)
}

// unsealedRows answers the rows of a replayed WAL file that no block has, and
// nil when the file is not needed. sealed is the end of the last block: a file
// that starts there or later needs no look at the blocks.
func (e *Engine) unsealedRows(ctx context.Context, namespace string, sealed int64, file *wal.ReplayResult) ([]RowRange, error) {
	start := file.Header.RowStart
	end := start + int64(len(file.Records))
	if sealed <= start {
		return []RowRange{{start, end}}, nil
	}

	return e.rowsInNoBlock(ctx, namespace, start, end)
}
