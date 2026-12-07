package lease

import (
	"testing"
	"time"
)

// fakeNow is an advanceable clock for deterministic lease tests.
type fakeNow struct{ t time.Time }

func (f *fakeNow) now() time.Time          { return f.t }
func (f *fakeNow) advance(d time.Duration) { f.t = f.t.Add(d) }
func newFake() (*fakeNow, *Clock, time.Duration) {
	f := &fakeNow{t: time.Unix(1000, 0)}
	ttl := 36 * time.Second
	return f, New(ttl, f.now), ttl
}

// TestBornExpired: authority is granted by the referee's first ack, never
// assumed at construction.
func TestBornExpired(t *testing.T) {
	_, c, _ := newFake()
	if c.Valid() || !c.Expired() || c.Remaining() != 0 {
		t.Fatalf("new lease valid=%v remaining=%v, want born expired", c.Valid(), c.Remaining())
	}
}

// TestRenewAndExpiry: valid inside ttl of the renewal instant, expired at
// and beyond it.
func TestRenewAndExpiry(t *testing.T) {
	f, c, ttl := newFake()
	c.Renew(f.t)

	f.advance(ttl - time.Second)
	if !c.Valid() || c.Remaining() != time.Second {
		t.Fatalf("valid=%v remaining=%v, want valid with 1s left", c.Valid(), c.Remaining())
	}

	f.advance(time.Second)
	if c.Valid() {
		t.Fatal("lease valid at exactly ttl — patience must not outlast the referee")
	}
}

// TestRenewFromSendTime: renewal extends from the heartbeat's SEND instant,
// not the ack's arrival — elapsed request time eats into the lease.
func TestRenewFromSendTime(t *testing.T) {
	f, c, ttl := newFake()
	sent := f.t
	f.advance(2 * time.Second) // ack arrives 2s after send
	c.Renew(sent)

	if got := c.Remaining(); got != ttl-2*time.Second {
		t.Fatalf("remaining = %v, want ttl-2s (send-time anchoring)", got)
	}
}

// TestOutOfOrderRenewIgnored: an ack for an OLDER heartbeat never moves
// authority backwards.
func TestOutOfOrderRenewIgnored(t *testing.T) {
	f, c, ttl := newFake()
	older := f.t
	f.advance(10 * time.Second)
	newer := f.t

	c.Renew(newer)
	c.Renew(older) // late ack for the older heartbeat
	if got := c.Remaining(); got != ttl {
		t.Fatalf("remaining = %v, want full ttl anchored at the NEWER send", got)
	}
}

// TestTTLFor: the pairing principle's default — 80% of the reaper's
// promotion threshold.
func TestTTLFor(t *testing.T) {
	if got := TTLFor(45 * time.Second); got != 36*time.Second {
		t.Fatalf("TTLFor(45s) = %v, want 36s", got)
	}
}
