// Package door is the node's write-admission valve — the P4/D4-11 state
// machine with the D4-12 SELF-FENCED extension:
//
//	FOLLOWER -> OPEN -> DRAINING -> FOLLOWER   (switchover)
//	OPEN -> SELF-FENCED -> OPEN | FOLLOWER     (lease expiry -> blip | deposed)
//
// Admission is COUNTED: every admitted write holds a slot until released,
// and CloseAndDrain refuses new work AND waits out in-flight before
// returning — the P4 "DRAINING precision" that keeps a switchover
// exactly-once (an in-flight append completing after drain-equality would
// become a forked suffix on the deposed primary).
//
// Refusals are TYPED, mirroring the redirect protocol: a Redirect carries
// the successor when it is known (DRAINING, FOLLOWER); ReResolve carries
// nothing because a self-fenced zombie cannot name a successor it cannot
// see. The door is transport-free — consumers translate refusals to their
// wire format (HTTP 307 + body, gRPC status detail, ...).
//
// The package depends on the standard library only.
package door

import (
	"context"
	"sync"
)

// State is the door's admission posture.
type State int32

const (
	// Follower refuses writes with a redirect to the current primary.
	// It is the BIRTH state: a node never assumes leadership — the
	// directory tells it.
	Follower State = iota

	// Open admits writes: this node is the primary and holds a valid lease.
	Open

	// Draining refuses NEW writes (redirect to the switchover candidate)
	// while in-flight writes complete — the D4-11 switchover posture.
	Draining

	// SelfFenced refuses writes with ReResolve: the lease expired and the
	// node no longer trusts its own leadership (D4-12). Blip vs deposal is
	// undecidable from inside; the next heartbeat ack resolves it.
	SelfFenced
)

// String names the state for logs and dashboards.
func (s State) String() string {
	switch s {
	case Follower:
		return "FOLLOWER"
	case Open:
		return "OPEN"
	case Draining:
		return "DRAINING"
	case SelfFenced:
		return "SELF-FENCED"
	default:
		return "UNKNOWN"
	}
}

// Target is the successor a refusal points at — the typed redirect payload
// of the P4 protocol.
type Target struct {
	Instance string
	BaseURL  string
	GRPCAddr string
	Term     int64
}

// RefusalKind separates "go THERE" from "go ask the directory".
type RefusalKind int

const (
	// KindRedirect: the successor is known; retry against Target with
	// backoff and a max-attempts cap.
	KindRedirect RefusalKind = iota

	// KindReResolve: no successor is known (self-fenced); re-resolve the
	// primary via the directory and retry there.
	KindReResolve
)

// Refusal is the typed non-admission answer.
type Refusal struct {
	Kind   RefusalKind
	State  State   // the door state that refused, for observability
	Target *Target // set for KindRedirect
}

// Door is the admission valve. The zero value is not usable; use New.
// All methods are safe for concurrent use.
type Door struct {
	mu       sync.Mutex
	cond     *sync.Cond // signals in-flight reaching zero
	state    State
	target   *Target // successor when known (Follower/Draining)
	inflight int
}

// New returns a door in the FOLLOWER state with no known primary yet
// (refusals are ReResolve until Follow or Open is called).
func New() *Door {
	d := &Door{state: Follower}
	d.cond = sync.NewCond(&d.mu)
	return d
}

// Enter requests admission for one write. A nil Refusal means admitted —
// the caller MUST call release when the write completes (success or error);
// holding it is what CloseAndDrain waits on. A non-nil Refusal means the
// write was not admitted and release is nil.
func (d *Door) Enter() (release func(), refusal *Refusal) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.state != Open {
		return nil, d.refusalLocked()
	}

	d.inflight++
	var once sync.Once
	return func() {
		once.Do(func() {
			d.mu.Lock()
			d.inflight--
			if d.inflight == 0 {
				d.cond.Broadcast()
			}

			d.mu.Unlock()
		})
	}, nil
}

// refusalLocked builds the typed answer for the current non-open state.
func (d *Door) refusalLocked() *Refusal {
	if d.target != nil && (d.state == Follower || d.state == Draining) {
		t := *d.target
		return &Refusal{Kind: KindRedirect, State: d.state, Target: &t}
	}

	return &Refusal{Kind: KindReResolve, State: d.state}
}

// Open admits writes: promotion has been ENACTED (feed serving at the new
// term). Clears any successor target — this node is the destination now.
func (d *Door) Open() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state = Open
	d.target = nil
}

// CloseAndDrain moves OPEN -> DRAINING (new writes get a Redirect to
// target) and blocks until every in-flight write has released or ctx ends.
// A nil error means the door is drained: nothing is in flight, and nothing
// new can enter — the drain-equality measurement may begin. On ctx
// expiry the door STAYS DRAINING (the caller decides whether to Reopen).
// Calling it in any state but OPEN is a no-op error-free drain wait of
// that state's in-flight (normally zero).
func (d *Door) CloseAndDrain(ctx context.Context, target Target) error {
	d.mu.Lock()
	if d.state == Open {
		d.state = Draining
		d.target = &target
	}

	// Wake the waiter when ctx dies; Cond has no ctx support of its own.
	stop := context.AfterFunc(ctx, func() {
		d.mu.Lock()
		d.cond.Broadcast()
		d.mu.Unlock()
	})

	defer stop()

	for d.inflight > 0 && ctx.Err() == nil {
		d.cond.Wait()
	}

	defer d.mu.Unlock()
	return ctx.Err()
}

// Follow demotes the door to FOLLOWER, redirecting writers at the given
// primary (enacted demotion, or a self-fenced node learning it was
// deposed from the heartbeat ack). A nil target is honest ignorance —
// refusals fall back to ReResolve until the follower learns who leads.
func (d *Door) Follow(target *Target) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state = Follower
	if target != nil {
		t := *target
		d.target = &t
		return
	}

	d.target = nil
}

// SelfFence is the D4-12 lease-expiry transition: refuse writes with
// ReResolve. The target is CLEARED — a zombie cannot name its successor,
// and pointing writers at a stale one would be worse than the directory
// round-trip.
func (d *Door) SelfFence() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.state = SelfFenced
	d.target = nil
}

// State reports the current posture.
func (d *Door) State() State {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state
}

// InFlight reports the number of admitted, unreleased writes (observability).
func (d *Door) InFlight() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.inflight
}
