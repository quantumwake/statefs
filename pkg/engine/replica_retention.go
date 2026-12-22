package engine

import (
	"fmt"
	"os"
	"sync"

	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// WAL retention slot (seam 2a.2, Option A). By default a sealed segment's WAL
// file is deleted at retire (delete-on-seal — the pre-replication behavior).
// Once a replication slot is registered via SetReplicationFloor, retireHead
// RETAINS the WAL file instead: sealing stays prompt (the Parquet block is
// written and the memtable freed exactly as before), but the row-oriented WAL
// coexists with the block on disk so a ReplicaCursor can still stream those rows
// to catching-up replicas. A retained file is deleted only once the floor — the
// minimum durably-written position across the replication group — passes its
// RowEnd. A lagging replica therefore costs DISK (retained WAL ∝ lag), never RAM.
//
// v1 caveat: the floor is not persisted. On restart, recoverWAL treats
// already-sealed WAL as stale and removes it, so retention does not survive a
// process restart — a replica whose position predates the restart must bootstrap
// (blocks + manifest snapshot). Persisting the floor is a hardening follow-up.

// retainedSeg is one sealed segment's retained WAL file: immutable rows
// [rowStart, rowEnd] readable via lazy pread, awaiting floor passage.
type retainedSeg struct {
	path     string
	rowStart int64
	rowCount int

	mu      sync.Mutex
	reader  *wal.Reader // lazily opened on first read; file is immutable
	dropped bool        // set by drop(); readers treat the segment as gone
}

// rowEnd is the global row index of the segment's last row (inclusive).
func (r *retainedSeg) rowEnd() int64 { return r.rowStart + int64(r.rowCount) - 1 }

// readRange returns up to limit records starting at global row position pos.
// The lock is held through the pread (mirroring segment.readRange) so a
// concurrent drop waits for in-flight reads instead of yanking the fd.
// Returns (nil, false, nil) if the segment was dropped meanwhile.
func (r *retainedSeg) readRange(pos, limit int64) ([]types.Record, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.dropped {
		return nil, false, nil
	}
	if r.reader == nil {
		rd, err := wal.OpenReader(r.path, 0)
		if err != nil {
			return nil, false, fmt.Errorf("open retained wal %s: %w", r.path, err)
		}
		r.reader = rd
	}
	local := pos - r.rowStart
	if local < 0 {
		local = 0
	}
	n := limit
	if max := int64(r.rowCount) - local; n > max {
		n = max
	}
	if n <= 0 {
		return nil, true, nil
	}
	recs, err := r.reader.ReadAt(local, n)
	return recs, true, err
}

// drop closes the reader and (when remove is set) deletes the WAL file. Safe to
// call once retention no longer needs the segment; in-flight reads finish first.
func (r *retainedSeg) drop(remove bool) {
	r.mu.Lock()
	r.dropped = true
	rd := r.reader
	r.reader = nil
	r.mu.Unlock()
	if rd != nil {
		_ = rd.Close()
	}
	if remove {
		_ = os.Remove(r.path)
	}
}

// retainWAL reports whether a replication slot is active for this namespace.
func (h *nsHandle) retainWAL() bool {
	h.retainMu.Lock()
	defer h.retainMu.Unlock()
	return h.floorSet || h.retainUnacked
}

// retainDecision decides — under the SAME lock the floor setter uses — whether
// a retiring segment still needs its WAL retained. A segment the floor has
// already passed is NOT retained. This closes the end-of-stream ordering hole:
// the last floor update can land while the final segment is still sealing; the
// retire then acted on stale knowledge and registered a file nothing would
// ever prune (pruning only runs on the next SetReplicationFloor, and after the
// last mark there is no next). Taking retainMu makes the pair atomic: either
// the retirer sees the floor (skips retention), or the floor setter sees the
// retained entry (prunes it).
func (h *nsHandle) retainDecision(rowEnd int64) bool {
	h.retainMu.Lock()
	defer h.retainMu.Unlock()

	// No floor yet: retain iff this engine holds un-acked history for
	// replicas that have not registered (replicated-primary posture).
	if !h.floorSet {
		return h.retainUnacked
	}

	return h.floor <= rowEnd
}

// appendRetained records a just-retired segment's WAL file (FIFO by rowStart).
func (h *nsHandle) appendRetained(r *retainedSeg) {
	h.retainMu.Lock()
	h.retained = append(h.retained, r)
	h.retainMu.Unlock()
}

// retainedFor returns the retained segment owning position pos, or nil.
func (h *nsHandle) retainedFor(pos int64) *retainedSeg {
	h.retainMu.Lock()
	defer h.retainMu.Unlock()
	for _, r := range h.retained {
		if pos >= r.rowStart && pos <= r.rowEnd() {
			return r
		}
	}
	return nil
}

// retainedPaths is the files of the retained segments.
func (h *nsHandle) retainedPaths() []string {
	h.retainMu.Lock()
	defer h.retainMu.Unlock()
	paths := make([]string, len(h.retained))
	for i, r := range h.retained {
		paths[i] = r.path
	}

	return paths
}

// closeRetained releases every retained segment's reader without touching the
// files (namespace delete removes the whole wal dir; engine Close leaves files
// for the next start's recovery to reconcile).
func (h *nsHandle) closeRetained() {
	h.retainMu.Lock()
	rs := h.retained
	h.retained = nil
	h.retainMu.Unlock()
	for _, r := range rs {
		r.drop(false)
	}
}

// SetReplicationFloor registers (or advances) the namespace's replication slot:
// row is the minimum durably-written global position across the replication
// group. Sealed segments' WAL files are retained from the first call onward and
// deleted once their RowEnd falls below the floor. Setting the floor to 0 before
// the first append retains the namespace's full WAL history.
//
// The floor never regresses: a stale (lower) value is ignored, so out-of-order
// mark reports cannot re-extend retention over rows already released —
// retention only shrinks forward.
func (e *Engine) SetReplicationFloor(namespace string, row int64) {
	h, _ := e.nsHandleFor(namespace, true)
	h.retainMu.Lock()
	if h.floorSet && row < h.floor {
		h.retainMu.Unlock()
		return
	}
	h.floorSet = true
	h.floor = row
	var keep, drop []*retainedSeg
	for _, r := range h.retained {
		if r.rowEnd() < row {
			drop = append(drop, r)
		} else {
			keep = append(keep, r)
		}
	}
	h.retained = keep
	h.retainMu.Unlock()
	for _, r := range drop {
		r.drop(true)
	}
}

// ReplicationFloor returns the namespace's current floor and whether a slot is
// registered.
func (e *Engine) ReplicationFloor(namespace string) (int64, bool) {
	h, ok := e.nsHandleFor(namespace, false)
	if !ok {
		return 0, false
	}
	h.retainMu.Lock()
	defer h.retainMu.Unlock()
	return h.floor, h.floorSet
}

// retainedBytes sums the retained WAL files' on-disk sizes (metering:
// lagging replicas cost disk, and this is that number).
func (h *nsHandle) retainedBytes() int64 {
	h.retainMu.Lock()
	defer h.retainMu.Unlock()

	var total int64
	for _, seg := range h.retained {
		total += statSize(seg.path)
	}

	return total
}
