// quiesce_test.go pins the shared quiesce (quiesce.go) on the two teardown
// paths that lacked it — DeleteNamespace (STAB-ENG-4) and the bootstrap
// adopt path (STAB-ENG-3) — with the two probes first written for
// TruncateToFork: a seal in flight is waited out, and a seal queued on the
// old handle finds nothing. Plus the lock split: a delete must not hand the
// next appender a different mutex while it still holds the old one.
package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// holdOneSeal arms the beforeSeal seam so the first seal blocks inside
// sealHead, holding sealMu, until release is called. held is signalled once
// the seal is in flight.
func holdOneSeal(test *testing.T, engine *Engine) (held <-chan struct{}, release func()) {
	test.Helper()
	gate := make(chan struct{})
	var open sync.Once
	release = func() { open.Do(func() { close(gate) }) }
	// Registered before the engine's own cleanup runs, so a failed assertion
	// never leaves the engine's Close waiting on a held seal.
	test.Cleanup(release)

	signal := make(chan struct{}, 1)
	engine.beforeSeal = func() {
		select {
		case signal <- struct{}{}:
		default:
		}

		<-gate
	}

	return signal, release
}

// fiveRowsThreePerSegment appends five rows to "people" on an engine that
// rotates every three: [0,3) freezes and is handed to the sealer, [3,5)
// stays active.
func fiveRowsThreePerSegment(test *testing.T, engine *Engine) {
	test.Helper()
	appendRows(test, engine, "people",
		types.Record{"name": "alice"}, types.Record{"name": "bob"}, types.Record{"name": "carol"},
		types.Record{"name": "dave"}, types.Record{"name": "erin"})
}

// awaitSealInFlight fails the test if no seal starts within five seconds.
func awaitSealInFlight(test *testing.T, held <-chan struct{}) {
	test.Helper()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		test.Fatal("the seal never started")
	}
}

// mustBlockThenFinish runs op and asserts it does NOT return while the seal
// is held, then releases the seal and asserts it finishes.
func mustBlockThenFinish(test *testing.T, what string, release func(), op func() error) {
	test.Helper()
	finished := make(chan error, 1)
	go func() { finished <- op() }()

	select {
	case err := <-finished:
		test.Fatalf("the %s ran while a seal was in flight (err %v); it must wait for it", what, err)
	case <-time.After(200 * time.Millisecond):
	}

	release()
	select {
	case err := <-finished:
		if err != nil {
			test.Fatalf("%s: %v", what, err)
		}
	case <-time.After(10 * time.Second):
		test.Fatalf("the %s never finished after the seal was released", what)
	}
}

// oldHandle returns the namespace's live handle, which a later teardown
// will replace — the one a queued seal would still hold.
func oldHandle(test *testing.T, engine *Engine, namespace string) *nsHandle {
	test.Helper()
	raw, found := engine.segments.Load(namespace)
	if !found {
		test.Fatalf("no handle for %q after appending", namespace)
	}

	h := raw.(*nsHandle)
	if view := h.view.Load(); view == nil || len(view.pending) == 0 {
		test.Fatalf("want a pending segment before the teardown, got view %+v", view)
	}

	return h
}

// TestDeleteNamespaceWaitsOutAnInFlightSeal: a delete that starts while a
// seal holds sealMu waits for it rather than tearing the namespace down
// under it.
func TestDeleteNamespaceWaitsOutAnInFlightSeal(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()
	held, release := holdOneSeal(test, engine)

	fiveRowsThreePerSegment(test, engine)
	awaitSealInFlight(test, held)

	mustBlockThenFinish(test, "delete", release, func() error {
		return engine.DeleteNamespace(ctx, "people")
	})

	blocks, err := engine.manifest.ListBlocks(ctx, "people")
	if err != nil {
		test.Fatal(err)
	}

	if len(blocks) != 0 {
		test.Fatalf("%d block(s) in the manifest after the delete; the waited-out seal must not survive it", len(blocks))
	}
}

// TestDeleteNamespaceLeavesNothingForASealQueuedOnTheOldHandle: a seal
// queued on the handle before the delete runs once sealMu is released, on
// the OLD handle. It must find nothing — before the fix it sealed the old
// view's pending segment into a namespace the manifest had just deleted,
// bringing the namespace back with rows the caller had removed.
func TestDeleteNamespaceLeavesNothingForASealQueuedOnTheOldHandle(test *testing.T) {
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

	fiveRowsThreePerSegment(test, engine)
	old := oldHandle(test, engine, "people")

	if err := engine.DeleteNamespace(ctx, "people"); err != nil {
		test.Fatalf("delete: %v", err)
	}

	failSeals.Store(false)
	progressed, err := engine.sealHead(ctx, "people", old)
	if err != nil {
		test.Fatalf("seal on the old handle: %v", err)
	}

	if progressed {
		test.Fatal("a seal on the old handle sealed a segment the delete had removed")
	}

	blocks, err := engine.manifest.ListBlocks(ctx, "people")
	if err != nil {
		test.Fatal(err)
	}

	if len(blocks) != 0 {
		test.Fatalf("%d block(s) in a deleted namespace; a late seal resurrected it", len(blocks))
	}
}

// TestDeleteNamespaceKeepsTheOneWriterLock: the mutex an appender takes
// after a delete is the same one the delete held. Dropping the nsLocks
// entry mid-delete handed the next appender a fresh mutex — two writers on
// one namespace at once.
func TestDeleteNamespaceKeepsTheOneWriterLock(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	ctx := context.Background()
	fiveRowsThreePerSegment(test, engine)

	before := engine.getNamespaceLock("people")
	if err := engine.DeleteNamespace(ctx, "people"); err != nil {
		test.Fatalf("delete: %v", err)
	}

	if after := engine.getNamespaceLock("people"); after != before {
		test.Fatal("DeleteNamespace replaced the namespace's write lock; an appender arriving mid-delete would not contend with it")
	}

	// And the namespace is usable again under that lock.
	appendRows(test, engine, "people", types.Record{"name": "frank"})
	if head, _ := engine.logicalRowCount(ctx, "people"); head != 1 {
		test.Fatalf("head after delete + one append = %d, want 1", head)
	}
}

// installOver installs one block of a leader that holds the rows from 0 to past
// the engine's own tail.
func installOver(engine *Engine, namespace string) error {
	total, _ := engine.loadView(namespace).totalRows()
	rows := make([]types.Record, total+1000)
	for i := range rows {
		rows[i] = types.Record{"name": fmt.Sprintf("leader-%d", i)}
	}

	data, err := engine.writer.WriteBlock(rows)
	if err != nil {
		return err
	}

	return engine.InstallBlock(context.Background(), &types.Block{
		ID: "leader-block", Namespace: namespace, RowStart: 0, RowEnd: int64(len(rows)) - 1, RowCount: len(rows),
	}, data)
}

// TestInstallWaitsOutAnInFlightSeal: an install that covers the tail (a
// lagging joiner whose installed blocks passed its own tail) waits for a
// seal in flight rather than dropping the view under it.
func TestInstallWaitsOutAnInFlightSeal(test *testing.T) {
	engine := newIndexedEngine(test, test.TempDir())
	held, release := holdOneSeal(test, engine)

	fiveRowsThreePerSegment(test, engine)
	awaitSealInFlight(test, held)

	mustBlockThenFinish(test, "install", release, func() error {
		return installOver(engine, "people")
	})

	if _, live := engine.segments.Load("people"); live {
		test.Fatal("the live handle survived the install")
	}
}

// TestInstallLeavesNothingForASealQueuedOnTheOldHandle: a
// seal queued before the install, running after it on the old handle, must
// find nothing. Before the fix the old view was left intact, so the queued
// seal committed a block of rows the installed coverage already held — a
// duplicate block that compaction later merged into wrong reads.
func TestInstallLeavesNothingForASealQueuedOnTheOldHandle(test *testing.T) {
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

	fiveRowsThreePerSegment(test, engine)
	old := oldHandle(test, engine, "people")
	if err := installOver(engine, "people"); err != nil {
		test.Fatal(err)
	}

	failSeals.Store(false)
	progressed, err := engine.sealHead(ctx, "people", old)
	if err != nil {
		test.Fatalf("seal on the old handle: %v", err)
	}

	if progressed {
		test.Fatal("a seal on the old handle sealed a segment the install had dropped")
	}

	blocks, err := engine.manifest.ListBlocks(ctx, "people")
	if err != nil {
		test.Fatal(err)
	}

	if len(blocks) != 1 {
		test.Fatalf("%d blocks, want the installed one; the others were sealed from a dropped tail", len(blocks))
	}
}
