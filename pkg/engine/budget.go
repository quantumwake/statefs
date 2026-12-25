// budget.go — the block-load memory budget. Without it a member can be
// OOM-killed: a client's one-row read on a namespace with a large sealed
// block makes readBlockData load that whole block into memory, once per
// request, with nothing bounding how many such loads are in flight at
// once, so a client polling once a second can drive a member to its
// memory limit in under a minute.
//
// The rule for a block load: refuse, never queue. A misbehaving client must
// not crash the server, and it gets the correct error instead of a wait.
// loadBudget is a semaphore.Weighted used ONLY with TryAcquire, so a load
// that cannot be admitted fails fast instead of piling up a goroutine
// behind an Acquire.
//
// A live tail charges the same semaphore, and it also has a share. One
// identity may hold one eighth of the budget, and one tenant one quarter.
// A block load and an index range pass an empty ReadHolder and do not
// count against either share. The semaphore still refuses them. An open
// tail that is refused waits in the events route. This file does not queue.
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

// ReadHolder names who holds a tail charge. An empty Identity is not
// counted against the identity share. An empty Tenant is not counted
// against the tenant share. Block loads and index ranges pass the zero
// value.
type ReadHolder struct {
	Identity string
	Tenant   string
}

// loadBudget bounds the bytes of block data resident in memory across every
// in-flight readBlockData call on one engine. A nil *loadBudget (built from
// Config.BlockLoadBudgetBytes <= 0) is DISABLED: acquire always admits with
// a no-op release, so readBlockData behaves exactly as it did before the
// budget existed.
type loadBudget struct {
	sem           *semaphore.Weighted
	limit         int64
	identityShare int64
	tenantShare   int64
	mu            sync.Mutex
	byIdentity    map[string]int64
	byTenant      map[string]int64
}

// newLoadBudget builds a budget of limitBytes, or answers nil (disabled)
// when limitBytes <= 0. Config.Validate rejects a negative value before
// this ever runs, so <= 0 here means exactly zero: "disabled".
//
// identityShare and tenantShare bound tail charges only. Zero means one
// eighth and one quarter of limitBytes. A share above the limit is clamped
// to the limit, because the member total is the real ceiling.
func newLoadBudget(limitBytes, identityShare, tenantShare int64) *loadBudget {
	if limitBytes <= 0 {
		return nil
	}

	identityShare = shareOrDefault(identityShare, limitBytes, 8)
	tenantShare = shareOrDefault(tenantShare, limitBytes, 4)
	return &loadBudget{
		sem:           semaphore.NewWeighted(limitBytes),
		limit:         limitBytes,
		identityShare: identityShare,
		tenantShare:   tenantShare,
		byIdentity:    map[string]int64{},
		byTenant:      map[string]int64{},
	}
}

// acquire admits a load of size bytes for the block named blockID, or
// refuses with one of the two typed errors above. The returned release
// func is idempotent (safe to call more than once) and must be called
// once the caller is DONE with the loaded bytes — not when the read
// merely returns them (see readBlockData's callers in read.go and
// bootstrap.go for why release is threaded separately).
func (b *loadBudget) acquire(blockID string, size int64, holder ReadHolder) (func(), error) {
	if b == nil {
		return noopRelease, nil
	}

	if size > b.limit {
		return nil, fmt.Errorf("%w: block %s is %d bytes, budget is %d bytes",
			ErrBlockExceedsBudget, blockID, size, b.limit)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if !shareFits(b.byIdentity, holder.Identity, b.identityShare, size) ||
		!shareFits(b.byTenant, holder.Tenant, b.tenantShare, size) {
		return nil, fmt.Errorf("%w: block %s needs %d bytes",
			ErrOverMemoryBudget, blockID, size)
	}

	if size > 0 && !b.sem.TryAcquire(size) {
		return nil, fmt.Errorf("%w: block %s needs %d bytes",
			ErrOverMemoryBudget, blockID, size)
	}

	addShare(b.byIdentity, holder.Identity, size)
	addShare(b.byTenant, holder.Tenant, size)
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			subShare(b.byIdentity, holder.Identity, size)
			subShare(b.byTenant, holder.Tenant, size)
			if size > 0 {
				b.sem.Release(size)
			}
			b.mu.Unlock()
		})
	}, nil
}

// shareAllows reports whether holder may take size more bytes on either
// share. It does not take the member semaphore. The caller holds no lock.
func (b *loadBudget) shareAllows(size int64, holder ReadHolder) bool {
	if b == nil || size <= 0 {
		return true
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	return shareFits(b.byIdentity, holder.Identity, b.identityShare, size) &&
		shareFits(b.byTenant, holder.Tenant, b.tenantShare, size)
}

// shareOrDefault answers share, or limit/parts when share is zero. A share
// above the limit becomes the limit. A tiny limit whose fraction is zero
// uses the whole limit, so the share is never a second "disabled" switch.
func shareOrDefault(share, limit, parts int64) int64 {
	if share <= 0 {
		share = limit / parts
		if share < 1 {
			share = limit
		}
	}

	if share > limit {
		return limit
	}

	return share
}

// shareFits reports whether key may take size more bytes. An empty key is
// not in the share. The first charge may be larger than the share, so one
// oversized row can move. The next charge waits until this one is released.
func shareFits(held map[string]int64, key string, share, size int64) bool {
	if key == "" || share <= 0 || size <= 0 {
		return true
	}

	cur := held[key]
	if cur+size <= share {
		return true
	}

	return cur == 0
}

func addShare(held map[string]int64, key string, size int64) {
	if key == "" || size <= 0 {
		return
	}

	held[key] += size
}

func subShare(held map[string]int64, key string, size int64) {
	if key == "" || size <= 0 {
		return
	}

	held[key] -= size
	if held[key] <= 0 {
		delete(held, key)
	}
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
