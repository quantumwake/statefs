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
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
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
	mu            sync.Mutex
	limit         int64
	current       int64
	identityShare int64
	tenantShare   int64
	byIdentity    map[string]int64
	byTenant      map[string]int64

	promised int64         // room given to replica applies that have not written yet (apply_room.go)
	waiting  []*roomWaiter // replica applies that wait for room, the first in first out
	closed   bool          // the engine closed: nobody gets room or waits for it

	refusedTotal int64 // appends refused since the start
	// refusedBytes is the largest append refused since the last takeUse. An
	// append larger than the whole budget is not recorded: no seal can make
	// room for it.
	refusedBytes int64
	// refusedShares is, for each share that refused an append since the last
	// takeShares, the largest one it refused. A key names one share: its
	// identity or its tenant, never both.
	refusedShares map[writeHolder]int64
	// refusedUntil names a tenant the member total refused, until this time.
	// That tenant counts as another tenant, so the tenant that filled the
	// member does not take the freed room back at once.
	refusedUntil map[string]time.Time
}

// writeHolder is the identity and tenant a client append charges. Empty
// strings are not counted against that share. A replica apply and a
// recovered tail have no holder: they count on the member total only.
type writeHolder struct {
	identity string
	tenant   string
}

type writeHolderKey struct{}

// WithWriteHolder returns a context that charges a client append to the
// write-budget shares. The member route sets it from the verified ticket.
// An empty identity and an empty tenant charge the member total only.
func WithWriteHolder(ctx context.Context, identity, tenant string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}

	return context.WithValue(ctx, writeHolderKey{}, writeHolder{identity: identity, tenant: tenant})
}

func writeHolderFrom(ctx context.Context) writeHolder {
	if ctx == nil {
		return writeHolder{}
	}

	h, _ := ctx.Value(writeHolderKey{}).(writeHolder)
	return h
}

// writeReservation is what a segment hands back exactly once. byHolder is
// the part of bytes that clients wrote, one total for each holder.
type writeReservation struct {
	bytes    int64
	byHolder map[writeHolder]int64
}

func reservationOf(size int64, h writeHolder) writeReservation {
	r := writeReservation{bytes: size}
	if h != (writeHolder{}) {
		r.byHolder = map[writeHolder]int64{h: size}
	}

	return r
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
//
// A zero share is one half of the limit. The member does not leave the
// identity share at zero: it sets two segment maxima plus one append
// before it builds the engine, so a writer can fill the next segment
// while the previous one is still sealing. The tenant share stays one
// half. It applies only while another tenant holds unsealed bytes. One
// tenant alone may use the whole write budget.
func newWriteBudget(limitBytes int64) *writeBudget {
	return newWriteBudgetWithShares(limitBytes, 0, 0)
}

func newWriteBudgetWithShares(limitBytes, identityShare, tenantShare int64) *writeBudget {
	if limitBytes <= 0 {
		return nil
	}

	identityShare = shareOrDefault(identityShare, limitBytes, 2)
	tenantShare = shareOrDefault(tenantShare, limitBytes, 2)
	return &writeBudget{
		limit:         limitBytes,
		identityShare: identityShare,
		tenantShare:   tenantShare,
		byIdentity:    map[string]int64{},
		byTenant:      map[string]int64{},
	}
}

// errOverWriteShare is the refusal of a share while the member total has room.
// The two are apart because tryAdmit counts a refusal of the total itself,
// and the caller counts one of a share, after it tried to free the share.
var errOverWriteShare = fmt.Errorf("%w: the caller's share of it is in use", ErrOverWriteBudget)

// tryAdmit reserves size bytes for a CLIENT-driven append, refusing with
// ErrOverWriteBudget if that would take the running total over the budget,
// and with errOverWriteShare if only a share has no room.
// A disabled budget always admits. size itself exceeding the whole budget
// always refuses (current can only grow from zero, so current+size>limit
// forever); main.go's writeBudgetBytes clamps the configured budget to at
// least APPEND_MAX_BYTES precisely so this cannot arise from ordinary
// traffic on a correctly configured member.
func (b *writeBudget) tryAdmit(size int64, h writeHolder) error {
	if b == nil {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current+b.promised+size > b.limit {
		b.noteRefusal(size)
		b.noteRefusedTenant(h.tenant)
		return ErrOverWriteBudget
	}

	// A share refuses only when this append would pass the member's high
	// mark. Below that mark the relief seals quiet segments, and the
	// append is admitted.
	if b.pastShareMark(size) && !shareFits(b.byIdentity, h.identity, b.identityShare, size) {
		return errOverWriteShare
	}

	if b.pastShareMark(size) && b.tenantShareApplies(h.tenant) && !shareFits(b.byTenant, h.tenant, b.tenantShare, size) {
		return errOverWriteShare
	}

	b.current += size
	addShare(b.byIdentity, h.identity, size)
	addShare(b.byTenant, h.tenant, size)
	return nil
}

// shareWouldRefuse reports that the identity share or the tenant share
// would refuse this append, and the member total would not. A refusal of
// the member total is not a share refusal.
func (b *writeBudget) shareWouldRefuse(size int64, h writeHolder) bool {
	if b == nil || size <= 0 {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.current+b.promised+size > b.limit {
		return false
	}

	if !b.pastShareMark(size) {
		return false
	}

	if !shareFits(b.byIdentity, h.identity, b.identityShare, size) {
		return true
	}

	// A tenant the member total refused holds nothing, and still counts.
	if !anotherTenantHolds(b.byTenant, h.tenant) && b.tenantShareApplies(h.tenant) && !shareFits(b.byTenant, h.tenant, b.tenantShare, size) {
		return true
	}

	return anotherTenantHolds(b.byTenant, h.tenant) && !shareFits(b.byTenant, h.tenant, b.tenantShare, size)
}

// anotherTenantHolds reports that a tenant other than this one holds
// unsealed bytes. The tenant share applies only then.
func anotherTenantHolds(held map[string]int64, tenant string) bool {
	for key, n := range held {
		if key != tenant && n > 0 {
			return true
		}
	}

	return false
}

// noteRefusedTenant remembers a tenant the member total refused, for the
// relief hold. The caller holds mu.
func (b *writeBudget) noteRefusedTenant(tenant string) {
	if tenant == "" {
		return
	}

	if b.refusedUntil == nil {
		b.refusedUntil = map[string]time.Time{}
	}
	b.refusedUntil[tenant] = time.Now().Add(reliefMaxWait)
}

// pastShareMark reports that this append would pass the member's high mark.
// A share refuses only then. The caller holds mu.
func (b *writeBudget) pastShareMark(size int64) bool {
	return b.current+b.promised+size > b.limit-b.limit/4
}

// tenantShareApplies is the one rule for a tenant share. It applies while
// another tenant holds unsealed bytes, or while a tenant the member total
// refused is still inside the relief hold. One tenant alone, with no such
// refusal, may use the whole write budget. The caller holds mu.
func (b *writeBudget) tenantShareApplies(tenant string) bool {
	if anotherTenantHolds(b.byTenant, tenant) {
		return true
	}

	now := time.Now()
	for key, until := range b.refusedUntil {
		if !until.After(now) {
			delete(b.refusedUntil, key)
			continue
		}
		if key != tenant {
			return true
		}
	}

	return false
}

// highShares answers each share that holds its high mark or more, with the
// share's limit. The relief seals those quiet segments with no refusal.
func (b *writeBudget) highShares() map[writeHolder]int64 {
	if b == nil {
		return nil
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	var high map[writeHolder]int64
	note := func(share writeHolder, held, limit int64) {
		if limit <= 0 || held < limit-limit/4 {
			return
		}
		if high == nil {
			high = map[writeHolder]int64{}
		}
		high[share] = limit
	}
	for id, held := range b.byIdentity {
		note(writeHolder{identity: id}, held, b.identityShare)
	}
	for tenant, held := range b.byTenant {
		note(writeHolder{tenant: tenant}, held, b.tenantShare)
	}

	return high
}

// noteShareRefusal records for the relief that a share refused an append and
// that sealing the append's own namespace did not help. The client gets a
// 503 for it, so it counts as a refusal.
func (b *writeBudget) noteShareRefusal(size int64, h writeHolder) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refusedTotal++
	if b.refusedShares == nil {
		b.refusedShares = map[writeHolder]int64{}
	}

	if !b.pastShareMark(size) {
		return
	}

	if !shareFits(b.byIdentity, h.identity, b.identityShare, size) {
		share := writeHolder{identity: h.identity}
		b.refusedShares[share] = max(b.refusedShares[share], size)
	}

	// A tenant the member total refused holds nothing, and still counts.
	if !anotherTenantHolds(b.byTenant, h.tenant) && b.tenantShareApplies(h.tenant) && !shareFits(b.byTenant, h.tenant, b.tenantShare, size) {
		share := writeHolder{tenant: h.tenant}
		b.refusedShares[share] = max(b.refusedShares[share], size)
	}

	if anotherTenantHolds(b.byTenant, h.tenant) && !shareFits(b.byTenant, h.tenant, b.tenantShare, size) {
		share := writeHolder{tenant: h.tenant}
		b.refusedShares[share] = max(b.refusedShares[share], size)
	}
}

// takeShares hands over the share refusals recorded since the last call.
func (b *writeBudget) takeShares() map[writeHolder]int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	refused := b.refusedShares
	b.refusedShares = nil
	return refused
}

// shareUse answers what one share holds now, and its limit.
func (b *writeBudget) shareUse(share writeHolder) (held, limit int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if share.identity != "" {
		return b.byIdentity[share.identity], b.identityShare
	}

	return b.byTenant[share.tenant], b.tenantShare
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
func (b *writeBudget) release(r writeReservation) {
	if b == nil || r.bytes <= 0 {
		return
	}

	b.mu.Lock()
	b.current -= r.bytes
	if b.current < 0 {
		b.current = 0
	}
	for h, n := range r.byHolder {
		subShare(b.byIdentity, h.identity, n)
		subShare(b.byTenant, h.tenant, n)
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
