package door

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBirthStateAndRefusals: a door is born FOLLOWER with no known primary
// (ReResolve), learns a target (Redirect), and each state refuses with the
// contract's kind.
func TestBirthStateAndRefusals(t *testing.T) {
	d := New()
	if d.State() != Follower {
		t.Fatalf("birth state = %v, want FOLLOWER (a node never assumes leadership)", d.State())
	}

	// FOLLOWER without a known primary: ReResolve.
	if _, r := d.Enter(); r == nil || r.Kind != KindReResolve {
		t.Fatalf("refusal = %+v, want ReResolve (no target yet)", r)
	}

	// FOLLOWER with a known primary: Redirect carrying the target.
	d.Follow(&Target{Instance: "b", BaseURL: "http://b", Term: 2})
	_, r := d.Enter()
	if r == nil || r.Kind != KindRedirect || r.Target == nil || r.Target.Instance != "b" || r.Target.Term != 2 {
		t.Fatalf("refusal = %+v, want Redirect to b@2", r)
	}

	// SELF-FENCED clears the target: a zombie cannot name its successor.
	d.SelfFence()
	if _, r := d.Enter(); r == nil || r.Kind != KindReResolve || r.Target != nil {
		t.Fatalf("refusal = %+v, want bare ReResolve after SelfFence", r)
	}

	if d.State() != SelfFenced {
		t.Fatalf("state = %v, want SELF-FENCED", d.State())
	}
}

// TestOpenAdmitsAndCounts: OPEN admits; release is idempotent; InFlight
// tracks the outstanding count.
func TestOpenAdmitsAndCounts(t *testing.T) {
	d := New()
	d.Open()

	rel1, r := d.Enter()
	if r != nil {
		t.Fatalf("open door refused: %+v", r)
	}

	rel2, _ := d.Enter()
	if got := d.InFlight(); got != 2 {
		t.Fatalf("inflight = %d, want 2", got)
	}

	rel1()
	rel1() // idempotent: double release must not corrupt the count
	if got := d.InFlight(); got != 1 {
		t.Fatalf("inflight after idempotent release = %d, want 1", got)
	}

	rel2()
	if got := d.InFlight(); got != 0 {
		t.Fatalf("inflight = %d, want 0", got)
	}
}

// TestCloseAndDrainWaitsOutInFlight: the DRAINING precision — new writes
// are refused with a redirect the moment the drain begins, and the call
// does not return while an admitted write is still in flight.
func TestCloseAndDrainWaitsOutInFlight(t *testing.T) {
	d := New()
	d.Open()

	release, r := d.Enter()
	if r != nil {
		t.Fatalf("admit: %+v", r)
	}

	var drained atomic.Bool
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = d.CloseAndDrain(context.Background(), Target{Instance: "b"})
		drained.Store(true)
	}()

	// The drain must flip the state promptly (refuse new) but NOT complete.
	deadline := time.Now().Add(2 * time.Second)
	for d.State() != Draining && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	if _, r := d.Enter(); r == nil || r.Kind != KindRedirect || r.Target.Instance != "b" {
		t.Fatalf("refusal during drain = %+v, want Redirect to b", r)
	}

	if drained.Load() {
		t.Fatal("drain returned while a write was in flight — forked-suffix hazard")
	}

	release()
	wg.Wait()
	if !drained.Load() || d.InFlight() != 0 {
		t.Fatalf("drain incomplete after release (inflight %d)", d.InFlight())
	}
}

// TestCloseAndDrainCtxExpiry: a hung in-flight write bounds the drain via
// ctx; the door STAYS DRAINING (caller decides whether to reopen).
func TestCloseAndDrainCtxExpiry(t *testing.T) {
	d := New()
	d.Open()
	release, _ := d.Enter()
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	if err := d.CloseAndDrain(ctx, Target{Instance: "b"}); err == nil {
		t.Fatal("drain returned nil despite a hung in-flight write")
	}

	if d.State() != Draining {
		t.Fatalf("state after expired drain = %v, want DRAINING", d.State())
	}
}

// TestAbortedSwitchoverReopens: promote refused -> Open() degrades the
// switchover to "nothing happened" and writes resume.
func TestAbortedSwitchoverReopens(t *testing.T) {
	d := New()
	d.Open()
	if err := d.CloseAndDrain(context.Background(), Target{Instance: "b"}); err != nil {
		t.Fatalf("drain: %v", err)
	}

	d.Open()
	if rel, r := d.Enter(); r != nil {
		t.Fatalf("reopened door refused: %+v", r)
	} else {
		rel()
	}
}

// TestConcurrentAdmissionRace: many writers against a draining door — every
// admitted write is either released before drain completes or refused;
// the in-flight count ends at zero. Run with -race.
//
// Each writer keeps writing UNTIL it is refused (rather than a fixed
// iteration count) — so the test cannot end with zero refusals just
// because the writers happened to finish before the drain began.
func TestConcurrentAdmissionRace(t *testing.T) {
	d := New()
	d.Open()

	var admitted, refused atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			// Write until the closing door turns us away.
			for {
				rel, r := d.Enter()
				if r != nil {
					refused.Add(1)
					return
				}

				admitted.Add(1)
				time.Sleep(time.Microsecond)
				rel()
			}
		}()
	}

	// Let the writers land some work, then drain mid-storm.
	time.Sleep(5 * time.Millisecond)
	if err := d.CloseAndDrain(context.Background(), Target{Instance: "b"}); err != nil {
		t.Fatalf("drain: %v", err)
	}

	if d.InFlight() != 0 {
		t.Fatalf("inflight after drain = %d, want 0", d.InFlight())
	}

	// Every writer must have been admitted at least once collectively, and
	// every writer ends on a refusal (that is its only exit).
	wg.Wait()
	if admitted.Load() == 0 || refused.Load() != 64 {
		t.Fatalf("admitted %d refused %d, want admitted > 0 and refused == 64", admitted.Load(), refused.Load())
	}

	if d.InFlight() != 0 {
		t.Fatalf("final inflight = %d, want 0", d.InFlight())
	}
}
