package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

// defaultMaxPendingSegments bounds how many frozen (SEALING) segments may await
// the background sealer per namespace before the appender applies backpressure.
const defaultMaxPendingSegments = 4

// maxSealAttempts bounds sealer retries so a persistent failure (e.g. disk full)
// cannot loop forever; after it, the head segment stays frozen in pending — its
// rows remain durable in the WAL and live in the memtable, recoverable on restart.
const maxSealAttempts = 3

// rowMax is "no unsealed segment owns this row" — used as the watermark when a
// namespace has no unsealed tail (everything is sealed into blocks).
const rowMax = int64(1)<<62 - 1

// nsView is an immutable snapshot of a namespace's unsealed segments, published
// via atomic.Pointer for lock-free reads (RCU, RFC §6.8). pending holds frozen
// SEALING segments in FIFO row order (oldest first); active is the current
// writable segment. Everything below the watermark (pending[0].rowStart, or
// active.rowStart when pending is empty) is sealed into immutable Parquet blocks
// and served from the manifest. Segments are contiguous and gap-free by row.
//
// INVARIANT: segments seal, commit (InsertBlock), and retire in strict FIFO row
// order (see sealHead/retireHead). So committed blocks always form a contiguous
// prefix [0, watermark) and the watermark advances without ever leaving a
// committed block stranded above it. Reads query the manifest only below the
// watermark and the memtables at/above it — no gap, no duplicate.
type nsView struct {
	pending []*segment
	active  *segment
}

// watermark is the first unsealed global row index: rows below it are committed
// Parquet blocks (served via the manifest), rows at/above it live in pending or
// active memtables.
func (v *nsView) watermark() int64 {
	if v == nil {
		return rowMax
	}
	if len(v.pending) > 0 {
		return v.pending[0].startRow()
	}
	if v.active != nil {
		return v.active.startRow()
	}
	return rowMax
}

// totalRows returns the namespace's logical row count from the unsealed tail.
// Segments are contiguous with active highest, so the total is simply the active
// segment's end (falling back to the last pending segment, then "no view").
func (v *nsView) totalRows() (int64, bool) {
	if v == nil {
		return 0, false
	}
	if v.active != nil {
		return v.active.nextRow(), true
	}
	if n := len(v.pending); n > 0 {
		last := v.pending[n-1]
		return last.nextRow(), true
	}
	return 0, false
}

// segmentFor returns the unsealed segment owning global row index row, or nil if
// no unsealed segment covers it (row is sealed → read from blocks).
func (v *nsView) segmentFor(row int64) *segment {
	if v == nil {
		return nil
	}
	for _, s := range v.pending {
		if row >= s.startRow() && row < s.nextRow() {
			return s
		}
	}
	if a := v.active; a != nil && row >= a.startRow() && row < a.nextRow() {
		return a
	}
	return nil
}

// activeOrNil returns the active segment, tolerating a nil view.
func (v *nsView) activeOrNil() *segment {
	if v == nil {
		return nil
	}
	return v.active
}

// allSegments returns pending (FIFO) followed by active — every memtable-backed
// segment, for materialize / iteration.
func (v *nsView) allSegments() []*segment {
	if v == nil {
		return nil
	}
	out := make([]*segment, 0, len(v.pending)+1)
	out = append(out, v.pending...)
	if v.active != nil {
		out = append(out, v.active)
	}
	return out
}

// nsHandle holds a namespace's unsealed-segment view plus the synchronization for
// publishing it. The append path serializes via the engine's per-namespace write
// lock (single writer). View *pointer swaps* — rotation by the appender and
// seal-completion by the sealer — serialize via viewMu, held only for the O(1)
// swap (never across WAL/Parquet I/O), so reads stay lock-free. sealMu serializes
// seals of the FIFO head so the async sealer and an inline backpressure /
// forceRotate seal never race on the same segment; it is never held with the
// per-namespace write lock by the async sealer, so there is no lock-order cycle.
type nsHandle struct {
	view   atomic.Pointer[nsView]
	viewMu sync.Mutex
	sealMu sync.Mutex
	// sealQueued coalesces sealer nudges: a producer enqueues this namespace only
	// on the false→true transition, and a worker clears it BEFORE draining, so a
	// rotation during the drain re-enqueues. Bounds the channel to ≤1 entry per
	// namespace and stops a hot namespace from monopolizing the worker pool.
	sealQueued atomic.Bool

	// reliefHold is the UnixNano time before which the write-budget relief
	// leaves this namespace alone (budget_relief.go), because a seal of its
	// FIFO head failed or its active segment could not be rotated. 0 = no
	// failure. A head that seals clears it. The age sweep does not look at
	// it: it retries each pending head on each sweep.
	reliefHold atomic.Int64

	// WAL retention slot (seam 2a.2, see replica_retention.go). floorSet marks a
	// registered replication slot: retireHead then RETAINS sealed segments' WAL
	// files (in retained, FIFO by rowStart) instead of deleting them, until the
	// floor — min durably-written position across the replication group — passes
	// each segment's RowEnd. No slot ⇒ delete-on-seal, exactly as before.
	retainMu sync.Mutex
	retained []*retainedSeg
	floorSet bool
	floor    int64

	// retainUnacked: retain sealed WAL even before the first floor (see
	// Config.WALRetainUnacked).
	retainUnacked bool
}

// newNSHandle constructs an empty handle; retainUnacked seeds the WAL
// retention posture (see Config.WALRetainUnacked).
func newNSHandle(retainUnacked bool) *nsHandle { return &nsHandle{retainUnacked: retainUnacked} }

// nsHandleFor returns the per-namespace handle, creating it when create is true.
func (e *Engine) nsHandleFor(namespace string, create bool) (*nsHandle, bool) {
	if v, ok := e.segments.Load(namespace); ok {
		return v.(*nsHandle), true
	}
	if !create {
		return nil, false
	}
	actual, _ := e.segments.LoadOrStore(namespace, newNSHandle(e.config.WALRetainUnacked))
	return actual.(*nsHandle), true
}

// loadView returns the current immutable view for a namespace (nil if none).
func (e *Engine) loadView(namespace string) *nsView {
	if v, ok := e.segments.Load(namespace); ok {
		return v.(*nsHandle).view.Load()
	}
	return nil
}

// publishView atomically swaps a handle's view under viewMu. mutate receives the
// current view (possibly nil) and returns the replacement.
func (h *nsHandle) publishView(mutate func(*nsView) *nsView) {
	h.viewMu.Lock()
	h.view.Store(mutate(h.view.Load()))
	h.viewMu.Unlock()
}

// ---- background sealer (head-driven, strict FIFO) ----------------------------

// sealReq nudges the background sealer that a namespace has frozen segments to
// migrate. The sealer always seals the *head* of the pending list (lowest rows
// first), so committed blocks form a contiguous prefix and the watermark advances
// cleanly even if a transient seal failure delays the head (RFC §6.3).
type sealReq struct {
	namespace string
	handle    *nsHandle
}

// The sealer scheduling strategies (serial vs pool) live in sealer.go; the shared
// drain mechanics (drainSeals → sealHead → retireHead) stay here.

// drainSeals seals a namespace's pending segments in FIFO order until none remain
// or the head fails maxSealAttempts times (after which it stays pending — durable
// in its WAL, retried on the next rotation/recovery nudge).
func (e *Engine) drainSeals(ctx context.Context, namespace string, h *nsHandle) {
	attempts := 0
	for {
		progressed, err := e.sealHead(ctx, namespace, h)
		if errors.Is(err, ErrWALDamaged) {
			return // it waits for an operator; recovery logged it
		}
		if err != nil {
			attempts++
			if attempts >= maxSealAttempts {
				e.logger.Error("wal sealer: seal failed permanently; head stays pending (recoverable from WAL)",
					"namespace", namespace, "attempts", attempts, "error", err)
				return
			}
			time.Sleep(2 * time.Millisecond)
			continue
		}
		if !progressed {
			return
		}
		attempts = 0
	}
}

// sealHead seals the FIFO head of a namespace's pending list into a Parquet block
// and retires it. Returns (false, nil) when there is nothing to seal. sealMu
// serializes seals per namespace so the async sealer and an inline backpressure /
// forceRotate seal never race on the same head; each re-reads pending[0] under
// sealMu, so a head retired by the other path is simply skipped. progressed=true
// means one segment was sealed + retired.
func (e *Engine) sealHead(ctx context.Context, namespace string, h *nsHandle) (bool, error) {
	h.sealMu.Lock()
	defer h.sealMu.Unlock()

	// A seal can run on the request of a client. When the client leaves during
	// the commit, SQLite answers an error for a block that is in the manifest,
	// and the next try would insert the same rows again.
	ctx = context.WithoutCancel(ctx)

	v := h.view.Load()
	if v == nil || len(v.pending) == 0 {
		return false, nil
	}
	head := v.pending[0]
	if err := e.behindDamage(namespace, head); err != nil {
		h.holdRelief()
		return false, err
	}

	if e.beforeSeal != nil {
		e.beforeSeal() // test seam: hold the head in the SEALING state
	}
	if err := e.sealSegmentToBlock(ctx, namespace, head); err != nil {
		if e.metrics != nil {
			e.metrics.SealFails.Add(1)
		}
		h.holdRelief()
		return false, err
	}
	e.retireHead(namespace, h, head)
	h.reliefHold.Store(0)
	if e.metrics != nil {
		e.metrics.Seals.Add(1)
	}
	return true, nil
}

// sealSegmentToBlock writes a frozen segment's memtable to an immutable Parquet
// block and commits it to the manifest. It touches no view state and takes no
// lock — the segment is frozen (immutable). InsertBlock is the COMMIT POINT:
// after it returns the rows are durably a Parquet block. It is written BEFORE the
// WAL is retired (in retireHead), so recovery can always distinguish a committed
// seal (range covered by a block ⇒ stale WAL) from an uncommitted one (replay).
// Because seals are FIFO, blocks are always inserted in row order — the manifest
// stays a contiguous prefix, which GetNamespaceRowCount and recovery rely on.
//
// The Parquet encode is STREAMED (streamSealBlock, RFC-0022 D-M7), not built
// as one whole-block byte slice: measured on main, appending 82 MiB of ~250
// KiB rows peaked at 883 to 943 MiB of Go heap, because WriteBlock held the
// whole block as one row group in goparquet's buffers, then again as one
// byte slice — a member appending nothing but large rows could be driven out
// of memory by its own seal (security ledger SR-25). Streaming flushes a row
// group every few MiB instead, so peak residency is one row group, not the
// whole segment (213 to 233 MiB for the same run).
func (e *Engine) sealSegmentToBlock(ctx context.Context, namespace string, seg *segment) error {
	records, rowStart, rowCount, err := seg.snapshotRecords()
	if err != nil {
		return fmt.Errorf("seal: read segment records: %w", err)
	}
	if rowCount == 0 {
		return nil
	}
	if e.sealErr != nil { // test seam: inject a seal failure to exercise retry/give-up
		if err := e.sealErr(); err != nil {
			return err
		}
	}

	// Only the rows that no block has: an installed block of the leader, or a
	// try that committed and still answered an error, can hold some already.
	unsealed, err := e.rowsInNoBlock(ctx, namespace, rowStart, rowStart+int64(rowCount))
	if err != nil {
		return fmt.Errorf("seal: %w", err)
	}

	for _, r := range unsealed {
		if err := e.sealRows(ctx, namespace, r.Start, records[r.Start-rowStart:r.End-rowStart]); err != nil {
			return err
		}
	}

	return nil
}

// sealRows writes records, which start at position rowStart, as one block and
// commits it.
func (e *Engine) sealRows(ctx context.Context, namespace string, rowStart int64, records []types.Record) error {
	rowCount := len(records)
	blockID := uuid.New().String()
	path := blockPath(namespace, blockID)
	written, err := e.streamSealBlock(ctx, namespace, path, records)
	if err != nil {
		return fmt.Errorf("seal: write block: %w", err)
	}

	block := &types.Block{
		ID:        blockID,
		Namespace: namespace,
		Tier:      types.TierLocal,
		Path:      path,
		RowStart:  rowStart,
		RowEnd:    rowStart + int64(rowCount) - 1,
		RowCount:  rowCount,
		Status:    types.BlockStatusActive,
		CreatedAt: time.Now().UTC(),
		ByteSize:  written,
	}
	if err := e.manifest.InsertBlock(ctx, block); err != nil { // COMMIT POINT
		return fmt.Errorf("seal: register block: %w", err)
	}

	// Metering: add the sealed bytes to the namespace's running counter
	// (incremental by design — the read side never rescans the manifest).
	e.addSealedBlock(namespace, block.RowEnd, written)
	e.indexOnSeal(ctx, namespace, block.RowStart, block.RowEnd)
	e.logger.Debug("wal: sealed segment",
		"namespace", namespace, "block_id", blockID, "rows", rowCount, "bytes", written,
		"row_range", fmt.Sprintf("[%d, %d]", block.RowStart, block.RowEnd))
	return nil
}

// defaultSealRowGroupBytes is the byte target streamSealBlock flushes a row
// group at when Config.SealRowGroupBytes is unset. Unlike
// BlockLoadBudgetBytes, 0 here means "use this default", never "unbounded" —
// sealing a segment as one row group is exactly the defect D-M7 fixes, so
// there is no "off" setting to fall back to.
const defaultSealRowGroupBytes = 8 << 20

// sealRowGroupBytes answers the configured seal row-group byte target
// (Config.SealRowGroupBytes), or defaultSealRowGroupBytes when it is <= 0.
func (e *Engine) sealRowGroupBytes() int64 {
	if e.config.SealRowGroupBytes > 0 {
		return e.config.SealRowGroupBytes
	}
	return defaultSealRowGroupBytes
}

// streamSealBlock writes records to path on the local tier through a
// streaming parquet encoder (RFC-0022 D-M7): records are encoded straight
// into an io.Pipe that e.local.Write reads from and streams to disk
// (LocalStorage.Write is itself a plain io.Copy, pkg/tier/local.go), the
// same pipe-into-tier-Write shape pkg/compaction's streamMerge already uses
// for a merged block — reused here rather than forked. The whole encoded
// block is never held in memory at once: peak residency is one row group's
// column buffers (bounded by sealRowGroupBytes) plus the source records
// (already in memory from snapshotRecords, unavoidable — they are read from
// the WAL/memtable once, not re-read per row group). Answers the exact
// bytes written, read back from the tier Write's own count — WriteBlock's
// approach of measuring len(data) on a whole in-memory buffer no longer
// applies since there is no such buffer.
//
// A freshly sealed LOCAL block is no longer pushed into e.cache here (the
// old code's e.cache.Put(path, data), now impossible without holding the
// whole block again). This changes nothing observable: the primary read
// path for a LOCAL-tier block reads it through its OPEN FILE
// (readBlockFileRecords/ReadBlockAt, RFC-0022 D-M6), never through e.cache;
// and e.cache itself is nil unless Config.MemCacheEnabled is set, which no
// statefs-member deployment does (loadBlockData's doc comment, read.go). An
// embedder that DOES enable the in-memory cache simply warms it on the
// block's first read instead of at seal time — a colder first read, not a
// correctness gap.
func (e *Engine) streamSealBlock(ctx context.Context, namespace, path string, records []types.Record) (int64, error) {
	columns, report := parquet.Discover(records)
	e.noteMixedColumns(namespace, path, report)

	pr, pw := io.Pipe()
	encErr := make(chan error, 1)
	go func() {
		encErr <- streamEncodeRecords(pw, columns, records, e.sealRowGroupBytes())
	}()

	written, werr := e.local.Write(ctx, path, pr)
	// Close the read end once the tier is done. If Write returned early
	// without draining (e.g. a disk error mid-copy), this makes the
	// encoder's pending pw.Write return so the goroutine above unblocks and
	// reports on encErr — otherwise it (and the receive below) would
	// deadlock. Mirrors pkg/compaction's identical pipe teardown
	// (compactor.go's mergeBatch).
	pr.CloseWithError(werr)
	if err := <-encErr; err != nil {
		_ = e.local.Delete(ctx, path)
		return 0, err
	}
	if werr != nil {
		_ = e.local.Delete(ctx, path)
		return 0, fmt.Errorf("write local: %w", werr)
	}
	return written, nil
}

// streamEncodeRecords writes records to a streaming parquet encoder over pw,
// flushing a row group every maxRowGroupBytes estimated bytes in addition to
// the writer's own row-count trigger (parquet.WithMaxRowGroupBytes). It
// always closes pw — with the error, if any — so the tier's Read on the
// other end of the pipe unblocks instead of hanging on a half-written file.
func streamEncodeRecords(pw *io.PipeWriter, columns []types.ColumnInfo, records []types.Record, maxRowGroupBytes int64) error {
	sw, err := parquet.NewStreamingWriter(pw, columns, 0, parquet.WithMaxRowGroupBytes(maxRowGroupBytes))
	if err != nil {
		pw.CloseWithError(err)
		return err
	}
	if err := sw.WriteRecords(records); err != nil {
		pw.CloseWithError(err)
		return err
	}
	if err := sw.Close(); err != nil {
		pw.CloseWithError(err)
		return err
	}
	return pw.Close()
}

// retireHead removes the FIFO head (now committed) from the view — advancing the
// watermark over its range — and deletes its WAL. Because seals are FIFO the head
// is always the lowest-row unsealed segment, so dropping it keeps committed blocks
// a contiguous prefix: reads switch from its memtable to the committed block with
// no gap or duplicate. Called only under sealMu (so pending[0] is stable here).
func (e *Engine) retireHead(namespace string, h *nsHandle, head *segment) {
	// RFC-0022 D-M8: head's rows are now a committed Parquet block — give
	// back its whole write-budget reservation. Done first and unconditionally
	// (retireHead runs at most once per segment, only from sealHead right
	// after a successful seal) so nothing below can skip it on an early
	// return and leak the reservation forever.
	e.writeBudget.release(head.takeWriteBudget())

	// With a replication slot active, RETAIN the sealed WAL file for replica
	// catch-up (seam 2a.2) — it will coexist with its Parquet block until the
	// replication floor passes its RowEnd. The writer is flush-closed and the
	// retained entry registered BEFORE the view swap, so the instant the
	// watermark advances a ReplicaCursor finds the (fully flushed) retained file
	// — no torn tail, no coverage gap. Closing the writer early is safe: the
	// segment is frozen (no appends) and reads go through the memtable / pread
	// reader, never the writer.
	// Floor re-checked at retire time (see retainDecision): a segment the
	// replication floor already covers is deleted, never retained.
	rows := head.rows() // stable: the segment is frozen
	retain := h.retainDecision(head.startRow() + int64(rows) - 1)
	walPath := head.path()
	if retain {
		if err := head.closeWAL(); err != nil {
			e.logger.Warn("wal: close on seal failed", "namespace", namespace, "error", err)
		}
	}
	// A file whose write, sync or close failed is not kept: a follower that
	// needs its rows gets the block instead (wal_failed.go).
	if head.failed() {
		retain = false
		e.logger.Info("wal: sealed the rows of a failed wal file from memory",
			"namespace", namespace, "path", walPath, "row_start", head.startRow(), "rows", rows)
	}
	if retain {
		h.appendRetained(&retainedSeg{path: walPath, rowStart: head.startRow(), rowCount: rows})
	}

	h.viewMu.Lock()
	if old := h.view.Load(); old != nil && len(old.pending) > 0 && old.pending[0] == head {
		np := append([]*segment{}, old.pending[1:]...)
		h.view.Store(&nsView{pending: np, active: old.active})
	}
	h.viewMu.Unlock()

	head.closeReader() // release any WAL-floor pread reader
	if retain {
		return
	}
	if err := head.closeWAL(); err != nil {
		e.logger.Warn("wal: close on seal failed", "namespace", namespace, "error", err)
	}
	if err := os.Remove(walPath); err != nil && !os.IsNotExist(err) {
		e.logger.Warn("wal: remove on seal failed", "namespace", namespace, "path", walPath, "error", err)
	}
}

// noteMixedColumns counts in the engine metrics (MixedColumns), at each
// seal, each column the seal typed because the segment held different
// kinds in it (parquet.Report): a string column that holds a non-string
// (stored as its JSON text), a JSON column (a number beside a bool, an
// object or a vector), and a float64 column that rounds an integer with no
// exact float64 (the one value change the column rule allows). It logs each
// (namespace, column, case) once per process: a mixed column stays mixed,
// so a line at every seal would say nothing new.
func (e *Engine) noteMixedColumns(namespace, path string, report parquet.Report) {
	for _, column := range report.Mixed {
		e.metrics.MixedColumns.Add(1)
		if _, logged := e.mixedLogged.LoadOrStore(namespace+"\x00mixed\x00"+column, true); !logged {
			e.logger.Warn("seal: a column holds values of different kinds; a string column keeps each other value as its JSON text, otherwise a JSON column keeps every value",
				"namespace", namespace, "block", path, "column", column)
		}
	}

	for _, column := range report.Rounded {
		e.metrics.MixedColumns.Add(1)
		if _, logged := e.mixedLogged.LoadOrStore(namespace+"\x00rounded\x00"+column, true); !logged {
			e.logger.Warn("seal: a column holds fractions and integers beyond 2^53; the float64 column rounds those integers",
				"namespace", namespace, "block", path, "column", column)
		}
	}
}

// forgetMixedColumns drops the namespace's noteMixedColumns keys, here and
// in the compactor, so the log-once map holds keys only for namespaces that
// exist: a deleted namespace's keys go, and a namespace made again under
// the same name logs its mixed columns again.
func (e *Engine) forgetMixedColumns(namespace string) {
	forgetNamespaceKeys(&e.mixedLogged, namespace)
	if e.compactor != nil {
		e.compactor.ForgetNamespace(namespace)
	}
}

// forgetNamespaceKeys deletes every key of keys that starts with the
// namespace and the separator noteMixedColumns writes after it.
func forgetNamespaceKeys(keys *sync.Map, namespace string) {
	prefix := namespace + "\x00"
	keys.Range(func(key, _ any) bool {
		if strings.HasPrefix(key.(string), prefix) {
			keys.Delete(key)
		}
		return true
	})
}
