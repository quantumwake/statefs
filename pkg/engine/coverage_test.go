package engine

import (
	"context"
	"path/filepath"
	"testing"
)

// holdsRows checks that the engine answers rows 0 to n-1 of "ns", each one at
// its position, in one long read and one by one, and that its blocks and its
// tail have no position two times or not at all.
func holdsRows(t *testing.T, e *Engine, n int64) {
	t.Helper()
	ctx := context.Background()
	if head, err := e.Head(ctx, "ns"); err != nil || head != n {
		t.Fatalf("head = %d, %v, want %d", head, err, n)
	}

	for offset := int64(0); offset < n; {
		page, err := e.Read(ctx, "ns", offset, n)
		if err != nil || len(page.Records) == 0 {
			t.Fatalf("read at %d: %d rows, %v", offset, len(page.Records), err)
		}

		for i, r := range page.Records {
			if r["i"] != offset+int64(i) {
				t.Fatalf("position %d gives row %v", offset+int64(i), r["i"])
			}
		}
		offset += int64(len(page.Records))
	}

	for p := int64(0); p < n; p++ {
		page, err := e.Read(ctx, "ns", p, 1)
		if err != nil || len(page.Records) != 1 || page.Records[0]["i"] != p {
			t.Fatalf("position %d alone gives %v, %v", p, page, err)
		}
	}

	blocks, err := e.SealedBlocks(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}

	next := int64(0)
	for _, b := range blocks {
		if b.RowStart != next || !rowsPerPosition(b) {
			t.Fatalf("block %d to %d with %d rows, want it to start at %d", b.RowStart, b.RowEnd, b.RowCount, next)
		}
		next = b.RowEnd + 1
	}
	if wm := e.loadView("ns").watermark(); wm != rowMax && wm > next {
		t.Fatalf("the tail starts at %d, the blocks end at %d", wm, next)
	}
}

// coverageConfig is a member of a group: it keeps sealed WAL files for its
// followers and rotates only when the test says so.
func coverageConfig(t *testing.T) Config {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 1 << 20
	cfg.WALRetainUnacked = true
	return cfg
}

// leaderOf makes an engine with one sealed block for each count of rows.
func leaderOf(t *testing.T, counts ...int) *Engine {
	t.Helper()
	leader := openEngine(t, coverageConfig(t))
	t.Cleanup(func() { _ = leader.Close() })
	at := 0
	for _, n := range counts {
		if _, err := leader.Append(context.Background(), "ns", makeRecs(at, n)); err != nil {
			t.Fatal(err)
		}
		if _, err := leader.SealTail(context.Background(), "ns", false); err != nil {
			t.Fatal(err)
		}
		at += n
	}

	return leader
}

// applyRows brings rows [from, to) to a follower through the feed's path.
func applyRows(t *testing.T, e *Engine, from, to int) {
	t.Helper()
	if _, err := e.AppendAt(context.Background(), "ns", makeRecs(from, to-from), int64(from)); err != nil {
		t.Fatal(err)
	}
}

func sealTail(t *testing.T, e *Engine) {
	t.Helper()
	if _, err := e.SealTail(context.Background(), "ns", false); err != nil {
		t.Fatal(err)
	}
}

// installFrom copies the leader's blocks whose first row is in starts.
func installFrom(t *testing.T, leader, follower *Engine, starts ...int64) {
	t.Helper()
	ctx := context.Background()
	blocks, err := leader.SealedBlocks(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}

	for _, start := range starts {
		found := false
		for _, b := range blocks {
			if b.RowStart != start {
				continue
			}

			found = true
			data, meta, err := leader.ReadBlockFile(ctx, "ns", b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := follower.InstallBlock(ctx, meta, data); err != nil {
				t.Fatalf("install the block at %d: %v", start, err)
			}
		}
		if !found {
			t.Fatalf("the leader has no block at %d", start)
		}
	}
}

// TestBootstrapAtABlockBoundary: the follower holds rows 20 to 39 only in its
// WAL, and that is where a block of the leader ends. A caller that installs
// only the block behind them (v0.7.5 did) must not cost the follower those
// rows, now or after a restart.
func TestBootstrapAtABlockBoundary(t *testing.T) {
	leader := leaderOf(t, 20, 20, 20)
	cfg := coverageConfig(t)
	follower := openEngine(t, cfg)
	applyRows(t, follower, 0, 20)
	sealTail(t, follower)
	applyRows(t, follower, 20, 40)

	installFrom(t, leader, follower, 40)
	holdsRows(t, follower, 60)
	applyRows(t, follower, 60, 70)
	holdsRows(t, follower, 70)

	crash(follower)
	follower = openEngine(t, cfg)
	defer follower.Close()
	holdsRows(t, follower, 70)
}

// TestInstallKeepsAndAddsEachRowOnce: every shape of what a follower has when
// the blocks of the leader arrive.
func TestInstallKeepsAndAddsEachRowOnce(t *testing.T) {
	for _, tc := range []struct {
		name         string
		leader       []int
		sealed, tail int // the follower's rows: [0, sealed) in one block, [sealed, tail) in the WAL
		install      []int64
		head         int64
		tailStays    bool
	}{
		{"empty follower", []int{20, 20}, 0, 0, []int64{0, 20}, 40, false},
		{"tail inside the first block", []int{20, 20}, 0, 5, []int64{0, 20}, 40, false},
		{"tail ends at the block's end", []int{20, 20}, 0, 20, []int64{0, 20}, 40, false},
		{"tail longer than the blocks", []int{20, 20}, 0, 50, []int64{0, 20}, 50, true},
		{"tail longer than one block", []int{20, 20, 20}, 20, 45, []int64{20}, 45, true},
		{"block starts below the sealed end", []int{20, 20, 20}, 30, 30, []int64{20, 40}, 60, false},
		{"block starts below the sealed end, with a tail", []int{20, 40}, 30, 35, []int64{20}, 60, false},
		{"one block over everything", []int{60}, 13, 27, []int64{0}, 60, false},
		{"block that is sealed here already", []int{20, 20}, 40, 45, []int64{0, 20}, 45, true},
		{"only the last block", []int{20, 20, 20}, 7, 40, []int64{40}, 60, false},
		{"only the last block, tail reaches into it", []int{20, 20, 20}, 7, 47, []int64{40}, 60, false},
		{"one row in front of the block", []int{20, 20, 20}, 39, 40, []int64{40}, 60, false},
		{"last block first", []int{20, 20, 20}, 7, 47, []int64{40, 20, 0}, 60, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			leader := leaderOf(t, tc.leader...)
			cfg := coverageConfig(t)
			f := openEngine(t, cfg)
			if tc.sealed > 0 {
				applyRows(t, f, 0, tc.sealed)
				sealTail(t, f)
			}
			if tc.tail > tc.sealed {
				applyRows(t, f, tc.sealed, tc.tail)
			}

			for round := 0; round < 2; round++ { // a second bootstrap changes nothing
				before := countedSize(t, f) // seeds the counters
				installFrom(t, leader, f, tc.install...)
				holdsRows(t, f, tc.head)
				counted := countedSize(t, f)
				f.invalidateSizes("ns")
				if fresh := countedSize(t, f); counted != fresh {
					t.Fatalf("round %d: the size went from %+v to %+v, and the manifest says %+v", round, before, counted, fresh)
				}
			}

			rows, ok := f.loadView("ns").totalRows()
			if ok != tc.tailStays || ok && rows != tc.head {
				t.Fatalf("live tail: %v to row %d, want %v", ok, rows, tc.tailStays)
			}
			// What is left is a live segment, or a sealed one kept for followers.
			known := len(f.loadView("ns").allSegments())
			if h, ok := f.nsHandleFor("ns", false); ok {
				known += len(h.retainedPaths())
			}
			if files := walFilesOf(f); len(files) != known {
				t.Fatalf("wal files %v, the engine knows %d", files, known)
			}

			applyRows(t, f, int(tc.head), int(tc.head)+9)
			holdsRows(t, f, tc.head+9)
			crash(f)
			f = openEngine(t, cfg)
			holdsRows(t, f, tc.head+9)
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			f = openEngine(t, cfg)
			defer f.Close()
			holdsRows(t, f, tc.head+9)
		})
	}
}

func countedSize(t *testing.T, e *Engine) NamespaceSize {
	t.Helper()
	size, err := e.NamespaceSize(context.Background(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	return size
}

func walFilesOf(e *Engine) []string {
	files, _ := filepath.Glob(filepath.Join(e.walDir("ns"), "*.wal"))
	return files
}

// TestACutOfATailThatBlocksReachInto: the WAL file starts below the last
// block's end. A cut above that end keeps the file's other rows.
func TestACutOfATailThatBlocksReachInto(t *testing.T) {
	leader := leaderOf(t, 30)
	f := openEngine(t, coverageConfig(t))
	defer f.Close()
	applyRows(t, f, 0, 45)
	installFrom(t, leader, f, 0)
	holdsRows(t, f, 45)
	if _, err := f.TruncateToFork(context.Background(), "ns", 40, "test"); err != nil {
		t.Fatal(err)
	}
	holdsRows(t, f, 40)
}
