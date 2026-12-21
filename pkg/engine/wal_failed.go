// wal_failed.go is what the engine does after a write or a sync of a WAL
// file failed.
//
// The client of that append gets an error, but its rows can stand in the
// file, whole or cut, and nothing proves what the disk holds: after a failed
// fsync the kernel can drop the pages and answer the next fsync with success.
// So the file is not repaired. It takes no more rows, and memory is the
// truth, because memory holds exactly the acknowledged rows:
//
//  1. The segment moves to the pending list and seals from memory. The block
//     in the manifest ends at the last acknowledged row.
//  2. No append of the namespace is accepted before that seal is committed.
//     So no row is ever acknowledged at a position that a refused row still
//     has in a file that a restart would replay.
//  3. The file is never a source of rows for this process: it is not evicted
//     to (wal-floor) and not kept for the followers.
//
// If the process dies before the commit, the restart replays the file, and
// the refused rows can come back as rows whose append was in flight. No other
// row has their positions, by rule 2. After the commit the manifest covers
// the file, and recovery removes it.
package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/quantumwake/statefs/pkg/internal/durable"
	"github.com/quantumwake/statefs/pkg/wal"
)

// failed reports whether an unsealed segment of the view has a failed WAL.
// Each append asks it: one atomic load for each unsealed segment.
func (v *nsView) failed() bool {
	if v == nil {
		return false
	}

	return v.active != nil && v.active.failed() || v.pendingFailed()
}

func (v *nsView) pendingFailed() bool {
	for _, s := range v.pending {
		if s.failed() {
			return true
		}
	}

	return false
}

// reportFailedWAL logs a failed WAL file, once for each file. The caller
// calls it with each error; an error that is not a failure of the file is
// not logged.
func (e *Engine) reportFailedWAL(namespace string, seg *segment, err error) {
	if !seg.failed() {
		return
	}

	seg.failReport.Do(func() {
		e.logger.Error("wal: a wal file failed and takes no more rows; appends to the namespace wait until its rows are sealed from memory",
			"namespace", namespace, "path", seg.path(), "row_start", seg.startRow(), "rows", seg.rows(), "error", err)
	})
}

// setFailedAside moves an active segment with a failed WAL to the pending
// list and tells the sealer, so its rows get a durable copy now and not at
// the next append. A segment with no rows has nothing to seal: it stays, and
// clearFailedWAL replaces it. The caller holds the namespace write lock.
func (e *Engine) setFailedAside(ctx context.Context, namespace string, h *nsHandle, active *segment) {
	if !active.failed() || active.rows() == 0 {
		return
	}

	h.publishView(func(old *nsView) *nsView {
		active.freeze()
		pending := make([]*segment, 0, len(old.pending)+1)
		pending = append(pending, old.pending...)
		return &nsView{pending: append(pending, active)}
	})
	e.seal.enqueue(ctx, namespace, h)
}

// clearFailedWAL returns when no unsealed segment of the namespace has a
// failed WAL, or with the reason why one still has. It seals such a segment
// from memory, here and now, together with the segments before it. The caller
// holds the namespace write lock and appends nothing after an error.
func (e *Engine) clearFailedWAL(ctx context.Context, namespace string, h *nsHandle) error {
	v := h.view.Load()
	if !v.failed() {
		return nil
	}

	if active := v.active; active != nil && active.failed() {
		if active.rows() == 0 {
			if err := e.replaceFailedEmpty(namespace, h, active); err != nil {
				return fmt.Errorf("replace a failed wal file: %w", err)
			}
		}

		e.setFailedAside(ctx, namespace, h, active)
	}

	for h.view.Load().pendingFailed() {
		if _, err := e.sealHead(ctx, namespace, h); err != nil {
			return fmt.Errorf("seal the rows of a failed wal file: %w", err)
		}
	}

	return nil
}

// replaceFailedEmpty opens a new file for an active segment that has no
// acknowledged row and a failed WAL. The rows of a refused append can stand
// in the old file, under the name the new one needs, so the old one goes
// first, and durably: if it came back after a power loss, its rows would
// stand at the positions of the rows acknowledged since. On an error the
// failed segment stays in the view and the next append tries again.
func (e *Engine) replaceFailedEmpty(namespace string, h *nsHandle, active *segment) error {
	path := active.path()
	_ = active.closeWAL() // nothing in this file is wanted
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}

	if err := durable.SyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync wal dir: %w", err)
	}

	fresh, err := e.openSegment(namespace, active.startRow())
	if err != nil {
		return err
	}

	e.dropSegmentsBudget(active)
	h.publishView(func(old *nsView) *nsView { return &nsView{pending: old.pending, active: fresh} })
	return nil
}

// reopenWAL opens a replayed file for more appends. When that fails, the
// rows are in memory and must stay readable, so the writer it answers has
// failed, and the caller gives the error to markReopened.
func reopenWAL(path string, res *wal.ReplayResult) (*wal.Writer, error) {
	w, _, err := wal.OpenForAppend(path, res.ValidBytes)
	if err != nil {
		return wal.NewFailedWriter(path, res.Header, err), err
	}

	return w, nil
}

// markReopened gives a recovered segment the failure of its reopenWAL: it is
// then sealed from memory like any other segment with a failed WAL.
func (e *Engine) markReopened(namespace string, seg *segment, openErr error) {
	if openErr == nil {
		return
	}

	seg.walFailed.Store(true)
	e.reportFailedWAL(namespace, seg, openErr)
}

// clipRefusedRows cuts the rows off a recovered segment that stand at
// positions of the segment after it. A segment starts one row after the last
// acknowledged row of the segment before it, so such rows were refused.
// v0.7.5 and older could leave them: they kept a file with a failed append,
// and could open the next one behind it. segs are in row order.
func (e *Engine) clipRefusedRows(namespace string, segs []*segment) {
	for i := 0; i+1 < len(segs); i++ {
		over := segs[i].nextRow() - segs[i+1].startRow()
		if over <= 0 {
			continue
		}

		e.logger.Warn("wal recovery: dropped the rows of a refused append; the next wal file has their positions",
			"namespace", namespace, "path", segs[i].path(), "row_start", segs[i+1].startRow(), "rows", over)
		segs[i].dropLast(int(over))
	}
}
