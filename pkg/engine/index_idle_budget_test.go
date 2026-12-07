package engine

// index_idle_budget_test.go is the standing regression test for
// RFC-0018 §12 (D15-12).
// It measures the PER-NAMESPACE cost of an index store — heap, goroutines,
// and open file descriptors — for a namespace with no index, one hash, one
// btree, one vector, and all three together (the search twin), asserts a
// ceiling with headroom over what was actually measured so the build fails
// the day that cost regresses, and then proves the fix: with a short
// Config.IndexIdleClose, the indexed namespaces' cost falls back to the
// PLAIN ceiling once the janitor has run, and a single touch reopens
// exactly one store with a correct answer.
//
// Measured 2026-09-20 on darwin/arm64 (go1.25, Apple Silicon laptop,
// APFS), engine.DefaultConfig with WALEnabled, per namespace (delta over
// N namespaces of the given shape, two rows appended to each, after two
// runtime.GC() calls) — this is this test's own -v output:
//
//	shape   heap (bytes)  goroutines  fds
//	plain          6,129        0.00  1.00
//	hash         274,268       23.00  9.00
//	btree        274,157       23.00  9.00
//	vector       274,172       23.00  9.00
//	triple       276,199       25.00  9.00
//
// A namespace of one index costs about the same as three: the cost is
// almost entirely the one Pebble store a namespace opens, shared by every
// index declared on it, not the indexes themselves.
//
// On the fd column, the one number worth reading carefully: an indexed
// namespace holds 9, and 8 of them are the index STORE — the ninth is the
// namespace's own WAL segment, which the plain row shows a plain
// namespace paying too and which an idle close does not touch. So "8 fds
// per index store" (RFC-0018 §12.2, ROADMAP, an internal gap list) and the 9 in the
// table above are the same reading from different baselines; the
// idle-close phase below asserts against the PLAIN ceiling measured in
// the same run rather than against either number written down here.
//
// The ceilings below are roughly double the larger of this platform's own
// numbers and the RFC's, so the test catches a regression against either
// baseline.
import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

// budgetPlainNamespaces/budgetIndexedNamespaces/budgetTripleNamespaces are
// chosen to keep the test to a few seconds: plain namespaces are cheap
// (no Pebble store to open), indexed ones each open a real one.
const (
	budgetPlainNamespaces    = 500
	budgetIndexedNamespaces  = 120
	budgetTripleNamespaces   = 80
	budgetIdleCloseNamespace = 15 // per shape, in the idle-close phase
)

var byAge = []index.Definition{{Name: "by_age", Type: "btree", Column: "age"}}

var byNameAgeEmbedding = []index.Definition{
	{Name: "by_name", Type: "hash", Column: "name"},
	{Name: "by_age", Type: "btree", Column: "age"},
	{Name: "by_embedding", Type: "vector", Column: "embedding", Dimensions: 2, Metric: index.MetricCosine, Model: "budget-model"},
}

// budgetRecord is one row for a budget namespace: enough columns to feed
// any of the four shapes below.
func budgetRecord(i int) types.Record {
	return types.Record{
		"name":      "user-" + strconv.Itoa(i),
		"age":       int64(i),
		"embedding": []any{float64(i % 7), float64((i + 1) % 7)},
	}
}

// budgetShape is one of the five namespace shapes the budget covers.
type budgetShape struct {
	name       string
	definePfx  string // namespace name prefix
	definition []index.Definition
}

func budgetShapes() []budgetShape {
	return []budgetShape{
		{"plain", "plain", nil},
		{"hash", "hash", byName},
		{"btree", "btree", byAge},
		{"vector", "vector", byEmbedding},
		{"triple", "triple", byNameAgeEmbedding},
	}
}

// newBudgetEngine opens a WAL-mode engine on directory with the given
// idle-close TTL (0 leaves the engine default in force; a negative one
// turns the janitor off, for a test that drives a close itself).
func newBudgetEngine(test testing.TB, directory string, idleClose time.Duration) *Engine {
	test.Helper()

	config := DefaultConfig()
	config.LocalPath = directory + "/blocks"
	config.ManifestPath = directory + "/statefs.db"
	config.WALEnabled = true
	config.IndexIdleClose = idleClose

	engine, err := NewEngine(config, nil)
	if err != nil {
		test.Fatalf("new engine: %v", err)
	}

	test.Cleanup(func() { engine.Close() })
	return engine
}

// populate creates count namespaces of shape, two rows each, declaring
// shape.definition first when it names one.
func populate(test *testing.T, engine *Engine, shape budgetShape, count int) {
	test.Helper()
	ctx := context.Background()

	for i := 0; i < count; i++ {
		namespace := fmt.Sprintf("%s-%d", shape.definePfx, i)
		if shape.definition != nil {
			if err := engine.SetIndexes(ctx, namespace, shape.definition); err != nil {
				test.Fatalf("%s: set indexes: %v", namespace, err)
			}
		}

		appendRows(test, engine, namespace, budgetRecord(2*i), budgetRecord(2*i+1))
	}
}

// snapshot is one point-in-time reading of the three resources the budget
// tracks.
type snapshot struct {
	heap       uint64
	goroutines int
	fds        int
	fdOK       bool
}

func takeSnapshot() snapshot {
	runtime.GC()
	runtime.GC()

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)

	fds, ok := openFileDescriptorCount()
	return snapshot{heap: mem.HeapAlloc, goroutines: runtime.NumGoroutine(), fds: fds, fdOK: ok}
}

// perNamespace is (after-before)/count for each resource; fds is left at
// zero with ok=false if either snapshot could not measure them.
type perNamespace struct {
	heap       float64
	goroutines float64
	fds        float64
	fdOK       bool
}

func (before snapshot) costOf(after snapshot, count int) perNamespace {
	return perNamespace{
		heap:       float64(int64(after.heap)-int64(before.heap)) / float64(count),
		goroutines: float64(after.goroutines-before.goroutines) / float64(count),
		fds:        float64(after.fds-before.fds) / float64(count),
		fdOK:       before.fdOK && after.fdOK,
	}
}

// openFileDescriptorCount answers this process's open file descriptors.
// /proc/self/fd is authoritative on Linux (CI). On macOS /dev/fd can be
// unreadable under sandboxing, so lsof is the fallback; if neither works
// ok is false and the caller skips only the fd assertion, never the whole
// test.
func openFileDescriptorCount() (int, bool) {
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		if entries, err := os.ReadDir(dir); err == nil {
			return len(entries), true
		}
	}

	out, err := exec.Command("lsof", "-p", strconv.Itoa(os.Getpid())).Output()
	if err != nil {
		return 0, false
	}

	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) == 0 {
		return 0, false
	}

	return len(lines) - 1, true // minus the header row
}

// TestIndexIdleCloseResourceBudget is the regression test: it
// measures what one namespace of each shape costs while nobody has
// touched it in a while, asserts a ceiling with headroom over the
// measured numbers (see this file's own header comment for the
// 2026-09-20 darwin/arm64 baseline), and then proves the idle janitor
// brings an indexed namespace's cost back down to the plain ceiling.
func TestIndexIdleCloseResourceBudget(test *testing.T) {
	engine := newBudgetEngine(test, test.TempDir(), 0) // default TTL: nothing closes during this phase

	costs := map[string]perNamespace{}
	for _, shape := range budgetShapes() {
		count := budgetIndexedNamespaces
		switch shape.name {
		case "plain":
			count = budgetPlainNamespaces
		case "triple":
			count = budgetTripleNamespaces
		}

		before := takeSnapshot()
		populate(test, engine, shape, count)
		after := takeSnapshot()
		costs[shape.name] = before.costOf(after, count)
	}

	test.Logf("per-namespace cost (heap bytes / goroutines / fds), platform %s/%s:", runtime.GOOS, runtime.GOARCH)
	for _, shape := range budgetShapes() {
		c := costs[shape.name]
		test.Logf("  %-6s heap=%.0f goroutines=%.2f fds=%.2f (fds measured: %v)", shape.name, c.heap, c.goroutines, c.fds, c.fdOK)
	}

	// Ceilings: 2x the larger of what this platform measured (see header
	// comment) and the RFC's own headline numbers, so the test catches a
	// regression against either.
	const (
		plainHeapCeiling  = 16 << 10  // 2.6x the ~6,129 bytes measured 2026-09-20
		indexHeapCeiling  = 600 << 10 // 2x the ~276,199 bytes measured (triple, the largest)
		indexGoroutineCap = 50.0      // 2x the 25 measured (triple)
		indexFDCap        = 18.0      // 2x the 9 measured
	)

	if c := costs["plain"]; c.heap > plainHeapCeiling {
		test.Errorf("plain namespace heap cost %.0f bytes exceeds the %d-byte ceiling", c.heap, plainHeapCeiling)
	}

	for _, name := range []string{"hash", "btree", "vector", "triple"} {
		c := costs[name]
		if c.heap > indexHeapCeiling {
			test.Errorf("%s namespace heap cost %.0f bytes exceeds the %d-byte ceiling", name, c.heap, indexHeapCeiling)
		}
		if c.goroutines > indexGoroutineCap {
			test.Errorf("%s namespace goroutine cost %.2f exceeds the %.0f ceiling", name, c.goroutines, indexGoroutineCap)
		}
		if !c.fdOK {
			test.Logf("%s: fds could not be measured on this platform; skipping the fd assertion for it", name)
			continue
		}
		if c.fds > indexFDCap {
			test.Errorf("%s namespace fd cost %.2f exceeds the %.0f ceiling", name, c.fds, indexFDCap)
		}
	}

	if test.Failed() {
		return
	}

	// ---- the point of the change: idle close brings the cost back down ----
	//
	// The TTL is short enough that the janitor starts closing namespaces
	// from EARLIER in the populate loop below before the loop even
	// finishes (each SetIndexes+append pair takes longer than the TTL, and
	// the janitor's period is a quarter of it) — that is the mechanism
	// working, not a race to guard against, so nothing here asserts how
	// many stores are open until AFTER the sleep below has given the
	// janitor a full period to close everything that is left.
	const idleTTL = 300 * time.Millisecond

	idleEngine := newBudgetEngine(test, test.TempDir(), idleTTL)
	plainBefore := takeSnapshot()
	populate(test, idleEngine, budgetShape{"plain", "idle-plain", nil}, budgetIdleCloseNamespace)
	plainAfter := takeSnapshot()
	plainCeiling := plainBefore.costOf(plainAfter, budgetIdleCloseNamespace)

	indexedShapes := []budgetShape{
		{"hash", "idle-hash", byName},
		{"btree", "idle-btree", byAge},
		{"vector", "idle-vector", byEmbedding},
		{"triple", "idle-triple", byNameAgeEmbedding},
	}

	before := takeSnapshot()
	for _, shape := range indexedShapes {
		populate(test, idleEngine, shape, budgetIdleCloseNamespace)
	}

	totalIndexed := int64(len(indexedShapes) * budgetIdleCloseNamespace)
	test.Logf("idle-close phase: %d indexed namespaces populated, %d already closed by the janitor before the loop finished",
		totalIndexed, idleEngine.IndexIdleCloses())

	// The janitor wakes every quarter of the TTL, floored at one second
	// (startIndexJanitor); idleTTL/4 < 1s, so the period is the 1s floor.
	// Two periods past the last append is comfortably past its next wake,
	// whichever namespace it lands on.
	time.Sleep(2 * time.Second)

	if open := idleEngine.IndexStoresOpen(); open != 0 {
		test.Fatalf("index_stores_open = %d after the janitor ran, want 0", open)
	}

	// At least one close per namespace. Not EXACTLY one: the TTL is short
	// enough that the janitor may close a namespace between its SetIndexes
	// and its first append, whose reopen then earns it a second close —
	// the mechanism working, not a fault. Paired with index_stores_open
	// being 0 above, "every namespace ended up closed" is what this says.
	if closes := idleEngine.IndexIdleCloses(); closes < totalIndexed {
		test.Fatalf("index_idle_closes = %d, want at least %d (every indexed namespace closed)", closes, totalIndexed)
	}

	afterClose := takeSnapshot()
	closedCost := before.costOf(afterClose, len(indexedShapes)*budgetIdleCloseNamespace)
	test.Logf("idle-close phase, after the janitor: heap=%.0f goroutines=%.2f fds=%.2f (fds measured: %v); plain ceiling heap=%.0f goroutines=%.2f fds=%.2f",
		closedCost.heap, closedCost.goroutines, closedCost.fds, closedCost.fdOK,
		plainCeiling.heap, plainCeiling.goroutines, plainCeiling.fds)

	// Headroom over the plain ceiling: the namespace handle itself (not
	// unloaded — RFC-0018 §12) still costs a little more than truly
	// nothing, so this compares against the plain ceiling plus the same
	// 2x headroom the shape assertions above use, not an exact match.
	if closedCost.heap > plainCeiling.heap*2+plainHeapCeiling {
		test.Errorf("closed indexed namespace heap cost %.0f exceeds the plain ceiling %.0f (x2 + floor)", closedCost.heap, plainCeiling.heap)
	}
	if closedCost.goroutines > plainCeiling.goroutines*2+1 {
		test.Errorf("closed indexed namespace goroutine cost %.2f exceeds the plain ceiling %.2f (x2 + 1)", closedCost.goroutines, plainCeiling.goroutines)
	}
	if closedCost.fdOK && plainCeiling.fdOK && closedCost.fds > plainCeiling.fds*2+1 {
		test.Errorf("closed indexed namespace fd cost %.2f exceeds the plain ceiling %.2f (x2 + 1)", closedCost.fds, plainCeiling.fds)
	}

	// Touching one namespace reopens exactly its own store, with a
	// correct answer — the store's cost was freed, not the row's data.
	found := lookupName(test, idleEngine, "idle-hash-0", "user-0")
	expect(test, "reopened lookup", found, 0)

	if open := idleEngine.IndexStoresOpen(); open != 1 {
		test.Fatalf("index_stores_open = %d after touching one namespace, want 1", open)
	}
}

// ---- what a reopen costs the append path ---------------------------------

// reopenSampleRows is how many rows each reopen benchmark's namespace holds
// before it starts timing: enough that the store has real content to open
// and a sealed block or two behind it, not so many that the setup
// dominates the run.
const reopenSampleRows = 2000

// BenchmarkIndexAppendAfterIdleClose is the operator-visible cost of the
// default: the FIRST append to a namespace whose index store the janitor
// closed pays for a Pebble open plus a replay from the mark, inside the
// append and under the namespace write lock, so a burst of appends to a
// just-closed namespace queues behind that one reopen and the rest are
// ordinary appends.
//
// It reports p50 and p99 over the timed appends beside the usual mean;
// BenchmarkIndexAppendSteadyState below is the same append with the store
// already open, which is what the difference should be read against. Run:
//
//	go test -run xxx -bench 'IndexAppend' -benchtime 300x ./pkg/engine/
func BenchmarkIndexAppendAfterIdleClose(bench *testing.B) {
	benchmarkReopenAppend(bench, true)
}

// BenchmarkIndexAppendSteadyState is the baseline for the benchmark above:
// the same append to the same namespace with nothing closing its store.
func BenchmarkIndexAppendSteadyState(bench *testing.B) {
	benchmarkReopenAppend(bench, false)
}

func benchmarkReopenAppend(bench *testing.B, closeFirst bool) {
	// The janitor is off: closing between appends by hand is the only way
	// to time EVERY append against a freshly closed store (its own period
	// is floored at a second).
	engine := newBudgetEngine(bench, bench.TempDir(), -1)
	ctx := context.Background()
	const namespace = "reopen-bench"

	if err := engine.SetIndexes(ctx, namespace, byName); err != nil {
		bench.Fatalf("set indexes: %v", err)
	}

	for i := 0; i < reopenSampleRows; i++ {
		if _, err := engine.Append(ctx, namespace, []types.Record{{"name": "v"}}); err != nil {
			bench.Fatalf("seed append: %v", err)
		}
	}

	samples := make([]time.Duration, 0, bench.N)
	bench.ResetTimer()
	for i := 0; i < bench.N; i++ {
		if closeFirst {
			bench.StopTimer()
			engine.closeIdleIndexes(0)
			bench.StartTimer()
		}

		start := time.Now()
		if _, err := engine.Append(ctx, namespace, []types.Record{{"name": "v"}}); err != nil {
			bench.Fatalf("append: %v", err)
		}

		samples = append(samples, time.Since(start))
	}

	bench.StopTimer()
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	bench.ReportMetric(float64(percentile(samples, 0.50).Microseconds()), "p50-us")
	bench.ReportMetric(float64(percentile(samples, 0.99).Microseconds()), "p99-us")
}

// percentile answers the value at fraction of a SORTED slice, nearest rank.
func percentile(sorted []time.Duration, fraction float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}

	at := int(float64(len(sorted)-1) * fraction)
	return sorted[at]
}

// ---- the janitor's own lifecycle -----------------------------------------

// TestIndexJanitorLifecycle covers the goroutine itself: a negative TTL
// starts none at all, a positive one starts exactly one, and Close stops
// AND joins it — no tick can run after Close returns, which is what lets
// closeAllIndexes assume nothing else is closing a store underneath it.
func TestIndexJanitorLifecycle(test *testing.T) {
	off := newBudgetEngine(test, test.TempDir(), -1)
	if off.indexes.janitorStop != nil {
		test.Errorf("a negative IndexIdleClose started a janitor; it should start none")
	}

	// Counted around one engine's whole life: an engine that leaves its
	// janitor running would show up here as a goroutine that never came
	// back, whatever else the process happens to be doing.
	before := runtime.NumGoroutine()
	engine, err := func() (*Engine, error) {
		config := DefaultConfig()
		directory := test.TempDir()
		config.LocalPath = directory + "/blocks"
		config.ManifestPath = directory + "/statefs.db"
		config.WALEnabled = true
		config.IndexIdleClose = time.Second
		return NewEngine(config, nil)
	}()
	if err != nil {
		test.Fatalf("new engine: %v", err)
	}

	if engine.indexes.janitorStop == nil {
		test.Fatalf("a positive IndexIdleClose started no janitor")
	}

	if err := engine.Close(); err != nil {
		test.Fatalf("close: %v", err)
	}

	if engine.indexes.janitorStop != nil {
		test.Errorf("Close left the janitor's stop channel in place; it should have joined and cleared it")
	}

	// Close is idempotent, and so is stopping a janitor that already
	// stopped — a second Close must not block on a channel nobody will
	// close again.
	if err := engine.Close(); err != nil {
		test.Errorf("second close: %v", err)
	}

	// The engine's other goroutines (sealer, sweeper, metrics) stop on
	// Close too, so the count comes back to where it started; give the
	// runtime a moment to reap them before believing otherwise.
	for i := 0; i < 50 && runtime.NumGoroutine() > before; i++ {
		time.Sleep(10 * time.Millisecond)
	}

	if after := runtime.NumGoroutine(); after > before {
		test.Errorf("goroutines %d before the engine, %d after it closed", before, after)
	}
}

// janitorScanStores is how many open stores BenchmarkIndexJanitorTick
// pretends a member is carrying: the shape of the question is "what does
// one wake cost a member holding ten thousand namespaces", which is far
// past what opening ten thousand real Pebble stores in a benchmark would
// allow.
const janitorScanStores = 10000

// BenchmarkIndexJanitorTick measures one janitor wake against a registry
// of janitorScanStores entries, NONE of them idle — the steady state on a
// busy member, and the case that has to stay cheap, since it is what the
// janitor pays every period forever whether or not there is anything to
// close.
//
// The entries carry no Maintainer. That is safe precisely because none of
// them is idle: closeIdleIndexes reads only lastUseNanos while it scans,
// and tryCloseIdleIndex is reached only for an entry past the deadline.
// The benchmark would panic on a nil Maintainer the day that stopped
// being true, which is a fair way to find out.
func BenchmarkIndexJanitorTick(bench *testing.B) {
	engine := newBudgetEngine(bench, bench.TempDir(), -1)
	for i := 0; i < janitorScanStores; i++ {
		engine.indexes.maintainers.Store("scan-"+strconv.Itoa(i), newOpenIndex(nil))
	}

	bench.ResetTimer()
	for i := 0; i < bench.N; i++ {
		engine.closeIdleIndexes(time.Hour)
	}

	// Nothing may be left in the registry for the engine's own Close to
	// trip over: these entries have no Maintainer to close.
	bench.StopTimer()
	engine.indexes.maintainers.Range(func(key, _ any) bool {
		engine.indexes.maintainers.Delete(key)
		return true
	})
}

// TestIdleCloseSparesAStoreUsedAfterTheSnapshot pins tryCloseIdleIndex's
// re-check of lastUseNanos under the lock. closeIdleIndexes decides which
// stores are idle from a lock-free snapshot and only then locks each one; a
// use that lands between the two must keep its store open, or the janitor
// closes a store that was used a moment ago and the next use pays a reopen.
// The window is too narrow to hit by racing, so the test drives the two
// halves by hand: take the deadline the snapshot would have used, USE the
// store after it, then run the locked half with that same deadline.
//
// Found by a mutation check: with the
// re-check removed, every other idle test still passed.
func TestIdleCloseSparesAStoreUsedAfterTheSnapshot(test *testing.T) {
	engine := newBudgetEngine(test, test.TempDir(), -1) // janitor off: this test is the janitor
	ctx := context.Background()
	const namespace = "used-after-snapshot"

	if err := engine.SetIndexes(ctx, namespace, byName); err != nil {
		test.Fatalf("set indexes: %v", err)
	}

	if _, err := engine.Append(ctx, namespace, []types.Record{{"name": "v"}}); err != nil {
		test.Fatalf("append: %v", err)
	}

	// The snapshot's deadline: everything last used at or before it looked idle.
	deadline := time.Now().UnixNano()
	time.Sleep(2 * time.Millisecond)

	// A use after the snapshot, and finished before the lock is tried.
	_, release, err := engine.IndexOf(ctx, namespace, "by_name")
	if err != nil {
		test.Fatalf("index of: %v", err)
	}

	release()

	engine.tryCloseIdleIndex(namespace, deadline)
	if open := engine.IndexStoresOpen(); open != 1 {
		test.Fatalf("a store used after the snapshot was closed: %d open, want 1", open)
	}

	if closes := engine.IndexIdleCloses(); closes != 0 {
		test.Fatalf("idle closes = %d, want 0", closes)
	}

	// And the same store IS closed once the deadline passes its last use,
	// so the test is not passing because the close never runs at all.
	engine.tryCloseIdleIndex(namespace, time.Now().UnixNano())
	if open := engine.IndexStoresOpen(); open != 0 {
		test.Fatalf("a store idle past the deadline stayed open: %d open, want 0", open)
	}
}
