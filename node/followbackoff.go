// followbackoff.go is the follower supervisor's pacing when it has nothing
// to follow: a directory that is failing, or a group with no primary. It
// used to poll every 200 ms regardless (STAB-REP-7, code review
// 2026-09-21): a directory that is down or overloaded took five group-view
// requests per second from every follower in the fleet, exactly when it
// could least afford them, and a headless group did the same for as long
// as it stayed headless. The delay now doubles from 200 ms to a 5 s cap
// and drops back to 200 ms the moment a primary resolves, so a healthy
// cluster re-follows as fast as before and a sick one is left alone.
package node

import "time"

const (
	followBackoffMin = 200 * time.Millisecond
	followBackoffMax = 5 * time.Second
)

// followBackoff is the doubling delay. Zero value is ready to use.
type followBackoff struct {
	cur time.Duration
}

// next answers the delay to sleep now and doubles it for the next call,
// up to the cap.
func (b *followBackoff) next() time.Duration {
	if b.cur < followBackoffMin {
		b.cur = followBackoffMin
	}

	d := b.cur
	b.cur = min(b.cur*2, followBackoffMax)
	return d
}

// reset returns to the minimum: something resolved, the next miss is a
// fresh one.
func (b *followBackoff) reset() { b.cur = followBackoffMin }
