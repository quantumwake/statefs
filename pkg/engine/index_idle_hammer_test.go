package engine

// index_idle_hammer_test.go is the -race stress test for the idle-close
// concurrency mechanism (RFC-0018 §12, openIndex.useLock): several
// goroutines appending and looking up on a handful of indexed namespaces
// for a couple of seconds while the janitor tries to close them out from
// under whatever is using them, on a TTL short enough that a namespace
// goes idle (and the janitor tries it) many times over the run. It
// asserts the invariant a close must never violate: no error from any
// append or lookup, every lookup's answer correct for the rows
// acknowledged before it started, and the final index contents match the
// rows. Run with -race -count=10 (see the change's verification report).
//
// The janitor's own wake period is floored at one second, which is far too
// slow to land a tick inside the few microseconds a close-and-reopen takes.
// The three tests after the hammer therefore drive closeIdleIndexes — the
// body of one janitor tick — in a tight loop instead, which is the same
// code the janitor runs and puts a close between every pair of appends
// rather than one every second. Each of them failed before the close path
// was fixed to hold the store's registry entry across Close; see the
// comment on closeEntryLocked.

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

const (
	hammerNamespaces      = 4
	hammerIdleTTL         = 50 * time.Millisecond
	hammerLookupsPerSpace = 3

	// startIndexJanitor floors the janitor's wake period at one second
	// however short the TTL, so a burst of activity followed by a QUIET
	// window shorter than that floor would never actually give the
	// janitor a namespace to find idle. hammerBurst/hammerQuiet alternate
	// activity with quiet windows comfortably longer than the floor, over
	// hammerRounds repeats, so the janitor gets several real chances to
	// close a namespace mid-quiet and something has to reopen it on the
	// next burst.
	hammerBurst  = 300 * time.Millisecond
	hammerQuiet  = 1300 * time.Millisecond
	hammerRounds = 3
)

func hammerNamespaceName(i int) string { return "hammer-" + strconv.Itoa(i) }

// TestIndexIdleCloseHammer is described in this file's own header
// comment.
func TestIndexIdleCloseHammer(test *testing.T) {
	engine := newBudgetEngine(test, test.TempDir(), hammerIdleTTL)
	ctx := context.Background()

	// committed[i] is the last position namespace i's appender has been
	// TOLD succeeded, -1 meaning none yet. A lookup goroutine reads it
	// BEFORE calling Lookup, so "the rows acknowledged before it started"
	// has an exact, race-free meaning to check the answer against.
	committed := make([]atomic.Int64, hammerNamespaces)
	for i := range committed {
		committed[i].Store(-1)
	}

	for i := 0; i < hammerNamespaces; i++ {
		if err := engine.SetIndexes(ctx, hammerNamespaceName(i), byName); err != nil {
			test.Fatalf("%s: set indexes: %v", hammerNamespaceName(i), err)
		}
	}

	stop := make(chan struct{})
	var paused atomic.Bool
	var wg sync.WaitGroup

	// Appenders: one per namespace, every row carrying the SAME indexed
	// value, so Lookup("v") always answers exactly the contiguous range
	// [0, committed] once the index has settled. Each respects paused, so
	// the quiet windows below are actually quiet — otherwise a namespace
	// under continuous load would never go idle for hammerIdleTTL at all.
	for i := 0; i < hammerNamespaces; i++ {
		wg.Add(1)
		go func(ns string, count *atomic.Int64) {
			defer wg.Done()
			position := int64(0)
			for {
				select {
				case <-stop:
					return
				default:
				}

				if paused.Load() {
					time.Sleep(5 * time.Millisecond)
					continue
				}

				if _, err := engine.Append(ctx, ns, []types.Record{{"name": "v"}}); err != nil {
					test.Errorf("%s: append %d: %v", ns, position, err)
					return
				}

				count.Store(position)
				position++
			}
		}(hammerNamespaceName(i), &committed[i])
	}

	// Lookups: several per namespace, hammering IndexOf+Lookup — and
	// release — while the janitor tries to close the same namespace's
	// store out from under them.
	for i := 0; i < hammerNamespaces; i++ {
		for l := 0; l < hammerLookupsPerSpace; l++ {
			wg.Add(1)
			go func(ns string, count *atomic.Int64) {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}

					if paused.Load() {
						time.Sleep(5 * time.Millisecond)
						continue
					}

					acknowledged := count.Load()
					found, release, err := engine.IndexOf(ctx, ns, "by_name")
					if err != nil {
						test.Errorf("%s: index of: %v", ns, err)
						continue
					}

					positions, err := found.(index.PointIndex).Lookup(ctx, "v")
					release()
					if err != nil {
						test.Errorf("%s: lookup: %v", ns, err)
						continue
					}

					if acknowledged < 0 {
						continue // nothing acknowledged yet; any answer is fine
					}

					if int64(len(positions)) <= acknowledged {
						test.Errorf("%s: lookup answered %d positions, want more than %d (acknowledged before the call)",
							ns, len(positions), acknowledged)
						continue
					}

					for at := int64(0); at <= acknowledged; at++ {
						if positions[at] != at {
							test.Errorf("%s: lookup position %d is %d, want %d (a row acknowledged before the call)",
								ns, at, positions[at], at)
							break
						}
					}
				}
			}(hammerNamespaceName(i), &committed[i])
		}
	}

	// Alternate a burst of activity with a quiet window longer than both
	// the TTL and the janitor's floor period, several times: the janitor
	// gets a real chance to find every namespace idle and close it during
	// each quiet window, and the next burst's first append/lookup has to
	// reopen it.
	for round := 0; round < hammerRounds; round++ {
		paused.Store(false)
		time.Sleep(hammerBurst)
		paused.Store(true)
		time.Sleep(hammerQuiet)
	}

	close(stop)
	wg.Wait()

	if closes := engine.IndexIdleCloses(); closes == 0 {
		test.Errorf("index_idle_closes = 0; the janitor never got a chance to race the appenders/lookups, so this run proved nothing")
	}

	// Final contents match the rows: every namespace's index answers
	// exactly [0, lastCommitted], however many times it was closed and
	// reopened along the way.
	for i := 0; i < hammerNamespaces; i++ {
		ns := hammerNamespaceName(i)
		want := committed[i].Load()

		found, release, err := engine.IndexOf(ctx, ns, "by_name")
		if err != nil {
			test.Fatalf("%s: final index of: %v", ns, err)
		}

		positions, err := found.(index.PointIndex).Lookup(ctx, "v")
		release()
		if err != nil {
			test.Fatalf("%s: final lookup: %v", ns, err)
		}

		if int64(len(positions)) != want+1 {
			test.Fatalf("%s: final index has %d positions, want %d (rows 0..%d acknowledged)", ns, len(positions), want+1, want)
		}

		for at, position := range positions {
			if position != int64(at) {
				test.Fatalf("%s: final position %d is %d, want %d", ns, at, position, at)
			}
		}
	}
}

// raceCap bounds each of the three close-racing tests below, which
// otherwise run until they have seen enough to prove something (raceLoops'
// own ready func). It is a ceiling on a stuck run, not the expected
// duration: on an idle machine they finish in well under a second.
const raceCap = 30 * time.Second

// raceMinRows/raceMinCloses/raceMinLookups are what "enough has happened"
// means to the tests below: enough appends that most of them had to reopen
// a store the closer had taken away, enough closes that they really did
// land between the appends and the lookups, and enough lookups to have met
// a close in progress many times over. The defect these tests were written
// against failed dozens of times a second, so these are generous.
const (
	raceMinRows    = 5
	raceMinCloses  = 20
	raceMinLookups = 50
)

// raceGroup is one set of identical goroutines in a close-racing test:
// count of them, each running body over and over.
type raceGroup struct {
	count int
	body  func() bool
}

// raceLoops runs every group until ready answers true — enough has
// happened for the test's assertions to mean something — or raceCap
// passes, then stops them all and joins. A body returns false to bow out
// early, after reporting its own failure.
//
// Why not a fixed window: every goroutine in these tests contends for ONE
// index store, and a close-and-reopen costs tens of milliseconds (RFC-0018
// §12.2.1), so on a loaded machine a fixed second fitted as little as one
// append — which tripped the "did this run prove anything" guard rather
// than finding a fault. Waiting for the work itself makes the run as long
// as the machine needs and no longer.
func raceLoops(ready func() bool, groups ...raceGroup) {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, group := range groups {
		for i := 0; i < group.count; i++ {
			wg.Add(1)
			go func(body func() bool) {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}

					if !body() {
						return
					}
				}
			}(group.body)
		}
	}

	deadline := time.Now().Add(raceCap)
	for !ready() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	close(stop)
	wg.Wait()
}

// raceUsePause is the gap each appending or reading goroutine leaves
// between one use of the store and the next in the janitor-driven race
// tests below.
//
// Without it the janitor cannot close anything, by design: it only
// TryLocks (tryCloseIdleIndex), and four goroutines using the store back
// to back hold the read side with no gap at all. Measured without it: one
// close in 30s. With it the TryLock finds gaps, and the race these tests
// exist for still happens on every close: a close holds the write side for
// tens of milliseconds (a Pebble flush and close, RFC-0018 §12.2.1), far
// longer than this pause, so goroutines waking from it arrive in the middle
// of a close and hit exactly the window closeEntryLocked guards.
const raceUsePause = 500 * time.Microsecond

// paced wraps a use-side race body so it leaves raceUsePause between uses.
func paced(body func() bool) func() bool {
	return func() bool {
		if !body() {
			return false
		}

		time.Sleep(raceUsePause)
		return true
	}
}

// closeIdleLoop is one goroutine's body: a janitor tick for which every
// store counts as idle, so every store not in use at that instant is
// closed. It is the janitor's own code, driven far faster than the
// janitor's floored period allows.
//
// The TTL is negative, not zero, on purpose. closeIdleIndexes takes its
// deadline as now-ttl BEFORE it looks at any store, and both its snapshot
// and tryCloseIdleIndex's re-check under the lock skip a store used after
// that deadline. With ttl=0 the deadline is the instant the tick began, so
// against a namespace under continuous load (the whole point of these
// tests) some append or lookup always stamps in between and the tick
// closes nothing: measured, 0 closes in 30s. A deadline an hour in the
// future makes every store idle to both checks, which leaves the use lock
// (the TryLock) as the only thing that can stop a close, and the use lock
// is what these tests exist to exercise.
//
// The small pause is what keeps it from starving the very appends and
// lookups it is supposed to be racing: without it this one goroutine
// spends the whole run holding or contending for the write lock, and
// hundreds of closes a second is already far more than the mechanism ever
// sees in production.
func closeIdleLoop(engine *Engine) func() bool {
	return func() bool {
		engine.closeIdleIndexes(-time.Hour)
		time.Sleep(200 * time.Microsecond)
		return true
	}
}

// TestIndexIdleCloseNeverFailsAConcurrentReopen is the regression test for
// the window a close leaves open if it takes its store out of the registry
// before Close has finished with it: the next append or lookup finds
// nothing open, opens the same index directory itself, and Pebble refuses
// the second open of a directory it still holds the lock on ("lock held by
// current process"). A lookup answers that as a 500; an append swallows it
// (the tap is skipped, the row waits for the next open's replay), so the
// lookups are what this test watches.
//
// It also proves the invariant on the append side: after a run in which
// the store was closed thousands of times between appends, EVERY
// acknowledged row is findable — none was lost to a close that landed in
// the same instant.
func TestIndexIdleCloseNeverFailsAConcurrentReopen(test *testing.T) {
	// The janitor itself is off: this test drives its tick directly (see
	// this file's header comment) rather than waiting out its floor.
	engine := newBudgetEngine(test, test.TempDir(), -1)
	ctx := context.Background()
	const namespace = "reopen-race"

	if err := engine.SetIndexes(ctx, namespace, byName); err != nil {
		test.Fatalf("set indexes: %v", err)
	}

	// acknowledged is the last position Append has returned success for, so
	// a lookup that reads it BEFORE it calls has an exact claim to check.
	var acknowledged atomic.Int64
	acknowledged.Store(-1)

	var failures sync.Map // message → *atomic.Int64, so one log line per distinct failure
	report := func(what string, err error) {
		counter, _ := failures.LoadOrStore(what+": "+err.Error(), &atomic.Int64{})
		counter.(*atomic.Int64).Add(1)
	}

	position := int64(0)
	appendOne := func() bool {
		if _, err := engine.Append(ctx, namespace, []types.Record{{"name": "v"}}); err != nil {
			report("append", err)
			return false
		}

		acknowledged.Store(position)
		position++
		return true
	}

	lookupOne := func() bool {
		before := acknowledged.Load()
		found, release, err := engine.IndexOf(ctx, namespace, "by_name")
		if err != nil {
			report("index of", err)
			return true
		}

		positions, err := found.(index.PointIndex).Lookup(ctx, "v")
		release()
		if err != nil {
			report("lookup", err)
			return true
		}

		if before < 0 || int64(len(positions)) > before {
			return true
		}

		test.Errorf("lookup answered %d positions, want more than %d (acknowledged before the call)", len(positions), before)
		return false
	}

	// Enough to prove something: a run of appends that each had closes
	// landing around them. Every append but the first has to reopen a
	// store the closer took away, which is the whole point.
	var lookups atomic.Int64
	countedLookup := func() bool {
		lookups.Add(1)
		return lookupOne()
	}

	raceLoops(
		func() bool {
			return acknowledged.Load() >= raceMinRows &&
				engine.IndexIdleCloses() >= raceMinCloses &&
				lookups.Load() >= raceMinLookups
		},
		raceGroup{1, closeIdleLoop(engine)},
		raceGroup{1, paced(appendOne)},
		raceGroup{3, paced(countedLookup)},
	)

	failures.Range(func(message, count any) bool {
		test.Errorf("%d x %s", count.(*atomic.Int64).Load(), strings.TrimSpace(message.(string)))
		return true
	})

	if engine.IndexStoresOpen() > 1 {
		test.Errorf("index_stores_open = %d after the run, want at most 1", engine.IndexStoresOpen())
	}

	if closes := engine.IndexIdleCloses(); closes < raceMinCloses {
		test.Fatalf("only %d closes in %v; the run proved nothing", closes, raceCap)
	}

	// Every acknowledged row is findable, whatever the run did to the store.
	want := acknowledged.Load() + 1
	if want <= raceMinRows {
		test.Fatalf("only %d rows were appended in %v; the run proved nothing", want, raceCap)
	}

	positions := lookupName(test, engine, namespace, "v")
	if int64(len(positions)) != want {
		test.Fatalf("final lookup answered %d positions, want %d (every acknowledged row)", len(positions), want)
	}

	for at, found := range positions {
		if found != int64(at) {
			test.Fatalf("final position %d is %d, want %d", at, found, at)
		}
	}
}

// TestSetIndexesNeverFailsAConcurrentOpen is the same hazard on the other
// close-and-reopen path: a declaration change closes the namespace's store
// and opens a new one in its place, and a lookup takes no namespace lock,
// so its own first touch can land between the two. Both opens then fail on
// the Pebble directory lock — the declaration change with an error to its
// caller, the lookup with a 500. SetIndexes holds the
// namespace's open lock across the pair to make it atomic against that touch.
func TestSetIndexesNeverFailsAConcurrentOpen(test *testing.T) {
	engine := newBudgetEngine(test, test.TempDir(), -1)
	ctx := context.Background()
	const namespace = "declare-race"

	if err := engine.SetIndexes(ctx, namespace, byName); err != nil {
		test.Fatalf("set indexes: %v", err)
	}

	if _, err := engine.Append(ctx, namespace, []types.Record{{"name": "v"}}); err != nil {
		test.Fatalf("append: %v", err)
	}

	var failures sync.Map
	report := func(what string, err error) {
		counter, _ := failures.LoadOrStore(what+": "+err.Error(), &atomic.Int64{})
		counter.(*atomic.Int64).Add(1)
	}

	// The same declaration every time: SetIndexes still closes and reopens
	// the store, and an unchanged definition is left as it was, so the
	// index keeps answering throughout.
	var redeclares, lookups atomic.Int64
	redeclare := func() bool {
		if err := engine.SetIndexes(ctx, namespace, byName); err != nil {
			report("set indexes", err)
		}

		redeclares.Add(1)
		return true
	}

	lookupOne := func() bool {
		lookups.Add(1)
		found, release, err := engine.IndexOf(ctx, namespace, "by_name")
		if err != nil {
			report("index of", err)
			return true
		}

		positions, err := found.(index.PointIndex).Lookup(ctx, "v")
		release()
		if err != nil {
			report("lookup", err)
			return true
		}

		if len(positions) != 1 || positions[0] != 0 {
			test.Errorf("lookup answered %v, want [0]", positions)
			return false
		}

		return true
	}

	// Enough to prove something: every redeclare is itself a close and a
	// reopen of the same directory, so raceMinCloses of them is the same
	// bar the janitor-driven tests set, met by the other close path.
	raceLoops(
		func() bool {
			return redeclares.Load() >= raceMinCloses && lookups.Load() >= raceMinLookups
		},
		raceGroup{1, redeclare},
		raceGroup{3, lookupOne},
	)

	if redeclares.Load() < raceMinCloses {
		test.Fatalf("only %d redeclarations in %v; the run proved nothing", redeclares.Load(), raceCap)
	}

	failures.Range(func(message, count any) bool {
		test.Errorf("%d x %s", count.(*atomic.Int64).Load(), strings.TrimSpace(message.(string)))
		return true
	})
}

// TestIndexReportersSurviveAnIdleClose covers the two engine calls that
// read a Maintainer WITHOUT taking its use lock: IndexStates, which the
// member's heartbeat asks for on every namespace on every beat, and
// IndexStoreMetrics. Both may therefore read a Maintainer that a close has
// just finished with, which is deliberate — taking the lock would make a
// heartbeat wait on a close, and stamping a use would keep an untouched
// store's idle clock running so the janitor never found it.
//
// It is safe because of what those two read: States answers from each
// index's own atomic mark over a map written once at Open, and StoreMetrics
// from Pebble's own mutex-guarded counters, which answer stale numbers
// after a close rather than panicking. This test is what says so still:
// under -race, with a close landing between the registry lookup and the
// read, over and over.
func TestIndexReportersSurviveAnIdleClose(test *testing.T) {
	engine := newBudgetEngine(test, test.TempDir(), -1)
	ctx := context.Background()
	const namespace = "reporter-race"

	if err := engine.SetIndexes(ctx, namespace, byName); err != nil {
		test.Fatalf("set indexes: %v", err)
	}

	// The appender is what reopens the store after each close, so the
	// reporters keep finding something to read rather than an empty
	// registry.
	appendOne := func() bool {
		if _, err := engine.Append(ctx, namespace, []types.Record{{"name": "v"}}); err != nil {
			test.Errorf("append: %v", err)
			return false
		}

		return true
	}

	var reports atomic.Int64
	readReports := func() bool {
		reports.Add(1)
		if _, err := engine.IndexStates(ctx, namespace); err != nil {
			test.Errorf("index states: %v", err)
			return false
		}

		engine.IndexStoreMetrics(namespace)
		return true
	}

	// Enough to prove something: enough closes that they really did land
	// between the reporters' registry lookup and their read, and enough
	// reports to have met one in progress many times over.
	raceLoops(
		func() bool {
			return engine.IndexIdleCloses() >= raceMinCloses && reports.Load() >= raceMinLookups
		},
		raceGroup{1, closeIdleLoop(engine)},
		raceGroup{1, paced(appendOne)},
		raceGroup{3, paced(readReports)},
	)

	if closes := engine.IndexIdleCloses(); closes < raceMinCloses {
		test.Fatalf("only %d closes in %v; the run proved nothing", closes, raceCap)
	}
}
