package api

// White-box tests for resourceEventTracker (RFC-0020 amendment §14) --
// package api, like credentialgate_internal_test.go, because observe()
// and resourceEvent are both unexported.

import (
	"fmt"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/resources"
)

func at(sec int) time.Time { return time.Date(2026, 9, 14, 12, 0, sec, 0, time.UTC) }

func withOOMKills(n int64) *resources.Resources  { return &resources.Resources{MemoryOOMKills: &n} }
func withOOMEvents(n int64) *resources.Resources { return &resources.Resources{MemoryOOMEvents: &n} }

// TestOOMKillEmitsOneEvent proves the rise rule (finding 6: the comparison
// is against the CALLER-supplied previous block, the row's own baseline —
// not anything the tracker remembers itself): no previous block means
// nothing to compare against and nothing emits; a higher count than the
// previous block's emits exactly one error event naming the DELTA; the
// same count again (the same previous/current pair an unchanged row would
// produce) emits nothing.
func TestOOMKillEmitsOneEvent(t *testing.T) {
	tr := newResourceEventTracker()

	if got := tr.observe("m-0", nil, withOOMKills(1), at(0)); len(got) != 0 {
		t.Fatalf("no previous block: want no events, got %+v", got)
	}

	got := tr.observe("m-0", withOOMKills(1), withOOMKills(3), at(2))
	if len(got) != 1 {
		t.Fatalf("a rise from 1 to 3: want exactly 1 event, got %+v", got)
	}

	if got[0].level != "error" || got[0].kind != "memory_oom_kill" {
		t.Fatalf("event = %+v, want level=error kind=memory_oom_kill", got[0])
	}

	if got[0].message != "member m-0 OOM-killed 2 time(s)" {
		t.Fatalf("message = %q, want the instance named and the delta (2), not the running total (3)", got[0].message)
	}

	if got := tr.observe("m-0", withOOMKills(3), withOOMKills(3), at(4)); len(got) != 0 {
		t.Fatalf("same count again (no rise): want no events, got %+v", got)
	}
}

// TestOOMEventsIsRateLimited proves memory_oom_events earns at most one
// event per member per minute (finding 3: the trigger is the cgroup's
// distinct "oom" counter — reclaim FAILED — not memory_limit_hits, which
// rises on every reading of a member merely sitting at its memory
// ceiling): a rise inside the minute is swallowed, and a rise after the
// minute emits again.
func TestOOMEventsIsRateLimited(t *testing.T) {
	tr := newResourceEventTracker()

	if got := tr.observe("m-0", nil, withOOMEvents(1), at(0)); len(got) != 0 {
		t.Fatalf("no previous block: want no events, got %+v", got)
	}

	first := tr.observe("m-0", withOOMEvents(1), withOOMEvents(5), at(1))
	if len(first) != 1 || first[0].level != "warn" || first[0].kind != "memory_oom_event" {
		t.Fatalf("first rise: want exactly 1 warn memory_oom_event event, got %+v", first)
	}

	// A second rise 30s later — inside the one-minute window — must be
	// swallowed even though the counter DID rise.
	if got := tr.observe("m-0", withOOMEvents(5), withOOMEvents(9), at(31)); len(got) != 0 {
		t.Fatalf("rise inside the rate-limit window: want no events, got %+v", got)
	}

	// A third rise past the minute emits again.
	got := tr.observe("m-0", withOOMEvents(9), withOOMEvents(12), at(62))
	if len(got) != 1 {
		t.Fatalf("rise after the rate-limit window: want exactly 1 event, got %+v", got)
	}

	if got[0].message != "member m-0 ran out of memory 3 time(s): reclaim failed" {
		t.Fatalf("message = %q, want the instance named and the delta since the previous block (12-9=3)", got[0].message)
	}
}

// TestOOMKillSuppressesTheAccompanyingOOMEventsWarn proves a single OOM
// kill -- which raises both memory_oom_kills AND memory_oom_events in the
// same observation -- emits exactly one event (the error), not two: the
// warn would just be a second line for the identical kill.
func TestOOMKillSuppressesTheAccompanyingOOMEventsWarn(t *testing.T) {
	tr := newResourceEventTracker()

	both := func(kills, events int64) *resources.Resources {
		return &resources.Resources{MemoryOOMKills: &kills, MemoryOOMEvents: &events}
	}

	tr.observe("m-0", nil, both(0, 0), at(0))

	got := tr.observe("m-0", both(0, 0), both(1, 1), at(1))
	if len(got) != 1 {
		t.Fatalf("both counters rose together: want exactly 1 event, got %+v", got)
	}

	if got[0].level != "error" || got[0].kind != "memory_oom_kill" {
		t.Fatalf("event = %+v, want the ERROR memory_oom_kill, not the warn", got[0])
	}

	// A later rise in memory_oom_events ALONE (no accompanying kill) must
	// still warn normally -- the suppression is only for the same
	// observation as a kill, not a standing rate-limit substitute.
	got = tr.observe("m-0", both(1, 1), both(1, 2), at(2))
	if len(got) != 1 || got[0].kind != "memory_oom_event" {
		t.Fatalf("a later rise in memory_oom_events alone: want exactly 1 memory_oom_event warn, got %+v", got)
	}
}

// TestMemoryLimitHitsNeverEmits proves finding 3's fix directly: a rise in
// memory_limit_hits (memory.events' "max" key) alone — with no matching
// rise in memory_oom_events — earns no event at all. max rises whenever
// usage merely reaches the limit, which a healthy member's page cache does
// continuously in steady state; only oom (reclaim FAILING) is worth an
// operator's attention.
func TestMemoryLimitHitsNeverEmits(t *testing.T) {
	tr := newResourceEventTracker()

	limitHits := func(n int64) *resources.Resources { return &resources.Resources{MemoryLimitHits: &n} }

	tr.observe("m-0", nil, limitHits(100), at(0))
	if got := tr.observe("m-0", limitHits(100), limitHits(9000), at(1)); len(got) != 0 {
		t.Fatalf("a large rise in memory_limit_hits alone: want no events (finding 3), got %+v", got)
	}
}

// TestResourceEvents_NilBlocksEmitNothing: a nil previous block (the
// instance's first-ever stored heartbeat) or a nil current block (an old
// member, or a heartbeat with no resources) must not panic and must not
// emit.
func TestResourceEvents_NilBlocksEmitNothing(t *testing.T) {
	tr := newResourceEventTracker()

	if got := tr.observe("m-0", nil, withOOMKills(1), at(0)); len(got) != 0 {
		t.Fatalf("nil previous: want no events, got %+v", got)
	}

	if got := tr.observe("m-0", withOOMKills(1), nil, at(1)); len(got) != 0 {
		t.Fatalf("nil current: want no events, got %+v", got)
	}
}

// TestResourceEvents_IndependentPerInstance: one instance's rate-limit
// state must not leak into another's.
func TestResourceEvents_IndependentPerInstance(t *testing.T) {
	tr := newResourceEventTracker()
	tr.observe("m-0", nil, withOOMEvents(1), at(0))
	tr.observe("m-0", withOOMEvents(1), withOOMEvents(2), at(1))

	// m-1's first warn must not be swallowed by m-0's rate-limit clock.
	got := tr.observe("m-1", withOOMEvents(1), withOOMEvents(2), at(1))
	if len(got) != 1 {
		t.Fatalf("m-1's rise: want exactly 1 event (independent of m-0's rate limit), got %+v", got)
	}
}

// TestResourceEvents_ForgetDropsRateLimitState proves forget() drops the
// rate-limit clock — the comparison baseline itself needs no equivalent
// here (finding 6 moved it onto the row; DeregisterInstance deletes the
// row, so a re-registered instance id's first heartbeat has no previous
// block regardless of this tracker).
func TestResourceEvents_ForgetDropsRateLimitState(t *testing.T) {
	tr := newResourceEventTracker()
	tr.observe("m-0", nil, withOOMEvents(1), at(0))
	tr.observe("m-0", withOOMEvents(1), withOOMEvents(5), at(1)) // the first warn, sets the rate-limit clock

	tr.forget("m-0")
	if _, still := tr.seen["m-0"]; still {
		t.Fatalf("forget left m-0 in the map: %+v", tr.seen)
	}

	// Without forget, this would be rate-limited (inside the minute); after
	// forget, the clock is gone and the rise warns again.
	got := tr.observe("m-0", withOOMEvents(5), withOOMEvents(9), at(2))
	if len(got) != 1 {
		t.Fatalf("rise after forget: want exactly 1 event (rate-limit clock reset), got %+v", got)
	}
}

// TestResourceEvents_MapIsCapped proves the tracker cannot grow without
// bound from members that DIE rather than deregister: past the cap, an
// insert evicts the least-recently-observed entry, so a directory running
// for months across StatefulSet churn holds a bounded map. Evicting can
// only cost a rate-limit reset (the comparison baseline lives on the row,
// not here — finding 6), never invent an event.
func TestResourceEvents_MapIsCapped(t *testing.T) {
	tr := newResourceEventTracker()
	for i := range maxTrackedInstances + 50 {
		tr.observe(fmt.Sprintf("m-%d", i), nil, withOOMKills(1), at(i%60))
	}

	if len(tr.seen) > maxTrackedInstances {
		t.Fatalf("tracked %d instance(s), want at most %d", len(tr.seen), maxTrackedInstances)
	}

	// The most recent member is still tracked — eviction takes the oldest.
	if _, ok := tr.seen[fmt.Sprintf("m-%d", maxTrackedInstances+49)]; !ok {
		t.Fatalf("the newest instance was evicted; eviction must take the least recently observed")
	}
}

// TestResourceEvents_CounterResetEmitsNothing proves S12's restart case on
// the event path: a member whose container restarts reports a FRESH cgroup
// counter, well below the previous block's. That is a decrease, not a
// rise — no event.
func TestResourceEvents_CounterResetEmitsNothing(t *testing.T) {
	tr := newResourceEventTracker()

	if got := tr.observe("m-0", withOOMKills(5), withOOMKills(0), at(1)); len(got) != 0 {
		t.Fatalf("a counter reset (5 -> 0): want no events, got %+v", got)
	}

	got := tr.observe("m-0", withOOMKills(0), withOOMKills(1), at(2))
	if len(got) != 1 || got[0].message != "member m-0 OOM-killed 1 time(s)" {
		t.Fatalf("a kill after the reset (0 -> 1): want one event naming 1, got %+v", got)
	}
}

// TestResourceEvents_MissingCounterSkipsComparison proves a previous or
// current block with no memory counters at all (cgroup v1, or a member on
// the pre-amendment build) neither panics nor fabricates a comparison
// against zero — the row-based baseline (finding 6) is simply whatever the
// previous heartbeat's block literally carried, so a reading with no
// counter is skipped exactly like a nil block would be.
func TestResourceEvents_MissingCounterSkipsComparison(t *testing.T) {
	tr := newResourceEventTracker()

	if got := tr.observe("m-0", withOOMKills(3), &resources.Resources{}, at(1)); len(got) != 0 {
		t.Fatalf("a current block with no memory counters: want no events, got %+v", got)
	}

	if got := tr.observe("m-0", &resources.Resources{}, withOOMKills(3), at(2)); len(got) != 0 {
		t.Fatalf("a previous block with no memory counters: want no events (nothing to compare against), got %+v", got)
	}
}
