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
	// enqueue schedules namespace ns (handle h) to be drained. It coalesces where
	// applicable and, on shutdown, drains inline so no frozen tail is lost.
	enqueue(ctx context.Context, ns string, h *nsHandle)
}

// newSealer picks the concrete strategy from the SealWorkers knob.
func (e *Engine) newSealer() sealer {
	if e.config.SealWorkers > 1 {
		return &poolSealer{e: e, workers: e.config.SealWorkers}
	}
	return &serialSealer{e: e}
}

// startSealer selects the seal strategy (per SealWorkers) and starts it.
// Called from engine construction before recovery, so recovered pending
// segments can be enqueued immediately.
func (e *Engine) startSealer() {
	e.seal = e.newSealer()
	e.seal.start()
}

// stopSealer stops the running seal strategy (draining its queue so no frozen
// tail is lost). No-op if the sealer was never started (WAL disabled).
func (e *Engine) stopSealer() {
	if e.seal != nil {
		e.seal.stop()
	}
}

// ---- serialSealer: one background goroutine (default) ------------------------

// serialSealer is the default strategy: a single background goroutine through
// which every namespace's seal work funnels, in nudge-arrival order. No
// coalescing is needed — the channel is deep and drainSeals tolerates
// already-drained nudges (sealHead returns "no progress").
type serialSealer struct {
	e      *Engine
	ch     chan sealReq
	stopCh chan struct{}
	done   chan struct{}
}

// start launches the sealer goroutine. On stop it first drains any queued
// nudges inline so no frozen tail is left unsealed at shutdown.
func (s *serialSealer) start() {
	s.ch = make(chan sealReq, 1024)
	s.stopCh = make(chan struct{})
	s.done = make(chan struct{})
	go func() {
		defer close(s.done)
		for {
			select {
			case <-s.stopCh:
				// No drain here (PERF-7): Close runs sealAllSegments right
				// after stop, which seals every namespace's whole pending
				// list concurrently — a serial drain of the queued nudges
				// first only made shutdown longer. A nudge that arrives
				// during stop seals inline (enqueue).
				return
			case req := <-s.ch:
				s.e.drainSeals(context.Background(), req.namespace, req.handle)
			}
		}
	}()
}

// stop signals the goroutine and waits for it to exit (it drains the queue
// first). No-op if start was never called. Not safe to call twice.
func (s *serialSealer) stop() {
	if s.stopCh == nil {
		return
	}
	close(s.stopCh)
	<-s.done
}

// enqueue queues a seal nudge for the namespace; if the sealer is stopping
// (stopCh closed) it seals inline instead so the tail isn't lost.
func (s *serialSealer) enqueue(ctx context.Context, ns string, h *nsHandle) {
	select {
	case s.ch <- sealReq{namespace: ns, handle: h}:
	case <-s.stopCh:
		s.e.drainSeals(ctx, ns, h) // shutting down: seal inline so the tail isn't lost
	}
}

// ---- poolSealer: N workers; different namespaces seal concurrently -----------

// poolSealer runs `workers` goroutines so DIFFERENT namespaces can seal
// concurrently; per-namespace FIFO is preserved by sealMu (one in-flight seal
// per namespace) and enqueue coalescing (≤1 queued nudge per namespace via
// nsHandle.sealQueued). See the sealer interface doc for why this is opt-in.
type poolSealer struct {
	e       *Engine
	workers int
	ch      chan sealReq
	stopCh  chan struct{}
	wg      sync.WaitGroup
}

// start launches the worker goroutines, defaulting workers to GOMAXPROCS when
// unset (<= 0).
func (p *poolSealer) start() {
	if p.workers <= 0 {
		if n := runtime.GOMAXPROCS(0); n > 0 {
			p.workers = n
		} else {
			p.workers = 1
		}
	}
	p.ch = make(chan sealReq, 4096)
	p.stopCh = make(chan struct{})
	p.wg.Add(p.workers)
	for i := 0; i < p.workers; i++ {
		go p.worker()
	}
}

// worker clears sealQueued BEFORE draining so a concurrent rotation re-enqueues (no
// lost segment); the drain loop reads the live view, so the same worker also seals
// any segment frozen mid-drain. sealMu (in sealHead) keeps one in-flight seal per ns.
func (p *poolSealer) worker() {
	defer p.wg.Done()
	for {
		select {
		case <-p.stopCh:
			// No drain (PERF-7): Close runs sealAllSegments right after
			// stop, which seals every namespace's pending list concurrently.
			return
		case req := <-p.ch:
			req.handle.sealQueued.Store(false)
			p.e.drainSeals(context.Background(), req.namespace, req.handle)
		}
	}
}

// stop signals every worker and waits for them to exit; queued nudges are
// left to sealAllSegments. No-op if start was never called. Not safe to
// call twice.
func (p *poolSealer) stop() {
	if p.stopCh == nil {
		return
	}
	close(p.stopCh)
	p.wg.Wait()
}

// enqueue coalesces: send only on the false→true transition (a worker clears it
// before draining, so a rotation during the drain re-enqueues), bounding the channel
// to ≤1 entry per namespace and stopping a hot namespace from monopolizing the pool.
func (p *poolSealer) enqueue(ctx context.Context, ns string, h *nsHandle) {
	if h.sealQueued.CompareAndSwap(false, true) {
		select {
		case p.ch <- sealReq{namespace: ns, handle: h}:
		case <-p.stopCh:
			h.sealQueued.Store(false)
			p.e.drainSeals(ctx, ns, h)
		}
	}
}
