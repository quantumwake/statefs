package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// atStep takes a copy of the member's files behind the n-th step of the
// installs that do makes, as a crash there leaves them. It answers the config
// of the copy, and the name of the step, or "" when there are fewer steps.
func atStep(t *testing.T, e *Engine, cfg Config, n int, do func()) (Config, string) {
	t.Helper()
	dir, at := t.TempDir(), ""
	e.installStep = func(step string) {
		if n--; n == 0 {
			at = step
			copyMember(t, filepath.Dir(cfg.ManifestPath), dir)
		}
	}
	do()
	e.installStep = nil
	cfg.LocalPath, cfg.ManifestPath = filepath.Join(dir, "blocks"), filepath.Join(dir, "statefs.db")
	return cfg, at
}

// TestCrashAtEachStepOfAnInstall: after a crash at any step the member has the
// rows it had, and the next bootstrap completes it. A crash inside that one,
// or right after the start, changes nothing.
func TestCrashAtEachStepOfAnInstall(t *testing.T) {
	leader := leaderOf(t, 20, 20, 20, 20)
	for _, tc := range []struct {
		name         string
		sealed, tail int
		starts       []int64
	}{
		{"tail ends at a block", 20, 40, []int64{40, 60}}, // what v0.7.5 installed
		{"tail ends inside a block", 20, 47, []int64{20, 40, 60}},
		{"own block ends inside a block", 30, 47, []int64{20, 40, 60}},
		{"tail in two segments", 0, 47, []int64{0, 20, 40, 60}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			steps := map[string]int{}
			for n := 1; ; n++ {
				cfg := coverageConfig(t)
				f := openEngine(t, cfg)
				if tc.sealed > 0 {
					applyRows(t, f, 0, tc.sealed)
					sealTail(t, f)
				}
				applyRows(t, f, tc.sealed, tc.tail)
				cfg, at := atStep(t, f, cfg, n, func() { installFrom(t, leader, f, tc.starts...) })
				holdsRows(t, f, 80)
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
				if at == "" {
					break
				}
				steps[at]++

				again := openEngine(t, cfg)
				head, err := again.Head(context.Background(), "ns")
				if err != nil || head < int64(tc.tail) {
					t.Fatalf("crash at %q (step %d): head %d, %v, had %d", at, n, head, err, tc.tail)
				}
				holdsRows(t, again, head)
				if got := again.RowFaults(); got != (RowFaultCounts{}) {
					t.Fatalf("crash at %q (step %d): %+v", at, n, got)
				}
				installFrom(t, leader, again, 0, 20, 40, 60)
				holdsRows(t, again, 80)
				crash(again)
				last := openEngine(t, cfg)
				holdsRows(t, last, 80)
				if err := last.Close(); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("crashes behind %v", steps)
			if tc.tail != 40 && steps["wal file next"] == 0 {
				t.Error("no crash between the block and the removal of the WAL file")
			}
			for _, step := range []string{"front sealed", "blocks committed"} {
				if steps[step] == 0 {
					t.Errorf("no crash behind %q", step)
				}
			}
		})
	}
}

// olderState makes the files that a crash of v0.7.5 inside a bootstrap left:
// rows in one WAL file, and the leader's blocks inserted beside it.
func olderState(t *testing.T, leader *Engine, sealed, tail int, starts ...int64) Config {
	t.Helper()
	ctx := context.Background()
	cfg := coverageConfig(t)
	f := openEngine(t, cfg)
	if sealed > 0 {
		applyRows(t, f, 0, sealed)
		sealTail(t, f)
	}
	applyRows(t, f, sealed, tail)
	blocks, err := leader.SealedBlocks(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		for _, start := range starts {
			if b.RowStart != start {
				continue
			}
			data, meta, err := leader.ReadBlockFile(ctx, "ns", b.ID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(cfg.LocalPath, "ns", "blocks"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cfg.LocalPath, meta.Path), data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := f.manifest.InsertBlock(ctx, meta); err != nil {
				t.Fatal(err)
			}
		}
	}
	crash(f)
	return cfg
}

// TestStartWithBlocksOverTheWAL: a start removes a WAL file only when blocks
// have each of its rows. v0.7.5 removed it when a block stood above its first
// row.
func TestStartWithBlocksOverTheWAL(t *testing.T) {
	leader := leaderOf(t, 20, 20, 20)
	for _, tc := range []struct {
		name         string
		sealed, tail int
		starts       []int64
		head         int64
	}{
		{"block above the file", 20, 40, []int64{40}, 60},
		{"block over the start of the file", 20, 45, []int64{20}, 45},
		{"block over the end of the file", 0, 45, []int64{40}, 60},
		{"block in the middle of the file", 0, 60, []int64{20}, 60},
		{"blocks over all of the file", 20, 60, []int64{20, 40}, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := olderState(t, leader, tc.sealed, tc.tail, tc.starts...)
			for range 2 {
				e := openEngine(t, cfg)
				holdsRows(t, e, tc.head)
				if got := e.RowFaults(); got != (RowFaultCounts{}) {
					t.Fatalf("%+v", got)
				}
				crash(e)
			}
			e := openEngine(t, cfg)
			applyRows(t, e, int(tc.head), int(tc.head)+5)
			holdsRows(t, e, tc.head+5)
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestStartWhenTheSealUnderBlocksFails: the file and the rows stay, no position
// answers another row, and the sealer tries again.
func TestStartWhenTheSealUnderBlocksFails(t *testing.T) {
	leader := leaderOf(t, 20, 20, 20)
	t.Run("tail below the last block", func(t *testing.T) { sealUnderBlocksFails(t, olderState(t, leader, 20, 40, 40), 40, 60) })
	t.Run("tail ends above the last block", func(t *testing.T) { sealUnderBlocksFails(t, olderState(t, leader, 20, 45, 20), 45, 45) })
}

func sealUnderBlocksFails(t *testing.T, cfg Config, tail, total int64) {
	blocks := filepath.Join(cfg.LocalPath, "ns", "blocks")
	if _, err := os.Stat(blocks); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(blocks, 0o500); err != nil {
		t.Fatal(err)
	}
	restore := func() { _ = os.Chmod(blocks, 0o755) }
	t.Cleanup(restore)

	e := openEngine(t, cfg)
	if head, err := e.Head(context.Background(), "ns"); err != nil || head != total {
		t.Fatalf("head %d, %v", head, err)
	}
	for p := int64(0); p < total; p++ {
		// Rows behind the tail wait for the seal: an empty page, not another row.
		page, err := e.Read(context.Background(), "ns", p, 1)
		if err != nil || len(page.Records) == 0 && p < tail || len(page.Records) == 1 && page.Records[0]["i"] != p {
			t.Fatalf("position %d gives %v, %v", p, page, err)
		}
	}
	if files := walFilesOf(e); len(files) != 1 {
		t.Fatalf("wal files %v", files)
	}

	applyRows(t, e, int(total), int(total)+5) // behind the blocks and behind the tail
	restore()
	for end := time.Now().Add(30 * time.Second); len(e.loadView("ns").pending) > 0 && time.Now().Before(end); {
		e.sweepAgedSegments(context.Background()) // offers it to the sealer again, as each sweep does
		time.Sleep(20 * time.Millisecond)
	}
	holdsRows(t, e, total+5)
	crash(e)
	e = openEngine(t, cfg)
	defer e.Close()
	holdsRows(t, e, total+5)
}

// TestStartWithAGapBehindTheBlocks: the blocks alone are whole, so only the
// tail shows the gap.
func TestStartWithAGapBehindTheBlocks(t *testing.T) {
	cfg := coverageConfig(t)
	cfg.WALRetainUnacked = false
	e := openEngine(t, cfg)
	for i := range 2 {
		applyRows(t, e, 20*i, 20*i+20)
		sealTail(t, e)
	}
	applyRows(t, e, 40, 45)
	dropBlock(t, e, 20)
	crash(e)
	e = openEngine(t, cfg)
	defer e.Close()
	if faults := e.RowFaults(); faults.Missing != 1 {
		t.Fatalf("after the start: %+v", faults)
	}
	if got, err := e.CheckRows(context.Background(), "ns"); err != nil || !reflect.DeepEqual(got.Missing, []RowRange{{20, 40}}) {
		t.Fatalf("%+v, %v", got, err)
	}
}

// TestInstallOfABlockWithOtherRows: the leader has a block whose rows do not
// match its positions. The follower takes it as it is, says so, and does not
// drop rows of its own for it.
func TestInstallOfABlockWithOtherRows(t *testing.T) {
	ctx := context.Background()
	leader := leaderOf(t, 20, 20)
	blocks, err := leader.SealedBlocks(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}
	data, meta, err := leader.ReadBlockFile(ctx, "ns", blocks[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	meta.RowEnd = 34 // 20 rows for 15 positions

	cfg := coverageConfig(t)
	f := openEngine(t, cfg)
	applyRows(t, f, 0, 30)
	for range 2 {
		if err := f.InstallBlock(ctx, meta, data); err != nil {
			t.Fatal(err)
		}
	}
	if rows, err := f.rowsInNoBlock(ctx, "ns", 0, 30); err != nil || len(rows) != 0 {
		t.Fatalf("rows of the WAL that are in no block: %v, %v", rows, err)
	}
	got, err := f.CheckRows(ctx, "ns")
	if err != nil || !reflect.DeepEqual(got.Displaced, []RowRange{{20, 35}}) {
		t.Fatalf("%+v, %v", got, err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// TestCompactionKeepsAGapAndAnOverlap: a merge over one of them would move the
// rows behind it, and no check could find it later.
func TestCompactionKeepsAGapAndAnOverlap(t *testing.T) {
	ctx := context.Background()
	cfg := coverageConfig(t)
	cfg.Compaction.MinBlocksToCompact = 2
	e := openEngine(t, cfg)
	defer e.Close()
	for i := range 6 {
		applyRows(t, e, 20*i, 20*i+20)
		sealTail(t, e)
	}
	dropBlock(t, e, 40)
	if err := e.sealRows(ctx, "ns", 90, makeRecs(90, 10)); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := e.Compact(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []int64{0, 20, 39, 60, 79, 80, 90, 99, 100, 119} {
		page, err := e.Read(ctx, "ns", p, 1)
		if err != nil || len(page.Records) != 1 || page.Records[0]["i"] != p {
			t.Fatalf("position %d gives %v, %v", p, page, err)
		}
	}
	got, err := e.CheckRows(ctx, "ns")
	want := RowFaults{Missing: []RowRange{{40, 60}}, Doubled: []RowRange{{90, 100}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v, %v, want %+v", got, err, want)
	}

	// The leader's block fills the gap, and the merge goes on there.
	installFrom(t, leaderOf(t, 40, 20, 60), e, 40)
	if err := e.Compact(ctx, "ns"); err != nil {
		t.Fatal(err)
	}
	blocks, err := e.SealedBlocks(ctx, "ns")
	if err != nil || blocks[0].RowEnd < 79 {
		t.Fatalf("first block ends at %d, %v", blocks[0].RowEnd, err)
	}
}

// TestStartKeepsRowsUnderABlockWithOtherRows: a block with fewer rows than
// positions does not prove that it has the rows of the WAL file, so they get a
// block of their own.
func TestStartKeepsRowsUnderABlockWithOtherRows(t *testing.T) {
	cfg := coverageConfig(t)
	e := openEngine(t, cfg)
	applyRows(t, e, 0, 20)
	sealTail(t, e)
	applyRows(t, e, 20, 40)
	insertBlock(t, e, "merged", 20, 39, 15)
	crash(e)

	e = openEngine(t, cfg)
	defer e.Close()
	blocks, err := e.SealedBlocks(context.Background(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if b.RowStart == 20 && b.RowEnd == 39 && b.RowCount == 20 {
			return
		}
	}
	t.Fatalf("%d blocks, and none has the rows of the WAL file", len(blocks))
}

// TestInstallHoldsTheSealer: a seal of the tail must not commit between the
// install's look at the blocks and its own commit. Both would add the rows.
func TestInstallHoldsTheSealer(t *testing.T) {
	leader := leaderOf(t, 40)
	cfg := coverageConfig(t)
	cfg.MaxRowsPerFile = 20
	f := openEngine(t, cfg)
	defer f.Close()
	var hold atomic.Bool
	hold.Store(true)
	f.sealErr = func() error {
		if hold.Load() {
			return errors.New("injected: not yet")
		}
		return nil
	}
	applyRows(t, f, 0, 20) // a full segment, which waits for its seal
	if len(f.loadView("ns").pending) != 1 {
		t.Fatal("no segment waits for its seal")
	}

	h, _ := f.nsHandleFor("ns", false)
	f.installStep = func(step string) {
		if step != "blocks listed" {
			return
		}
		hold.Store(false)
		for range 20 {
			f.seal.enqueue(context.Background(), "ns", h)
			time.Sleep(20 * time.Millisecond)
		}
	}
	installFrom(t, leader, f, 0)
	holdsRows(t, f, 40)
}

// TestInstallOfAShortFile: the leader's manifest says 25 rows and the file has
// 20. The follower, which needs a part of them, adds nothing.
func TestInstallOfAShortFile(t *testing.T) {
	ctx := context.Background()
	leader := leaderOf(t, 20)
	blocks, err := leader.SealedBlocks(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}
	data, meta, err := leader.ReadBlockFile(ctx, "ns", blocks[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	meta.RowEnd, meta.RowCount = 24, 25

	f := openEngine(t, coverageConfig(t))
	defer f.Close()
	applyRows(t, f, 0, 10)
	sealTail(t, f)
	if err := f.InstallBlock(ctx, meta, data); err == nil {
		t.Fatal("the block was installed")
	}
	holdsRows(t, f, 10)
}

// TestInstallWaitsForADelete: the namespace is deleted and made again while an
// install waits for its lock. The install adds none of the old rows.
func TestInstallWaitsForADelete(t *testing.T) {
	ctx := context.Background()
	leader := leaderOf(t, 20)
	blocks, err := leader.SealedBlocks(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}
	data, meta, err := leader.ReadBlockFile(ctx, "ns", blocks[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	f := openEngine(t, coverageConfig(t))
	defer f.Close()
	applyRows(t, f, 0, 10) // the install needs a part of the block
	sealTail(t, f)
	token := f.DeleteToken("ns")
	lock := f.getNamespaceLock("ns")
	lock.Lock()
	answer := make(chan error, 1)
	go func() { answer <- f.InstallBlockSince(ctx, token, meta, data) }()
	time.Sleep(200 * time.Millisecond) // the install is at the lock
	f.beginDelete("ns")
	f.endDelete("ns")
	lock.Unlock()

	if err := <-answer; !errors.Is(err, ErrNamespaceDeleted) {
		t.Fatalf("install: %v, want %v", err, ErrNamespaceDeleted)
	}
	holdsRows(t, f, 10)
}

// TestInstallLeavesOtherFiles: a file in the WAL directory that is no segment
// of the member, for example one that an operator set aside, stays.
func TestInstallLeavesOtherFiles(t *testing.T) {
	leader := leaderOf(t, 40)
	f := openEngine(t, coverageConfig(t))
	defer f.Close()
	applyRows(t, f, 0, 20)
	other := filepath.Join(f.walDir("ns"), "00000000000000000005.wal.damaged")
	if err := os.WriteFile(other, []byte("rows"), 0o600); err != nil {
		t.Fatal(err)
	}

	installFrom(t, leader, f, 0)
	holdsRows(t, f, 40)
	if _, err := os.Stat(other); err != nil {
		t.Fatal(err)
	}
}

// TestLeaderBlockAcrossTheFollowersBlocks: the follower has blocks of its own
// up to row 119, and the leader's block holds 80 to 139. v0.7.5 kept both, and
// a merge made one block of 180 rows for the positions 0 to 119.
func TestLeaderBlockAcrossTheFollowersBlocks(t *testing.T) {
	ctx := context.Background()
	own := func(t *testing.T) (*Engine, Config) {
		cfg := coverageConfig(t)
		cfg.Compaction.MinBlocksToCompact = 2
		f := openEngine(t, cfg)
		at := 0
		for _, end := range []int{20, 60, 100, 120} {
			applyRows(t, f, at, end)
			sealTail(t, f)
			at = end
		}
		return f, cfg
	}

	t.Run("a bootstrap adds only the other rows", func(t *testing.T) {
		f, cfg := own(t)
		installFrom(t, leaderOf(t, 80, 60), f, 80)
		holdsRows(t, f, 140)
		if err := f.Compact(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
		holdsRows(t, f, 140)
		if blocks, err := f.SealedBlocks(ctx, "ns"); err != nil || len(blocks) != 1 {
			t.Fatalf("%d blocks after the merge, %v, want 1", len(blocks), err)
		}

		crash(f)
		f = openEngine(t, cfg)
		defer f.Close()
		holdsRows(t, f, 140)
	})

	// What v0.7.5 left on disk: no merge joins the blocks, so each position
	// keeps its row, and the fault has a name.
	t.Run("a merge keeps the blocks of an older version apart", func(t *testing.T) {
		f, _ := own(t)
		defer f.Close()
		if err := f.sealRows(ctx, "ns", 80, makeRecs(80, 60)); err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if err := f.Compact(ctx, "ns"); err != nil {
				t.Fatal(err)
			}
		}
		for p := range int64(140) {
			page, err := f.Read(ctx, "ns", p, 1)
			if err != nil || len(page.Records) != 1 || page.Records[0]["i"] != p {
				t.Fatalf("position %d gives %v, %v", p, page, err)
			}
		}
		got, err := f.CheckRows(ctx, "ns")
		if err != nil || len(got.Missing)+len(got.Displaced) != 0 || len(got.Doubled) == 0 {
			t.Fatalf("%+v, %v, want only doubled rows", got, err)
		}
	})
}
