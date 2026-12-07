package auth

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestKDFGateRefusesInsteadOfQueueing: with every slot held the next
// caller is refused after the wait, the token untouched; a released slot
// admits again.
func TestKDFGateRefusesInsteadOfQueueing(t *testing.T) {
	g := NewKDFGate(1, 50*time.Millisecond)
	release, err := g.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if _, err := g.Acquire(context.Background()); !errors.Is(err, ErrKDFBusy) {
		t.Fatalf("second acquire with the slot held: err = %v, want ErrKDFBusy", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("the refusal waited far past the gate's wait")
	}

	release()
	if release2, err := g.Acquire(context.Background()); err != nil {
		t.Fatalf("acquire after release: %v", err)
	} else {
		release2()
	}
}
