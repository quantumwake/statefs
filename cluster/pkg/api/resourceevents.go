package api

import (
	"fmt"
	"sync"
	"time"

	"github.com/quantumwake/statefs/pkg/resources"
)

// oomEventWarnInterval bounds memory_oom_events events to at most one per
// member per minute (RFC-0020 amendment §14, finding 3): a member sitting
// against its cgroup memory limit can enter the kernel's OOM path many
// times a minute, and the event feed exists to be read by a human, not to
// mirror a counter tick for tick.
const oomEventWarnInterval = time.Minute

// maxTrackedInstances caps the tracker's map. A deregistered member's rate-
// limit state is forgotten explicitly (forget, from
// handleDeregisterInstance), but a member that merely DIES never
// deregisters -- and an operator who churns StatefulSet ordinals for a
// year would otherwise leave one entry per instance id ever seen, on a
// process that is meant to run for months. The cap is far above any real
// cluster's member count, and evicting is harmless: the only thing lost is
// a rate-limit reset, never a comparison baseline (that lives on the row —
// finding 6), so an eviction can cost at most one extra warn event, never
// a fabricated one.
const maxTrackedInstances = 4096

// resourceEventState is one instance's rate-limit clock for the OOM-events
// warn event, plus the observation clock the cap evicts by.
type resourceEventState struct {
	lastOOMEventWarnAt time.Time // zero = never warned
	lastSeen           time.Time
}

// resourceEventTracker turns a RISE in a member's cumulative
// memory_oom_kills / memory_oom_events counters into console events
// (RFC-0020 amendment §14, findings 3 and 6). The comparison BASELINE is
// the PREVIOUS resources_json that HeartbeatInstance's own atomic
// read-then-update returns (postgres/instances.go's CTE: SELECT ... FOR
// UPDATE the old row, then UPDATE, RETURNING the old block) — the ROW, not
// this process's memory. A deployment can run two directory replicas behind one
// Postgres store; an in-memory baseline per replica meant each one could
// independently see the SAME counter rise as a fresh "first" observation
// depending on which replica's heartbeat happened to land first, double
// (or triple, or N-) reporting one real event. Comparing against the row
// fixes that: whichever replica's heartbeat lands, it reads back the SAME
// previous block the other replica would have.
//
// What remains here, in memory, is only what genuinely cannot live on the
// row without a schema change: the rate-limit clock for the OOM-events
// warn event (at most one per member per minute — a small, non-critical
// imprecision if two replicas' clocks briefly disagree, unlike the
// baseline comparison itself), and the eviction bookkeeping that bounds
// this map against members that DIE without deregistering.
type resourceEventTracker struct {
	mu   sync.Mutex
	seen map[string]resourceEventState
}

func newResourceEventTracker() *resourceEventTracker {
	return &resourceEventTracker{seen: map[string]resourceEventState{}}
}

// resourceEvent is one event observe() decided to emit -- level/kind/
// message, the shape (Server).events.add already takes; observe itself
// never touches Events, so it can be tested without an HTTP server.
type resourceEvent struct {
	level, kind, message string
}

// observe compares previous (the instance's PREVIOUS heartbeat's resources
// block, as HeartbeatInstance's own atomic read-then-update returned it)
// against current (this heartbeat's block) and returns the events a RISE
// in memory_oom_kills / memory_oom_events earns (zero, one, or both).
//
// previous == nil never emits: it means either this is the instance's
// first-ever stored heartbeat (a member that had already OOM-killed once
// by the time its first heartbeat reached this directory did not do so
// during this observation window), or the previous stored block simply
// carried no resources at all. current == nil (an old member, or a
// heartbeat with no resources reported) never emits either — there is
// nothing this reading says.
func (t *resourceEventTracker) observe(instanceID string, previous, current *resources.Resources, now time.Time) []resourceEvent {
	t.touch(instanceID, now)
	if previous == nil || current == nil {
		return nil
	}

	var events []resourceEvent
	killEvent, killed := observeOOMKills(instanceID, previous, current)
	if killed {
		events = append(events, killEvent)
	}

	// A single OOM kill raises BOTH memory_oom_kills (a task was actually
	// killed) and memory_oom_events (the kernel entered the OOM path at
	// all) in the same observation -- they are the same real-world event
	// seen through two counters, not two events. When the kill's ERROR
	// already fired this observation, the events WARN would just be a
	// second line for the identical kill, so it is suppressed; a rise in
	// memory_oom_events with no accompanying kill rise (reclaim failing
	// without an actual kill) still warns normally, and the rate-limit
	// clock is untouched by a suppressed-for-this-reason warn.
	if !killed {
		if event, ok := t.observeOOMEvents(instanceID, previous, current, now); ok {
			events = append(events, event)
		}
	}

	return events
}

// observeOOMKills answers the ERROR event a rise in memory_oom_kills (a
// task in the cgroup was actually killed) earns — unconditional, no rate
// limit: an OOM kill is rare and always worth a fresh line. Either counter
// missing (a pre-amendment member, or cgroup v1) answers no event, never a
// panic or a fabricated comparison against zero. A DECREASE is a fresh
// container cgroup after a restart, and must not be reported as a kill.
//
// The message names the INSTANCE because the event itself is filed under
// the member's GROUP (Event.Node is the feed's group axis — see
// handleInstanceHeartbeat), so the message is the only place the reader
// learns which member of the group it was.
func observeOOMKills(instanceID string, previous, current *resources.Resources) (resourceEvent, bool) {
	if previous.MemoryOOMKills == nil || current.MemoryOOMKills == nil {
		return resourceEvent{}, false
	}

	if *current.MemoryOOMKills <= *previous.MemoryOOMKills {
		return resourceEvent{}, false
	}

	return resourceEvent{
		level:   "error",
		kind:    "memory_oom_kill",
		message: fmt.Sprintf("member %s OOM-killed %d time(s)", instanceID, *current.MemoryOOMKills-*previous.MemoryOOMKills),
	}, true
}

// observeOOMEvents answers the WARN event a rise in memory_oom_events
// earns — the cgroup's distinct "oom" counter: usage reached the limit and
// reclaim FAILED, so the kernel entered the OOM path, whether or not a
// kill followed. Rate-limited to at most one event per member per minute
// (oomEventWarnInterval); the rate-limit clock still advances on a
// swallowed rise, so it is not re-reported the instant the window reopens.
//
// This REPLACES the pre-fix warn trigger, which was a rise in
// memory_limit_hits (memory.events' "max" key): max rises whenever usage
// merely REACHES the limit, which reclaim succeeds at far more often than
// it fails — a storage member's page cache routinely sits at its cgroup
// ceiling in healthy steady state, so that trigger warned forever on
// members that were never actually in trouble (finding 3).
func (t *resourceEventTracker) observeOOMEvents(instanceID string, previous, current *resources.Resources, now time.Time) (resourceEvent, bool) {
	if previous.MemoryOOMEvents == nil || current.MemoryOOMEvents == nil {
		return resourceEvent{}, false
	}

	if *current.MemoryOOMEvents <= *previous.MemoryOOMEvents {
		return resourceEvent{}, false
	}

	t.mu.Lock()
	state := t.seen[instanceID]
	rateLimited := !state.lastOOMEventWarnAt.IsZero() && now.Sub(state.lastOOMEventWarnAt) < oomEventWarnInterval
	if !rateLimited {
		state.lastOOMEventWarnAt = now
		t.seen[instanceID] = state
	}
	t.mu.Unlock()

	if rateLimited {
		return resourceEvent{}, false
	}

	return resourceEvent{
		level:   "warn",
		kind:    "memory_oom_event",
		message: fmt.Sprintf("member %s ran out of memory %d time(s): reclaim failed", instanceID, *current.MemoryOOMEvents-*previous.MemoryOOMEvents),
	}, true
}

// forget drops an instance's rate-limit state -- called when a member
// leaves the roster deliberately (handleDeregisterInstance). The
// comparison BASELINE needs no equivalent here: DeregisterInstance DELETEs
// the row (postgres/instances.go), so a re-registered instance id starts
// from a NULL resources_json, and its first heartbeat is a first reading,
// which never emits (finding 6 moved the baseline off this tracker
// entirely).
func (t *resourceEventTracker) forget(instanceID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.seen, instanceID)
}

// touch records instanceID as observed now, evicting the least-recently-
// observed entry first if inserting a NEW instance would exceed the cap.
// Called once per observe(), before any event is derived, so eviction can
// only ever cost a rate-limit reset — never the comparison baseline, which
// does not live here (finding 6) — and can never invent an event.
func (t *resourceEventTracker) touch(instanceID string, now time.Time) {
	t.mu.Lock()
	defer t.mu.Unlock()

	state, known := t.seen[instanceID]
	if !known {
		t.evictOldestIfFullLocked()
	}

	state.lastSeen = now
	t.seen[instanceID] = state
}

// evictOldestIfFullLocked is touch's eviction step. Called under t.mu.
func (t *resourceEventTracker) evictOldestIfFullLocked() {
	if len(t.seen) < maxTrackedInstances {
		return
	}

	oldestID, oldestSeen := "", time.Time{}
	for id, state := range t.seen {
		if oldestID != "" && !state.lastSeen.Before(oldestSeen) {
			continue
		}

		oldestID, oldestSeen = id, state.lastSeen
	}

	delete(t.seen, oldestID)
}
