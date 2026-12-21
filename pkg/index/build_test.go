package index

// Tests for the background build (build.go) against a scanner that grows
// while the build runs, the way the engine's namespace does: appends
// arrive through OnAppend during the build, a truncate cuts the rows in
// the middle of it, and a second, ready index shares the queue. Run with
// -race: the build, the apply workers and the appender all meet here.

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// growingRows is an engine stand-in whose rows grow (and can be cut)
// while a build reads them. Extent makes it an ExtentScanner, so Open
// builds a large backlog in the background; every row counts as sealed.
type growingRows struct {
	mu      sync.Mutex
	records []types.Record
}

func (g *growingRows) ScanFrom(ctx context.Context, position int64, visit func(int64, types.Record) error) error {
	for {
		g.mu.Lock()
		if position >= int64(len(g.records)) {
			g.mu.Unlock()
			return nil
		}

		record := g.records[position]
		g.mu.Unlock()
		if err := visit(position, record); err != nil {
			return err
		}

		position++
	}
}

func (g *growingRows) Extent(context.Context) (int64, int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return int64(len(g.records)), int64(len(g.records)), nil
}

// add appends records (readable first, as the engine's memtable is) and
// answers the position of the first.
func (g *growingRows) add(records ...types.Record) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	first := int64(len(g.records))
	g.records = append(g.records, records...)
	return first
}

func (g *growingRows) cut(fork int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.records = g.records[:fork]
}

func userRow(seq int) types.Record {
	return types.Record{"user": fmt.Sprintf("u%d", seq%10), "seq": seq}
}

var byUserDef = Definition{Name: "by_user", Type: "hash", Column: "user"}

// waitIndexReady waits for one index to leave StateBuilding.
func waitIndexReady(test *testing.T, target Maintainer, name string) {
	test.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if target.States()[name].State == StateReady {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	test.Fatalf("%s still building: %+v", name, target.States()[name])
}

// checkUsers checks the by_user index holds exactly the positions below
// rows whose seq mod 10 is the key.
func checkUsers(test *testing.T, target Maintainer, rows int) {
	test.Helper()
	found, _ := target.Index("by_user")
	for key := 0; key < 10; key++ {
		positions, err := found.(PointIndex).Lookup(context.Background(), fmt.Sprintf("u%d", key))
		if err != nil {
			test.Fatal(err)
		}

		if want := (rows - key + 9) / 10; len(positions) != want {
			test.Fatalf("u%d: %d positions, want %d", key, len(positions), want)
		}

		for _, position := range positions {
			if position%10 != int64(key) || position >= int64(rows) {
				test.Fatalf("u%d answered position %d", key, position)
			}
		}
	}
}

// A build over a large backlog runs while appends arrive. A ready index
// declared beside it keeps taking the appends through the queue; the
// building one reads them from the scanner; when it goes live, both are
// exact over every row, old and new.
func TestBuildGoesLiveUnderAppends(test *testing.T) {
	defer func(old int) { buildStepRows = old }(buildStepRows)
	buildStepRows = 256

	scanner := &growingRows{}
	for seq := 0; seq < 5000; seq++ {
		scanner.add(userRow(seq))
	}

	directory := test.TempDir()
	// by_seq exists first and is caught up; by_user arrives later.
	first, err := Open(context.Background(), directory, []Definition{bySeq}, scanner, Options{SyncBuildRows: -1})
	if err != nil {
		test.Fatal(err)
	}

	waitIndexReady(test, first, "by_seq")
	if err := first.Close(); err != nil {
		test.Fatal(err)
	}

	target, err := Open(context.Background(), directory, []Definition{bySeq, byUserDef}, scanner, Options{SyncBuildRows: 100, BuildLimit: NewBuildLimit(1, 20000)})
	if err != nil {
		test.Fatal(err)
	}

	defer target.Close()
	if state := target.States()["by_user"]; state.State != StateBuilding {
		test.Fatalf("by_user right after Open: %+v, want building", state)
	}

	if _, declared := target.Index("by_user"); !declared {
		test.Fatal("a building index must still be declared")
	}

	// Append while it builds, the engine's way: readable, then OnAppend.
	for seq := 5000; seq < 8000; seq += 50 {
		batch := make([]types.Record, 50)
		for i := range batch {
			batch[i] = userRow(seq + i)
		}

		position := scanner.add(batch...)
		if err := target.OnAppend(position, batch); err != nil {
			test.Fatal(err)
		}
	}

	waitIndexReady(test, target, "by_user")
	for seq := 8000; seq < 8100; seq++ {
		position := scanner.add(userRow(seq))
		if err := target.OnAppend(position, []types.Record{userRow(seq)}); err != nil {
			test.Fatal(err)
		}
	}

	checkUsers(test, target, 8100)
	found, _ := target.Index("by_seq")
	positions, err := found.(RangeIndex).Range(context.Background(), 7990, 8099)
	if err != nil || len(positions) != 110 {
		test.Fatalf("by_seq range over the newest rows: %d positions (%v), want 110", len(positions), err)
	}
}

// A truncate in the middle of a build cuts what the build had written,
// and the build goes on from the cut: no posting at or above the fork
// survives, and the rows written after the cut are indexed.
func TestBuildSurvivesATruncate(test *testing.T) {
	defer func(old int) { buildStepRows = old }(buildStepRows)
	buildStepRows = 128

	scanner := &growingRows{}
	for seq := 0; seq < 6000; seq++ {
		scanner.add(userRow(seq))
	}

	target, err := Open(context.Background(), test.TempDir(), []Definition{byUserDef}, scanner, Options{SyncBuildRows: 10, BuildLimit: NewBuildLimit(1, 10000)})
	if err != nil {
		test.Fatal(err)
	}

	defer target.Close()
	time.Sleep(150 * time.Millisecond) // part of the way
	scanner.cut(3000)
	if err := target.OnTruncate(context.Background(), 3000); err != nil {
		test.Fatal(err)
	}

	for seq := 3000; seq < 3500; seq++ {
		// Different values above the fork: a stale posting would show.
		record := types.Record{"user": "after-cut", "seq": seq}
		position := scanner.add(record)
		if err := target.OnAppend(position, []types.Record{record}); err != nil {
			test.Fatal(err)
		}
	}

	waitIndexReady(test, target, "by_user")
	checkUsers(test, target, 3000)
	found, _ := target.Index("by_user")
	positions, err := found.(PointIndex).Lookup(context.Background(), "after-cut")
	if err != nil || len(positions) != 500 || positions[0] != 3000 {
		test.Fatalf("rows after the cut: %d positions from %v (%v), want 500 from 3000", len(positions), positions[:min(1, len(positions))], err)
	}
}

// The limit's slots bound how many builds run at once. While the one slot
// is taken, no build reads a row (they report building). After that the two
// builds run one after the other. The test holds the slot itself and
// compares states, not times, so a slow machine cannot fail it.
func TestBuildLimitSlots(test *testing.T) {
	defer func(old int) { buildStepRows = old }(buildStepRows)
	buildStepRows = 256

	limit := NewBuildLimit(1, 20000)
	if err := limit.acquire(context.Background()); err != nil {
		test.Fatal(err)
	}

	open := func() Maintainer {
		scanner := &growingRows{}
		for seq := 0; seq < 4000; seq++ {
			scanner.add(userRow(seq))
		}

		target, err := Open(context.Background(), test.TempDir(), []Definition{byUserDef}, scanner, Options{SyncBuildRows: 10, BuildLimit: limit})
		if err != nil {
			test.Fatal(err)
		}

		test.Cleanup(func() { target.Close() })
		return target
	}

	// running: the build has read rows and is not complete.
	running := func(state State) bool { return state.State == StateBuilding && state.BuiltThrough >= 0 }
	state := func(target Maintainer) State { return target.States()["by_user"] }

	first, second := open(), open()
	time.Sleep(50 * time.Millisecond) // time for a build that does not wait
	for name, target := range map[string]Maintainer{"first": first, "second": second} {
		if got := state(target); got.State != StateBuilding || got.BuiltThrough >= 0 {
			test.Fatalf("the %s build did not wait for the slot: %+v", name, got)
		}
	}

	limit.release()
	deadline := time.Now().Add(30 * time.Second)
	for state(first).State != StateReady || state(second).State != StateReady {
		// The first runs before and after the second is seen running: both
		// were running at the time of the second look.
		before, other, after := state(first), state(second), state(first)
		if running(before) && running(other) && running(after) {
			test.Fatalf("two builds ran at once under a one-slot limit: %+v and %+v", after, other)
		}

		if time.Now().After(deadline) {
			test.Fatalf("the builds did not complete: %+v and %+v", after, other)
		}

		time.Sleep(time.Millisecond)
	}

	checkUsers(test, first, 4000)
	checkUsers(test, second, 4000)
}
