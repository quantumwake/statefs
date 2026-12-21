package engine

// write_budget_test.go exercises the member-wide write budget (write_budget.go,
// RFC-0022 D-M8, security ledger SR-25): admission BEFORE the WAL is
// touched, exact release at retire/delete, no leak on a failing seal, the
// replica-apply path's "never refuse" contract, and concurrency (-race).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// writeBudgetConfig is walConfig with a write budget of budgetBytes and
// every OTHER rotation threshold left at walConfig's disabled defaults, so
// a test controls exactly when a segment rotates/seals (via forceRotate or
// MaxRowsPerFile, set per test).
func writeBudgetConfig(dir string, budgetBytes int64) Config {
	cfg := walConfig(dir)
	cfg.WriteBudgetBytes = budgetBytes
	return cfg
}

// TestWriteBudgetDisabledIsUnbounded pins Config.WriteBudgetBytes == 0 (the
// default) to the exact pre-budget behavior.
func TestWriteBudgetDisabledIsUnbounded(t *testing.T) {
	e := openEngine(t, writeBudgetConfig(t.TempDir(), 0))
	defer e.Close()
	ctx := context.Background()

	if _, err := e.Append(ctx, "ns", makeRecs(0, 500)); err != nil {
		t.Fatalf("append with write budget disabled: %v", err)
	}
}

// TestWriteBudgetRefusesBeforeWAL pins the admission contract: an append
// that would take the budget over refuses with ErrOverWriteBudget, and
// NOTHING about the namespace changed — no rows readable, the logical row
// count unchanged. This is a client-driven append (enforceWriteBudget=true
// in appendWALLocked).
func TestWriteBudgetRefusesBeforeWAL(t *testing.T) {
	e := openEngine(t, writeBudgetConfig(t.TempDir(), 8)) // smaller than any real record
	defer e.Close()
	ctx := context.Background()
	ns := "refuse-ns"

	_, err := e.Append(ctx, ns, makeRecs(0, 5))
	if !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("err = %v, want ErrOverWriteBudget", err)
	}

	rows, err := e.logicalRowCount(ctx, ns)
	if err != nil {
		t.Fatalf("logical row count: %v", err)
	}
	if rows != 0 {
		t.Fatalf("logical row count = %d, want 0 (nothing should have been appended)", rows)
	}

	res, err := e.Read(ctx, ns, 0, 10)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(res.Records) != 0 {
		t.Fatalf("records = %d, want 0", len(res.Records))
	}
}

// TestWriteBudgetReleasesOnRetire pins the release contract: once a segment
// that reserved budget seals and retires, its bytes are given back and a
// following append that needed the freed room is admitted.
func TestWriteBudgetReleasesOnRetire(t *testing.T) {
	dir := t.TempDir()
	cfg := writeBudgetConfig(dir, 0) // set precisely below, after measuring
	cfg.MaxRowsPerFile = 5           // rotate (and seal) at exactly 5 rows
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()
	ns := "retire-ns"

	// Measure one batch's exact WAL-encoded size (walEncodedSize is the same
	// function appendWALLocked uses to admit), then size the budget to fit
	// exactly one batch at a time — a second concurrent reservation must
	// refuse until the first retires.
	batch := makeRecs(0, 5)
	size := walEncodedSize(batch)
	e.writeBudget = newWriteBudget(size)

	if _, err := e.Append(ctx, ns, batch); err != nil {
		t.Fatalf("first append (fills the budget, triggers rotation+seal): %v", err)
	}
	// The sealed rows show at the manifest commit; retireHead gives the
	// budget back just after. Wait on the release itself, or the second
	// append can come in between and be refused (enterprise CI run
	// 50548599602, the same race as run 47702818061 in the test below).
	waitForSealed(t, e, ns, 5)
	waitForBudgetReleased(t, e)

	if _, err := e.Append(ctx, ns, makeRecs(5, 5)); err != nil {
		t.Fatalf("second append after retire should be admitted (budget released): %v", err)
	}
}

// TestWriteBudgetNoLeakOnSealFailure pins that a segment which fails to
// seal keeps its reservation (correct — its rows are still unsealed), and
// that once the injected failure clears and the seal eventually succeeds,
// the reservation is released exactly once (not leaked, not double-freed):
// a following append that needs the freed room is then admitted.
func TestWriteBudgetNoLeakOnSealFailure(t *testing.T) {
	dir := t.TempDir()
	cfg := writeBudgetConfig(dir, 0)
	cfg.MaxRowsPerFile = 5
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()
	ns := "sealfail-ns"

	batch := makeRecs(0, 5)
	size := walEncodedSize(batch)
	e.writeBudget = newWriteBudget(size)

	var failures int
	errInjected := errors.New("injected seal failure")
	var mu sync.Mutex
	e.sealErr = func() error {
		mu.Lock()
		defer mu.Unlock()
		if failures < 2 {
			failures++
			return errInjected
		}
		return nil
	}

	if _, err := e.Append(ctx, ns, batch); err != nil {
		t.Fatalf("first append: %v", err)
	}

	// While the seal keeps failing, the reservation must still be held: a
	// second append cannot be admitted.
	if _, err := e.Append(ctx, ns, makeRecs(5, 1)); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("append while segment stuck pending: err = %v, want ErrOverWriteBudget", err)
	}

	// The seal eventually succeeds (3rd attempt) and retires, releasing the
	// reservation exactly once. Re-append the SAME batch shape (not new row
	// numbers, whose extra digits would encode a few bytes larger and
	// spuriously overflow this exactly-sized budget) to prove the release
	// was exact, not just "eventually some room freed up".
	waitForSealed(t, e, ns, 5)
	waitForBudgetReleased(t, e)
	if _, err := e.Append(ctx, ns, batch); err != nil {
		t.Fatalf("append after eventual seal success should be admitted: %v", err)
	}
}

// waitForBudgetReleased waits until the write budget holds no reservation.
// The sealed row count is visible at the manifest commit, and retireHead
// releases the reservation just after it, so a test that only waits for
// the rows can append in between and be refused (CI run 47702818061).
func waitForBudgetReleased(t *testing.T, e *Engine) {
	t.Helper()
	deadline := time.Now().Add(testPatience)
	for {
		e.writeBudget.mu.Lock()
		cur := e.writeBudget.current
		e.writeBudget.mu.Unlock()
		if cur == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("write budget still holds %d bytes", cur)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestWriteBudgetReleaseOnDeleteNamespace pins that DELETING a namespace
// (discarding its unsealed segments outright, never sealing them) still
// gives back their write-budget reservation.
func TestWriteBudgetReleaseOnDeleteNamespace(t *testing.T) {
	e := openEngine(t, writeBudgetConfig(t.TempDir(), 0))
	defer e.Close()
	ctx := context.Background()
	ns := "delete-ns"

	batch := makeRecs(0, 5)
	size := walEncodedSize(batch)
	e.writeBudget = newWriteBudget(size)

	if _, err := e.Append(ctx, ns, batch); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := e.Append(ctx, ns, makeRecs(5, 1)); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("append while budget is full: err = %v, want ErrOverWriteBudget", err)
	}

	if err := e.DeleteNamespace(ctx, ns); err != nil {
		t.Fatalf("delete namespace: %v", err)
	}

	if _, err := e.Append(ctx, ns, makeRecs(0, 5)); err != nil {
		t.Fatalf("append after delete should be admitted (budget released): %v", err)
	}
}

// TestWriteBudgetReplicaApplyNeverRefused pins the asymmetry that is the
// whole point of appendWALLocked's enforceWriteBudget flag: a REPLICA apply
// (AppendAt) must never be refused by this member's own write budget, even
// when it is already full — a follower applies what the leader already
// committed. The bytes ARE still reserved (not "unbudgeted"): a client
// append that would now push the total over refuses.
func TestWriteBudgetReplicaApplyNeverRefused(t *testing.T) {
	e := openEngine(t, writeBudgetConfig(t.TempDir(), 8)) // smaller than any real record
	defer e.Close()
	ctx := context.Background()
	ns := "replica-ns"

	// A replica apply starting at position 0 must succeed despite the tiny
	// budget.
	if _, err := e.AppendAt(ctx, ns, makeRecs(0, 5), 0); err != nil {
		t.Fatalf("AppendAt over budget should never be refused: %v", err)
	}

	// A client-driven append is still refused: the replica's bytes count.
	if _, err := e.Append(ctx, ns, makeRecs(5, 1)); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("client append after a replica apply filled the budget: err = %v, want ErrOverWriteBudget", err)
	}
}

// TestWriteBudgetConcurrency races many concurrent appends against a small
// budget: every refusal must be ErrOverWriteBudget (never a different
// error, never a panic), and admitted appends must never, even
// transiently, be double-counted. Run with -race.
func TestWriteBudgetConcurrency(t *testing.T) {
	e := openEngine(t, writeBudgetConfig(t.TempDir(), 0))
	defer e.Close()
	ctx := context.Background()
	ns := "concurrent-ns"

	rec := makeRecs(0, 1)
	size := walEncodedSize(rec)
	const admits = 5
	e.writeBudget = newWriteBudget(size * admits)

	const workers = 50
	var wg sync.WaitGroup
	var okCount, refusedCount, otherErr int32
	var mu sync.Mutex
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.Append(ctx, ns, makeRecs(i+1, 1))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				okCount++
			case errors.Is(err, ErrOverWriteBudget):
				refusedCount++
			default:
				otherErr++
			}
		}(i)
	}
	wg.Wait()

	if otherErr != 0 {
		t.Fatalf("otherErr = %d, want 0 (every refusal must be ErrOverWriteBudget)", otherErr)
	}
	if okCount > admits {
		t.Fatalf("okCount = %d, want <= %d (the budget must never over-admit)", okCount, admits)
	}
	if okCount+refusedCount != workers {
		t.Fatalf("okCount+refusedCount = %d, want %d", okCount+refusedCount, workers)
	}
}

// TestWriteBudgetSingleAppendOverWholeBudgetRefuses pins that an append
// larger than the WHOLE budget refuses like any other over-budget append
// (never panics, never succeeds) — main.go's writeBudgetBytes is what
// keeps this from arising in a correctly configured member (it clamps the
// budget to at least APPEND_MAX_BYTES); the engine itself has no opinion
// on that policy and simply refuses.
func TestWriteBudgetSingleAppendOverWholeBudgetRefuses(t *testing.T) {
	e := openEngine(t, writeBudgetConfig(t.TempDir(), 4)) // smaller than any real record
	defer e.Close()
	ctx := context.Background()

	_, err := e.Append(ctx, "ns", makeRecs(0, 1))
	if !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("err = %v, want ErrOverWriteBudget", err)
	}
	if strings.Contains(err.Error(), "panic") {
		t.Fatalf("unexpected panic text in error: %v", err)
	}
}

// budgetHeld answers the engine's running write-budget total. Same package,
// so it reads the counter under its own mutex — the tests below are about
// EXACT accounting, which "an append was/wasn't admitted" can only prove
// indirectly.
func budgetHeld(e *Engine) int64 {
	if e.writeBudget == nil {
		return 0
	}

	e.writeBudget.mu.Lock()
	defer e.writeBudget.mu.Unlock()
	return e.writeBudget.current
}

// TestWriteBudgetReleasedOnTruncateToFork pins that truncating a namespace
// back to a fork point gives its unsealed segments' reservations back.
// TruncateToFork drops the whole nsHandle (truncate.go's LoadAndDelete), so
// no retireHead can ever run for those segments: before dropSegmentsBudget
// was called there, the reservation was orphaned for the life of the
// process, and a follower that forks repeatedly ratcheted its own budget
// down until every client append answered ErrOverWriteBudget.
func TestWriteBudgetReleasedOnTruncateToFork(t *testing.T) {
	e := openEngine(t, writeBudgetConfig(t.TempDir(), 1<<20))
	defer e.Close()
	ctx := context.Background()
	ns := "fork-ns"

	if _, err := e.Append(ctx, ns, makeRecs(0, 20)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if held := budgetHeld(e); held == 0 {
		t.Fatalf("budget held after append = 0, want the unsealed batch's bytes")
	}

	// Fork at 0: the whole timeline is orphaned, so recoverNamespace replays
	// nothing back in and the budget must land at exactly 0. (A non-zero
	// fork would leave a legitimately-held replayed tail and blunt the
	// assertion — the orphan showed up as the total not dropping at all.)
	if _, err := e.TruncateToFork(ctx, ns, 0, "term-2"); err != nil {
		t.Fatalf("truncate to fork: %v", err)
	}

	if rows, err := e.logicalRowCount(ctx, ns); err != nil || rows != 0 {
		t.Fatalf("logical row count after truncating to 0 = %d (err %v), want 0", rows, err)
	}
	if held := budgetHeld(e); held != 0 {
		t.Fatalf("budget held = %d after truncating the namespace away, want 0 (reservation orphaned)", held)
	}
}

// TestWriteBudgetReleasedOnBootstrapAdopt pins the same leak on the OTHER
// LoadAndDelete path: adoptInstalledCoverage replaces a shadowed unsealed
// tail with an installed snapshot's coverage and drops the handle.
func TestWriteBudgetReleasedOnBootstrapAdopt(t *testing.T) {
	e := openEngine(t, writeBudgetConfig(t.TempDir(), 1<<20))
	defer e.Close()
	ctx := context.Background()
	ns := "adopt-ns"

	if _, err := e.Append(ctx, ns, makeRecs(0, 20)); err != nil {
		t.Fatalf("append: %v", err)
	}
	before := budgetHeld(e)
	if before == 0 {
		t.Fatalf("budget held after append = 0, want the unsealed batch's bytes")
	}

	total, ok := e.loadView(ns).totalRows()
	if !ok {
		t.Fatalf("no view for %q", ns)
	}
	e.adoptInstalledCoverage(total+1000, ns)

	if held := budgetHeld(e); held != 0 {
		t.Fatalf("budget held = %d after bootstrap adoption dropped the tail, want 0 (reservation orphaned)", held)
	}
}

// TestWriteBudgetDeleteRacingSealReleasesOnce pins that a segment's
// reservation is given back exactly ONCE when a delete meets a seal in
// flight on the same head. The async sealer holds only sealMu, never the
// per-namespace write lock, so the delete used to land mid-seal; since the
// shared quiesce (quiesce.go, STAB-ENG-4) the delete WAITS for that seal,
// then drops what is left of the view. Either way the head's reservation
// must come back once: the counter is engine-wide, so a second release
// silently eats an UNRELATED namespace's reservation and widens the budget
// for every writer on the member.
func TestWriteBudgetDeleteRacingSealReleasesOnce(t *testing.T) {
	dir := t.TempDir()
	cfg := writeBudgetConfig(dir, 1<<20)
	cfg.MaxRowsPerFile = 20 // doomed-ns rotates at 20 rows; keep-ns (15) never does
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Park the FIRST seal (doomed-ns's — keep-ns never rotates) inside the
	// ASYNC sealer, holding sealMu.
	parked := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	e.beforeSeal = func() {
		once.Do(func() {
			close(parked)
			<-release
		})
	}
	t.Cleanup(func() { // a failed assertion must not leave Close waiting on the parked seal
		select {
		case <-release:
		default:
			close(release)
		}
	})

	// A bystander namespace whose reservation must be untouched throughout.
	if _, err := e.Append(ctx, "keep-ns", makeRecs(0, 15)); err != nil {
		t.Fatalf("append keep-ns: %v", err)
	}
	keep := budgetHeld(e)
	if keep == 0 {
		t.Fatalf("bystander namespace reserved 0 bytes")
	}

	if _, err := e.Append(ctx, "doomed-ns", makeRecs(0, 20)); err != nil {
		t.Fatalf("append doomed-ns: %v", err)
	}

	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("sealer never reached the beforeSeal seam")
	}

	// The delete waits for the parked seal (the quiesce), so it runs in the
	// background and is released by letting the seal finish.
	deleted := make(chan error, 1)
	go func() { deleted <- e.DeleteNamespace(ctx, "doomed-ns") }()
	select {
	case err := <-deleted:
		t.Fatalf("the delete ran under a seal in flight (err %v); it must wait for it", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	select {
	case err := <-deleted:
		if err != nil {
			t.Fatalf("delete namespace: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the delete never finished after the seal was released")
	}

	// The retired head's reservation came back through retireHead, the rest
	// of the view's through the delete: once each, so only the bystander's
	// remains — and stays, with nothing left to release a second time.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if held := budgetHeld(e); held != keep {
			t.Fatalf("after the delete, budget held = %d, want the bystander's %d unchanged", held, keep)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestTakeWriteBudgetIsOnce pins the guard the race above used to exercise
// directly: a segment hands its reservation out once and answers 0 after,
// so two release paths meeting on one segment can never double-release.
func TestTakeWriteBudgetIsOnce(t *testing.T) {
	s := &segment{}
	s.reserveWriteBudget(4096)
	if got := s.takeWriteBudget(); got != 4096 {
		t.Fatalf("first take = %d, want 4096", got)
	}
	if got := s.takeWriteBudget(); got != 0 {
		t.Fatalf("second take = %d, want 0", got)
	}
}

// TestWriteBudgetRecoveryChargesReplayedTail pins that a member restarted
// with an unsealed WAL tail charges that tail to the write budget. Without
// it the counter starts at 0 while the rows are already resident — a member
// that crashed under write pressure would come back believing it had its
// whole budget free, which is exactly the OOM the budget exists to stop.
func TestWriteBudgetRecoveryChargesReplayedTail(t *testing.T) {
	dir := t.TempDir()
	cfg := writeBudgetConfig(dir, 1<<20)
	e := openEngine(t, cfg)
	ctx := context.Background()
	ns := "recover-ns"

	if _, err := e.Append(ctx, ns, makeRecs(0, 20)); err != nil {
		t.Fatalf("append: %v", err)
	}
	crash(e)

	e2 := openEngine(t, cfg)
	defer e2.Close()

	rows, err := e2.logicalRowCount(ctx, ns)
	if err != nil {
		t.Fatalf("logical row count: %v", err)
	}
	if rows != 20 {
		t.Fatalf("recovered rows = %d, want 20", rows)
	}
	if held := budgetHeld(e2); held <= 0 {
		t.Fatalf("budget held after recovering %d unsealed rows = %d, want > 0", rows, held)
	}

	// And the charge must still DRAIN: sealing the replayed tail gives it
	// all back, so recovery cannot make the budget permanently smaller.
	if err := e2.forceRotate(ctx, ns); err != nil {
		t.Fatalf("force rotate: %v", err)
	}
	waitForSealed(t, e2, ns, 20)
	waitForRetired(t, e2, ns)
	if held := budgetHeld(e2); held != 0 {
		t.Fatalf("budget held after the replayed tail sealed = %d, want 0", held)
	}
}

// bigRecs builds n records each carrying a payload of payloadBytes, so a
// handful of rows is worth many MiB — the shape that made the age sweep's
// row-only gate a hole (minSealBytes, wal_engine.go).
func bigRecs(start, n, payloadBytes int) []types.Record {
	out := make([]types.Record, n)
	for j := 0; j < n; j++ {
		out[j] = types.Record{"i": int64(start + j), "p": strings.Repeat("x", payloadBytes)}
	}
	return out
}

// TestWriteBudgetIdleLargeRowTailDrains is the availability test the smaller
// default makes essential: several namespaces each hold a large-row tail in
// FAR fewer rows than FlushThreshold, together filling the member-wide write
// budget. No further appends arrive (an idle namespace, or a cordoned one —
// the engine cannot tell them apart, and cordon stops appends, which were
// the only other thing that could rotate the tail). Before minSealBytes, the
// age sweep skipped those segments on the row gate and NOTHING ever rotated
// them: every client append was refused with ErrOverWriteBudget and the
// Retry-After on that refusal could never come true short of a restart.
//
// With the byte gate, the budget drains within SegmentMaxAge plus a seal and
// an append is admitted again. The assertion is exactly that.
func TestWriteBudgetIdleLargeRowTailDrains(t *testing.T) {
	dir := t.TempDir()
	cfg := walConfig(dir)
	cfg.SegmentMaxAge = 150 * time.Millisecond // shortened; the sweep ticks at half this
	cfg.FlushThreshold = 1000                  // the production gate: far above 8 rows
	cfg.MaxRowsPerFile = 0                     // no row rotation
	cfg.SegmentMaxBytes = 0                    // no byte rotation either
	cfg.MemtableMaxBytes = 0
	cfg.WriteBudgetBytes = 1 << 30 // generous while seeding; tightened below

	e := openEngine(t, cfg)
	defer e.Close()
	e.stopBudgetRelief() // this test is about the sweep's byte gate alone
	e.stopWALSweeper()   // until the budget is full: a slow disk must not let it run before that
	ctx := context.Background()

	// Four namespaces, 8 rows of 256 KiB each = ~2 MiB apiece: over
	// minSealBytes, nowhere near FlushThreshold.
	const perNS = 8
	for n := 0; n < 4; n++ {
		if _, err := e.Append(ctx, fmt.Sprintf("idle%d", n), bigRecs(0, perNS, 256*1024)); err != nil {
			t.Fatalf("seeding append: %v", err)
		}
	}

	held := budgetHeld(e)
	if held == 0 {
		t.Fatal("the seeded namespaces reserved nothing")
	}

	// Tighten the LIMIT down to exactly what is held (keeping the running
	// total, which a fresh writeBudget would lose), so the very next append
	// is refused — the outage this test is about.
	e.writeBudget.mu.Lock()
	e.writeBudget.limit = e.writeBudget.current
	e.writeBudget.mu.Unlock()
	if _, err := e.Append(ctx, "live", bigRecs(0, 1, 256*1024)); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("append while the budget is full: err = %v, want ErrOverWriteBudget", err)
	}

	// Nothing else appends to the idle namespaces. Within the age plus a
	// seal, the sweep must rotate and seal them, releasing their budget.
	e.startWALSweeper()
	deadline := time.Now().Add(testPatience)
	for time.Now().Before(deadline) {
		if budgetHeld(e) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if h := budgetHeld(e); h != 0 {
		t.Fatalf("budget still holds %d bytes after the age sweep should have drained four idle large-row tails; a refusal's Retry-After can never come true", h)
	}

	if _, err := e.Append(ctx, "live", bigRecs(0, 1, 256*1024)); err != nil {
		t.Fatalf("append after the sweep drained the budget should be admitted: %v", err)
	}
}

// TestAgeSweepStillSkipsTinySegments pins the OTHER half of the gate: the
// byte gate is an OR beside the row gate, not a replacement for it. A
// namespace holding a few SMALL rows is still below both, so the age sweep
// leaves it alone and the tiny-block protection FlushThreshold exists for is
// preserved.
func TestAgeSweepStillSkipsTinySegments(t *testing.T) {
	dir := t.TempDir()
	cfg := walConfig(dir)
	cfg.SegmentMaxAge = 100 * time.Millisecond
	cfg.FlushThreshold = 1000
	cfg.MaxRowsPerFile = 0
	cfg.SegmentMaxBytes = 0
	cfg.MemtableMaxBytes = 0

	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	if _, err := e.Append(ctx, "tiny", makeRecs(0, 5)); err != nil {
		t.Fatalf("append: %v", err)
	}

	// Past the age, then drive the sweep DIRECTLY rather than waiting on
	// its ticker (which floors at one second, so a sleep short enough to
	// keep this test fast would never see a tick and the assertion would be
	// vacuous — it was, until this was measured).
	time.Sleep(cfg.SegmentMaxAge + 20*time.Millisecond)
	e.sweepAgedSegments(ctx)
	time.Sleep(200 * time.Millisecond) // let any (wrongly) enqueued seal land

	sealed, err := e.manifest.GetNamespaceRowCount(ctx, "tiny")
	if err != nil {
		t.Fatalf("row count: %v", err)
	}
	if sealed != 0 {
		t.Fatalf("age sweep sealed %d rows of a 5-small-row namespace; both gates should have held it (tiny-block protection lost)", sealed)
	}
}

// TestAgeSweepRetriesAGivenUpSeal pins the last case where the budget could
// be charged until a restart: drainSeals gives up on a head after
// maxSealAttempts and returns, leaving it pending with its reservation held
// and nothing scheduled to try again. The age sweep now re-nudges any
// namespace still carrying pending segments, so once the cause of the
// failure clears the head seals and its bytes come back.
func TestAgeSweepRetriesAGivenUpSeal(t *testing.T) {
	dir := t.TempDir()
	cfg := writeBudgetConfig(dir, 1<<20)
	cfg.SegmentMaxAge = 100 * time.Millisecond
	cfg.MaxRowsPerFile = 5
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()
	ns := "givenup-ns"

	var mu sync.Mutex
	failing, attempts := true, 0
	errInjected := errors.New("injected seal failure")
	e.sealErr = func() error {
		mu.Lock()
		defer mu.Unlock()
		if failing {
			attempts++
			return errInjected
		}
		return nil
	}

	if _, err := e.Append(ctx, ns, makeRecs(0, 5)); err != nil {
		t.Fatalf("append: %v", err)
	}

	// Wait until the sealer has exhausted maxSealAttempts and RETURNED from
	// drainSeals, so what follows can only be driven by a new nudge. Its
	// reservation is correctly still held — the rows really are unsealed.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := attempts
		mu.Unlock()
		if n >= maxSealAttempts && budgetHeld(e) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	gaveUp := attempts >= maxSealAttempts
	mu.Unlock()
	if !gaveUp || budgetHeld(e) == 0 {
		t.Fatalf("the sealer did not reach the give-up state (attempts=%d, held=%d)", attempts, budgetHeld(e))
	}

	// Clear the cause. Nothing appends, nothing rotates, and drainSeals has
	// already returned: only the sweep's re-nudge can move it.
	mu.Lock()
	failing = false
	mu.Unlock()

	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if budgetHeld(e) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("budget still holds %d bytes after the seal's cause cleared; the given-up head was never retried", budgetHeld(e))
}
