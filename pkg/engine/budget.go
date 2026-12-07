// budget.go — the block-load memory budget. Without it a member can be
// OOM-killed: a client's one-row read on a namespace with a large sealed
// block makes readBlockData load that whole block into memory, once per
// request, with nothing bounding how many such loads are in flight at
// once, so a client polling once a second can drive a member to its
// memory limit in under a minute.
//
// The rule: refuse, never queue. A misbehaving client must not crash the
// server, and it gets the correct error instead of a wait. loadBudget is
// a semaphore.Weighted used ONLY
// with TryAcquire, so a load that cannot be admitted fails fast instead of
// piling up a goroutine behind an Acquire.
package engine

import (
	"errors"
	"fmt"
	"sync"

	"golang.org/x/sync/semaphore"
)

// ErrOverMemoryBudget is returned when a block load could fit within the
// budget in principle (its size does not exceed the whole budget) but the
// budget's current bytes are already spoken for by other in-flight loads.
// Transient: retrying later, once other loads have released, can succeed.
var ErrOverMemoryBudget = errors.New("statefs: over the block-load memory budget")

// ErrBlockExceedsBudget is returned when a block's own byte size exceeds
// the WHOLE configured budget — this read can never succeed on this
// member no matter how many other loads are in flight (or absent), so a
// caller must not retry it here.
var ErrBlockExceedsBudget = errors.New("statefs: block exceeds the memory budget")

// loadBudget bounds the bytes of block data resident in memory across every
// in-flight readBlockData call on one engine. A nil *loadBudget (built from
// Config.BlockLoadBudgetBytes <= 0) is DISABLED: acquire always admits with
// a no-op release, so readBlockData behaves exactly as it did before the
// budget existed.
type loadBudget struct {
	sem   *semaphore.Weighted
	limit int64
}

// newLoadBudget builds a budget of limitBytes, or answers nil (disabled)
// when limitBytes <= 0. Config.Validate rejects a negative value before
// this ever runs, so <= 0 here means exactly zero: "disabled".
func newLoadBudget(limitBytes int64) *loadBudget {
	if limitBytes <= 0 {
		return nil
	}

	return &loadBudget{sem: semaphore.NewWeighted(limitBytes), limit: limitBytes}
}

// acquire admits a load of size bytes for the block named blockID, or
// refuses with one of the two typed errors above. The returned release
// func is idempotent (safe to call more than once) and must be called
// once the caller is DONE with the loaded bytes — not when the read
// merely returns them (see readBlockData's callers in read.go and
// bootstrap.go for why release is threaded separately).
func (b *loadBudget) acquire(blockID string, size int64) (func(), error) {
	if b == nil {
		return noopRelease, nil
	}

	if size > b.limit {
		return nil, fmt.Errorf("%w: block %s is %d bytes, budget is %d bytes",
			ErrBlockExceedsBudget, blockID, size, b.limit)
	}

	if !b.sem.TryAcquire(size) {
		return nil, fmt.Errorf("%w: block %s needs %d bytes",
			ErrOverMemoryBudget, blockID, size)
	}

	var once sync.Once
	return func() { once.Do(func() { b.sem.Release(size) }) }, nil
}

// noopRelease is the release func for a cache hit or a disabled budget:
// nothing was acquired, so there is nothing to release.
func noopRelease() {}

// isLoadBudgetError reports whether err is one of the two budget refusals
// above (possibly wrapped) — readBlockData uses it to tell a genuine
// budget refusal apart from an ordinary I/O failure that should fall
// through to the next storage path (see the ensureLocal branch).
func isLoadBudgetError(err error) bool {
	return errors.Is(err, ErrOverMemoryBudget) || errors.Is(err, ErrBlockExceedsBudget)
}
