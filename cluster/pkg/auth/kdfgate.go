// kdfgate.go bounds how many argon2id evaluations run at once. Each
// CheckPassphrase holds 64 MiB for its duration, and a redemption route is
// pre-auth: before SR-34 forty concurrent guesses
// at one token held ~3.5 GiB, because nothing serialized the KDF and the
// five-miss counter only moved after it. The gate is process-wide: it is
// the directory's memory that is being protected, not one token's.
package auth

import (
	"context"
	"errors"
	"time"
)

const (
	// DefaultKDFConcurrency caps the KDFs in flight; at 64 MiB each the
	// ceiling is 128 MiB, and an honest enrollment burst queues for a few
	// hundred milliseconds rather than the directory paging.
	DefaultKDFConcurrency = 2

	// DefaultKDFWait is how long a caller waits for a slot before it is
	// refused. Bounded on purpose: overload is refused, never queued
	// without limit.
	DefaultKDFWait = 2 * time.Second
)

// ErrKDFBusy is a passphrase check the gate could not admit in time. The
// token is untouched: the caller may simply try again.
var ErrKDFBusy = errors.New("auth: passphrase check busy")

// KDFGate admits a bounded number of KDF evaluations at once.
type KDFGate struct {
	slots chan struct{}
	wait  time.Duration
}

// NewKDFGate makes a gate with n slots and the given wait.
func NewKDFGate(n int, wait time.Duration) *KDFGate {
	if n < 1 {
		n = 1
	}

	return &KDFGate{slots: make(chan struct{}, n), wait: wait}
}

// KDF is the process-wide gate every passphrase check takes.
var KDF = NewKDFGate(DefaultKDFConcurrency, DefaultKDFWait)

// Acquire takes a slot, waiting at most the gate's wait or until ctx ends,
// and answers the release. ErrKDFBusy when no slot came free in time.
func (g *KDFGate) Acquire(ctx context.Context) (release func(), err error) {
	timer := time.NewTimer(g.wait)
	defer timer.Stop()

	select {
	case g.slots <- struct{}{}:
		return func() { <-g.slots }, nil
	case <-timer.C:
		return nil, ErrKDFBusy
	case <-ctx.Done():
		return nil, ErrKDFBusy
	}
}
