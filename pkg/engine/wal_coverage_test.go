package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// WALSync="off" flushes without fsync; rows are still readable and sealable.
func TestWALSyncOff(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.WALSync = "off"
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	if _, err := e.Append(ctx, "ns", makeRecs(0, 30)); err != nil {
		t.Fatal(err)
	}
	assertContiguous(t, readAll(t, e, "ns", 30), 0)
	if err := e.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}
	waitForSealed(t, e, "ns", 30)
	assertContiguous(t, readAll(t, e, "ns", 30), 0)
}

// WALSync="interval" flushes between syncs and fsyncs once the interval elapses —
// this exercises both branches.
func TestWALSyncIntervalFlushThenSync(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.WALSync = "interval"
	cfg.WALSyncInterval = 40 * time.Millisecond
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// First append lands within the interval of segment open → flush (no fsync).
	if _, err := e.Append(ctx, "ns", makeRecs(0, 5)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(60 * time.Millisecond)
	// Second append is past the interval → fsync.
	if _, err := e.Append(ctx, "ns", makeRecs(5, 5)); err != nil {
		t.Fatal(err)
	}
	assertContiguous(t, readAll(t, e, "ns", 10), 0)
}

// WALSync="interval" with a zero interval falls back to a 1s default (covers that
// guard) and still serves reads.
func TestWALSyncIntervalDefault(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.WALSync = "interval"
	cfg.WALSyncInterval = 0 // → 1s default
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()
	if _, err := e.Append(ctx, "ns", makeRecs(0, 3)); err != nil {
		t.Fatal(err)
	}
	assertContiguous(t, readAll(t, e, "ns", 3), 0)
}

// forceRotate on a never-touched namespace is a no-op.
func TestForceRotateNoHandle(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	if err := e.forceRotate(context.Background(), "never"); err != nil {
		t.Fatalf("forceRotate on unknown namespace: %v", err)
	}
}

// forceRotate called twice: the first seals the tail; the second finds nothing
// unsealed and returns via the early no-op path. (The empty-active-WITH-pending
// branch is covered by TestForceRotateEmptyActiveWithPendingError.)
func TestForceRotateEmptyActive(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	ctx := context.Background()
	if _, err := e.Append(ctx, "ns", makeRecs(0, 10)); err != nil {
		t.Fatal(err)
	}
	if err := e.forceRotate(ctx, "ns"); err != nil { // seals the 10 rows; active→nil
		t.Fatal(err)
	}
	waitForSealed(t, e, "ns", 10)
	if err := e.forceRotate(ctx, "ns"); err != nil { // nothing unsealed left
		t.Fatal(err)
	}
	if rc, _ := e.GetNamespaceRowCount(ctx, "ns"); rc != 10 {
		t.Fatalf("row count %d != 10", rc)
	}
}

// logicalRowCount with no WAL view falls back to the manifest's sealed count.
func TestLogicalRowCountNoView(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	if rc, _ := e.GetNamespaceRowCount(context.Background(), "empty"); rc != 0 {
		t.Fatalf("empty namespace row count %d != 0", rc)
	}
}

// --- seal error paths (fault injection) -----------------------------------

// The sealer retries a transient seal failure and eventually commits the block.
func TestWALSealRetryThenSucceed(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 20
	cfg.MaxPendingSegments = 100
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	var calls int32
	e.sealErr = func() error {
		if atomic.AddInt32(&calls, 1) <= 2 { // fail the first two attempts
			return errInjected
		}
		return nil
	}

	if _, err := e.Append(ctx, "ns", makeRecs(0, 25)); err != nil { // crosses cap → seal
		t.Fatal(err)
	}
	waitForSealed(t, e, "ns", 25)
	if got := atomic.LoadInt32(&calls); got < 3 {
		t.Fatalf("expected >=3 seal attempts (2 fail + 1 succeed), got %d", got)
	}
	assertContiguous(t, readAll(t, e, "ns", 25), 0)
}

// A permanently failing seal gives up after maxSealAttempts; the rows stay
// readable from the frozen memtable (durable in the WAL, recoverable on restart).
func TestWALSealPermanentFailureStaysReadable(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 20
	cfg.MaxPendingSegments = 100
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	e.sealErr = func() error { return errInjected }

	if _, err := e.Append(ctx, "ns", makeRecs(0, 25)); err != nil {
		t.Fatal(err)
	}
	// Give the sealer time to exhaust its retries.
	time.Sleep(100 * time.Millisecond)
	if sealed, _ := e.manifest.GetNamespaceRowCount(ctx, "ns"); sealed != 0 {
		t.Fatalf("seal should have failed permanently, sealed=%d", sealed)
	}
	// Rows remain readable from the (frozen) memtable. (On Close, sealAllSegments
	// logs the injected failure and drops the segment from the view; the rows stay
	// durable in the WAL, recoverable on restart.)
	assertContiguous(t, readAll(t, e, "ns", 25), 0)
}

var errInjected = errInjectedErr{}

type errInjectedErr struct{}

func (errInjectedErr) Error() string { return "injected seal failure" }
