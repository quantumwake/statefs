package engine

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// segState is a segment's lifecycle position (RFC §6.3).
type segState int32

// The two segment lifecycle states: a segment is ACTIVE while it accepts
// appends and SEALING once frozen at rotation (immutable, awaiting migration
// into a Parquet block).
const (
	segActive  segState = iota // accepting appends
	segSealing                 // frozen (no more writes); being migrated to a Parquet block
)

// segment is one namespace's unsealed segment: a durable WAL plus an in-memory
// memtable. The ACTIVE segment accepts appends, serialized by the engine's
// per-namespace write lock (single writer); the memtable is additionally guarded
// by mu so lock-free tail reads stay race-safe while an append mutates it. Once
// rotated, a segment is FROZEN (segSealing) — immutable — so the background sealer
// and readers touch it with no lock (RFC §6.3 freeze-on-rotate).
//
// The memtable is a list of appended batches ([][]types.Record) rather than one
// growing slice: appending a batch is O(1) (append the slice header) with no
// per-append O(n) recopy of the whole memtable. It is bounded by the rotation
// thresholds, so a sub-range read copies at most one segment's worth of rows.
type segment struct {
	// walMu serializes every call on w. wal.Writer is a plain single-owner
	// type (one bufio.Writer, no lock), and three parties reach it: the
	// appender (appendWAL/flush/sync, under the namespace write lock), the
	// sealer (closeWAL, under sealMu) and a sync-mode append's SyncNamespace,
	// which holds neither. Without this lock a SyncNamespace flush ran
	// concurrently with an append's bufio write and corrupted acknowledged
	// rows on disk (STAB-ENG-1). walClosed makes a
	// sync or flush on a retired segment a no-op instead of an error: retired
	// means its rows are a committed block, so they are already durable.
	walMu     sync.Mutex
	w         *wal.Writer
	walClosed bool
	// walFailed is set by the first write, sync or close of w that failed, and
	// never cleared: the file is not a source of truth from then on
	// (wal_failed.go). Atomic, because each append asks it with no lock.
	// failReport logs that failure once.
	walFailed  atomic.Bool
	failReport sync.Once
	rowStart   int64 // global row index of this segment's first row

	state segState // ACTIVE while writable, SEALING once frozen; read/written under the ns write lock

	mu       sync.RWMutex
	batches  [][]types.Record
	rowCount int
	memBytes int64 // running payload-byte estimate (0 once evicted); memory/byte guards

	// writeBudgetBytes is this segment's cumulative reservation against the
	// engine's member-wide write budget (write_budget.go, RFC-0022 D-M8).
	// Unlike memBytes it is NEVER zeroed by evict(): WAL-floor eviction
	// drops the segment's rows from the Go heap, but they are still
	// UNSEALED, and the write budget tracks unsealed bytes, not resident
	// bytes. Released exactly once, in full, when the segment retires
	// (retireHead) or its namespace is deleted (DeleteNamespace).
	writeBudgetBytes int64
	// writeCharges is the part of writeBudgetBytes that clients wrote: one
	// total for each identity and tenant, however many appends made it. A
	// replica apply and a recovered tail add to writeBudgetBytes and leave
	// this empty. takeWriteBudget hands both out once.
	writeCharges map[writeHolder]int64

	// WAL-floor (RFC §6.13): once a frozen segment is evicted, its rows are dropped
	// from memory (batches=nil) and served via the pread reader instead. rowCount is
	// retained so the view's totals/watermark are unaffected.
	//
	// INVARIANT: evicted ⇒ reader != nil. evict() and closeReader() update both
	// fields together under the write lock, so a reader holding the RLock never sees
	// evicted==true with a nil reader (which would nil-panic). retired guards against
	// evicting a segment the sealer is concurrently retiring (fd leak).
	evicted bool
	retired bool
	reader  *wal.Reader

	openedAt time.Time
	lastSync time.Time // last WAL fsync (for WALSync=="interval")
}

// evict drops a frozen segment's in-memory rows, serving subsequent reads from the
// WAL via the given pread reader. No-op (and closes r) if the segment has already
// been retired — otherwise the freshly opened fd would be assigned to a segment no
// longer in any view and never closed.
func (s *segment) evict(r *wal.Reader) {
	s.mu.Lock()
	if s.retired {
		s.mu.Unlock()
		_ = r.Close()
		return
	}
	s.batches = nil
	s.memBytes = 0
	s.evicted = true
	s.reader = r
	s.mu.Unlock()
}

// isEvicted reports whether the segment's rows have been spilled to the WAL.
func (s *segment) isEvicted() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.evicted
}

// closeReader retires the segment: it closes the WAL-floor pread reader (if any) and
// clears the evicted flag so a reader holding a stale reference falls through to the
// (now-empty) resident path and re-resolves to the committed block, instead of
// dereferencing a nil reader. Called on seal-retire and delete.
func (s *segment) closeReader() {
	s.mu.Lock()
	s.retired = true
	r := s.reader
	s.reader = nil
	s.evicted = false
	s.mu.Unlock()
	if r != nil {
		_ = r.Close()
	}
}

// freeze marks the segment SEALING: it will accept no further appends. Called by
// the appender under the ns write lock at rotation; after this the segment is
// immutable and safe to read/migrate without the write lock.
func (s *segment) freeze() { s.state = segSealing }

// startRow returns the global row index of this segment's first row.
func (s *segment) startRow() int64 { return s.rowStart }

// nextRow returns the global row index one past this segment's last row
// (startRow + current memtable rows) — the resume point for the next segment.
func (s *segment) nextRow() int64 { return s.rowStart + int64(s.rows()) }

// age reports how long ago this segment was opened (for age-based rotation).
func (s *segment) age() time.Duration { return time.Since(s.openedAt) }

// path returns the segment's WAL file path.
func (s *segment) path() string { return s.w.Path() }

// appendWAL writes records to the segment's WAL buffer, returning the payload
// byte size. The caller holds the ns write lock (single appender); walMu is
// what keeps the write apart from a concurrent SyncNamespace flush. Pair with
// (*segment).append to mirror the same records into the memtable.
func (s *segment) appendWAL(records []types.Record) (int64, error) {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if s.walClosed {
		return 0, errSegmentRetired
	}

	n, err := s.w.Append(records)
	return n, s.noteWAL(err)
}

// noteWAL marks the segment when err is a failure of its WAL file, and
// answers err. The caller holds walMu.
func (s *segment) noteWAL(err error) error {
	if err != nil {
		s.walFailed.Store(true)
	}

	return err
}

// failed reports whether the segment's WAL file failed (wal_failed.go).
func (s *segment) failed() bool { return s.walFailed.Load() }

// flush pushes buffered WAL bytes to the OS without an fsync (WALSync=off/rotate,
// or the between-tick path of WALSync=interval). A retired segment has nothing
// left to flush.
func (s *segment) flush() error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if s.walClosed {
		return nil
	}

	return s.noteWAL(s.w.Flush())
}

// sync fsyncs the WAL and records the sync time (for the interval policy). The
// segment owns lastSync — callers never touch it directly. On a retired
// segment it is a no-op: its rows are a committed block, already durable.
func (s *segment) sync() error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if s.walClosed {
		return nil
	}

	if err := s.w.Sync(); err != nil {
		return s.noteWAL(err)
	}

	s.lastSync = time.Now()
	return nil
}

// syncedWithin reports whether the segment was fsynced within d (the interval
// policy skips a sync when true).
func (s *segment) syncedWithin(d time.Duration) bool {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	return time.Since(s.lastSync) < d
}

// lastSyncAt is when the segment's WAL was last fsynced (its open time until
// the first sync). For tests that pin which segments a sync reached.
func (s *segment) lastSyncAt() time.Time {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	return s.lastSync
}

// closeWAL closes the segment's WAL writer (on seal-retire and namespace
// delete). Idempotent: a second close is a no-op, and every later flush or
// sync on the segment is too.
func (s *segment) closeWAL() error {
	s.walMu.Lock()
	defer s.walMu.Unlock()
	if s.walClosed {
		return nil
	}

	s.walClosed = true
	return s.noteWAL(s.w.Close())
}

// errSegmentRetired is an append on a segment whose WAL is closed. It cannot
// happen through Append (only the ACTIVE segment is appended to, and only a
// frozen one retires); it is a guard, not a path.
var errSegmentRetired = errors.New("engine: append on a retired segment")

// append records to the memtable. The caller must already hold the engine's
// per-namespace write lock AND have durably written the same records to the WAL.
// payloadBytes is the WAL payload size of this batch (used for byte/memory guards).
func (s *segment) append(records []types.Record, payloadBytes int64) {
	s.mu.Lock()
	s.batches = append(s.batches, records)
	s.rowCount += len(records)
	s.memBytes += payloadBytes
	s.mu.Unlock()
}

// dropLast cuts the last n rows off a segment that recovery just built (one
// batch, nothing reads it yet).
func (s *segment) dropLast(n int) {
	s.rowCount -= n
	s.batches[0] = s.batches[0][:s.rowCount:s.rowCount]
}

// reserveWriteBudget adds n to this segment's cumulative write-budget
// reservation (write_budget.go) — called once per accepted append,
// alongside memBytes. See the writeBudgetBytes field comment for why it is
// tracked separately from memBytes rather than reusing it.
func (s *segment) reserveWriteBudget(n int64, h writeHolder) {
	s.mu.Lock()
	s.writeBudgetBytes += n
	if h != (writeHolder{}) {
		if s.writeCharges == nil {
			s.writeCharges = map[writeHolder]int64{}
		}
		s.writeCharges[h] += n
	}
	s.mu.Unlock()
}

// releaseWriteBudget undoes a reserveWriteBudget call whose WAL write or sync
// then failed. The rows are refused, so they are not durable, and the
// reservation must not outlive the failed attempt. appendWALLocked is the
// only caller.
func (s *segment) releaseWriteBudget(n int64, h writeHolder) {
	s.mu.Lock()
	s.writeBudgetBytes -= n
	if left := s.writeCharges[h] - n; left > 0 {
		s.writeCharges[h] = left
	} else {
		delete(s.writeCharges, h) // also when the map is nil
	}
	s.mu.Unlock()
}

// takeWriteBudget zeroes this segment's write-budget reservation and answers
// what it was. It is the ONLY way a reservation is given back, and it is
// idempotent by construction: a second caller sees 0, and writeBudget.release
// ignores 0. That matters because the engine-wide counter is shared —
// releasing the same segment twice would not merely floor at zero, it would
// subtract a live namespace's reservation and silently widen the budget for
// every writer on the member. The seal path (retireHead) and the drop paths
// (DeleteNamespace, TruncateToFork, dropCoveredTail, a rotated-away
// empty active) can genuinely race: the async sealer holds only sealMu, never
// the per-namespace write lock the drop paths hold (wal_view.go's sealMu
// comment). Pinned by TestWriteBudgetDeleteRacingSealReleasesOnce.
func (s *segment) takeWriteBudget() writeReservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := writeReservation{bytes: s.writeBudgetBytes, byHolder: s.writeCharges}
	s.writeBudgetBytes = 0
	s.writeCharges = nil
	return r
}

// eachShare calls f with what this segment holds of each share, an identity
// or a tenant. It may call f more than once for one share.
func (s *segment) eachShare(f func(share writeHolder, n int64)) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for h, n := range s.writeCharges {
		if h.identity != "" {
			f(writeHolder{identity: h.identity}, n)
		}
		if h.tenant != "" {
			f(writeHolder{tenant: h.tenant}, n)
		}
	}
}

// writeBudgetReserved answers this segment's outstanding write-budget
// reservation without taking it — for assertions and logging only; the
// release paths all go through takeWriteBudget.
func (s *segment) writeBudgetReserved() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.writeBudgetBytes
}

// rows returns the number of rows currently in the memtable.
func (s *segment) rows() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rowCount
}

// bytes returns the running payload-byte estimate of the memtable.
func (s *segment) bytes() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.memBytes
}

// readRange returns up to limit records starting at global row index offset.
// offset must be >= rowStart (a row this segment owns); rows before rowStart live
// in sealed blocks. Resident rows are returned as a fresh copy; for an evicted
// (WAL-floor) segment they are pread + decoded from the WAL. Safe to use without
// holding the lock.
func (s *segment) readRange(offset, limit int64) ([]types.Record, error) {
	// Hold the RLock for the whole call — including the pread for an evicted segment
	// — so closeReader (write lock, on seal/retire) waits for in-flight reads and the
	// pread can never hit a just-closed fd. Concurrent reads share the RLock.
	s.mu.RLock()
	defer s.mu.RUnlock()

	local := offset - s.rowStart
	if local < 0 {
		local = 0
	}
	end := local + limit
	if max := int64(s.rowCount); end > max {
		end = max
	}
	if local >= end {
		return nil, nil
	}

	if s.evicted {
		return s.reader.ReadAt(local, end-local) // pread from the WAL
	}

	out := make([]types.Record, 0, end-local)
	var idx int64
	for _, b := range s.batches {
		bn := int64(len(b))
		if idx+bn <= local {
			idx += bn
			continue // batch entirely before the window
		}
		for j := int64(0); j < bn; j++ {
			gi := idx + j
			if gi < local {
				continue
			}
			if gi >= end {
				return out, nil
			}
			out = append(out, b[j])
		}
		idx += bn
	}
	return out, nil
}

// snapshotRecords returns all of the segment's rows in append order (for sealing
// into a Parquet block or a materialize snapshot), plus its first row index and
// count. An evicted segment's rows are pread from the WAL.
func (s *segment) snapshotRecords() ([]types.Record, int64, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock() // held through the pread so closeReader waits (no use-after-close)
	if s.evicted {
		recs, err := s.reader.ReadAt(0, int64(s.rowCount))
		if err == nil && len(recs) != s.rowCount {
			// A short answer would seal a block that claims rows it does not
			// hold, and the WAL file with them would then go.
			err = fmt.Errorf("wal file %s answers %d rows of %d", s.path(), len(recs), s.rowCount)
		}
		return recs, s.rowStart, s.rowCount, err
	}
	out := make([]types.Record, 0, s.rowCount)
	for _, b := range s.batches {
		out = append(out, b...)
	}
	return out, s.rowStart, s.rowCount, nil
}
