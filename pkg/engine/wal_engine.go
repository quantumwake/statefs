package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/quantumwake/statefs/pkg/internal/durable"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// walDir returns the directory holding a namespace's active-segment WAL files.
func (e *Engine) walDir(namespace string) string {
	return filepath.Join(e.config.LocalPath, namespace, "wal")
}

// walFilePath names a WAL file by the segment's first global row index. rowStart
// is strictly increasing per namespace (each new segment starts where the last
// ended), so the name is unique and self-describing. Zero-padded so a directory
// listing sorts in row (= seal) order.
func (e *Engine) walFilePath(namespace string, rowStart int64) string {
	return filepath.Join(e.walDir(namespace), fmt.Sprintf("%020d.wal", rowStart))
}

// openSegment creates a fresh ACTIVE segment (WAL file + empty memtable) rooted
// at rowStart. The caller holds the namespace write lock.
func (e *Engine) openSegment(namespace string, rowStart int64) (*segment, error) {
	if err := durable.MkdirAll(e.walDir(namespace), 0o755); err != nil {
		return nil, fmt.Errorf("create wal dir: %w", err)
	}
	now := time.Now().UTC()
	w, err := wal.Create(e.walFilePath(namespace, rowStart), namespace, rowStart, now.UnixNano())
	if err != nil {
		return nil, fmt.Errorf("create wal: %w", err)
	}
	if e.wrapWAL != nil { // test seam
		w.WrapFile(e.wrapWAL)
	}
	return &segment{w: w, rowStart: rowStart, state: segActive, openedAt: now, lastSync: now}, nil
}

// ensureActive returns the namespace's ACTIVE segment, opening a fresh one
// (rooted at the head, nextSegmentRow) if none exists. The caller holds the
// namespace write lock.
func (e *Engine) ensureActive(ctx context.Context, namespace string, h *nsHandle) (*segment, error) {
	// Each append path, client and replica, gets its segment here. So this is
	// where a namespace with a failed WAL file waits for its seal: no row is
	// acknowledged above a segment whose file failed (wal_failed.go).
	if err := e.clearFailedWAL(ctx, namespace, h); err != nil {
		return nil, err
	}

	if v := h.view.Load(); v != nil && v.active != nil {
		return v.active, nil
	}
	rowStart, err := e.nextSegmentRow(ctx, namespace, h)
	if err != nil {
		return nil, err
	}
	seg, err := e.openSegment(namespace, rowStart)
	if err != nil {
		return nil, err
	}
	h.publishView(func(old *nsView) *nsView {
		if old != nil {
			return &nsView{pending: old.pending, active: seg}
		}
		return &nsView{active: seg}
	})
	return seg, nil
}

// nextSegmentRow is where a namespace with no active segment opens its next
// one: after its last frozen segment, or at the sealed row count when that is
// higher or when it has none. A frozen segment with no active one is what a
// SealTail or a Snapshot leaves when its seal fails. Its rows are not in the
// sealed count yet, so a segment opened there would start at rows that exist,
// and its WAL file has the name of the frozen one's. After a start, such a
// segment can also stand below blocks (sealUnderBlocks).
func (e *Engine) nextSegmentRow(ctx context.Context, namespace string, h *nsHandle) (int64, error) {
	row, err := e.manifest.GetNamespaceRowCount(ctx, namespace)
	if err != nil {
		return 0, fmt.Errorf("get row count: %w", err)
	}

	if tail, ok := h.view.Load().totalRows(); ok {
		row = max(row, tail)
	}

	return row, nil
}

// appendWAL is the WAL-enabled Append path: durably log the rows, add them to the
// active segment's memtable, and rotate (freeze + hand to the async sealer) when a
// threshold is crossed. Rotation does NOT seal under the write lock — appends
// never stall on a Parquet write (RFC §6.3).
func (e *Engine) appendWAL(ctx context.Context, namespace string, records []types.Record) (*types.AppendResult, error) {
	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()

	if e.isFrozen(namespace) {
		return nil, ErrNamespaceFrozen
	}

	if err := e.WALDamage(namespace); err != nil {
		return nil, err
	}

	h, _ := e.nsHandleFor(namespace, true)
	active, err := e.ensureActive(ctx, namespace, h)
	if err != nil {
		return nil, err
	}
	return e.appendWALLocked(ctx, namespace, h, active, records, true)
}

// appendWALLocked is the appendWAL body once the namespace lock is held and the
// active segment resolved — shared by Append (enforceWriteBudget=true) and the
// replica-apply path (AppendAt, enforceWriteBudget=false), which performs its
// position/dedup check first.
//
// enforceWriteBudget picks which of the write budget's two admission entry
// points (write_budget.go) this call uses: a CLIENT append may be refused
// (RFC-0022 D-M8) before anything is written to the WAL; a REPLICA apply
// must never be refused — a follower applies what the leader already
// committed, so refusing it here would desync it from the leader over its
// own local memory pressure. Both paths still RESERVE the bytes (a replica
// apply is not "unbudgeted"), just through admit() instead of tryAdmit().
func (e *Engine) appendWALLocked(ctx context.Context, namespace string, h *nsHandle, active *segment, records []types.Record, enforceWriteBudget bool) (*types.AppendResult, error) {
	// 0. An index may refuse the batch, and only here, before anything is
	//    durable (RFC-0016 §7.1).
	if err := e.indexValidate(ctx, namespace, records); err != nil {
		return nil, err
	}

	// 0a. RFC-0022 D-M8: reserve this batch's WAL payload bytes against the
	//     member-wide write budget BEFORE anything is written to the WAL.
	//     size mirrors exactly what active.appendWAL below reports (same
	//     wal.EncodeRecord encoding), so the segment's cumulative
	//     reservation always matches what gets released at retire.
	size := walEncodedSize(records)
	holder := writeHolder{}
	if enforceWriteBudget {
		holder = writeHolderFrom(ctx)
		if err := e.writeBudget.tryAdmit(size, holder); err != nil {
			// A share refusal seals this namespace's unsealed segments and
			// tries once more. The member total does not take this path.
			if !errors.Is(err, errOverWriteShare) {
				return nil, err
			}
			// If that does not help, other namespaces hold the share, and the
			// relief seals those (share_relief.go).
			fresh, rerr := e.sealForShare(ctx, namespace, h, size, holder)
			if rerr != nil || fresh == nil {
				e.writeBudget.noteShareRefusal(size, holder)
				return nil, err
			}
			active = fresh
			err = e.writeBudget.tryAdmit(size, holder)
			if errors.Is(err, errOverWriteShare) {
				e.writeBudget.noteShareRefusal(size, holder)
			}
			if err != nil {
				return nil, err // a refusal of the total is counted by now
			}
		}
	} else {
		// A replica apply is never refused and is not a client's share.
		e.writeBudget.admit(size)
	}
	active.reserveWriteBudget(size, holder)

	// 1. Durably append to the WAL (group-commit: one buffered write + one fsync
	//    for the whole batch).
	payloadBytes, syncStart, err := e.logRows(active, records)
	if err != nil {
		// The rows are refused: give back the reservation above, so a run
		// of failed appends cannot leak write budget, and take no more rows
		// into this file, because the refused ones can be in it.
		active.releaseWriteBudget(size, holder)
		e.writeBudget.release(reservationOf(size, holder))
		e.reportFailedWAL(namespace, active, err)
		e.setFailedAside(ctx, namespace, h, active)
		return nil, err
	}
	if e.metrics != nil {
		e.metrics.ObserveFsync(time.Since(syncStart))
		e.metrics.Appends.Add(1)
		e.metrics.Rows.Add(int64(len(records)))
	}

	// 2. Row range for this batch (computed before the memtable grows).
	rowStart := active.nextRow()
	rowEnd := rowStart + int64(len(records)) - 1

	// 3. Add to the memtable so reads see the rows immediately.
	active.append(records, payloadBytes)

	// 3a. The index tap: after the rows are durable and visible, before the
	//     append returns, so a client's own append is searchable when the
	//     call comes back. Never fails the append.
	e.indexOnAppend(ctx, namespace, rowStart, records)

	res := &types.AppendResult{
		Namespace: namespace,
		RowStart:  rowStart,
		RowEnd:    rowEnd,
		RowCount:  len(records),
		// BlockID empty: durable in the WAL, not yet a Parquet block (seal is async).
	}

	// 4. Rotate if a threshold was crossed: freeze the active segment, open a fresh
	//    one, and hand the frozen segment to the background sealer.
	if e.shouldRotate(active) {
		e.rotate(ctx, namespace, h, active)
	}

	// 5. WAL-floor: bound resident unsealed-tail memory (k8s has no swap).
	e.enforceFloor(namespace, h)

	e.logger.Debug("wal append",
		"namespace", namespace, "rows", len(records),
		"row_range", fmt.Sprintf("[%d, %d]", rowStart, rowEnd))
	return res, nil
}

// logRows writes a batch to the segment's WAL and applies the sync policy. It
// answers the payload bytes and when the sync began.
func (e *Engine) logRows(active *segment, records []types.Record) (int64, time.Time, error) {
	payloadBytes, err := active.appendWAL(records)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("wal append: %w", err)
	}

	syncStart := time.Now()
	return payloadBytes, syncStart, e.walSync(active)
}

// walEncodedSize is the exact WAL payload byte size records will produce when
// appended — wal.Writer.Append sums the same per-record lengths internally
// (pkg/wal/wal.go), and wal.EncodedSize computes each one by arithmetic over
// the codec's layout rather than by encoding the record, so admitting a batch
// against the write budget (RFC-0022 D-M8) before any WAL write costs no
// second copy of the payloads. The number this answers is byte-for-byte what
// active.appendWAL reports right after — pinned by pkg/wal's
// TestEncodedSizeMatchesEncodeRecord and by TestWriteBudgetSizeMatchesWAL.
func walEncodedSize(records []types.Record) int64 {
	var n int64
	for _, rec := range records {
		n += int64(wal.EncodedSize(rec))
	}
	return n
}

// enforceFloor bounds resident unsealed-tail memory to InMemTailMaxBytes when
// MemtableMode=="wal-floor": it evicts the coldest (newest) frozen pending segments
// to WAL-backed pread reads until Σ resident bytes is under the floor. The active
// segment is never evicted (it is bounded by MaxRowsPerFile / MemtableMaxBytes).
// Called under the namespace write lock; eviction only touches frozen (immutable)
// segments, whose WAL bytes are already flushed to the OS and readable via pread.
func (e *Engine) enforceFloor(namespace string, h *nsHandle) {
	if e.config.MemtableMode != "wal-floor" {
		return
	}
	maxBytes, maxRows := e.config.InMemTailMaxBytes, e.config.InMemTailMaxRows
	if maxBytes <= 0 && maxRows <= 0 {
		return
	}
	v := h.view.Load()
	if v == nil {
		return
	}
	// overFloor reports whether resident bytes/rows exceed either configured floor.
	overFloor := func() bool {
		var bytes, rows int64
		for _, sg := range v.allSegments() {
			bytes += sg.bytes()
			if !sg.isEvicted() {
				rows += int64(sg.rows())
			}
		}
		return (maxBytes > 0 && bytes > maxBytes) || (maxRows > 0 && rows > maxRows)
	}
	// Evict newest-first so the FIFO head (sealed next) stays resident longest.
	for i := len(v.pending) - 1; i >= 0 && overFloor(); i-- {
		sg := v.pending[i]
		if sg.isEvicted() || sg.failed() { // a failed file is no place for rows
			continue
		}
		r, err := wal.OpenReader(sg.path(), e.config.WALIndexStride)
		if err != nil {
			e.logger.Warn("wal-floor: open reader failed; not evicting", "namespace", namespace, "error", err)
			continue
		}
		sg.evict(r)
		if e.metrics != nil {
			e.metrics.Evictions.Add(1)
		}
		e.logger.Debug("wal-floor: evicted segment to pread",
			"namespace", namespace, "row_start", sg.startRow(), "rows", sg.rows())
	}
}

// walSync applies the configured fsync policy to a segment's WAL.
func (e *Engine) walSync(seg *segment) error {
	switch e.config.WALSync {
	case "off":
		return seg.flush()
	case "rotate":
		// Page-cache within the segment; the durability point is rotation
		// (see rotate(), which fsyncs the frozen segment once).
		return seg.flush()
	case "interval":
		interval := e.config.WALSyncInterval
		if interval <= 0 {
			interval = time.Second
		}
		if seg.syncedWithin(interval) {
			return seg.flush()
		}
		if err := seg.sync(); err != nil {
			return fmt.Errorf("wal sync: %w", err)
		}
		return nil
	default: // "always" (and empty)
		if err := seg.sync(); err != nil {
			return fmt.Errorf("wal sync: %w", err)
		}
		return nil
	}
}

// sealForShare seals this namespace until the identity share and the tenant
// share can take size. It does not look at other namespaces. The caller
// holds the namespace write lock. A nil active means the share still refuses.
//
// The active segment is rotated only when it is already large enough to be
// a block: at least minSealBytes, or at least minSealRows (FlushThreshold,
// 1,000 by default). A smaller segment stays open, so one append cannot
// cut a one-row block. Pending segments are sealed first. This path does
// not wait for SegmentMaxAge. The age sweep still does.
func (e *Engine) sealForShare(ctx context.Context, namespace string, h *nsHandle, size int64, holder writeHolder) (*segment, error) {
	// A failed seal holds this namespace for the relief hold. A refused
	// append does not try that seal again until the hold ends.
	if h.reliefHold.Load() > time.Now().UnixNano() {
		return nil, ErrOverWriteBudget
	}

	for n := 0; n < 16; n++ {
		if !e.writeBudget.shareWouldRefuse(size, holder) {
			return e.activeSegment(h), nil
		}

		progressed, err := e.sealHead(ctx, namespace, h)
		if err != nil {
			e.logger.Warn("wal: share seal failed", "namespace", namespace, "error", err)
			return nil, err
		}

		if !e.writeBudget.shareWouldRefuse(size, holder) {
			return e.activeSegment(h), nil
		}

		if active := e.activeSegment(h); e.segmentWorthSealing(active) {
			e.rotate(ctx, namespace, h, active)
			continue
		}

		if !progressed {
			return nil, ErrOverWriteBudget
		}
	}

	if e.writeBudget.shareWouldRefuse(size, holder) {
		return nil, ErrOverWriteBudget
	}

	return e.activeSegment(h), nil
}

// segmentWorthSealing reports that a share refusal may rotate this segment.
// The floor matches the age sweep's size gates and not its age gate.
func (e *Engine) segmentWorthSealing(seg *segment) bool {
	if seg == nil || seg.rows() == 0 {
		return false
	}

	return seg.rows() >= e.minSealRows() || seg.bytes() >= minSealBytes
}

func (e *Engine) activeSegment(h *nsHandle) *segment {
	if h == nil {
		return nil
	}

	v := h.view.Load()
	if v == nil {
		return nil
	}

	return v.active
}

// shouldRotate reports whether the active segment has reached a seal threshold.
func (e *Engine) shouldRotate(seg *segment) bool {
	if e.config.MaxRowsPerFile > 0 && seg.rows() >= e.config.MaxRowsPerFile {
		return true
	}
	b := seg.bytes()
	if e.config.SegmentMaxBytes > 0 && b >= e.config.SegmentMaxBytes {
		return true
	}
	if e.config.MemtableMaxBytes > 0 && b >= e.config.MemtableMaxBytes {
		return true
	}
	return false
}

// maxPending returns the configured per-namespace SEALING backlog cap.
func (e *Engine) maxPending() int {
	if e.config.MaxPendingSegments > 0 {
		return e.config.MaxPendingSegments
	}
	return defaultMaxPendingSegments
}

// rotate freezes the full active segment, opens a fresh active segment, publishes
// the new view, and hands the frozen one to the background sealer. The caller
// holds the namespace write lock. The Parquet seal is NOT done under the lock in
// the common case — appends never stall on it (RFC §6.3).
//
// Backpressure (RFC §6.3/E9): if the SEALING backlog reaches MaxPendingSegments,
// the appender seals the FIFO head *synchronously inline* (under the write lock)
// until the backlog is back under the cap — bounding memory without ever blocking
// forever on the async sealer. A persistent seal failure logs and proceeds (the
// rows stay durable in the WAL); it never deadlocks the namespace.
func (e *Engine) rotate(ctx context.Context, namespace string, h *nsHandle, active *segment) {
	pendingLen, err := e.replaceActive(namespace, h, active)
	if err != nil {
		return // logged; the next append retries the rotation
	}

	// Hand the frozen tail to the seal scheduler (FIFO per namespace; coalescing +
	// shutdown-inline-drain handled by the strategy — see sealer.go).
	e.seal.enqueue(ctx, namespace, h)

	// At/over the cap, also seal synchronously now so the backlog can't grow.
	if pendingLen >= e.maxPending() {
		for {
			v := h.view.Load()
			if v == nil || len(v.pending) < e.maxPending() {
				break
			}
			progressed, err := e.sealHead(ctx, namespace, h)
			if err != nil {
				e.logger.Error("wal: backpressure seal failed; proceeding over cap (rows durable in WAL)",
					"namespace", namespace, "error", err)
				break
			}
			if !progressed {
				break
			}
		}
	}
}

// replaceActive freezes the active segment into the pending list and opens a
// fresh one after it. It answers the length of the pending list. It tells no
// sealer: the caller either enqueues the namespace (rotate) or seals it
// itself (the write-budget relief). On an error nothing changed, and the
// active segment stays writable. The caller holds the namespace write lock.
func (e *Engine) replaceActive(namespace string, h *nsHandle, active *segment) (int, error) {
	newActive, err := e.openSegment(namespace, active.nextRow())
	if err != nil {
		// Could not open the replacement WAL; leave the (full) active in place. The
		// rows are durable + readable.
		e.logger.Warn("wal: open replacement segment failed; deferring rotation", "namespace", namespace, "error", err)
		return 0, err
	}

	h.viewMu.Lock()
	active.freeze()
	var pending []*segment
	if old := h.view.Load(); old != nil {
		pending = old.pending
	}
	newPending := make([]*segment, 0, len(pending)+1)
	newPending = append(newPending, pending...)
	newPending = append(newPending, active)
	h.view.Store(&nsView{pending: newPending, active: newActive})
	h.viewMu.Unlock()

	// Rotation is a durability point for every policy that page-caches
	// within a segment: "rotate" by definition, and "interval" too
	// (STAB-ENG-6) — under interval the ticker only ever reaches the
	// segment being appended to, so a frozen segment's last rows were
	// never fsynced and an OS crash left a permanent hole below rows the
	// newer segment had synced. One fsync per segment, outside the view
	// lock so appends never stall on it; the segment is frozen (no more
	// writes), so this races nothing. "always" synced every append; "off"
	// promises nothing.
	if e.config.WALSync == "rotate" || e.config.WALSync == "interval" {
		if err := active.sync(); err != nil {
			e.logger.Warn("wal: the sync of a full segment failed; its rows seal from memory",
				"namespace", namespace, "row_start", active.startRow(), "error", err)
		}
	}

	return len(newPending), nil
}

// logicalRowCount is the total row count a reader sees: sealed blocks plus the
// unsealed tail. With an active view it equals the active segment's end (segments
// are contiguous); otherwise it is the manifest's sealed count.
func (e *Engine) logicalRowCount(ctx context.Context, namespace string) (int64, error) {
	if v := e.loadView(namespace); v != nil {
		if t, ok := v.totalRows(); ok {
			if v.active == nil {
				// Frozen segments only. A recovered one can stand below
				// blocks when its seal failed (sealUnderBlocks).
				sealed, err := e.sealedHead(ctx, namespace)
				return max(t, sealed), err
			}

			return t, nil
		}
	}
	// No unsealed tail: the head is the sealed head, kept in memory (seeded
	// in one batch at startup, advanced at every seal) — never a manifest
	// query per call (PERF-3).
	return e.sealedHead(ctx, namespace)
}

// recovered is what recovery made of one WAL file: a segment, or the damage
// that keeps it from being one, or neither (the file was not needed).
type recovered struct {
	namespace string
	segment   *segment
	damage    *DamagedWALError
	stale     bool // its rows are sealed; the file is gone
}

// recoverSegment replays one WAL file to its first torn or corrupt record. If
// blocks have each of its rows, the seal committed before the crash and the
// file is stale: it is removed. A file that cannot be taken and
// can hold rows is reported and stays (wal_damage.go).
func (e *Engine) recoverSegment(ctx context.Context, namespace, path string) recovered {
	res, err := e.replayWAL(namespace, path)
	if err != nil {
		return recovered{namespace: namespace, damage: e.keepDamaged(ctx, namespace, path, err)}
	}

	if res == nil {
		return recovered{namespace: namespace}
	}

	namespace = res.Header.Namespace
	out := recovered{namespace: namespace}
	sealed, err := e.manifest.GetNamespaceRowCount(ctx, namespace)
	if err != nil {
		out.damage = e.keepDamaged(ctx, namespace, path, fmt.Errorf("row count: %w", err))
		return out
	}

	rows, err := e.unsealedRows(ctx, namespace, sealed, res)
	if err != nil {
		out.damage = e.keepDamaged(ctx, namespace, path, err)
		return out
	}

	if len(rows) == 0 {
		_ = os.Remove(path) // every row is in a block → stale
		out.stale = true
		return out
	}

	if err := e.cutTornTail(namespace, path, res); err != nil {
		out.damage = e.keepDamaged(ctx, namespace, path, err)
		return out
	}

	// The file was read to its end and is good. If it cannot be opened for
	// more rows, its rows are in memory and seal from there, and the
	// namespace goes on (wal_failed.go). Only a file that cannot be read, or
	// that is damaged, makes the namespace refuse rows (wal_damage.go).
	w, openErr := reopenWAL(path, res)
	now := time.Now().UTC()
	unsealed := res.ValidBytes - wal.HeaderSize(namespace)
	out.segment = &segment{
		w:        w,
		rowStart: res.Header.RowStart,
		state:    segActive,
		batches:  [][]types.Record{res.Records},
		rowCount: len(res.Records),
		memBytes: unsealed,
		openedAt: now,
		lastSync: now,
		// RFC-0022 D-M8: a replayed segment is unsealed data the member
		// is holding right now, so it must be charged to the write
		// budget — otherwise a member that restarts with a big unsealed
		// tail believes it has its whole budget free while already
		// holding the tail, which is precisely the OOM the budget
		// exists to prevent. Charged from the WAL's own byte count
		// (framing included, so slightly above what walEncodedSize
		// would say); release never recomputes, it hands back exactly
		// this number, so the two cannot drift.
		writeBudgetBytes: unsealed,
	}
	e.writeBudget.admit(unsealed)
	e.markReopened(namespace, out.segment, openErr)
	e.logger.Info("wal recovery: replayed segment",
		"namespace", namespace, "rows", len(res.Records), "row_start", res.Header.RowStart, "torn_tail", res.Truncated)
	return out
}

// recoverWAL replays active-segment WALs left by a prior run, grouped by
// namespace and in row order (recoverSegment). The highest-rowStart survivor
// resumes as ACTIVE; any earlier survivors are frozen pending segments
// re-enqueued for sealing (RFC §6.7, multi-WAL).
func (e *Engine) recoverWAL(ctx context.Context) error {
	recoveryStart := time.Now()
	e.removeStagedWALs(filepath.Join(e.config.LocalPath, "*", "wal"))
	matches, err := filepath.Glob(filepath.Join(e.config.LocalPath, "*", "wal", "*.wal"))
	if err != nil {
		return fmt.Errorf("scan wal dirs: %w", err)
	}
	// Group surviving (uncommitted) segments by namespace, in row order.
	byNS := map[string][]*segment{}
	damaged := map[string]damagedWALs{}
	var stale, empty, unreadable int
	sort.Strings(matches) // {rowStart}.wal zero-padded ⇒ lexical = row order
	for _, path := range matches {
		got := e.recoverSegment(ctx, walFileNamespace(path), path)
		switch {
		case got.segment != nil:
			byNS[got.namespace] = append(byNS[got.namespace], got.segment)
		case got.damage != nil:
			damaged[got.namespace] = append(damaged[got.namespace], got.damage)
			unreadable++
		case got.stale:
			stale++
		default:
			empty++
		}
	}

	for ns, files := range damaged {
		e.markDamaged(ns, files)
	}

	var resumed, requeued, recoveredRows int
	for ns, segs := range byNS {
		sort.Slice(segs, func(i, j int) bool { return segs[i].startRow() < segs[j].startRow() })
		e.clipRefusedRows(ns, segs)
		h, _ := e.nsHandleFor(ns, true)
		// Highest rowStart resumes as ACTIVE; earlier ones are frozen pending segments.
		active := segs[len(segs)-1]
		pending := segs[:len(segs)-1]
		for _, s := range pending {
			s.freeze()
		}
		h.view.Store(&nsView{pending: append([]*segment{}, pending...), active: active})
		e.sealUnderBlocks(ctx, ns)
		e.enforceFloor(ns, h) // bound resident memory if many segments were recovered
		// Hand recovered pending segments to the seal scheduler (FIFO).
		if len(pending) > 0 {
			e.seal.enqueue(ctx, ns, h)
			requeued++
		}
		recoveredRows += active.rowCount
		for _, s := range pending {
			recoveredRows += s.rowCount
		}
		resumed++
	}
	if e.metrics != nil {
		e.metrics.RecoveredRows.Add(int64(recoveredRows))
		e.metrics.RecoveryNanos.Store(int64(time.Since(recoveryStart)))
	}
	if resumed+stale+empty+unreadable > 0 {
		e.logger.Info("wal recovery complete",
			"namespaces_resumed", resumed, "pending_requeued", requeued, "stale_deleted", stale, "empty_deleted", empty, "unreadable_kept", unreadable,
			"recovered_rows", recoveredRows, "elapsed_ms", time.Since(recoveryStart).Milliseconds())
	}
	return nil
}

// startWALSweeper launches the background goroutine that rotates active segments
// older than SegmentMaxAge, so low-traffic namespaces still seal (bounding the
// unsealed tail and crash-recovery time). No-op when SegmentMaxAge <= 0.
func (e *Engine) startWALSweeper() {
	if e.config.SegmentMaxAge <= 0 {
		return
	}
	e.walStop = make(chan struct{})
	e.walDone = make(chan struct{})
	interval := e.config.SegmentMaxAge / 2
	if interval < time.Second {
		interval = time.Second
	}
	go func() {
		defer close(e.walDone)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-e.walStop:
				return
			case <-t.C:
				e.sweepAgedSegments(context.Background())
			}
		}
	}()
}

// minSealBytes is the OTHER gate an age-triggered rotation may pass, beside
// FlushThreshold rows (RFC-0022 D-M8). A segment holding at least this many
// unsealed payload bytes is worth a block whatever its row count.
//
// The row gate alone is a hole the write budget turns into an outage: with
// large rows an idle namespace can sit on tens of MiB in far fewer than
// FlushThreshold (1,000) rows, and nothing rotates it — not the byte
// rotation thresholds (it is under SegmentMaxBytes), not the age sweep (it
// is under the row gate), and not a new append, because there are none. A
// handful of such namespaces pin the whole member-wide write budget, every
// client append is refused with ErrOverWriteBudget, and the Retry-After
// that refusal carries can never come true: nothing but a restart clears
// it. A cordoned namespace is the same shape — cordon stops appends, and
// appends were the only thing left that could rotate it.
//
// 1 MiB, because FlushThreshold exists to stop a near-idle namespace
// sealing TINY blocks, and a megabyte is not tiny. The two gates are an OR:
// a few small rows still wait for FlushThreshold exactly as before.
//
// Many namespaces of a few small rows are the same hole seen from the other
// side, and no fixed gate closes it: any gate leaves something below it.
// budget_relief.go closes it, by what the budget holds and not by the size of
// one segment.
const minSealBytes = 1 << 20

// sweepAgedSegments rotates (freeze + async-seal) every active segment past
// SegmentMaxAge that holds either at least FlushThreshold rows or at least
// minSealBytes of unsealed payload — the row gate so a near-idle namespace
// does not seal tiny blocks, the byte gate so a near-idle namespace of LARGE
// rows cannot hold the write budget forever (see minSealBytes). It also
// re-nudges the sealer for any namespace still carrying pending segments, so
// a head whose seal gave up after maxSealAttempts is retried on the next
// sweep instead of holding its bytes until the process restarts.
//
// This runs in the engine, which has no notion of cordon (that lives in the
// node layer and gates the HTTP route), so a cordoned namespace's aged tail
// is swept exactly like any other — which is the point: cordon must not be
// a way to pin budget.
func (e *Engine) sweepAgedSegments(ctx context.Context) {
	var aged, stuck []string
	e.segments.Range(func(k, v any) bool {
		h := v.(*nsHandle)
		view := h.view.Load()
		if active := view.activeOrNil(); active != nil {
			// A failed file does not wait for its age or its size: its rows
			// need a durable copy now, also when no append comes to ask.
			if active.failed() {
				aged = append(aged, k.(string))
				return true
			}
			if active.age() >= e.config.SegmentMaxAge && (active.rows() >= e.minSealRows() || active.bytes() >= minSealBytes) {
				aged = append(aged, k.(string))
				return true
			}
		}
		if view != nil && len(view.pending) > 0 {
			stuck = append(stuck, k.(string))
		}
		return true
	})
	for _, ns := range aged {
		e.rotateActive(ctx, ns)
	}
	for _, ns := range stuck {
		// A pending list that is still here a whole sweep later is either
		// mid-drain (the nudge coalesces away, costing nothing) or a head
		// that gave up. drainSeals re-reads pending[0] under sealMu and
		// returns at once when there is nothing to do, so this is safe to
		// call unconditionally.
		if h, ok := e.nsHandleFor(ns, false); ok {
			e.seal.enqueue(ctx, ns, h)
		}
	}
}

// rotateActive freezes a namespace's active segment (if non-empty) and hands it to
// the sealer, opening a fresh active. Used by the age sweeper. Acquires the write
// lock. It takes no view of cordon: the engine has none, and an aged tail must
// rotate whether or not the node layer is refusing new appends for it.
func (e *Engine) rotateActive(ctx context.Context, namespace string) {
	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()
	h, ok := e.nsHandleFor(namespace, false)
	if !ok {
		return
	}
	if err := e.clearFailedWAL(ctx, namespace, h); err != nil {
		e.logger.Warn("wal: the rows of a failed wal file are not sealed yet; the next sweep tries again", "namespace", namespace, "error", err)
		return
	}
	v := h.view.Load()
	if v == nil || v.active == nil || v.active.rows() == 0 {
		return
	}
	e.rotate(ctx, namespace, h, v.active)
}

// minSealRows is the minimum row count an age-triggered rotation will seal.
func (e *Engine) minSealRows() int {
	if e.config.FlushThreshold > 0 {
		return e.config.FlushThreshold
	}
	return 1
}

// stopWALSweeper stops the background sweeper and waits for it to exit.
func (e *Engine) stopWALSweeper() {
	if e.walStop == nil {
		return
	}
	close(e.walStop)
	<-e.walDone
	e.walStop = nil
}

// forceRotate seals a namespace's entire unsealed tail (pending + active)
// synchronously and IN-LINE (no async handoff), returning only once every row is a
// committed Parquet block — or an error if a seal fails. Used by Snapshot so the
// published set includes the tail. Acquires the write lock.
func (e *Engine) forceRotate(ctx context.Context, namespace string) error {
	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()
	return e.forceRotateLocked(ctx, namespace)
}

// forceRotateLocked is forceRotate's body for a caller that already holds the
// namespace lock (SealTail needs the lock to stay held while it reads the head).
func (e *Engine) forceRotateLocked(ctx context.Context, namespace string) error {
	h, ok := e.nsHandleFor(namespace, false)
	if !ok {
		return nil
	}

	// First the segments with a failed WAL, so that what is left below is an
	// active whose file holds its own rows and nothing else.
	if err := e.clearFailedWAL(ctx, namespace, h); err != nil {
		return fmt.Errorf("force rotate: %w", err)
	}

	// Freeze the active segment into pending, then seal the whole tail INLINE in
	// FIFO order — no async handoff, no waiting on the sealer (so a permanently
	// failing seal returns an error instead of hanging Snapshot).
	var dropped *segment
	h.viewMu.Lock()
	v := h.view.Load()
	if v == nil || (len(v.pending) == 0 && v.active == nil) {
		h.viewMu.Unlock()
		return nil
	}
	if v.active != nil && v.active.rows() > 0 {
		v.active.freeze()
		np := make([]*segment, 0, len(v.pending)+1)
		np = append(np, v.pending...)
		np = append(np, v.active)
		h.view.Store(&nsView{pending: np, active: nil})
	} else if v.active != nil {
		// empty active: drop it so a fresh one opens on the next append.
		// It holds no reservation: a refused append gives its own back.
		// This is for a reservation that some other path leaves, because
		// dropping the segment would orphan it (RFC-0022 D-M8).
		e.dropSegmentsBudget(v.active)
		h.view.Store(&nsView{pending: v.pending, active: nil})
		dropped = v.active
	}
	h.viewMu.Unlock()

	// The dropped empty active still has its WAL file, named by its first row.
	// The next append opens a fresh active at the same row (the sealed row
	// count), and wal.Create refuses an existing file, so that append would
	// fail with "file exists". A rotation leaves exactly such an empty active
	// behind. Its file holds no row, so remove it.
	if dropped != nil {
		walPath := dropped.path()
		if err := dropped.closeWAL(); err != nil {
			e.logger.Warn("wal: close of an empty active failed", "namespace", namespace, "error", err)
		}

		if err := os.Remove(walPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("force rotate: remove empty wal %s: %w", walPath, err)
		}
	}

	for {
		progressed, err := e.sealHead(ctx, namespace, h)
		if err != nil {
			return fmt.Errorf("force rotate: seal: %w", err)
		}
		if !progressed {
			return nil
		}
	}
}

// sealAllSegments freezes every namespace's active segment and seals every
// pending one, at shutdown. Namespaces are sealed CONCURRENTLY, bounded by
// GOMAXPROCS (PERF-7): a member with a few hundred
// namespaces, each with a live tail, took seconds per namespace serially
// and overran the pod's grace period, so the kubelet killed it mid-seal
// and the next start replayed every tail from WAL. Each namespace's work
// is independent — its own namespace lock, its own sealMu — and the block
// writes are what take the time, so parallelism is real. The sealer was
// stopped before this runs, so no worker races the async path.
func (e *Engine) sealAllSegments(ctx context.Context) {
	var nss []string
	e.segments.Range(func(k, _ any) bool {
		nss = append(nss, k.(string))
		return true
	})

	workers := min(len(nss), max(runtime.GOMAXPROCS(0), 1))
	if workers == 0 {
		return
	}

	queue := make(chan string)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ns := range queue {
				e.sealNamespaceOnClose(ctx, ns)
			}
		}()
	}
	for _, ns := range nss {
		queue <- ns
	}
	close(queue)
	wg.Wait()
}

// sealNamespaceOnClose is one namespace's share of sealAllSegments: freeze
// the active segment into pending, then drain the pending list through
// sealHead under the namespace lock.
func (e *Engine) sealNamespaceOnClose(ctx context.Context, ns string) {
	lock := e.getNamespaceLock(ns)
	h, ok := e.nsHandleFor(ns, false)
	if !ok {
		return
	}
	lock.Lock()
	defer lock.Unlock()
	if err := e.clearFailedWAL(ctx, ns, h); err != nil {
		e.logger.Error("wal: the rows of a failed wal file are not sealed on close; rows of a refused append can come back at the next start", "namespace", ns, "error", err)
	}
	// Freeze the active segment into pending so sealHead drains the entire tail.
	h.viewMu.Lock()
	if v := h.view.Load(); v != nil && v.active != nil {
		if v.active.rows() > 0 {
			v.active.freeze()
			np := make([]*segment, 0, len(v.pending)+1)
			np = append(np, v.pending...)
			np = append(np, v.active)
			h.view.Store(&nsView{pending: np, active: nil})
		} else {
			// See forceRotate's twin of this branch for why an
			// empty active can still hold write budget.
			e.dropSegmentsBudget(v.active)
			h.view.Store(&nsView{pending: v.pending, active: nil})
		}
	}
	h.viewMu.Unlock()
	for {
		progressed, err := e.sealHead(ctx, ns, h)
		if err != nil {
			e.logger.Warn("wal: seal on close failed; tail stays in WAL (recoverable)", "namespace", ns, "error", err)
			return
		}
		if !progressed {
			return
		}
	}
}

// recoverNamespace is per-namespace recovery: rebuild ONE namespace's
// live WAL state (segments, memtables, view) from its on-disk files —
// the same replay/classify/assemble steps recoverWAL runs for the whole
// engine at start, scoped so runtime surgery (truncate-to-fork) can
// tear a namespace down and stand it back up. The caller holds the
// namespace lock and has already closed/removed the old handle.
func (e *Engine) recoverNamespace(ctx context.Context, namespace string) error {
	e.removeStagedWALs(e.walDir(namespace))
	matches, err := filepath.Glob(filepath.Join(e.walDir(namespace), "*.wal"))
	if err != nil {
		return fmt.Errorf("scan wal dir: %w", err)
	}

	sort.Strings(matches)
	var segs []*segment
	var damaged damagedWALs
	for _, path := range matches {
		got := e.recoverSegment(ctx, namespace, path)
		if got.segment != nil {
			segs = append(segs, got.segment)
		}
		if got.damage != nil {
			damaged = append(damaged, got.damage)
		}
	}

	e.markDamaged(namespace, damaged)
	if len(segs) == 0 {
		return nil // nothing unsealed survived — manifest is the whole truth
	}

	sort.Slice(segs, func(i, j int) bool { return segs[i].startRow() < segs[j].startRow() })
	e.clipRefusedRows(namespace, segs)
	h, _ := e.nsHandleFor(namespace, true)
	active := segs[len(segs)-1]
	pending := segs[:len(segs)-1]
	for _, s := range pending {
		s.freeze()
	}

	h.view.Store(&nsView{pending: append([]*segment{}, pending...), active: active})
	e.sealUnderBlocks(ctx, namespace)
	e.enforceFloor(namespace, h)
	if len(pending) > 0 {
		e.seal.enqueue(ctx, namespace, h)
	}

	return nil
}

// SyncNamespace fsyncs every unsealed segment of the namespace now — the
// sync-mode durability point (RFC-0005 §11): a sync append calls this after
// its Append returns and before waiting on the replication quorum, so
// "leader durable" is a fact, not a ≤WALSyncInterval promise. No-op (nil)
// when the namespace has no unsealed tail.
//
// Every segment, not only the active one: the caller's Append may have
// rotated, in which case its rows sit in the newest FROZEN segment and the
// active one is empty — syncing only the active segment claimed durability
// for rows that were never fsynced (STAB-ENG-1's second defect). A frozen
// segment's fsync is cheap (its bytes are already flushed) and a retired one
// is skipped inside sync (its rows are a committed block).
//
// An error does not take rows back: the append before it was accepted, its
// rows are readable and will be sealed from memory (wal_failed.go). A caller
// that sends them again appends them a second time.
//
// It takes no namespace lock: each segment's walMu serializes this fsync
// against the appender's buffered write and the sealer's close, which is
// what makes it safe to call while appends continue.
func (e *Engine) SyncNamespace(ctx context.Context, namespace string) error {
	if err := ValidateNamespace(namespace); err != nil {
		return err
	}

	done, err := e.enter()
	if err != nil {
		return err
	}

	defer done()
	for _, sg := range e.loadView(namespace).allSegments() {
		if err := sg.sync(); err != nil {
			e.reportFailedWAL(namespace, sg, err)
			return fmt.Errorf("sync namespace %q segment at row %d: %w", namespace, sg.startRow(), err)
		}
	}

	return nil
}
