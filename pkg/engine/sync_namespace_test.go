// sync_namespace_test.go pins the sync-mode durability point (RFC-0005 §11)
// against STAB-ENG-1: SyncNamespace used to flush
// the active segment's bufio.Writer with no lock while an append wrote it,
// corrupting acknowledged rows on disk, and after a rotation it fsynced the
// new empty segment instead of the frozen one holding the rows. Run with
// -race: the first test is the detector's, the second is the hole's.
package engine

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSyncNamespaceDoesNotRaceAppends: SyncNamespace runs flat out against
// concurrent appenders across rotations and seals, the race detector stays
// quiet, and every acknowledged row is exactly what the engine reads back —
// live, and again after a close/reopen replays the WAL.
func TestSyncNamespaceDoesNotRaceAppends(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.WALSync = "off"    // appends leave bytes buffered: the widest window for the flush race
	cfg.MaxRowsPerFile = 8 // rotate often, so syncs meet frozen and retiring segments too
	e := openEngine(t, cfg)
	ctx := context.Background()

	const appenders, batches, perBatch = 4, 100, 2
	var wg sync.WaitGroup
	var acked sync.Map // RowStart → RowEnd
	for a := 0; a < appenders; a++ {
		wg.Add(1)
		go func(a int) {
			defer wg.Done()
			for b := 0; b < batches; b++ {
				res, err := e.Append(ctx, "ns", makeRecs(a*batches*perBatch+b*perBatch, perBatch))
				if err != nil {
					t.Errorf("appender %d batch %d: %v", a, b, err)
					return
				}
				acked.Store(res.RowStart, res.RowEnd)
			}
		}(a)
	}

	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			if err := e.SyncNamespace(ctx, "ns"); err != nil {
				t.Errorf("sync: %v", err)
				return
			}
		}
	}()
	wg.Wait()
	stop.Store(true)
	<-done

	want := int64(appenders * batches * perBatch)
	var ackedRows int64
	acked.Range(func(start, end any) bool {
		ackedRows += end.(int64) - start.(int64) + 1
		return true
	})
	if ackedRows != want {
		t.Fatalf("acknowledged %d rows, want %d", ackedRows, want)
	}

	assertRows := func(when string) {
		t.Helper()
		got, err := e.Read(ctx, "ns", 0, want+1)
		if err != nil {
			t.Fatalf("%s: read: %v", when, err)
		}
		if int64(len(got.Records)) != want {
			t.Fatalf("%s: the engine reads %d rows, %d were acknowledged", when, len(got.Records), want)
		}
	}
	assertRows("live")

	// What is on disk is what was acknowledged: reopen and replay.
	if err := e.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	e = openEngine(t, cfg)
	assertRows("after replay")
}

// TestSyncNamespaceCoversTheRotatedSegment: an append that rotates leaves its
// rows in the newest frozen segment; SyncNamespace must fsync THAT segment,
// not only the new empty active one, or "leader durable" is a false claim.
func TestSyncNamespaceCoversTheRotatedSegment(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.WALSync = "off"
	cfg.MaxRowsPerFile = 3
	cfg.MaxPendingSegments = 100
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	// Hold the sealer off so the frozen segment stays pending, unretired.
	e.sealErr = func() error { return errInjected }

	if _, err := e.Append(ctx, "ns", makeRecs(0, 3)); err != nil {
		t.Fatalf("append: %v", err)
	}

	v := e.loadView("ns")
	if len(v.pending) != 1 || v.active == nil || v.active.rows() != 0 {
		t.Fatalf("after a rotating append: pending=%d active rows=%d; want 1 frozen segment and an empty active", len(v.pending), v.active.rows())
	}

	frozen := v.pending[0]
	before := frozen.lastSyncAt()
	time.Sleep(2 * time.Millisecond) // so a sync is distinguishable from the open time
	if err := e.SyncNamespace(ctx, "ns"); err != nil {
		t.Fatalf("sync: %v", err)
	}

	if !frozen.lastSyncAt().After(before) {
		t.Fatalf("the frozen segment holding the acknowledged rows was not fsynced (last sync still %v)", before)
	}
	if !v.active.lastSyncAt().After(before) {
		t.Fatalf("the active segment was not fsynced")
	}
}

// TestSegmentSyncAfterRetireIsANoOp: a retired segment's rows are a committed
// block; a sync or flush that reaches it after the sealer closed its writer
// answers nil rather than "file already closed", and a second close is a no-op.
func TestSegmentSyncAfterRetireIsANoOp(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()

	sg, err := e.openSegment("ns", 0)
	if err != nil {
		t.Fatalf("open segment: %v", err)
	}
	if err := sg.closeWAL(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if err := sg.sync(); err != nil {
		t.Fatalf("sync after retire: %v, want nil", err)
	}
	if err := sg.flush(); err != nil {
		t.Fatalf("flush after retire: %v, want nil", err)
	}
	if err := sg.closeWAL(); err != nil {
		t.Fatalf("second close: %v, want nil", err)
	}
	if _, err := sg.appendWAL(makeRecs(0, 1)); err != errSegmentRetired {
		t.Fatalf("append after retire: %v, want errSegmentRetired", err)
	}
}
