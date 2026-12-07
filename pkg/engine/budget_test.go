package engine

// budget_test.go exercises the block-load memory budget (budget.go,
// read.go's readBlockData/readBlockFromTier) and the MaxBytes response cap
// on Read — both wired for the 2026-09-18 OOM incident: an unbounded
// client read loaded a namespace's ENTIRE sealed block per request.

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// newBudgetTestEngine is newTestEngine with an explicit BlockLoadBudgetBytes
// (0 = disabled, matching DefaultConfig).
func newBudgetTestEngine(t *testing.T, budgetBytes int64) *Engine {
	t.Helper()

	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.BlockLoadBudgetBytes = budgetBytes

	eng, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	t.Cleanup(func() { eng.Close() })
	return eng
}

// TestReadBlockDataBudgetDisabledIsUnbounded pins Config.BlockLoadBudgetBytes
// == 0 (the default) to the exact pre-budget behavior: a block far larger
// than any budget a real deployment would set still reads fine.
func TestReadBlockDataBudgetDisabledIsUnbounded(t *testing.T) {
	eng := newBudgetTestEngine(t, 0)
	ctx := context.Background()
	ns := "budget-disabled"

	payload := strings.Repeat("x", 200_000)
	if _, err := eng.Append(ctx, ns, []types.Record{{"a": payload}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	res, err := eng.Read(ctx, ns, 0, 10)
	if err != nil {
		t.Fatalf("read with budget disabled: %v", err)
	}
	if len(res.Records) != 1 {
		t.Fatalf("records = %d, want 1", len(res.Records))
	}
}

// TestReadBlockDataOverWholeBudgetRefuses pins a block whose own size
// exceeds the WHOLE budget: ErrBlockExceedsBudget, not the transient
// ErrOverMemoryBudget — this read can never succeed on this member.
//
// This calls the engine's readBlockData directly (white-box) rather than
// Read: Read's sealed-block path now reads a LOCAL-tier block through its
// open file (readBlockRecords/readBlockFileRecords), which never touches
// the budget at all (see readBlockRecords's doc comment in read.go) — the budget
// only guards the byte-loading FALLBACK path (a cache hit, or a tier read
// with no local file), which is what readBlockData IS. Read's own
// contract — that the budget bounds what a client's request can cost this
// member — is exercised at the member layer instead (state_routes_test.go),
// where the fallback is forced by disabling the disk cache.
func TestReadBlockDataOverWholeBudgetRefuses(t *testing.T) {
	eng := newBudgetTestEngine(t, 64) // smaller than any real parquet block
	ctx := context.Background()
	ns := "budget-too-big"

	if _, err := eng.Append(ctx, ns, []types.Record{{"a": strings.Repeat("x", 5000)}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	blocks, err := eng.manifest.ListBlocks(ctx, ns)
	if err != nil || len(blocks) != 1 {
		t.Fatalf("list blocks: %v (blocks=%d)", err, len(blocks))
	}

	_, _, err = eng.readBlockData(ctx, blocks[0])
	if !errors.Is(err, ErrBlockExceedsBudget) {
		t.Fatalf("err = %v, want ErrBlockExceedsBudget", err)
	}
	if errors.Is(err, ErrOverMemoryBudget) {
		t.Fatalf("err also matches ErrOverMemoryBudget — the two must stay distinct")
	}
}

// blockingTier wraps a TierStorage and blocks each Read until told to
// proceed, so a test can force two loads to overlap deterministically
// instead of racing on a sleep. Size is NOT blocked — readBlockFromTier
// calls Size before it ever calls Read, so a refused acquire never reaches
// this Read at all (see TestReadBlockDataBudgetConcurrentRefusesAndReleases,
// which relies on exactly that to prove the refusal never blocks).
type blockingTier struct {
	types.TierStorage
	started chan struct{}
	proceed chan struct{}
}

func (b *blockingTier) Read(ctx context.Context, path string) (io.ReadCloser, error) {
	b.started <- struct{}{}
	<-b.proceed
	return b.TierStorage.Read(ctx, path)
}

// TestReadBlockDataBudgetConcurrentRefusesAndReleases is the concurrency
// property the incident fix depends on end to end:
//
//  1. A load that fits alone is admitted.
//  2. A second, concurrent load that would push the budget over refuses
//     immediately with ErrOverMemoryBudget — proven by racing it against a
//     short timeout, since TryAcquire (never Acquire) must never block.
//  3. Once the first load's release fires, the budget has room again and a
//     third load is admitted.
//
// This deliberately exercises the S3 TIER-READ path (readBlockFromTier),
// not the local-file path (readLocalBlockFile): a LOCAL-tier block's bytes
// come from ensureLocal resolving straight to a path on disk and never
// touch a TierStorage.Read at all, so wrapping e.local here would silently
// test nothing. Wrapping e.s3 directly (bypassing WithS3, which would also
// stand up a disk cache) keeps e.diskCache nil, so ensureLocal's local-path
// guess is never staged, readLocalBlockFile's os.Stat fails (not a budget
// error), and readBlockData falls through to readBlockFromTier(e.s3) — the
// seam actually on the path under test.
func TestReadBlockDataBudgetConcurrentRefusesAndReleases(t *testing.T) {
	eng := newBudgetTestEngine(t, 150) // one 100-byte load fits; two concurrent do not

	mem := newMemTier()
	blob := bytes.Repeat([]byte("a"), 100)
	if _, err := mem.Write(context.Background(), "big.parquet", bytes.NewReader(blob)); err != nil {
		t.Fatalf("seed tier: %v", err)
	}

	blocker := &blockingTier{TierStorage: mem, started: make(chan struct{}, 4), proceed: make(chan struct{})}
	eng.s3 = blocker

	block := &types.Block{
		ID: "block-1", Namespace: "budget-concurrent", Tier: types.TierS3, Path: "big.parquet",
		RowStart: 0, RowEnd: 0, RowCount: 1, Status: types.BlockStatusActive,
	}

	type loadResult struct {
		data    []byte
		release func()
		err     error
	}

	firstDone := make(chan loadResult, 1)
	go func() {
		data, release, err := eng.readBlockData(context.Background(), block)
		firstDone <- loadResult{data, release, err}
	}()

	select {
	case <-blocker.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first load never reached the tier read")
	}

	secondDone := make(chan loadResult, 1)
	go func() {
		data, release, err := eng.readBlockData(context.Background(), block)
		secondDone <- loadResult{data, release, err}
	}()

	select {
	case res := <-secondDone:
		if !errors.Is(res.err, ErrOverMemoryBudget) {
			t.Fatalf("second load err = %v, want ErrOverMemoryBudget", res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second load blocked instead of refusing immediately (TryAcquire must never wait)")
	}

	close(blocker.proceed)
	first := <-firstDone
	if first.err != nil {
		t.Fatalf("first load: %v", first.err)
	}
	if len(first.data) != len(blob) {
		t.Fatalf("first load data length = %d, want %d", len(first.data), len(blob))
	}
	first.release()

	// The budget is released — a following load must now be admitted.
	blocker.proceed = make(chan struct{})
	close(blocker.proceed) // this load should not need to wait
	data, release, err := eng.readBlockData(context.Background(), block)
	if err != nil {
		t.Fatalf("load after release: %v", err)
	}
	release()
	if len(data) != len(blob) {
		t.Fatalf("third load data length = %d, want %d", len(data), len(blob))
	}
}

// TestReadWithOptionsMaxBytesPaging pins the READ_MAX_BYTES contract: pages
// stop growing once the estimated bytes gathered exceed MaxBytes, HasMore/
// NextOffset report the rest honestly, and looping over pages yields every
// row exactly once.
func TestReadWithOptionsMaxBytesPaging(t *testing.T) {
	eng := newTestEngine(t)
	ctx := context.Background()
	ns := "maxbytes-paging"

	const rowCount = 20
	payload := strings.Repeat("v", 500)
	for i := 0; i < rowCount; i++ {
		if _, err := eng.Append(ctx, ns, []types.Record{{"i": int64(i), "payload": payload}}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	var offset int64
	pages := 0
	for {
		res, err := eng.ReadWithOptions(ctx, ns, offset, rowCount, ReadOptions{MaxBytes: 600})
		if err != nil {
			t.Fatalf("read at offset %d: %v", offset, err)
		}
		if len(res.Records) == 0 {
			t.Fatalf("page at offset %d returned zero rows despite more being available", offset)
		}
		if int64(len(res.Records)) >= rowCount {
			t.Fatalf("MaxBytes=600 should bound a page well under all %d rows, got %d", rowCount, len(res.Records))
		}

		pages++
		offset += int64(len(res.Records))
		if pages > rowCount {
			t.Fatal("too many pages — MaxBytes paging did not terminate")
		}
		if !res.HasMore {
			if offset != res.TotalRows {
				t.Fatalf("finished at offset %d, want TotalRows %d", offset, res.TotalRows)
			}
			break
		}
	}

	if offset != rowCount {
		t.Fatalf("delivered %d rows total, want %d", offset, rowCount)
	}
	if pages < 2 {
		t.Fatalf("expected MaxBytes to force multiple pages, got %d page(s)", pages)
	}
}

// TestReadWithOptionsMaxBytesAlwaysReturnsOneRow pins the "never starve a
// caller" half of the contract: even a MaxBytes far smaller than a single
// row's estimate must still answer that one row, not zero.
func TestReadWithOptionsMaxBytesAlwaysReturnsOneRow(t *testing.T) {
	eng := newTestEngine(t)
	ctx := context.Background()
	ns := "maxbytes-floor"

	if _, err := eng.Append(ctx, ns, []types.Record{{"a": strings.Repeat("v", 5000)}}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := eng.Append(ctx, ns, []types.Record{{"a": strings.Repeat("v", 5000)}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	res, err := eng.ReadWithOptions(ctx, ns, 0, 10, ReadOptions{MaxBytes: 1})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(res.Records) != 1 {
		t.Fatalf("records = %d, want exactly 1 (the floor)", len(res.Records))
	}
	if !res.HasMore {
		t.Fatalf("HasMore = false, want true (a second row is still unread)")
	}
	if res.NextOffset != 1 {
		t.Fatalf("NextOffset = %d, want 1", res.NextOffset)
	}
}
