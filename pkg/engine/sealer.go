package engine

import (
	"context"
	"runtime"
	"sync"
)

// sealer schedules a namespace's frozen segments for migration into Parquet blocks.
// The drain MECHANICS are shared on the Engine (drainSeals → sealHead, FIFO per
// namespace via sealMu); a sealer only decides HOW that work is dispatched and
// parallelized. Config.SealWorkers selects the concrete implementation:
//
//   - <= 1 (default): serialSealer — one background goroutine; every namespace's
//     seals funnel through it. Simple, and the production default.
//   - >  1:           poolSealer — N workers seal DIFFERENT namespaces concurrently
//     (FIFO preserved per namespace), so parquet-encode can use many cores.
//
// NOTE (kept as an opt-in alternative, not the default): the pool was added to
// relieve high-concurrency append throughput, but BenchmarkAppendConcurrency showed
// NO gain over the serial sealer — the bottleneck under load is the single-connection
// SQLite manifest (every InsertBlock serializes there) plus small-file I/O, not
// sealer CPU. So more sealer goroutines just queue at the same connection. It earns
// its keep only where parquet-encode genuinely dominates a seal (large segments).
// An internal gap list tracks this.
type sealer interface {
	start()
	stop()
	// enqueue schedules namespace ns (handle h) to be drained, and returns
	// without waiting for the sealer: a caller can hold the sealMu that the
	// sealer waits for (TruncateToFork). After stop it drains inline, so no
	// frozen tail is lost.
	enqueue(ctx context.Context, ns string, h *nsHandle)
}

// newSealer picks the concrete strategy from the SealWorkers knob.
func (e *Engine) newSealer() sealer {
	if e.config.SealWorkers > 1 {
		return &poolSealer{e: e, workers: e.config.SealWorkers, queue: newSealQueue()}
	}
	return &serialSealer{e: e, queue: newSealQueue()}
}

// startSealer selects the seal strategy (per SealWorkers) and starts it.
// Called from engine construction before recovery, so recovered pending
// segments can be enqueued immediately.
func (e *Engine) startSealer() {
	e.seal = e.newSealer()
	e.seal.start()
}

// stopSealer stops the running seal strategy. What is still queued is left to
// sealAllSegments, or to the recovery of the next start. No-op if the sealer was never started (WAL disabled).
func (e *Engine) stopSealer() {
	if e.seal != nil {
		e.seal.stop()
	}
}

// ---- sealQueue: the nudges that wait for a sealer ----------------------------

// sealQueue holds the namespaces that wait for a sealer, in arrival order.
//
// Problem: it was a channel of a fixed size. TruncateToFork holds sealMu while
// it enqueues, and the sealer needs that sealMu to go on and make room. With a
// full channel, neither went on, and the member sealed nothing until a
// restart.
//
// Decision: push never waits. Each handle is in the queue at most one time
// (nsHandle.sealQueued), so the namespaces of the member bound its length, and
// no fixed size is necessary.
type sealQueue struct {
	mu      sync.Mutex
	waiting []sealReq
	// ready holds one token while waiting is not empty.
	ready chan struct{}
}

func newSealQueue() *sealQueue {
	return &sealQueue{ready: make(chan struct{}, 1)}
}

// push adds a nudge, unless the handle waits already.
func (q *sealQueue) push(req sealReq) {
	if !req.handle.sealQueued.CompareAndSwap(false, true) {
		return
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	q.waiting = append(q.waiting, req)
	q.signal()
}

// pop takes the oldest nudge. A worker calls it after it took the token of
// ready, and pop puts the token back while more nudges wait, so another worker
// can start at once.
//
// It clears sealQueued before the caller drains. A rotation during the drain
// is then queued again, and no segment is lost.
func (q *sealQueue) pop() (sealReq, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiting) == 0 {
		return sealReq{}, false
	}

	req := q.waiting[0]
	q.waiting[0] = sealReq{} // the array must not keep the handle alive
	q.waiting = q.waiting[1:]
	req.handle.sealQueued.Store(false)
	if len(q.waiting) > 0 {
		q.signal()
	}

	return req, true
}

// signal puts the token in ready, if it is not there. The caller holds mu.
func (q *sealQueue) signal() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

// drainQueue seals what q holds until stop is closed. It does not empty the
// queue then (PERF-7): Close runs sealAllSegments right after, which seals the
// whole pending list of every namespace concurrently.
func (e *Engine) drainQueue(q *sealQueue, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-q.ready:
			if req, ok := q.pop(); ok {
				e.drainSeals(context.Background(), req.namespace, req.handle)
			}
		}
	}
}

// enqueueOrSeal queues the nudge, or seals inline when the sealer has stopped.
func (e *Engine) enqueueOrSeal(ctx context.Context, q *sealQueue, stop <-chan struct{}, req sealReq) {
	select {
	case <-stop:
		e.drainSeals(ctx, req.namespace, req.handle)
	default:
		q.push(req)
	}
}

// ---- serialSealer: one background goroutine (default) ------------------------

// serialSealer is the default strategy: a single background goroutine through
// which every namespace's seal work funnels, in nudge-arrival order.
type serialSealer struct {
	e      *Engine
	queue  *sealQueue
	stopCh chan struct{}
	done   chan struct{}
}

// start launches the sealer goroutine.
func (s *serialSealer) start() {
	s.stopCh = make(chan struct{})
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		s.e.drainQueue(s.queue, s.stopCh)
	}()
}

// stop signals the goroutine and waits for it to exit. No-op if start was
// never called. Not safe to call twice.
func (s *serialSealer) stop() {
	if s.stopCh == nil {
		return
	}
	close(s.stopCh)
	<-s.done
}

func (s *serialSealer) enqueue(ctx context.Context, ns string, h *nsHandle) {
	s.e.enqueueOrSeal(ctx, s.queue, s.stopCh, sealReq{namespace: ns, handle: h})
}

// ---- poolSealer: N workers; different namespaces seal concurrently -----------

// poolSealer runs `workers` goroutines so DIFFERENT namespaces can seal
// concurrently; per-namespace FIFO is preserved by sealMu (one in-flight seal
// per namespace), and the queue holds each namespace at most one time. See the
// sealer interface doc for why this is opt-in.
type poolSealer struct {
	e       *Engine
	workers int
	queue   *sealQueue
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

// start launches the worker goroutines, defaulting workers to GOMAXPROCS when
// unset (<= 0).
func (p *poolSealer) start() {
	if p.workers <= 0 {
		p.workers = max(1, runtime.GOMAXPROCS(0))
	}

	p.stopCh = make(chan struct{})
	for range p.workers {
		p.wg.Go(func() { p.e.drainQueue(p.queue, p.stopCh) })
	}
}

// stop signals every worker and waits for them to exit. No-op if start was
// never called. Not safe to call twice.
func (p *poolSealer) stop() {
	if p.stopCh == nil {
		return
	}
	close(p.stopCh)
	p.wg.Wait()
}

func (p *poolSealer) enqueue(ctx context.Context, ns string, h *nsHandle) {
	p.e.enqueueOrSeal(ctx, p.queue, p.stopCh, sealReq{namespace: ns, handle: h})
}
