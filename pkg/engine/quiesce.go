// quiesce.go is the one way a namespace's live WAL state is torn down — by a
// delete, a truncate to a fork, or a bootstrap that installed blocks past
// the follower's own tail. Each used to do it by hand, and two of the three
// raced the async sealer (STAB-ENG-3 and STAB-ENG-4):
// the sealer holds only sealMu, never the namespace lock, so a teardown that
// held the namespace lock alone ran under a seal in flight, or left a view
// behind for a seal already queued, which then committed a block of rows the
// teardown had just removed. An earlier change closed that class in TruncateToFork
// only; this is the same quiesce, shared.
package engine

// holdSeals waits out any seal in flight on namespace and keeps new ones out
// until release is called. The caller holds the namespace write lock; sealMu
// after it is the order the inline backpressure seal already takes, and the
// async sealer never holds the namespace lock, so there is no cycle. A
// namespace with no live handle answers a nil handle and a no-op release.
func (e *Engine) holdSeals(namespace string) (*nsHandle, func()) {
	raw, loaded := e.segments.Load(namespace)
	if !loaded {
		return nil, func() {}
	}

	h := raw.(*nsHandle)
	h.sealMu.Lock()
	return h, h.sealMu.Unlock
}

// dropLiveState tears down the namespace's live WAL state under held seals:
// it unregisters the handle, empties its view so a seal queued on it before
// the teardown finds nothing once sealMu is released, gives the segments'
// write-budget reservations back (RFC-0022 D-M8: no retireHead will ever run
// for them), closes their readers and WAL files, and releases the
// retained-WAL readers. The caller holds the namespace write lock and
// holdSeals' hold on h. It removes no files: the WAL directory is the
// caller's to delete or, for a truncate, to archive first.
func (e *Engine) dropLiveState(namespace string, h *nsHandle) {
	e.segments.Delete(namespace)
	h.viewMu.Lock()
	view := h.view.Swap(nil)
	h.viewMu.Unlock()
	if view != nil {
		e.dropSegmentsBudget(view.allSegments()...)
		for _, s := range view.allSegments() {
			s.closeReader()
			_ = s.closeWAL()
		}
	}

	h.closeRetained()
}
