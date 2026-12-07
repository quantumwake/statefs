package access

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The background fill: how a cold namespace's blocks reach the cache
// without the fetch being bound to one query's deadline.
//
// Before the fill existed, cacheBlocks fetched every missing block one at a
// time with the REQUEST's context. A namespace whose cold fetch took longer
// than the query timeout (30 s) could never be queried: each attempt was
// cancelled part-way (the gRPC stream ends with RST_STREAM CANCEL), kept the
// blocks it had finished, and failed. Now:
//
//   - each missing block has at most ONE in-flight fetch (a blockFlight,
//     keyed by its cache key), however many queries need it;
//   - the fetches of one namespace belong to one nsFill, which owns their
//     context (not any request's), runs at most FetchConcurrency at once,
//     and ends at FillTimeout or when the cache cannot hold the namespace;
//   - a query only WAITS: when its deadline passes first it is answered
//     with a *WarmingError and the fill goes on, so a later query finds the
//     blocks cached.
//
// The fill never pins a block. Pins belong to a bound view (pinAll), so a
// query that gave up holds nothing and eviction stays the disk cache's own.

const (
	// defaultFetchConcurrency is 2, not more: the member serves each block
	// fetch by loading the WHOLE block into memory (engine.ReadBlockFile,
	// unbudgeted by design for bootstrap), so every concurrent fetch is
	// one more block held in the member's heap.
	defaultFetchConcurrency = 2
	defaultFillTimeout      = 30 * time.Minute
)

// ErrCacheTooSmall is the fill's answer when the disk cache evicted a block
// this same fill had fetched: the cache cannot hold the namespace, so
// fetching the rest would only evict the start again.
var ErrCacheTooSmall = errors.New("the query cache cannot hold this namespace")

// WarmingError answers a query whose deadline passed while the blocks it
// needs were still being fetched. The fetch goes on in the background.
type WarmingError struct {
	Ready int // blocks of the view cached when the deadline passed
	Total int // blocks the view needs
	cause error
}

func (e *WarmingError) Error() string {
	return fmt.Sprintf("caching blocks: %d of %d ready: %v", e.Ready, e.Total, e.cause)
}

func (e *WarmingError) Unwrap() error { return e.cause }

// nsFill is one namespace's background fill: the context every block fetch
// of the namespace runs under, the slots that bound them, and the keys the
// fill has landed (the budget check's input).
type nsFill struct {
	ctx    context.Context
	cancel context.CancelCauseFunc
	slots  chan struct{}
	active int      // flights not finished yet (guarded by Layer.fillMu)
	landed []string // keys this fill added to the cache (guarded by Layer.fillMu)
}

// blockFlight is the one in-flight fetch of one block. done closes when it
// ends; err is set before that.
type blockFlight struct {
	fill *nsFill
	done chan struct{}
	err  error

	// prev is the flight this one replaced: the same block, in a fill that
	// had ended. This flight starts only once prev is done, so the two
	// never write (or remove) the same destination file at once.
	prev *blockFlight
}

// awaitFill starts (or joins) the fetch of every block of refs the cache
// does not hold, and waits until they have all ended or ctx ends. It
// answers nil when the fetches ended well (the caller pins and checks
// again), the first fetch error, or a *WarmingError when ctx ended first.
func (l *Layer) awaitFill(ctx context.Context, m Member, ns string, refs []BlockRef, keys []string) error {
	// Checked first: with nothing left to start (every block landed, but
	// one was evicted again before the pin), the caller would otherwise
	// loop past its own deadline.
	if ctx.Err() != nil {
		return &WarmingError{Ready: l.readyCount(keys), Total: len(keys), cause: context.Cause(ctx)}
	}

	flights := l.startFlights(m, ns, refs, keys)
	for _, flight := range flights {
		select {
		case <-flight.done:
			if flight.err != nil {
				return flight.err
			}
		case <-ctx.Done():
			return &WarmingError{Ready: l.readyCount(keys), Total: len(keys), cause: context.Cause(ctx)}
		}
	}

	return nil
}

// startFlights answers one flight for each block of refs the cache does not
// hold: the in-flight fetch already running for it, or a new one launched
// in the namespace's fill.
func (l *Layer) startFlights(m Member, ns string, refs []BlockRef, keys []string) []*blockFlight {
	l.fillMu.Lock()
	defer l.fillMu.Unlock()

	var flights []*blockFlight
	for i, ref := range refs {
		key := keys[i]
		if l.cache.Has(key) {
			continue
		}

		previous, inFlight := l.flights[key]
		if inFlight && previous.fill.ctx.Err() == nil {
			flights = append(flights, previous)
			continue
		}

		flight := &blockFlight{fill: l.fillLocked(ns), done: make(chan struct{}), prev: previous}
		flight.fill.active++
		l.flights[key] = flight
		flights = append(flights, flight)
		go l.fly(flight, m, ns, ref, key)
	}

	return flights
}

// fillLocked answers the namespace's running fill, or starts one. A fill
// whose context has ended (timeout, cancelled by a fork, the cache too
// small) is never joined: its flights are finishing with its error.
// Caller holds fillMu.
func (l *Layer) fillLocked(ns string) *nsFill {
	if fill, ok := l.fills[ns]; ok && fill.ctx.Err() == nil {
		return fill
	}

	timeout := l.FillTimeout
	if timeout <= 0 {
		timeout = defaultFillTimeout
	}

	concurrency := l.FetchConcurrency
	if concurrency <= 0 {
		concurrency = defaultFetchConcurrency
	}

	// The fill's context is deliberately NOT derived from any request: the
	// request that started it may end at once, and the queries that join
	// it later must not inherit its deadline. The block feed is the
	// service's own gRPC connection, so no caller credential is needed.
	timed, stop := context.WithTimeout(context.Background(), timeout)
	ctx, cancel := context.WithCancelCause(timed)
	fill := &nsFill{
		ctx:    ctx,
		cancel: func(cause error) { cancel(cause); stop() },
		slots:  make(chan struct{}, concurrency),
	}
	l.fills[ns] = fill
	return fill
}

// fly runs one block's fetch inside its fill and publishes the result.
func (l *Layer) fly(flight *blockFlight, m Member, ns string, ref BlockRef, key string) {
	if flight.prev != nil {
		<-flight.prev.done // ends promptly: its fill's context is done
		flight.prev = nil
	}

	flight.err = l.fetchInFill(flight.fill, m, ns, ref, key)
	if flight.err != nil {
		// The first failure ends the fill: queued fetches of a member that
		// refuses, or of a namespace the cache cannot hold, would fail or
		// evict in turn. The next query starts a fresh fill.
		flight.fill.cancel(flight.err)
	}

	l.fillMu.Lock()
	if l.flights[key] == flight {
		delete(l.flights, key)
	}

	flight.fill.active--
	if flight.fill.active == 0 {
		flight.fill.cancel(nil) // releases the timer; a later query starts a new fill
		if l.fills[ns] == flight.fill {
			delete(l.fills, ns)
		}
	}
	l.fillMu.Unlock()

	close(flight.done)
}

// fetchInFill takes one of the fill's slots, fetches the block, and adds
// it to the cache — unless the fill ended meanwhile, in which case the
// block is not added (a fork may have dropped its namespace's blocks).
func (l *Layer) fetchInFill(fill *nsFill, m Member, ns string, ref BlockRef, key string) error {
	select {
	case fill.slots <- struct{}{}:
	case <-fill.ctx.Done():
		return fmt.Errorf("fetch block %s: %w", ref.ID, context.Cause(fill.ctx))
	}

	defer func() { <-fill.slots }()
	if l.cache.Has(key) {
		return nil // another fill landed it meanwhile
	}

	abs := filepath.Join(l.Root, key)
	if err := l.Blocks.FetchBlock(fill.ctx, m, ns, ref, abs); err != nil {
		// A fetch the fill itself ended reports WHY the fill ended (the
		// cache too small, the fill's timeout, a fork), not the transport's
		// view of it ("RST_STREAM ... CANCEL").
		if cause := context.Cause(fill.ctx); cause != nil {
			return fmt.Errorf("fetch block %s: %w", ref.ID, cause)
		}

		return fmt.Errorf("fetch block %s: %w", ref.ID, err)
	}

	info, err := os.Stat(abs)
	if err != nil {
		return fmt.Errorf("stat fetched block %s: %w", ref.ID, err)
	}

	if err := context.Cause(fill.ctx); err != nil {
		os.Remove(abs)
		return fmt.Errorf("fetch block %s: %w", ref.ID, err)
	}

	l.cache.Add(key, info.Size())
	return l.checkBudget(fill, key)
}

// checkBudget records key as landed by fill and answers ErrCacheTooSmall
// when the cache has evicted a block this same fill landed. Eviction is
// least-recently-used and the fill never pins, so losing its own earlier
// block means nothing older was left to evict: the namespace does not fit.
func (l *Layer) checkBudget(fill *nsFill, key string) error {
	l.fillMu.Lock()
	defer l.fillMu.Unlock()
	fill.landed = append(fill.landed, key)
	for _, earlier := range fill.landed {
		if !l.cache.Has(earlier) {
			return fmt.Errorf("%w: block %s was evicted while the namespace was being cached", ErrCacheTooSmall, filepath.Base(earlier))
		}
	}

	return nil
}

// cancelFill ends the namespace's running fill (a fork: its blocks belong
// to the old manifest). Its flights finish with the cancellation, and the
// next query starts a new fill.
func (l *Layer) cancelFill(ns string) {
	l.fillMu.Lock()
	defer l.fillMu.Unlock()
	fill, ok := l.fills[ns]
	if !ok {
		return
	}

	fill.cancel(errors.New("the namespace's term changed; its cached blocks were dropped"))
	delete(l.fills, ns)
}
