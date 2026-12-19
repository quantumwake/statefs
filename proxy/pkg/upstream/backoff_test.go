package upstream

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// instantEnd is a member that accepts every tail (200) and ends it cleanly
// at once, as an EOF does. It counts the opens.
type instantEnd struct{ opens atomic.Int64 }

func (s *instantEnd) Tail(_ context.Context, _, _ string, from int64, _ Credential, opened func(), _ func(int64, []types.Record) error) (int64, error) {
	s.opens.Add(1)
	opened()
	return from, nil
}

func (s *instantEnd) Page(context.Context, string, string, int64, int64, Credential, func(int64, []types.Record) error) error {
	return nil
}

// A member that ends each tail cleanly right after it opens must not make
// the upstream reopen in a tight loop. Reopens of short-lived tails back
// off (with jitter, up to a cap), so in half a second there are a handful
// of opens, not tens of thousands. Before, two tickets (of one subject or
// two) gave a loop with no pause.
func TestATailThatEndsAtOnceIsReopenedWithBackoff(t *testing.T) {
	for name, creds := range map[string][2]Credential{
		"one subject":  {ticketOf("alice", "t-alice-1", time.Hour), ticketOf("alice", "t-alice-2", time.Hour)},
		"two subjects": {cred("alice", time.Hour), cred("bob", time.Hour)},
	} {
		t.Run(name, func(t *testing.T) {
			src := &instantEnd{}
			mgr := New(Config{MaxUpstreams: 8}, src)
			a, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, creds[0])
			b, _ := mgr.Attach(context.Background(), "http://member", "ns", 0, creds[1])
			time.Sleep(500 * time.Millisecond)
			if n := src.opens.Load(); n > 12 {
				t.Fatalf("%d opens in 500ms against a member that ends each tail at once, want a handful", n)
			}
			a.Close()
			b.Close()
			waitFor(t, func() bool { return mgr.Open() == 0 }, "the upstream to be forgotten while backing off")
		})
	}
}

// The pause grows, with jitter, and stops at its cap; a tail that lived
// normally resets it.
func TestReopenBackoffGrowsToItsCap(t *testing.T) {
	var d time.Duration
	for i := 0; i < 20; i++ {
		d = nextBackoff(d)
		if p := jitter(d); p < d/2 || p > d {
			t.Fatalf("jitter(%v) = %v, want within [d/2, d]", d, p)
		}
	}
	if d != maxReopenBackoff {
		t.Fatalf("backoff after 20 short tails = %v, want the cap %v", d, maxReopenBackoff)
	}
	if nextBackoff(0) != minReopenBackoff {
		t.Fatalf("first backoff = %v, want %v", nextBackoff(0), minReopenBackoff)
	}
}
