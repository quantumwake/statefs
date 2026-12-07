// index_open_concurrency_test.go pins PERF-4:
// index-store opens of DIFFERENT namespaces run side by side up to
// Config.IndexOpenConcurrency, a first touch past that bound is refused
// (ErrIndexOpenBusy) rather than queued, and two first touches of the SAME
// namespace pay for one open.
package engine

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// openGate holds every index-store open inside the engine (the beforeOpen
// seam) until released, counting how many are in flight at once.
type openGate struct {
	mu       sync.Mutex
	gate     chan struct{}
	once     sync.Once
	inFlight atomic.Int32
	peak     atomic.Int32
	opens    atomic.Int32
}

func newOpenGate(t *testing.T, engine *Engine) *openGate {
	t.Helper()
	g := &openGate{gate: make(chan struct{})}
	t.Cleanup(g.release) // never leave an open — or the engine's Close — waiting
	engine.indexes.beforeOpen = func(string) {
		g.opens.Add(1)
		n := g.inFlight.Add(1)
		for {
			p := g.peak.Load()
			if n <= p || g.peak.CompareAndSwap(p, n) {
				break
			}
		}
		<-g.gate
		g.inFlight.Add(-1)
	}
	return g
}

func (g *openGate) release() { g.once.Do(func() { close(g.gate) }) }

// declared returns an indexed engine whose namespaces ns... each declare
// an index, with a first row appended so the store exists, and every
// store then closed by hand so the next touch is a real open.
func declared(t *testing.T, engine *Engine, namespaces ...string) {
	t.Helper()
	ctx := context.Background()
	for _, ns := range namespaces {
		if err := engine.SetIndexes(ctx, ns, byName); err != nil {
			t.Fatal(err)
		}
		appendRows(t, engine, ns, types.Record{"name": "seed"})
		engine.closeIndexes(ns)
	}
}

// TestIndexOpensOfDifferentNamespacesRunInParallel: eight namespaces
// first-touched at once must have more than one store opening at a time —
// the engine-wide lock that serialised them is gone.
func TestIndexOpensOfDifferentNamespacesRunInParallel(t *testing.T) {
	engine := newIndexedEngine(t, t.TempDir())
	names := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	declared(t, engine, names...)
	gate := newOpenGate(t, engine)

	var wg sync.WaitGroup
	for _, ns := range names {
		wg.Add(1)
		go func(ns string) {
			defer wg.Done()
			_, _ = engine.Append(context.Background(), ns, []types.Record{{"name": "x"}})
		}(ns)
	}

	// Let the appends reach their opens, then look at how many are inside.
	deadline := time.Now().Add(5 * time.Second)
	for gate.inFlight.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := gate.inFlight.Load(); got < 2 {
		t.Fatalf("only %d index store opening at once across 8 namespaces: opens are still serialised", got)
	}

	gate.release()
	wg.Wait()
	if p := gate.peak.Load(); p > int32(DefaultIndexOpenConcurrency) {
		t.Fatalf("peak concurrent opens %d exceeds the bound %d", p, DefaultIndexOpenConcurrency)
	}
}

// TestIndexOpenOverTheBoundIsRefusedNotQueued: with one opener slot, a
// second namespace's first touch while the first namespace's open is
// held must come back at once with ErrIndexOpenBusy — not wait behind it.
func TestIndexOpenOverTheBoundIsRefusedNotQueued(t *testing.T) {
	dir := t.TempDir()
	engine := newIndexedEngine(t, dir)
	declared(t, engine, "held", "next")
	engine.indexes.openSlots = make(chan struct{}, 1) // the bound under test
	gate := newOpenGate(t, engine)

	// The first open takes the only slot and is held inside it.
	go func() { _, _ = engine.Append(context.Background(), "held", []types.Record{{"name": "x"}}) }()
	deadline := time.Now().Add(5 * time.Second)
	for gate.inFlight.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if gate.inFlight.Load() != 1 {
		t.Fatal("the first open never started")
	}

	// The second namespace's first touch: refused, promptly.
	start := time.Now()
	_, err := engine.Append(context.Background(), "next", []types.Record{{"name": "y"}})
	took := time.Since(start)
	if !errors.Is(err, ErrIndexOpenBusy) {
		t.Fatalf("append while every opener slot is taken: err = %v, want ErrIndexOpenBusy (refuse, never queue)", err)
	}
	if took > time.Second {
		t.Fatalf("the refusal took %v: it queued behind the held open instead of refusing", took)
	}

	// Once the slot frees, the same namespace opens and the append lands.
	gate.release()
	deadline = time.Now().Add(5 * time.Second)
	for {
		_, err = engine.Append(context.Background(), "next", []types.Record{{"name": "y"}})
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("append after the slot freed: %v", err)
	}
}

// TestIndexOpenOfOneNamespaceIsSingleflight: four first touches of the
// same namespace at once open its store exactly once. Driven by IndexOf,
// not Append: appends already serialise on the namespace's WAL lock, so
// they would pass with the per-namespace open mutex removed — concurrent reads are what the mutex is for.
func TestIndexOpenOfOneNamespaceIsSingleflight(t *testing.T) {
	engine := newIndexedEngine(t, t.TempDir())
	declared(t, engine, "one")
	gate := newOpenGate(t, engine)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, release, err := engine.IndexOf(context.Background(), "one", "by_name")
			if err == nil {
				release()
			}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for gate.inFlight.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // give the other three time to arrive at the lock
	gate.release()
	wg.Wait()

	if n := gate.opens.Load(); n != 1 {
		t.Fatalf("one namespace touched four times opened its store %d times, want 1", n)
	}
}
