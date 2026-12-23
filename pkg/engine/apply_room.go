// apply_room.go keeps a follower inside its write budget (write_budget.go).
//
// A client append that finds no room is refused, and the client tries again.
// A replica apply must never be refused, dropped or skipped: the leader has
// committed those rows. So the feed asks for room before it applies a batch.
// If there is none, it waits until seals free the bytes, and then it takes
// the same rows again from its own head. The follower lags in that time. Its
// memory does not grow.
//
// The wait must not hold anything that a seal, a delete, a promotion or a
// shutdown needs. So it is not inside AppendAt, which holds the engine open
// and takes the namespace lock. It is a separate step, and it ends when its
// context ends or the engine closes.
//
// Room goes to the waiting ones in the order in which they came. A large
// batch thus gets its turn behind many small ones. A turn is worth more than
// one small batch (applyTurn): a follower that is far behind in thousands of
// namespaces would else take a few rows of each in turn, and each seal would
// make a tiny block.
package engine

import (
	"context"
	"slices"
)

// applyTurn is the least room that a wait asks for, or a sixteenth of the
// budget if that is less. It is one pull of the feed
// (ServerOptions.MaxPullBytes in replication).
const applyTurn = 2 << 20

// ApplyRoom is the part of the write budget that one follower stream has in
// hand: room for a batch that is not applied yet. It is not safe for use by
// two goroutines at once.
type ApplyRoom struct {
	budget *writeBudget
	bytes  int64
}

// ApplyRoom answers an empty hand. The caller must call Release when it ends,
// and when it has caught up: room in hand is room that others do not get.
func (e *Engine) ApplyRoom() *ApplyRoom {
	return &ApplyRoom{budget: e.writeBudget}
}

// Take says if there is room for a batch of size payload bytes, in hand or in
// the budget. It does not wait, and it does not pass the ones that do.
func (r *ApplyRoom) Take(size int64) bool {
	if r.budget == nil {
		return true
	}

	r.budget.mu.Lock()
	defer r.budget.mu.Unlock()
	more := size - r.bytes
	if more <= 0 {
		return true
	}

	if len(r.budget.waiting) > 0 || !r.budget.fits(more) {
		return false
	}

	r.budget.promised += more
	r.bytes = size
	return true
}

// Spend takes a batch that was applied out of the hand. The apply has charged
// its bytes to their segment by then.
func (r *ApplyRoom) Spend(size int64) {
	r.give(min(size, r.bytes))
}

// Wait gives back what is in hand and waits in line for size bytes or more. It
// answers the context's error when that ends first, and ErrClosed when the
// engine closes. The caller must hold no lock and no batch.
func (r *ApplyRoom) Wait(ctx context.Context, size int64) error {
	r.Release()
	if r.budget == nil {
		return nil
	}

	size = max(size, min(applyTurn, r.budget.limit/16))
	waiter, err := r.budget.join(size)
	if err != nil {
		return err
	}

	select {
	case <-waiter.done:
	case <-ctx.Done():
		r.budget.leave(waiter)
		return ctx.Err()
	}

	if !waiter.granted {
		return ErrClosed
	}

	r.bytes = size
	return nil
}

// Release gives back all that is in hand.
func (r *ApplyRoom) Release() {
	r.give(r.bytes)
}

func (r *ApplyRoom) give(size int64) {
	if r.budget == nil || size == 0 {
		return
	}

	r.budget.mu.Lock()
	r.budget.promised -= size
	r.budget.giveRoom()
	r.budget.mu.Unlock()
	r.bytes -= size
}

// roomWaiter is one Wait in line.
type roomWaiter struct {
	size    int64
	granted bool          // room was promised; written before done closes
	done    chan struct{} // closed when it leaves the line, but for its own leave
}

// fits says if size more bytes have room. A batch larger than the whole
// budget can never have that much, and it must still be applied: it goes in
// at the low mark. The caller holds mu.
func (b *writeBudget) fits(size int64) bool {
	return b.current+b.promised+b.demand(size) <= b.limit
}

// demand is the room that must be free for a batch of size.
func (b *writeBudget) demand(size int64) int64 {
	if size > b.limit {
		return b.limit - b.limit/2
	}

	return size
}

// join puts a new waiter at the end of the line.
func (b *writeBudget) join(size int64) (*roomWaiter, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return nil, ErrClosed
	}

	waiter := &roomWaiter{size: size, done: make(chan struct{})}
	b.waiting = append(b.waiting, waiter)
	b.giveRoom()
	return waiter, nil
}

// leave takes a waiter that gave up out of the line. If room came at the same
// moment, the room goes back.
func (b *writeBudget) leave(waiter *roomWaiter) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if waiter.granted {
		b.promised -= waiter.size
	}

	b.waiting = slices.DeleteFunc(b.waiting, func(w *roomWaiter) bool { return w == waiter })
	b.giveRoom()
}

// giveRoom gives room to the head of the line for as long as it fits. The
// caller holds mu, and calls it after each change that frees room.
func (b *writeBudget) giveRoom() {
	for len(b.waiting) > 0 && b.fits(b.waiting[0].size) {
		waiter := b.waiting[0]
		b.waiting = b.waiting[1:]
		b.promised += waiter.size
		waiter.granted = true
		close(waiter.done)
	}
}

// close ends each wait and refuses new ones.
func (b *writeBudget) close() {
	if b == nil {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for _, waiter := range b.waiting {
		close(waiter.done)
	}
	b.waiting = nil
}
