// write_budget.go — the member-wide write budget (RFC-0022 D-M8, security
// ledger SR-25): a member can be driven out of memory by perfectly legal
// appends of large rows, because nothing bounded how many UNSEALED bytes
// (rows accepted into the WAL/memtable but not yet a committed Parquet
// block) could accumulate across a namespace's active + pending segments —
// let alone across every namespace on the member. Measured on main: 336
// rows of ~250 KiB (82 MiB total) peaked at 883 MiB of Go heap sealing a
// single segment (see wal_view.go's streamSealBlock for the seal-side half
// of this fix); this file is the OTHER half — admission control in front of
// the WAL so the unsealed tail itself never grows past a budget.
//
// Same ruling as budget.go's block-load budget: refuse, never queue. But
// unlike a block load (one caller, one size, admit-or-refuse), the write
// budget has two kinds of writer: a CLIENT append, which may be refused
// (appendWAL, the door a client's own traffic knocks on), and a REPLICA
// apply (AppendAt), which must never be refused — a follower applies what
// the leader already committed, and refusing that would desync it from the
// leader over its own local memory pressure, not the leader's. So this is
// a plain mutex-guarded counter with two admission entry points
// (tryAdmit/admit), not a semaphore: exact accounting either way, but only
// one of the two paths can say no.
package engine

import (
	"errors"
	"sync"
)

// ErrOverWriteBudget is returned when a client append's WAL payload bytes
// would take the member's running unsealed-bytes total over
// Config.WriteBudgetBytes. Transient in the same sense ErrOverMemoryBudget
// is: once enough unsealed segments seal and retire, the budget has room
// again and a retry can succeed. budget_relief.go makes sure that they do,
// whatever their size. Never returned to a replica apply
// (AppendAt) — see this file's package doc comment.
var ErrOverWriteBudget = errors.New("statefs: over the write memory budget")

// writeBudget bounds the total unsealed bytes (active + pending segments,
// summed across every namespace) this engine may hold at once. A nil
// *writeBudget (built from Config.WriteBudgetBytes <= 0) is DISABLED: every
// method below is then a no-op, so appendWALLocked behaves exactly as it
// did before the budget existed.
type writeBudget struct {
	mu      sync.Mutex
	limit   int64
	current int64

	promised int64         // room given to replica applies that have not written yet (apply_room.go)
	waiting  []*roomWaiter // replica applies that wait for room, the first in first out
	closed   bool          // the engine closed: nobody gets room or waits for it

	refusedTotal int64 // appends refused since the start
	// refusedBytes is the largest append refused since the last takeUse. An
	// append larger than the whole budget is not recorded: no seal can make
	// room for it.
	refusedBytes int64
}

// budgetUse is one look at the budget by the relief (budget_relief.go).
type budgetUse struct {
	limit, held  int64
	refused      int64 // the largest append refused since the last look, 0 = none
	refusedTotal int64
	waiting      int // replica applies that wait for room now
}

// highMark is the use at which small quiet segments start to seal early:
// 3/4 of the budget. The quarter above it is the room for the appends that
// arrive while they seal.
func (u budgetUse) highMark() int64 { return u.limit - u.limit/4 }

// lowMark is the use at which that ends: 1/2 of the budget. The gap
// between the marks is a quarter of the budget, and it must fill again before
// the next small block is made.
func (u budgetUse) lowMark() int64 { return u.limit / 2 }

// newWriteBudget builds a budget of limitBytes, or answers nil (disabled)
// when limitBytes <= 0. Config.Validate rejects a negative value before
// this ever runs, so <= 0 here means exactly zero: "disabled".
func newWriteBudget(limitBytes int64) *writeBudget {
	if limitBytes <= 0 {
		return nil
	}

	return &writeBudget{limit: limitBytes}
}

// tryAdmit reserves size bytes for a CLIENT-driven append, refusing with
// ErrOverWriteBudget if that would take the running total over the budget.
// A disabled budget always admits. size itself exceeding the whole budget
// always refuses (current can only grow from zero, so current+size>limit
// forever); main.go's writeBudgetBytes clamps the configured budget to at
// least APPEND_MAX_BYTES precisely so this cannot arise from ordinary
// traffic on a correctly configured member.
func (b *writeBudget) tryAdmit(size int64) error {
	if b == nil {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current+b.promised+size > b.limit {
		b.noteRefusal(size)
		return ErrOverWriteBudget
	}

	b.current += size
	return nil
}

// noteRefusal records a refused append for the relief. The caller holds mu.
func (b *writeBudget) noteRefusal(size int64) {
	b.refusedTotal++
	if size > b.limit {
		return
	}

	b.refusedBytes = max(b.refusedBytes, size)
}

// takeUse answers the use now and hands over the refusal recorded since the
// last call. A replica apply that waits for room counts as a refusal at each
// call, for as long as it waits: nothing repeats its request.
func (b *writeBudget) takeUse() budgetUse {
	b.mu.Lock()
	defer b.mu.Unlock()
	use := budgetUse{limit: b.limit, held: b.current, refused: b.refusedBytes, refusedTotal: b.refusedTotal, waiting: len(b.waiting)}
	b.refusedBytes = 0
	if len(b.waiting) > 0 {
		use.refused = max(use.refused, b.demand(b.waiting[0].size))
	}

	return use
}

// stats answers the budget's numbers; a disabled budget answers zeros.
func (b *writeBudget) stats() WriteBudgetStats {
	if b == nil {
		return WriteBudgetStats{}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	return WriteBudgetStats{LimitBytes: b.limit, HeldBytes: b.current, RefusedTotal: b.refusedTotal, AppliesWaiting: len(b.waiting)}
}

// admit reserves size bytes UNCONDITIONALLY — the replica-apply entry
// point (AppendAt), which must never be refused. It is not "unbudgeted": a
// replica's reservation still counts against current and is still released
// at retire, so the budget's number stays a true account of unsealed bytes.
// What keeps a follower inside its budget is the feed, which asks for room
// before it applies a batch (apply_room.go).
func (b *writeBudget) admit(size int64) {
	if b == nil {
		return
	}

	b.mu.Lock()
	b.current += size
	b.mu.Unlock()
}

// release gives back size previously-reserved bytes — always the whole
// reservation segment.takeWriteBudget hands over, never a partial amount.
// Floors at zero defensively; the real defence against double-release is
// takeWriteBudget zeroing the segment, since flooring an ENGINE-WIDE counter
// cannot undo eating another namespace's reservation.
func (b *writeBudget) release(size int64) {
	if b == nil || size <= 0 {
		return
	}

	b.mu.Lock()
	b.current -= size
	if b.current < 0 {
		b.current = 0
	}
	b.giveRoom()
	b.mu.Unlock()
}

// dropSegmentsBudget gives back the write-budget reservations of segments
// that leave a namespace's view WITHOUT being sealed — the namespace is
// deleted (namespace.go), truncated back to a fork point (truncate.go),
// replaced wholesale by an installed snapshot (bootstrap.go), or the active
// segment is dropped empty at rotation/close (wal_engine.go). Those rows
// never become a block, so no retireHead will ever run for them: without
// this the reservation is orphaned with the segment and the member's budget
// shrinks for the rest of the process's life. Safe to call on a segment that
// is concurrently being sealed — takeWriteBudget zeroes it, so whichever of
// the two paths gets there first is the one that releases.
func (e *Engine) dropSegmentsBudget(segs ...*segment) {
	for _, s := range segs {
		if s == nil {
			continue
		}
		e.writeBudget.release(s.takeWriteBudget())
	}
}
