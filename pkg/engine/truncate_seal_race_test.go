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

// TestTruncateWaitsOutAnInFlightSeal pins TruncateToFork's quiesce of the
// async sealer. A seal is held in flight (the beforeSeal seam, inside
// sealHead, holding sealMu) while a truncate to fork 1 starts. The truncate
// must wait for it rather than tear the namespace down under it: the seal
// then commits rows [0,3) as a block, so fork 1 is below the sealed
// watermark and the truncate takes whole-namespace mode (the namespace
// resets empty and re-seeds from its group), and nothing the sealer does
// afterwards brings an archived row back.
//
// Before the fix the truncate ran alongside the held seal. Released, that
// seal committed a block of rows the truncate had just archived, or retired
// a WAL segment the truncate was replaying — the intermittent
// TestIndexFollowsTruncateToFork failure on main, after a later change
// widened the window.
func TestTruncateWaitsOutAnInFlightSeal(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	if err := engine.SetIndexes(ctx, "people", byName); err != nil {
		test.Fatal(err)
	}

	gate := make(chan struct{})
	var open sync.Once
	release := func() { open.Do(func() { close(gate) }) }
	// Registered after the engine's own cleanup, so it runs first: a failed
	// assertion must not leave the engine's Close waiting on a held seal.
	test.Cleanup(release)
	held := make(chan struct{}, 1)
	engine.beforeSeal = func() {
		select {
		case held <- struct{}{}:
		default:
		}

		<-gate
	}

	// Five rows at three per segment: [0,3) rotates and its seal blocks on the gate.
	appendRows(test, engine, "people",
		types.Record{"name": "alice"}, types.Record{"name": "bob"}, types.Record{"name": "carol"},
		types.Record{"name": "dave"}, types.Record{"name": "erin"})
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		test.Fatal("the seal never started")
	}

	truncated := make(chan error, 1)
	var archived *ForkArchive
	go func() {
		var err error
		archived, err = engine.TruncateToFork(ctx, "people", 1, "test")
		truncated <- err
	}()

	select {
	case err := <-truncated:
		test.Fatalf("the truncate ran while a seal was in flight (err %v); it must wait for it", err)
	case <-time.After(200 * time.Millisecond):
	}

	release()
	var report *ForkArchive
	select {
	case err := <-truncated:
		if err != nil {
			test.Fatalf("truncate: %v", err)
		}
	case <-time.After(10 * time.Second):
		test.Fatal("the truncate never finished after the seal was released")
	}

	report = archived
	// The held seal committed [0,3) before the truncate read the watermark,
	// so fork 1 is below it: whole-namespace mode. The archive holds that
	// block (Rows counts sealed rows only) and the tail WAL with rows 3-4.
	if report == nil || report.Mode != "namespace" || report.Rows != 3 || report.Files != 2 {
		test.Fatalf("archive report = %+v, want whole-namespace mode: one 3-row block and the tail WAL", report)
	}

	// Give any seal queued on the old handle time to run: it must find nothing.
	time.Sleep(200 * time.Millisecond)
	head, err := engine.logicalRowCount(ctx, "people")
	if err != nil {
		test.Fatal(err)
	}

	if head != 0 {
		test.Fatalf("head after a whole-namespace truncate = %d, want 0 (an archived row came back)", head)
	}

	expect(test, "no row survives in the index", lookupName(test, engine, "people", "alice"))
}

// TestTruncateLeavesNothingForASealQueuedOnTheOldHandle pins the other half
// of the quiesce: a seal queued on the namespace's handle before a truncate
// runs as soon as the truncate lets go of sealMu, and the handle it holds is
// the OLD one. The truncate empties that handle's view, so the late seal
// finds nothing. Without that, it seals the old view's pending segment —
// rows the truncate just archived — into the manifest.
//
// Every seal is failed (the sealErr seam) while the rows go in, so segments
// stay pending across the truncate; then seals are allowed again and the old
// handle is sealed directly, as a queued sealer would.
//
// Found uncovered by a mutation check.
func TestTruncateLeavesNothingForASealQueuedOnTheOldHandle(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()

	var failSeals atomic.Bool
	failSeals.Store(true)
	engine.sealErr = func() error {
		if failSeals.Load() {
			return errors.New("seal held off by the test")
		}

		return nil
	}

	appendRows(test, engine, "people",
		types.Record{"name": "alice"}, types.Record{"name": "bob"}, types.Record{"name": "carol"},
		types.Record{"name": "dave"}, types.Record{"name": "erin"})

	raw, found := engine.segments.Load("people")
	if !found {
		test.Fatal("no namespace handle after appending")
	}

	old := raw.(*nsHandle)
	if view := old.view.Load(); view == nil || len(view.pending) == 0 {
		test.Fatalf("want a pending segment before the truncate, got view %+v", view)
	}

	if _, err := engine.TruncateToFork(ctx, "people", 1, "test"); err != nil {
		test.Fatalf("truncate: %v", err)
	}

	failSeals.Store(false)
	progressed, err := engine.sealHead(ctx, "people", old)
	if err != nil {
		test.Fatalf("seal on the old handle: %v", err)
	}

	if progressed {
		test.Fatal("a seal on the old handle sealed a segment the truncate had archived")
	}

	blocks, err := engine.manifest.ListBlocks(ctx, "people")
	if err != nil {
		test.Fatal(err)
	}

	if len(blocks) != 0 {
		test.Fatalf("%d block(s) in the manifest after the truncate; an archived row was sealed back in", len(blocks))
	}

	if head, _ := engine.logicalRowCount(ctx, "people"); head != 1 {
		test.Fatalf("head after truncating to fork 1 = %d, want 1", head)
	}
}
