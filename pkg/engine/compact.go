// compact.go — compaction as the engine runs it: the manual entry point,
// the SCHEDULER (Config.Compaction.Interval > 0), the pause gates that
// bootstrap and block fetches hold while blocks are in flight, and the
// stats a status page shows. The compactor itself lives in pkg/compaction and is constructed
// in engine.go (rebuilt with S3 offload enabled in WithS3).
package engine

import (
	"context"
	"sync"
	"time"
)

// CompactionStats is what a status endpoint reports.
type CompactionStats struct {
	Scheduled  bool      `json:"scheduled"`            // a scheduler is running
	Interval   string    `json:"interval,omitempty"`   // its cadence
	OffloadS3  bool      `json:"offload_s3"`           // compacted blocks go to the S3 tier
	Runs       int64     `json:"runs"`                 // passes completed
	LastRun    time.Time `json:"last_run,omitempty"`   // when the last pass finished
	LastError  string    `json:"last_error,omitempty"` // from the last pass (cleared on success)
	LastTook   string    `json:"last_took,omitempty"`  // wall time of the last pass
	Namespaces int       `json:"namespaces,omitempty"` // namespaces visited by the last pass
	// MixedColumns counts merged columns stored as a JSON column because
	// their source blocks held values of different kinds (no value changed).
	MixedColumns int64 `json:"mixed_columns,omitempty"`
}

// Compact runs one compaction pass for the namespace, delegating to the
// engine's compactor (block merging / tier offload per Config.Compaction — see
// pkg/compaction). Waits for any in-flight bootstrap (PauseCompaction) and for
// the block fetches of this namespace (PauseCompactionOf).
func (e *Engine) Compact(ctx context.Context, namespace string) error {
	if err := ValidateNamespace(namespace); err != nil {
		return err
	}

	// The one place both the scheduler and CompactAll pass through. A
	// namespace that a transfer holds is left alone (see transferHeld).
	if e.transferHeld(namespace) {
		return nil
	}

	unlock, ok := e.lockGates(ctx, namespace)
	if !ok {
		return ctx.Err()
	}

	defer unlock()

	// Check again behind the gate: a pass that passed the first check, then
	// waited at the gate (a follower's fetch, an import), must not merge a
	// namespace that a transfer marked while it waited. SealTail and
	// ImportNamespace mark first and then pass the gate, so after the gate
	// the mark is visible.
	if e.transferHeld(namespace) {
		return nil
	}

	err := e.compactor.Compact(ctx, namespace)

	// Metering: compaction merges/tombstones blocks, so the running size
	// counter no longer matches the manifest — reseed on next read.
	e.invalidateSizes(namespace)
	return err
}

// CompactAll runs one pass over every namespace — what the scheduler does
// on each tick, and what an operator's "compact now" verb calls. The
// first error is returned after every namespace has had its turn.
func (e *Engine) CompactAll(ctx context.Context) error {
	start := time.Now()
	namespaces, err := e.manifest.ListNamespaces(ctx)
	if err != nil {
		e.recordCompaction(start, 0, err)
		return err
	}

	var first error
	for _, ns := range namespaces {
		if ctx.Err() != nil {
			first = ctx.Err()
			break
		}

		if err := e.Compact(ctx, ns); err != nil && first == nil {
			first = err
			e.logger.Warn("compaction pass failed", "namespace", ns, "error", err)
		}
	}

	e.recordCompaction(start, len(namespaces), first)
	return first
}

// lockGates takes the write side of the two gates of a pass: the engine's
// (compactGate), then the namespace's (fetchGate). It answers the function
// that releases them, or false when the context ended.
//
// It never blocks shutdown: a pause that is never resumed (a crashed
// bootstrap, a test that failed early) must not wedge Close. So it polls
// TryLock until the context ends.
//
// LOCK ORDER: compactGate, then the gate of the one namespace, and both
// before any other lock. A pass never waits for one gate with the other in
// its hand: when the second is taken it gives the first back. So a fetch of
// this namespace stops this pass only, not the bootstraps and seals that
// wait on compactGate, and no two gates can close a cycle.
func (e *Engine) lockGates(ctx context.Context, namespace string) (unlock func(), ok bool) {
	gate := e.fetchGate(namespace)
	for {
		if unlock, ok := e.tryGates(gate); ok {
			return unlock, true
		}

		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (e *Engine) tryGates(gate *sync.RWMutex) (unlock func(), ok bool) {
	if !e.compactGate.TryLock() {
		return nil, false
	}

	if !gate.TryLock() {
		e.compactGate.Unlock()
		return nil, false
	}

	return func() {
		gate.Unlock()
		e.compactGate.Unlock()
	}, true
}

// fetchGate answers the namespace's gate between its block fetches and its
// passes. One small entry per namespace name stays for the process, as in
// nsLocks: two callers must never have two gates for one name. The name comes
// from a feed request, so a name that no namespace can have makes no entry:
// all such names share one gate. A pass uses this function too, so a fetch
// and a pass of one name always meet at the same gate.
func (e *Engine) fetchGate(namespace string) *sync.RWMutex {
	if ValidateNamespace(namespace) != nil {
		namespace = ""
	}

	if gate, found := e.fetchGates.Load(namespace); found {
		return gate.(*sync.RWMutex)
	}

	gate, _ := e.fetchGates.LoadOrStore(namespace, &sync.RWMutex{})
	return gate.(*sync.RWMutex)
}

// PauseCompactionOf holds compaction of ONE namespace off until the returned
// resume func is called. The leader takes it for each manifest and block that
// it serves (replication/server.go). It waits for a pass of this namespace
// that runs, and not for a pass of another one.
//
// WHY one namespace is enough to keep a served block: a file is deleted only
// after its block was tombstoned, and only a pass of the block's own
// namespace tombstones it, behind this gate. The cleanup at the end of a pass
// deletes the tombstoned blocks of every namespace, but a block that was
// active when the caller listed it under this pause is not one of them.
//
// A namespace delete and a truncate do not use the gates, so a fetch that
// runs during one can fail.
func (e *Engine) PauseCompactionOf(namespace string) (resume func()) {
	gate := e.fetchGate(namespace)
	gate.RLock()
	return gate.RUnlock
}

// PauseCompaction holds compaction of every namespace off until the returned
// resume func is called. Bootstrap, import and repair take it for the whole
// install, so that no pass merges blocks while they add some. Many pauses may
// overlap; a pass waits for all of them. To serve a block, use
// PauseCompactionOf.
func (e *Engine) PauseCompaction() (resume func()) {
	e.compactGate.RLock()
	return e.compactGate.RUnlock
}

// CompactionStats answers the scheduler's state and the last pass's outcome.
func (e *Engine) CompactionStats() CompactionStats {
	e.compactMu.Lock()
	defer e.compactMu.Unlock()

	st := e.compactStats
	st.Scheduled = e.compactStop != nil
	if e.compactor != nil {
		st.MixedColumns = e.compactor.MixedColumns()
	}
	st.OffloadS3 = e.s3 != nil
	if e.config.Compaction.Interval > 0 {
		st.Interval = e.config.Compaction.Interval.String()
	}

	return st
}

func (e *Engine) recordCompaction(start time.Time, namespaces int, err error) {
	e.compactMu.Lock()
	defer e.compactMu.Unlock()

	e.compactStats.Runs++
	e.compactStats.LastRun = time.Now().UTC()
	e.compactStats.LastTook = time.Since(start).Round(time.Millisecond).String()
	e.compactStats.Namespaces = namespaces
	e.compactStats.LastError = ""
	if err != nil {
		e.compactStats.LastError = err.Error()
	}
}

// startCompactor runs CompactAll every Config.Compaction.Interval. Zero
// keeps the engine manual-only (the library default).
func (e *Engine) startCompactor() {
	interval := e.config.Compaction.Interval
	if interval <= 0 {
		return
	}

	// The goroutines close over their OWN channels: stopCompactor nils the
	// fields afterwards, and a field re-read from a goroutine would race it.
	stop := make(chan struct{})
	done := make(chan struct{})
	e.compactMu.Lock()
	e.compactStop, e.compactDone = stop, done
	e.compactMu.Unlock()
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				ctx, cancel := context.WithCancel(context.Background())
				go func() { // a stop mid-pass cancels the pass
					select {
					case <-stop:
						cancel()
					case <-ctx.Done():
					}
				}()
				_ = e.CompactAll(ctx)
				cancel()
			}
		}
	}()

	e.logger.Info("compaction scheduled", "interval", interval, "offload_s3", e.s3 != nil)
}

func (e *Engine) stopCompactor() {
	e.compactMu.Lock()
	stop, done := e.compactStop, e.compactDone
	e.compactStop, e.compactDone = nil, nil
	e.compactMu.Unlock()
	if stop == nil {
		return
	}

	close(stop)
	<-done
}
