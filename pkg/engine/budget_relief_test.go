package engine

// budget_relief_test.go pins the way out of a full write budget
// (budget_relief.go): many quiet namespaces, each too small for the age
// sweep, must not hold the member's budget for ever.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// reliefConfig is a member's shape in small: the production row gate, no
// row or byte rotation, and a budget that a few dozen small namespaces fill.
func reliefConfig(dir string, budgetBytes int64) Config {
	cfg := writeBudgetConfig(dir, budgetBytes)
	cfg.FlushThreshold = 1000
	cfg.MaxRowsPerFile = 50_000
	cfg.SegmentMaxAge = time.Second
	cfg.WALSync = "off"
	return cfg
}

// fillQuiet appends 20 small rows to one new namespace after another until
// the budget refuses, and answers how many namespaces took their rows.
func fillQuiet(t *testing.T, e *Engine) int {
	t.Helper()
	for n := 0; n < 10_000; n++ {
		_, err := e.Append(context.Background(), fmt.Sprintf("quiet-%04d", n), makeRecs(0, 20))
		if errors.Is(err, ErrOverWriteBudget) {
			return n
		}
		if err != nil {
			t.Fatalf("append to quiet-%04d: %v", n, err)
		}
	}

	t.Fatal("the budget never filled")
	return 0
}

// appendInTheEnd retries an append, as a client that honours Retry-After
// does, until it is admitted.
func appendInTheEnd(t *testing.T, e *Engine, namespace string) {
	t.Helper()
	deadline := time.Now().Add(testPatience)
	for {
		_, err := e.Append(context.Background(), namespace, makeRecs(0, 20))
		if err == nil {
			return
		}
		if !errors.Is(err, ErrOverWriteBudget) {
			t.Fatalf("append to %s: %v", namespace, err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("append to %s is still refused after %s: %v", namespace, testPatience, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestQuietNamespacesDoNotHoldTheBudget is the outage: the budget is full of
// namespaces with 20 small rows each. No segment passes a gate of the age
// sweep, and no more rows come to them. A new append must be admitted again,
// and no row of the quiet namespaces may be lost.
func TestQuietNamespacesDoNotHoldTheBudget(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 64<<10)
	// The relief runs while the test fills the budget. With a short age it
	// could seal as fast as a slow disk lets the test fill.
	cfg.SegmentMaxAge = time.Hour
	e := openEngine(t, cfg)
	defer e.Close()

	filled := fillQuiet(t, e)
	appendInTheEnd(t, e, "live")

	for n := 0; n < filled; n++ {
		namespace := fmt.Sprintf("quiet-%04d", n)
		rows := readAll(t, e, namespace, 100)
		if len(rows) != 20 {
			t.Fatalf("%s has %d rows after the relief, want 20", namespace, len(rows))
		}
		assertContiguous(t, rows, 0)
	}
}

// TestQuietNamespacesRecoverAfterARestart is the same outage met at start:
// a crash leaves the tails in the WAL, and the replay charges all of them.
func TestQuietNamespacesRecoverAfterARestart(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 64<<10)
	cfg.SegmentMaxAge = time.Hour // nothing is old enough after the restart
	e := openEngine(t, cfg)
	filled := fillQuiet(t, e)
	crash(e)

	e2 := openEngine(t, cfg)
	defer e2.Close()
	if _, err := e2.Append(context.Background(), "live", makeRecs(0, 20)); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("first append after the restart: err = %v, want ErrOverWriteBudget", err)
	}

	appendInTheEnd(t, e2, "live")
	for n := 0; n < filled; n++ {
		if rows := readAll(t, e2, fmt.Sprintf("quiet-%04d", n), 100); len(rows) != 20 {
			t.Fatalf("quiet-%04d has %d rows after the restart, want 20", n, len(rows))
		}
	}
}

// openManual opens an engine whose relief loop is off, so a test calls
// check itself and nothing seals between two assertions.
func openManual(t *testing.T, cfg Config) (*Engine, *budgetRelief) {
	t.Helper()
	e := openEngine(t, cfg)
	e.stopWALSweeper()
	e.stopBudgetRelief()
	t.Cleanup(func() { _ = e.Close() })
	return e, &budgetRelief{e: e}
}

// setBudget sizes the budget to a part of what is held now. It keeps the
// running total, which a new writeBudget would lose.
func setBudget(e *Engine, limit int64) {
	e.writeBudget.mu.Lock()
	e.writeBudget.limit = limit
	e.writeBudget.mu.Unlock()
}

// ageSegments makes each namespace's active segment look opened d earlier.
func ageSegments(e *Engine, d time.Duration) {
	e.segments.Range(func(_, v any) bool {
		if active := v.(*nsHandle).view.Load().activeOrNil(); active != nil {
			active.openedAt = active.openedAt.Add(-d)
		}
		return true
	})
}

// sealedRows is the number of rows the manifest holds for a namespace.
func sealedRows(t *testing.T, e *Engine, namespace string) int64 {
	t.Helper()
	rows, err := e.manifest.GetNamespaceRowCount(context.Background(), namespace)
	if err != nil {
		t.Fatalf("sealed rows of %s: %v", namespace, err)
	}

	return rows
}

// seedQuiet gives n namespaces 20 rows each and makes them quiet.
func seedQuiet(t *testing.T, e *Engine, n int) int64 {
	t.Helper()
	for i := 0; i < n; i++ {
		mustAppend(t, e, fmt.Sprintf("quiet-%04d", i), makeRecs(0, 20))
	}
	ageSegments(e, time.Hour)
	return budgetHeld(e)
}

func countSealed(t *testing.T, e *Engine, n int) int {
	t.Helper()
	sealed := 0
	for i := 0; i < n; i++ {
		if sealedRows(t, e, fmt.Sprintf("quiet-%04d", i)) > 0 {
			sealed++
		}
	}

	return sealed
}

// TestReliefLeavesSmallSegmentsWithoutPressure is the other half of the
// rule: just below the high mark, with old segments and no refusal, not one
// small block is made.
func TestReliefLeavesSmallSegmentsWithoutPressure(t *testing.T) {
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	held := seedQuiet(t, e, 12)
	limit := held*4/3 + 8 // 3/4 of it is just above held
	setBudget(e, limit)
	if use := (budgetUse{limit: limit, held: held}); use.held >= use.highMark() {
		t.Fatalf("the test is wrong: held %d is not below the high mark %d", held, use.highMark())
	}

	relief.check(context.Background(), time.Now())
	if sealed := countSealed(t, e, 12); sealed != 0 {
		t.Fatalf("%d small segments sealed without pressure, want 0", sealed)
	}
}

// TestReliefStopsAtTheLowMark: at the high mark the quiet segments seal
// before any append is refused, and no more of them than the low mark needs.
func TestReliefStopsAtTheLowMark(t *testing.T) {
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	const n = 16
	held := seedQuiet(t, e, n)
	setBudget(e, held*4/3)

	relief.check(context.Background(), time.Now())
	use := e.writeBudget.takeUse()
	if use.refusedTotal != 0 {
		t.Fatalf("refused = %d, want 0: the high mark comes before a refusal", use.refusedTotal)
	}
	if use.held > use.lowMark() {
		t.Fatalf("held = %d after the relief, want at most the low mark %d", use.held, use.lowMark())
	}
	if perNamespace := held / n; use.held < use.lowMark()-perNamespace {
		t.Fatalf("held = %d: the relief went more than one segment below the low mark %d", use.held, use.lowMark())
	}
	// Two thirds of the bytes must stay to reach 1/2 of a budget that is 4/3
	// of them, so about a third of the namespaces seal.
	if sealed := countSealed(t, e, n); sealed < n/4 || sealed > n/2 {
		t.Fatalf("%d of %d small segments sealed, want about a third", sealed, n)
	}
	if got := e.WriteBudgetStats().PressureSeals; got != int64(countSealed(t, e, n)) {
		t.Fatalf("pressure_seals = %d, want %d", got, countSealed(t, e, n))
	}

	// The relief is over: the next look makes no block.
	before := countSealed(t, e, n)
	relief.check(context.Background(), time.Now())
	if after := countSealed(t, e, n); after != before || relief.running {
		t.Fatalf("a second look sealed %d more segments (running=%v), want none", after-before, relief.running)
	}
}

// TestReliefLeavesYoungSegmentsUntilARefusal: at the high mark a segment
// that is younger than SegmentMaxAge is left alone. A refused append takes
// it too, but never one younger than a check.
func TestReliefLeavesYoungSegmentsUntilARefusal(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	cfg.SegmentMaxAge = 2 * time.Hour
	e, relief := openManual(t, cfg)
	mustAppend(t, e, "young", makeRecs(0, 20))
	ageSegments(e, cfg.SegmentMaxAge/2)
	setBudget(e, budgetHeld(e))

	relief.check(context.Background(), time.Now())
	if rows := sealedRows(t, e, "young"); rows != 0 {
		t.Fatalf("a young segment sealed at the high mark with no refusal")
	}

	refuse := func() {
		t.Helper()
		if _, err := e.Append(context.Background(), "other", makeRecs(0, 1)); !errors.Is(err, ErrOverWriteBudget) {
			t.Fatalf("append over the budget: err = %v, want ErrOverWriteBudget", err)
		}
	}
	refuse()
	opened := time.Now()
	e.loadView("young").active.openedAt = opened
	relief.check(context.Background(), opened.Add(reliefCheckInterval/2))
	if rows := sealedRows(t, e, "young"); rows != 0 {
		t.Fatalf("a segment younger than one check sealed")
	}

	// It is of age at the next check. No second refusal is needed for it.
	relief.check(context.Background(), opened.Add(reliefCheckInterval))
	if rows := sealedRows(t, e, "young"); rows != 20 {
		t.Fatalf("sealed rows after a refusal = %d, want 20", rows)
	}
	mustAppend(t, e, "other", makeRecs(0, 1))
}

// TestReliefDoesNotSealSmallWhenBusyHoldsTheBudget: when the quiet segments
// cannot bring the use to the low mark, they are not the cause, and making
// tiny blocks of them would free little.
func TestReliefDoesNotSealSmallWhenBusyHoldsTheBudget(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	cfg.SegmentMaxAge = time.Hour
	e, relief := openManual(t, cfg)
	seedQuiet(t, e, 4)
	mustAppend(t, e, "busy", makeRecs(0, 900))
	setBudget(e, budgetHeld(e)*5/4)

	relief.check(context.Background(), time.Now())
	if sealed := countSealed(t, e, 4); sealed != 0 {
		t.Fatalf("%d small segments sealed although a busy one holds the budget, want 0", sealed)
	}
}

// TestReliefOrder: the largest segment goes first, then the older of two
// equal ones, and the choice stops when it frees enough.
func TestReliefOrder(t *testing.T) {
	e, _ := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	mustAppend(t, e, "small", makeRecs(0, 5))
	mustAppend(t, e, "equal-older", makeRecs(0, 20))
	mustAppend(t, e, "equal-newer", makeRecs(0, 20))
	mustAppend(t, e, "large", makeRecs(0, 60))
	ageSegments(e, time.Hour)
	older := e.loadView("equal-newer").active.openedAt.Add(-time.Minute)
	e.loadView("equal-older").active.openedAt = older

	names := func(target int64) []string {
		var out []string
		for _, pick := range e.choosePressureSeals(budgetUse{limit: 1 << 20, held: budgetHeld(e)}, target, time.Now(), time.Time{}) {
			out = append(out, pick.namespace)
		}
		return out
	}
	want := []string{"large", "equal-older", "equal-newer", "small"}
	if got := names(0); !slices.Equal(got, want) {
		t.Fatalf("order = %v, want %v", got, want)
	}
	if got := names(budgetHeld(e) - 1); !slices.Equal(got, want[:1]) {
		t.Fatalf("to free one byte the choice is %v, want %v", got, want[:1])
	}
}

// TestReliefCountsSealsUnderWay: bytes of segments the sealer already has
// are on their way back, so no small block is made for them.
func TestReliefCountsSealsUnderWay(t *testing.T) {
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	seedQuiet(t, e, 4)
	mustAppend(t, e, "sealing", makeRecs(0, 100))

	parked, release := make(chan struct{}), make(chan struct{})
	var taken atomic.Bool
	e.beforeSeal = func() {
		if taken.CompareAndSwap(false, true) { // only the first seal waits
			close(parked)
			<-release
		}
	}
	e.rotateActive(context.Background(), "sealing")
	<-parked
	// Either the quiet segments or the seal under way can reach the low mark.
	setBudget(e, budgetHeld(e)*5/4)
	relief.check(context.Background(), time.Now())
	sealed := countSealed(t, e, 4)
	close(release)
	if sealed != 0 {
		t.Fatalf("%d small segments sealed while the seal under way frees enough, want 0", sealed)
	}
	waitForSealed(t, e, "sealing", 100)
}

// TestReliefMakesRoomForTheRefusedAppend: an append larger than the room
// above the low mark is admitted after the relief. Its Retry-After must come
// true as well. An append larger than the budget never can, and starts no
// relief.
func TestReliefMakesRoomForTheRefusedAppend(t *testing.T) {
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	held := seedQuiet(t, e, 8)
	limit := held * 5 / 2 // held is 40% of it, under both marks
	setBudget(e, limit)

	refuse := func(records []types.Record) {
		t.Helper()
		if _, err := e.Append(context.Background(), "large", records); !errors.Is(err, ErrOverWriteBudget) {
			t.Fatalf("err = %v, want ErrOverWriteBudget", err)
		}
	}

	refuse(bigRecs(0, 1, int(limit*2)))
	relief.check(context.Background(), time.Now())
	if sealed := countSealed(t, e, 8); sealed != 0 {
		t.Fatalf("%d segments sealed for an append that can never fit, want 0", sealed)
	}

	large := bigRecs(0, 1, int(limit*8/10))
	refuse(large)
	relief.check(context.Background(), time.Now())
	mustAppend(t, e, "large", large)
	if sealed := countSealed(t, e, 8); sealed == 8 {
		t.Fatal("every segment sealed; the append did not need all of them")
	}
}

// TestReliefGoesOnBelowTheHighMark: a relief that one round does not finish
// goes on to its target although the use is below the high mark again, and
// remembers the refusal it works for. The next relief starts anew.
func TestReliefGoesOnBelowTheHighMark(t *testing.T) {
	relief := &budgetRelief{}
	now := time.Now()
	at := func(seconds int) time.Time { return now.Add(time.Duration(seconds) * time.Second) }
	if relief.begin(budgetUse{limit: 100, held: 74}, now) {
		t.Fatal("a relief began below the high mark with no refusal")
	}

	steps := []struct {
		held, refused, target int64
		refusedAt             time.Time
	}{
		{held: 75, target: 50},
		{held: 60, target: 50},
		{held: 60, refused: 70, target: 30, refusedAt: at(2)},
		{held: 60, target: 30, refusedAt: at(2)},
		{held: 60, refused: 10, target: 30, refusedAt: at(4)},
	}
	for i, step := range steps {
		if !relief.begin(budgetUse{limit: 100, held: step.held, refused: step.refused}, at(i)) {
			t.Fatalf("step %d: the relief is not running", i)
		}
		if relief.target != step.target || !relief.refusedAt.Equal(step.refusedAt) {
			t.Fatalf("step %d: target %d refusedAt %v, want %d %v", i, relief.target, relief.refusedAt, step.target, step.refusedAt)
		}
	}

	relief.finish(budgetUse{})
	if !relief.begin(budgetUse{limit: 100, held: 80}, at(9)) || relief.target != 50 || !relief.refusedAt.IsZero() {
		t.Fatalf("a new relief kept target %d and refusedAt %v of the last one", relief.target, relief.refusedAt)
	}
}

// TestReliefOnAFollower: a replica apply is never refused, so a follower's
// use can pass the limit. The same relief brings it back, by the follower's
// own clock and with the follower's own block boundaries.
func TestReliefOnAFollower(t *testing.T) {
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	const n = 12
	setBudget(e, 512)
	for i := 0; i < n; i++ {
		if _, err := e.AppendAt(context.Background(), fmt.Sprintf("quiet-%04d", i), makeRecs(0, 20), 0); err != nil {
			t.Fatalf("replica apply over the budget: %v", err)
		}
	}
	if use := budgetHeld(e); use <= 512 {
		t.Fatalf("held = %d, want more than the limit", use)
	}

	ageSegments(e, time.Hour)
	relief.check(context.Background(), time.Now())
	if held := budgetHeld(e); held > 256 {
		t.Fatalf("held = %d on the follower after the relief, want at most 256", held)
	}

	// The feed goes on where it was, in the middle of what is now two
	// segments.
	if _, err := e.AppendAt(context.Background(), "quiet-0000", makeRecs(20, 5), 20); err != nil {
		t.Fatalf("replica apply after the relief: %v", err)
	}
	rows := readAll(t, e, "quiet-0000", 100)
	if len(rows) != 25 {
		t.Fatalf("rows = %d, want 25", len(rows))
	}
	assertContiguous(t, rows, 0)
}

// TestReliefKeepsTheRowsOfALaggingFollower: an early seal on a leader must
// not force a follower that is behind to copy blocks. The sealed segment's
// WAL file stays until the followers pass it, as after any other seal, and
// the cursor goes on from there into the new segment.
func TestReliefKeepsTheRowsOfALaggingFollower(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	cfg.WALRetainUnacked = true // a member of a group
	e, relief := openManual(t, cfg)
	setBudget(e, seedQuiet(t, e, 1))
	relief.check(context.Background(), time.Now())
	if rows := sealedRows(t, e, "quiet-0000"); rows != 20 {
		t.Fatalf("sealed rows = %d, want 20", rows)
	}

	mustAppend(t, e, "quiet-0000", makeRecs(20, 5))
	cursor := e.OpenReplicaCursor("quiet-0000", 0)
	var got []types.Record
	for {
		records, err := cursor.Next(100)
		if err != nil {
			t.Fatalf("the feed from row %d: %v", cursor.Position(), err)
		}
		if len(records) == 0 {
			break
		}
		got = append(got, records...)
	}
	if len(got) != 25 {
		t.Fatalf("the follower got %d rows, want 25", len(got))
	}
	assertContiguous(t, got, 0)
}

// TestReliefSkipsASegmentThatChanged: between the choice and the seal the
// segment can be rotated, or its namespace deleted and made again. The
// segment that stands there now was not chosen.
func TestReliefSkipsASegmentThatChanged(t *testing.T) {
	ctx := context.Background()
	e, _ := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	seedQuiet(t, e, 3)
	picks := e.choosePressureSeals(budgetUse{limit: 1 << 20, held: budgetHeld(e)}, 0, time.Now(), time.Time{})
	if len(picks) != 3 {
		t.Fatalf("picks = %d, want 3", len(picks))
	}

	byName := map[string]pressureSeal{}
	for _, pick := range picks {
		byName[pick.namespace] = pick
	}

	// Rotated by someone else, then written again.
	e.rotateActive(ctx, "quiet-0000")
	waitForRetired(t, e, "quiet-0000")
	mustAppend(t, e, "quiet-0000", makeRecs(20, 3))
	if got := e.sealForBudget(byName["quiet-0000"]); got != pressureSkipped {
		t.Fatalf("outcome for a rotated segment = %d, want skipped", got)
	}
	if rows := sealedRows(t, e, "quiet-0000"); rows != 20 {
		t.Fatalf("sealed rows = %d, want 20: the new segment was not chosen", rows)
	}

	// Deleted and made again.
	if err := e.DeleteNamespace(ctx, "quiet-0001"); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, e, "quiet-0001", makeRecs(0, 3))
	if got := e.sealForBudget(byName["quiet-0001"]); got != pressureSkipped {
		t.Fatalf("outcome for a deleted namespace = %d, want skipped", got)
	}

	// Written since the choice: the same segment, so the new rows go along.
	mustAppend(t, e, "quiet-0002", makeRecs(20, 7))
	if got := e.sealForBudget(byName["quiet-0002"]); got != pressureSealed {
		t.Fatalf("outcome for a segment that grew = %d, want sealed", got)
	}
	if rows := sealedRows(t, e, "quiet-0002"); rows != 27 {
		t.Fatalf("sealed rows = %d, want 27", rows)
	}
}

// TestReliefDoesNotLoopOnFailingSeals: with a disk that takes no block, a
// round stops after a few seals, the next one waits longer, and the segments
// that failed are not tried by the relief again. When the disk is back the
// budget drains and no row is lost.
func TestReliefDoesNotLoopOnFailingSeals(t *testing.T) {
	ctx := context.Background()
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	const n = 40
	held := seedQuiet(t, e, n)
	setBudget(e, held)

	var failing atomic.Bool
	failing.Store(true)
	e.sealErr = func() error {
		if failing.Load() {
			return errors.New("injected: no space left on device")
		}
		return nil
	}

	pending := func() int {
		count := 0
		for i := 0; i < n; i++ {
			count += len(e.loadView(fmt.Sprintf("quiet-%04d", i)).pending)
		}
		return count
	}

	relief.check(ctx, time.Now())
	first := pending()
	// Each worker can have one seal in hand when the third failure lands.
	if most := reliefMaxFailures + reliefWorkers; first == 0 || first > most {
		t.Fatalf("%d segments frozen by a round of failing seals, want 1 to %d", first, most)
	}
	if held != budgetHeld(e) {
		t.Fatalf("held moved from %d to %d although no segment sealed", held, budgetHeld(e))
	}

	relief.check(ctx, relief.notBefore.Add(-time.Nanosecond))
	if got := pending(); got != first {
		t.Fatalf("the relief froze %d more segments inside its wait", got-first)
	}

	// Each failed round waits twice as long as the one before, up to a limit.
	waits := []time.Duration{relief.wait}
	for range 5 {
		relief.check(ctx, relief.notBefore.Add(reliefMaxWait)) // those that failed may be tried again
		waits = append(waits, relief.wait)
	}
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second, reliefMaxWait, reliefMaxWait}
	if !slices.Equal(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}

	// The disk is back. Nothing else tries the frozen segments again: no
	// sweep runs here. After their wait the relief takes them too.
	failing.Store(false)
	relief.check(ctx, relief.notBefore.Add(reliefMaxWait))
	if got := budgetHeld(e); got > held/2 {
		t.Fatalf("held = %d after the disk came back, want at most %d", got, held/2)
	}
	if relief.failedRounds != 0 {
		t.Fatalf("failed rounds = %d after a round that sealed, want 0", relief.failedRounds)
	}
	for i := range n {
		if rows := readAll(t, e, fmt.Sprintf("quiet-%04d", i), 100); len(rows) != 20 {
			t.Fatalf("quiet-%04d has %d rows, want 20", i, len(rows))
		}
	}
}

// TestReliefLeavesAStuckNamespace: when a namespace's oldest segment cannot
// seal, one more rotation there frees nothing, so the relief leaves it alone
// for a time. It also does not count on that segment's bytes: the others
// must free the room. After that time the relief tries it again, frozen
// segments included, and with no sweep nothing else would.
func TestReliefLeavesAStuckNamespace(t *testing.T) {
	ctx := context.Background()
	e, _ := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	mustAppend(t, e, "stuck", makeRecs(0, 60))
	var failing atomic.Bool
	failing.Store(true)
	e.sealErr = func() error {
		if failing.Load() {
			return errors.New("injected seal failure")
		}
		return nil
	}
	before := time.Now()
	e.rotateActive(ctx, "stuck")
	stuck, _ := e.nsHandleFor("stuck", false)
	e.drainSeals(ctx, "stuck", stuck)

	mustAppend(t, e, "stuck", makeRecs(60, 50))
	seedQuiet(t, e, 2)
	choose := func(now time.Time) []pressureSeal {
		held := budgetHeld(e)
		return e.choosePressureSeals(budgetUse{limit: 1 << 20, held: held}, held/2, now, now)
	}
	names := func(now time.Time) []string {
		var out []string
		for _, pick := range choose(now) {
			out = append(out, pick.namespace)
		}
		return out
	}
	if got, want := names(before), []string{"quiet-0000", "quiet-0001"}; !slices.Equal(got, want) {
		t.Fatalf("choice = %v, want %v: not the stuck namespace, and no wait for its bytes", got, want)
	}

	later := time.Now().Add(reliefMaxWait)
	held, _ := reservedBytes(e, "stuck")
	picks := choose(later)
	if len(picks) != 1 || picks[0].namespace != "stuck" || picks[0].bytes != held {
		t.Fatalf("choice after the wait = %+v, want stuck with all its %d bytes", picks, held)
	}

	failing.Store(false)
	if got := e.sealForBudget(picks[0]); got != pressureSealed {
		t.Fatalf("outcome with the disk back = %d, want sealed", got)
	}
	if rows := sealedRows(t, e, "stuck"); rows != 110 {
		t.Fatalf("sealed rows = %d, want all 110", rows)
	}
	mustAppend(t, e, "stuck", makeRecs(110, 90))
	ageSegments(e, time.Hour)
	if got, want := names(time.Now()), []string{"stuck"}; !slices.Equal(got, want) {
		t.Fatalf("choice after the head sealed = %v, want %v", got, want)
	}
}

// TestReliefTakesAFrozenSegmentThatFailed: a namespace with a failed head and
// no rows after it has nothing to rotate. Its frozen segment is still tried.
func TestReliefTakesAFrozenSegmentThatFailed(t *testing.T) {
	ctx := context.Background()
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	setBudget(e, seedQuiet(t, e, 1))
	e.sealErr = func() error { return errors.New("injected seal failure") }
	before := time.Now()
	if _, err := e.SealTail(ctx, "quiet-0000", false); err == nil {
		t.Fatal("SealTail did not report the failed seal")
	}

	e.sealErr = nil
	relief.check(ctx, before)
	if rows := sealedRows(t, e, "quiet-0000"); rows != 0 {
		t.Fatal("the relief tried the segment at once")
	}
	relief.check(ctx, time.Now().Add(reliefMaxWait))
	if rows := sealedRows(t, e, "quiet-0000"); rows != 20 {
		t.Fatalf("sealed rows = %d, want 20", rows)
	}
}

// reservedBytes is what one namespace holds of the budget, and in how many
// segments.
func reservedBytes(e *Engine, namespace string) (int64, int) {
	var held int64
	segments := e.loadView(namespace).allSegments()
	for _, s := range segments {
		held += s.writeBudgetReserved()
	}

	return held, len(segments)
}

// TestCloseStopsTheRelief: the loop has ended before Close seals the tails
// and closes the manifest.
func TestCloseStopsTheRelief(t *testing.T) {
	e := openEngine(t, reliefConfig(t.TempDir(), 1<<20))
	done := e.reliefDone
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("the relief still runs after Close")
	}
}

// TestCloseWaitsForASealOfTheRelief: Close goes on to the seals of the tails
// and to the manifest. A seal of the relief that still ran would meet both.
func TestCloseWaitsForASealOfTheRelief(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	cfg.SegmentMaxAge = 0 // no sweep: only the relief seals
	e := openEngine(t, cfg)
	mustAppend(t, e, "ns", makeRecs(0, 20))
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.beforeSeal = func() {
		once.Do(func() { close(entered) })
		<-release
	}
	setBudget(e, budgetHeld(e))
	if err := e.writeBudget.tryAdmit(1, writeHolder{}); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatal(err)
	}
	<-entered

	stopped := make(chan struct{})
	go func() {
		e.stopBudgetRelief()
		close(stopped)
	}()
	select {
	case <-stopped:
		t.Error("the stop did not wait for the seal in flight")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-stopped
	if rows := sealedRows(t, e, "ns"); rows != 20 {
		t.Errorf("sealed rows = %d after the stop, want 20: the seal in flight was given up", rows)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestReliefRoundPassesFailuresBetweenSuccesses: some namespaces cannot seal,
// more than would end a round if they came in a row. The others all seal, and
// the relief does not wait before the next round.
func TestReliefRoundPassesFailuresBetweenSuccesses(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	e, relief := openManual(t, cfg)
	const n, every = 48, 8
	seedQuiet(t, e, n)
	for i := every / 2; i < n; i += every {
		// A file where the block directory belongs.
		if err := os.WriteFile(filepath.Join(cfg.LocalPath, fmt.Sprintf("quiet-%04d", i), "blocks"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var picks []pressureSeal
	for i := range n {
		name := fmt.Sprintf("quiet-%04d", i)
		h, _ := e.nsHandleFor(name, false)
		picks = append(picks, pressureSeal{namespace: name, handle: h, segment: e.loadView(name).active})
	}
	sealed := relief.round(context.Background(), picks, &relief.reliefPause)
	if want := n - n/every; sealed != want {
		t.Errorf("%d segments sealed, want %d", sealed, want)
	}
	if relief.failedRounds != 0 || !relief.notBefore.IsZero() {
		t.Errorf("failed rounds %d, next look at %v: the round counts as failed", relief.failedRounds, relief.notBefore)
	}
}

// TestTheLargestRefusalCounts: the relief must make room for each append that
// was refused since its last look, and it hears of one size only.
func TestTheLargestRefusalCounts(t *testing.T) {
	b := newWriteBudget(100)
	b.admit(95)
	for _, size := range []int64{20, 60, 30, 500} {
		if err := b.tryAdmit(size, writeHolder{}); !errors.Is(err, ErrOverWriteBudget) {
			t.Fatalf("%d bytes: %v", size, err)
		}
	}
	if use := b.takeUse(); use.refused != 60 || use.refusedTotal != 4 {
		t.Fatalf("use = %+v, want the refusal of 60 bytes and 4 in all", use)
	}
	if use := b.takeUse(); use.refused != 0 {
		t.Fatalf("the refusal is handed over twice: %+v", use)
	}
}

// TestReliefStopsInARound: a round ends when the engine closes. The picks that
// are left belong to Close.
func TestReliefStopsInARound(t *testing.T) {
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	seedQuiet(t, e, 12)
	ctx, cancel := context.WithCancel(context.Background())
	e.beforeSeal = cancel // the first seal of the round
	picks := e.choosePressureSeals(budgetUse{limit: 1 << 20, held: budgetHeld(e)}, 0, time.Now(), time.Time{})
	sealed := relief.round(ctx, picks, &relief.reliefPause)
	if sealed < 1 || sealed > reliefWorkers {
		t.Fatalf("%d segments sealed after the stop, want 1 to %d (one in the hands of each worker)", sealed, reliefWorkers)
	}
}

// TestReliefPassesARotationThatFails: with no room for the replacement file
// the rotation fails before a segment is frozen. The rows stay, appends go
// on, and the namespace is not the first choice of the next round, although
// it is the largest.
func TestReliefPassesARotationThatFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes into every directory")
	}
	ctx := context.Background()
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	const bad = reliefMaxFailures + reliefWorkers
	names := make([]string, bad)
	for i := range names {
		names[i] = fmt.Sprintf("bad-%d", i)
		mustAppend(t, e, names[i], makeRecs(0, 60))
	}
	held := seedQuiet(t, e, 40)
	setBudget(e, held)
	writable := func(mode os.FileMode) {
		t.Helper()
		for _, name := range names {
			if err := os.Chmod(e.walDir(name), mode); err != nil {
				t.Fatal(err)
			}
		}
	}
	writable(0o500)
	defer writable(0o700)

	start := time.Now()
	for range bad { // each round tries at least one more of them
		relief.notBefore = time.Time{}
		relief.check(ctx, start)
	}
	if got := budgetHeld(e); got > held/2 {
		t.Fatalf("held = %d of %d: the namespaces that cannot rotate stopped the relief", got, held)
	}
	for _, name := range names {
		if rows := sealedRows(t, e, name); rows != 0 {
			t.Fatalf("%s sealed %d rows; the test is wrong", name, rows)
		}
		applyAndRead(t, e, name, 60, 5)
	}

	// The disk has room again.
	writable(0o700)
	for i, name := range names {
		h, _ := e.nsHandleFor(name, false)
		if got := e.sealForBudget(pressureSeal{namespace: name, handle: h, segment: e.loadView(name).active}); got != pressureSealed {
			t.Fatalf("outcome %d with room again = %d, want sealed", i, got)
		}
	}
}

// TestReliefClearsAWALFileThatCannotBeRead: the file a crash of an older
// version left at the replacement's row stops the rotation, until the start
// of the member removes it.
func TestReliefClearsAWALFileThatCannotBeRead(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	e, relief := openManual(t, cfg)
	setBudget(e, seedQuiet(t, e, 1))
	if err := os.WriteFile(e.walFilePath("quiet-0000", 20), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	relief.check(context.Background(), time.Now())
	if rows := sealedRows(t, e, "quiet-0000"); rows != 0 || relief.wait == 0 {
		t.Fatalf("sealed rows = %d, wait = %s, want a failed round", rows, relief.wait)
	}
	crash(e)

	e2, relief2 := openManual(t, cfg)
	ageSegments(e2, time.Hour)
	setBudget(e2, budgetHeld(e2))
	relief2.check(context.Background(), time.Now())
	if rows := sealedRows(t, e2, "quiet-0000"); rows != 20 {
		t.Fatalf("sealed rows after the restart = %d, want 20", rows)
	}
	applyAndRead(t, e2, "quiet-0000", 20, 5)
}

// TestReliefStaysOutOfTheSealQueue: the relief seals what it rotates. A
// sealer that is busy with one long seal finds no nudge of the relief after
// it.
func TestReliefStaysOutOfTheSealQueue(t *testing.T) {
	e, relief := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	mustAppend(t, e, "long", makeRecs(0, 100))
	setBudget(e, seedQuiet(t, e, 12)/2) // the long seal alone is not enough
	parked, release := make(chan struct{}), make(chan struct{})
	var taken atomic.Bool
	e.beforeSeal = func() {
		if taken.CompareAndSwap(false, true) {
			close(parked)
			<-release
		}
	}
	e.rotateActive(context.Background(), "long")
	<-parked

	relief.check(context.Background(), time.Now())
	queued := queuedSeals(e.seal.(*serialSealer).queue)
	close(release)
	if sealed := countSealed(t, e, 12); sealed == 0 || queued != 0 {
		t.Fatalf("%d segments sealed with %d nudges in the queue, want some and none", sealed, queued)
	}
}

// synthetic registers n namespaces that only exist in memory: the choice
// reads the view, the rows, the age and the reservation.
func synthetic(e *Engine, n, rows int, bytes int64, opened time.Time) {
	for i := range n {
		h := newNSHandle(false)
		h.view.Store(&nsView{active: &segment{rowCount: rows, writeBudgetBytes: bytes, openedAt: opened}})
		e.segments.Store(fmt.Sprintf("synthetic-%d-%05d", rows, i), h)
	}
}

// TestReliefRoundIsBounded: one choice takes at most a round's worth of
// segments, and never one with no rows.
func TestReliefRoundIsBounded(t *testing.T) {
	e, _ := openManual(t, reliefConfig(t.TempDir(), 1<<30))
	now := time.Now()
	const n = 3 * reliefRoundSegments
	synthetic(e, n, 0, 9, now.Add(-time.Hour)) // no rows, but a reservation of a failed append
	synthetic(e, n, 5, 7, now.Add(-time.Hour))
	defer e.segments.Clear()

	picks := e.choosePressureSeals(budgetUse{limit: 16 * n, held: 16 * n}, 9*n, now, time.Time{})
	if len(picks) != reliefRoundSegments {
		t.Fatalf("%d segments in one round, want %d", len(picks), reliefRoundSegments)
	}
	for _, pick := range picks {
		if pick.segment.rows() == 0 {
			t.Fatalf("%s has no rows and was chosen", pick.namespace)
		}
	}
}

// TestReliefTakesNoSegmentOpenedAfterTheRefusal: a refusal takes what was
// open then. What a busy member opens later waits for the next refusal, so a
// relief does not make one small block of each namespace each second.
func TestReliefTakesNoSegmentOpenedAfterTheRefusal(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<30)
	cfg.SegmentMaxAge = time.Hour
	e, _ := openManual(t, cfg)
	refused := time.Now()
	synthetic(e, 10, 5, 7, refused)
	synthetic(e, 10, 6, 7, refused.Add(time.Millisecond))
	defer e.segments.Clear()

	picks := e.choosePressureSeals(budgetUse{limit: 200, held: 140}, 0, refused.Add(time.Minute), refused)
	if len(picks) != 10 {
		t.Fatalf("%d segments chosen, want the 10 that were open", len(picks))
	}
	for _, pick := range picks {
		if pick.segment.rows() != 5 {
			t.Fatalf("%s was opened after the refusal and was chosen", pick.namespace)
		}
	}
}

// TestOneRefusalStartsOneRelief: a refusal counts once. When its relief has
// ended, segments that opened since are left alone, however many looks follow.
func TestOneRefusalStartsOneRelief(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	cfg.SegmentMaxAge = time.Hour
	e, relief := openManual(t, cfg)
	ctx := context.Background()
	held := seedQuiet(t, e, 8)
	setBudget(e, held)
	if _, err := e.Append(ctx, "refused", makeRecs(0, 5)); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("err = %v, want ErrOverWriteBudget", err)
	}

	now := time.Now()
	for look := 0; look < 5; look++ {
		now = now.Add(reliefCheckInterval)
		relief.check(ctx, now)
	}
	if relief.running {
		t.Fatal("the relief of one refusal is still running after 5 looks")
	}

	// More than half of the budget, less than 3/4 of it, and no new refusal.
	mustAppend(t, e, "later", bigRecs(0, 1, int(held/5)))
	sealed := e.WriteBudgetStats().PressureSeals
	for look := 0; look < 5; look++ {
		now = now.Add(reliefCheckInterval)
		relief.check(ctx, now)
	}
	if got := e.WriteBudgetStats().PressureSeals; got != sealed {
		t.Fatalf("%d early seals with no new refusal, want 0", got-sealed)
	}
}

// TestReliefEndsWhenNothingCanSeal: a relief that finds nothing to seal ends.
// If it stayed, it would seal below the high mark later, with no new reason.
func TestReliefEndsWhenNothingCanSeal(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	cfg.SegmentMaxAge = time.Hour
	e, relief := openManual(t, cfg)
	ctx := context.Background()
	limit := seedQuiet(t, e, 8) * 3 / 2 // between the marks
	setBudget(e, limit)
	if _, err := e.Append(ctx, "refused", bigRecs(0, 1, int(limit*2/5))); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("err = %v, want ErrOverWriteBudget", err)
	}

	e.segments.Range(func(_, h any) bool { // each namespace failed a short time ago
		h.(*nsHandle).holdRelief()
		return true
	})
	now := time.Now()
	relief.check(ctx, now)
	relief.check(ctx, now.Add(2*reliefCheckInterval))
	if relief.running {
		t.Fatal("the relief goes on although it can seal nothing")
	}

	relief.check(ctx, now.Add(2*reliefMaxWait)) // they may be tried again
	if sealed := countSealed(t, e, 8); sealed != 0 {
		t.Fatalf("%d segments sealed after the relief ended, want 0", sealed)
	}
}

// TestReliefAfterOneRefusalGoesOnToTheTarget: a member starts with a full
// budget and more tails than one round takes. One refused append must bring
// the use to the target, over as many rounds as that needs, although no tail
// is older than SegmentMaxAge and no client comes back.
func TestReliefAfterOneRefusalGoesOnToTheTarget(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<30)
	cfg.SegmentMaxAge = time.Hour
	const n = reliefRoundSegments + 76
	writeTails(t, cfg, n)

	e, relief := openManual(t, cfg)
	held := budgetHeld(e)
	setBudget(e, held)
	ctx := context.Background()
	large := bigRecs(0, 1, int(held*97/100)) // needs all but about 3% of the tails
	if _, err := e.Append(ctx, "large", large); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("err = %v, want ErrOverWriteBudget", err)
	}

	now := time.Now()
	for round := 0; relief.running || round == 0; round++ {
		if round > 5 {
			t.Fatalf("the relief is still running after %d looks", round)
		}
		now = now.Add(reliefCheckInterval)
		relief.check(ctx, now)
	}
	if sealed := e.WriteBudgetStats().PressureSeals; sealed <= reliefRoundSegments {
		t.Fatalf("%d segments sealed, want more than one round of %d", sealed, reliefRoundSegments)
	}
	mustAppend(t, e, "large", large)
	for i := range n {
		if rows := readAll(t, e, tailName(i), 100); len(rows) != 5 {
			t.Fatalf("%s has %d rows, want 5", tailName(i), len(rows))
		}
	}
}

func tailName(i int) string { return fmt.Sprintf("tail-%05d", i) }

// writeTails leaves n namespaces with 5 unsealed rows each on disk, as a
// crash does. It copies one WAL file, because 1,000 new ones take 2,000
// syncs.
func writeTails(t *testing.T, cfg Config, n int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "0.wal")
	w, err := wal.Create(path, tailName(0), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(makeRecs(0, 5)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	tail, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		dir := filepath.Join(cfg.LocalPath, tailName(i), "wal")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		named := bytes.Replace(tail, []byte(tailName(0)), []byte(tailName(i)), 1)
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%020d.wal", 0)), named, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestReliefWithConcurrentAppendsAndDeletes runs the real loop at a budget
// that stays full, with writers and deletes on the same namespaces. Every
// acknowledged row of a namespace nobody deleted is there once, in order,
// and the budget balances to zero at the end.
func TestReliefWithConcurrentAppendsAndDeletes(t *testing.T) {
	ctx := context.Background()
	cfg := reliefConfig(t.TempDir(), 24<<10)
	e := openEngine(t, cfg)

	const writers, perWriter = 8, 6
	// Until the budget was under pressure and enough was written, however
	// long the machine takes for that.
	var appends atomic.Int64
	deadline := time.Now().Add(testPatience)
	enough := func() bool {
		stats := e.WriteBudgetStats()
		done := appends.Load() >= 600 && stats.RefusedTotal > 0 && stats.PressureSeals >= 30
		return done || time.Now().After(deadline)
	}
	acked := make([][perWriter]int, writers)
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !enough(); i++ {
				slot := i % perWriter
				from := acked[w][slot]
				_, err := e.Append(ctx, fmt.Sprintf("w%d-%d", w, slot), makeRecs(from, 5))
				if err == nil {
					acked[w][slot] += 5
					appends.Add(1)
					continue
				}
				if !errors.Is(err, ErrOverWriteBudget) {
					t.Errorf("append: %v", err)
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !enough(); i++ {
			namespace := fmt.Sprintf("gone-%d", i%4)
			if _, err := e.Append(ctx, namespace, makeRecs(0, 5)); err != nil && !errors.Is(err, ErrOverWriteBudget) {
				t.Errorf("append to %s: %v", namespace, err)
			}
			if i%3 != 0 {
				continue
			}
			if err := e.DeleteNamespace(ctx, namespace); err != nil {
				t.Errorf("delete %s: %v", namespace, err)
			}
		}
	}()
	wg.Wait()

	stats := e.WriteBudgetStats()
	if stats.RefusedTotal == 0 || stats.PressureSeals == 0 {
		t.Fatalf("stats = %+v: the test never put the budget under pressure", stats)
	}
	for w := range writers {
		for slot, want := range acked[w] {
			namespace := fmt.Sprintf("w%d-%d", w, slot)
			rows := readAll(t, e, namespace, want+100)
			if len(rows) != want {
				t.Fatalf("%s has %d rows, want the %d acknowledged", namespace, len(rows), want)
			}
			assertContiguous(t, rows, 0)
		}
	}

	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if held := budgetHeld(e); held != 0 {
		t.Fatalf("held = %d after Close sealed everything, want 0", held)
	}
}

// TestWriteBudgetStats: the numbers an operator watches, and zeros when the
// budget is off.
func TestWriteBudgetStats(t *testing.T) {
	e, _ := openManual(t, reliefConfig(t.TempDir(), 1<<20))
	mustAppend(t, e, "ns", makeRecs(0, 20))
	held := budgetHeld(e)
	setBudget(e, held+3)
	if _, err := e.Append(context.Background(), "ns", makeRecs(20, 1)); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("err = %v, want ErrOverWriteBudget", err)
	}

	if got, want := e.WriteBudgetStats(), (WriteBudgetStats{LimitBytes: held + 3, HeldBytes: held, RefusedTotal: 1}); got != want {
		t.Fatalf("stats = %+v, want %+v", got, want)
	}

	off, _ := openManual(t, reliefConfig(t.TempDir(), 0))
	if got := off.WriteBudgetStats(); got != (WriteBudgetStats{}) {
		t.Fatalf("stats with no budget = %+v, want zeros", got)
	}
}
