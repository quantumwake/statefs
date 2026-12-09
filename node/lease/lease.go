// Package lease is the D4-12 authority clock: a primary's right to keep
// exercising its term, renewed by each ACKNOWLEDGED heartbeat and measured
// entirely on this process's own monotonic clock — no timestamp from
// another machine ever enters the math (see the D4-12 clock-model note:
// offset never matters, only send-precedes-receipt ordering and clock
// rates).
//
// The pairing principle governs the TTL: the leader's patience must be
// shorter than the referee's credulity — against the as-built
// staleness-only reaper that means ttl <= InstanceDeadTTL - margin
// (DefaultTTLFactor encodes the recommended 0.8 x DeadTTL).
//
// The lease has no goroutines: expiry is OBSERVED by the caller's loop
// (which ticks far faster than the ttl), never scheduled.
//
// The package depends on the standard library only.
package lease

import (
	"sync"
	"time"
)

// DefaultTTLFactor is the recommended ttl as a fraction of the directory's
// InstanceDeadTTL: expiry at 80% of the reaper's promotion threshold leaves
// margin for sweep granularity and heartbeat RTT.
const DefaultTTLFactor = 0.8

// TTLFor derives a lease ttl from the directory's InstanceDeadTTL using
// DefaultTTLFactor.
func TTLFor(deadTTL time.Duration) time.Duration {
	return time.Duration(float64(deadTTL) * DefaultTTLFactor)
}

// Clock is the authority lease. The zero value is not usable; use New.
// Safe for concurrent use.
type Clock struct {
	ttl time.Duration
	now func() time.Time // injectable for tests; time.Now in production

	mu        sync.Mutex
	renewedAt time.Time // zero = never renewed -> NOT valid
}

// New returns a lease that is born EXPIRED: a primary is not authorized
// until its first acknowledged heartbeat (D4-12 — authority is granted by
// the referee's ack, never assumed).
//
//	ttl how long authority holds after each renewal. MUST stay below the
//	    directory's InstanceDeadTTL (use TTLFor for the recommended 0.8x).
//	now the clock, injectable for tests; nil = time.Now.
func New(
	ttl time.Duration,
	now func() time.Time) *Clock {
	if now == nil {
		now = time.Now
	}

	return &Clock{ttl: ttl, now: now}
}

// Renew extends authority from sentAt — the local monotonic instant the
// acked heartbeat was SENT (send-time, not ack-receipt: the referee's
// staleness clock started at receipt, which follows send, so renewing from
// send keeps this clock strictly ahead of the referee's). Renewals never
// move backwards: an out-of-order ack for an older heartbeat is ignored.
func (c *Clock) Renew(sentAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if sentAt.After(c.renewedAt) {
		c.renewedAt = sentAt
	}
}

// Valid reports whether authority currently holds: renewed at least once,
// and less than ttl has elapsed since the renewal instant.
func (c *Clock) Valid() bool {
	return c.Remaining() > 0
}

// Expired is the complement of Valid — the door's SelfFence trigger.
func (c *Clock) Expired() bool {
	return !c.Valid()
}

// Remaining reports how much authority is left (<= 0 when expired or
// never renewed).
func (c *Clock) Remaining() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.renewedAt.IsZero() {
		return 0
	}

	return c.ttl - c.now().Sub(c.renewedAt)
}

// TTL reports the configured lease duration.
func (c *Clock) TTL() time.Duration {
	return c.ttl
}
