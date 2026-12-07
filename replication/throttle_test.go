package replication

import (
	"context"
	"testing"
	"time"

	"github.com/quantumwake/statefs/coord"
)

// gateFixture: an engine with 1000 appended rows and a feed server whose
// board we drive directly (same package) to simulate replica marks.
func gateFixture(t *testing.T) (*FeedServer, *Gate, context.Context) {
	t.Helper()

	e, _ := newEngine(t, 100)
	ctx := context.Background()

	for i := 0; i < 10; i++ {
		if _, err := e.Append(ctx, "ns", makeRecs(i*100, 100)); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	fs := NewFeedServer(e, ServerOptions{}, testLogger())
	gate := NewGate(fs, e, GateConfig{
		Quorum:       1,
		SlowdownRows: 200,
		StopRows:     600,
		MaxDelay:     40 * time.Millisecond,
		Poll:         2 * time.Millisecond,
	})

	return fs, gate, ctx
}

// TestGateZones drives the board through open -> slowdown -> stop.
func TestGateZones(t *testing.T) {
	fs, gate, ctx := gateFixture(t)

	// No members reporting yet: the gate stays disengaged (lag 0, OPEN) —
	// a primary without replicas must not stall.
	if st := gate.State(ctx, "ns"); st.Zone != ZoneOpen || st.LagRows != 0 {
		t.Fatalf("no-member state = %+v, want OPEN/0", st)
	}

	// Replica within the slowdown threshold: OPEN.
	fs.board("ns").Report(coord.Member("r1"), 900) // lag 100 < 200
	if st := gate.State(ctx, "ns"); st.Zone != ZoneOpen {
		t.Fatalf("lag 100 zone = %v, want OPEN", st.Zone)
	}

	// Between slowdown and stop: SLOWDOWN, and Admit pays a scaled delay.
	fs.board("ns").Evict(coord.Member("r1"))
	fs.board("ns").Report(coord.Member("r1"), 600) // lag 400: halfway in [200,600)
	st := gate.State(ctx, "ns")
	if st.Zone != ZoneSlowdown {
		t.Fatalf("lag 400 zone = %v, want SLOWDOWN", st.Zone)
	}

	t0 := time.Now()
	if err := gate.Admit(ctx, "ns"); err != nil {
		t.Fatalf("admit: %v", err)
	}

	// Halfway overshoot -> ~half of MaxDelay (40ms) = ~20ms.
	if d := time.Since(t0); d < 10*time.Millisecond || d > 120*time.Millisecond {
		t.Fatalf("slowdown delay = %v, want ~20ms", d)
	}

	// At the stop threshold: STOP.
	fs.board("ns").Evict(coord.Member("r1"))
	fs.board("ns").Report(coord.Member("r1"), 400) // lag 600 >= 600
	if st := gate.State(ctx, "ns"); st.Zone != ZoneStop {
		t.Fatalf("lag 600 zone = %v, want STOP", st.Zone)
	}
}

// TestGateStopBlocksUntilReleased checks the stall: Admit holds in STOP and
// returns once the replica's mark catches up.
func TestGateStopBlocksUntilReleased(t *testing.T) {
	fs, gate, ctx := gateFixture(t)

	fs.board("ns").Report(coord.Member("r1"), 100) // lag 900: STOP

	released := make(chan error, 1)
	go func() { released <- gate.Admit(ctx, "ns") }()

	// Still held after a few polls.
	select {
	case err := <-released:
		t.Fatalf("admit returned during STOP: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	// Replica catches up -> lag 50 -> OPEN -> admit releases.
	fs.board("ns").Report(coord.Member("r1"), 950)

	select {
	case err := <-released:
		if err != nil {
			t.Fatalf("admit after release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("admit never released after pressure dropped")
	}
}

// TestGateQuorum checks the M-of-N semantics: one fast replica satisfies
// quorum 1 regardless of a dead one; quorum 2 keys off the second-best.
func TestGateQuorum(t *testing.T) {
	fs, gate, ctx := gateFixture(t)

	fs.board("ns").Report(coord.Member("fast"), 1000) // lag 0
	fs.board("ns").Report(coord.Member("dead"), 0)    // lag 1000

	// Quorum 1: the fast replica alone keeps the gate OPEN.
	if st := gate.State(ctx, "ns"); st.Zone != ZoneOpen {
		t.Fatalf("quorum-1 zone = %v, want OPEN (fast replica satisfies)", st.Zone)
	}

	// Quorum 2: the second-best is the dead one -> STOP.
	gate2 := NewGate(fs, gate.engine, GateConfig{Quorum: 2, SlowdownRows: 200, StopRows: 600})
	if st := gate2.State(ctx, "ns"); st.Zone != ZoneStop {
		t.Fatalf("quorum-2 zone = %v, want STOP (second-best is dead)", st.Zone)
	}
}

// TestGateCtxCancel checks a stalled Admit honors context cancellation.
func TestGateCtxCancel(t *testing.T) {
	fs, gate, _ := gateFixture(t)
	fs.board("ns").Report(coord.Member("r1"), 0) // lag 1000: STOP

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	if err := gate.Admit(ctx, "ns"); err == nil {
		t.Fatal("admit should return ctx error when cancelled during STOP")
	}
}
