package engine

// read_paging_test.go — the READ_MAX_BYTES paging contract of RFC-0022 §6.3,
// over a namespace that holds BOTH sealed blocks and an unsealed WAL tail,
// which is the shape every real read takes and the one the byte budget has
// to be right across: the two halves of readRowsBounded's loop gather rows
// from different sources and must share one running byte total.
//
// The properties pinned here:
//
//   - whole rows only, and a page never exceeds MaxBytes unless it is the
//     single-oversized-row case;
//   - at least one row per page when rows remain, so a client loop on
//     has_more always terminates;
//   - never an empty page with HasMore true;
//   - NextOffset is the position to resume from, at a block boundary, at
//     the sealed/tail boundary and at the head, and equals TotalRows on the
//     last page;
//   - TotalRows does not move with paging;
//   - every row is delivered exactly once, in order.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/manifest"
	"github.com/quantumwake/statefs/pkg/tier"
	"github.com/quantumwake/statefs/pkg/types"
)

// newPagingEngine opens a WAL-mode engine that seals every 4 rows, so a
// namespace of a couple of dozen rows holds several sealed blocks plus an
// unsealed tail at the head.
func newPagingEngine(t *testing.T) *Engine {
	t.Helper()

	directory := t.TempDir()
	config := DefaultConfig()
	config.LocalPath = directory + "/blocks"
	config.ManifestPath = directory + "/statefs.db"
	config.WALEnabled = true
	config.MaxRowsPerFile = 4

	engine, err := NewEngine(config, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	t.Cleanup(func() { engine.Close() })
	return engine
}

// TestReadMaxBytesPagesSealedBlocksAndTailExactlyOnce walks a namespace of
// sealed blocks plus a WAL tail with a MaxBytes small enough to cut most
// pages short, and asserts the whole contract above.
func TestReadMaxBytesPagesSealedBlocksAndTailExactlyOnce(t *testing.T) {
	engine := newPagingEngine(t)
	ctx := context.Background()
	namespace := "paging"

	// 26 rows at a seal every 4: six sealed blocks and two rows still in
	// the unsealed tail.
	const rowCount = 26
	const payloadBytes = 300
	for i := 0; i < rowCount; i++ {
		record := types.Record{"i": int64(i), "payload": strings.Repeat("p", payloadBytes)}
		if _, err := engine.Append(ctx, namespace, []types.Record{record}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	// Two rows' worth of estimate, so a page is cut in the middle of a
	// block as well as at the sealed/tail boundary.
	const maxBytes = 2 * payloadBytes

	var offset int64
	var seen []int64
	pages := 0
	for {
		result, err := engine.ReadWithOptions(ctx, namespace, offset, 1000, ReadOptions{MaxBytes: maxBytes})
		if err != nil {
			t.Fatalf("read at %d: %v", offset, err)
		}

		if result.TotalRows != rowCount {
			t.Fatalf("page at %d: TotalRows = %d, want %d (paging must not move it)", offset, result.TotalRows, rowCount)
		}
		if len(result.Records) == 0 {
			if result.HasMore {
				t.Fatalf("page at %d: empty page with HasMore true — a client loop would spin", offset)
			}
			t.Fatalf("page at %d: empty page below the head (%d rows)", offset, rowCount)
		}
		if result.NextOffset != offset+int64(len(result.Records)) {
			t.Fatalf("page at %d: NextOffset = %d, want %d", offset, result.NextOffset, offset+int64(len(result.Records)))
		}

		// Whole rows only, and under the budget unless this page is the
		// single-oversized-row case.
		var pageBytes int64
		for _, record := range result.Records {
			pageBytes += estimateRecordBytes(record)
		}
		if pageBytes > maxBytes && len(result.Records) != 1 {
			t.Fatalf("page at %d carried %d estimated bytes over a %d budget in %d rows",
				offset, pageBytes, maxBytes, len(result.Records))
		}

		for _, record := range result.Records {
			seen = append(seen, record["i"].(int64))
		}

		pages++
		if pages > rowCount+1 {
			t.Fatalf("paging did not terminate after %d pages", pages)
		}

		offset = result.NextOffset
		if !result.HasMore {
			if offset != result.TotalRows {
				t.Fatalf("last page ended at %d, want TotalRows %d", offset, result.TotalRows)
			}
			break
		}
	}

	if len(seen) != rowCount {
		t.Fatalf("delivered %d rows, want %d", len(seen), rowCount)
	}
	for i, got := range seen {
		if got != int64(i) {
			t.Fatalf("row %d of the walk carries i=%d — rows are out of order or duplicated", i, got)
		}
	}
	if pages < 5 {
		t.Fatalf("MaxBytes=%d over %d rows produced only %d pages — the budget is not bounding the page",
			maxBytes, rowCount, pages)
	}
}

// TestReadMaxBytesReturnsOneOversizedRowFromASealedBlock is I-3's floor on
// the path the incident actually used: the row lives in a SEALED block
// (read whole out of one block read), and a MaxBytes far under it must
// still answer that one row rather than an empty page — while still cutting
// the page there, not handing back the whole block's worth.
func TestReadMaxBytesReturnsOneOversizedRowFromASealedBlock(t *testing.T) {
	engine := newPagingEngine(t)
	ctx := context.Background()
	namespace := "oversized"

	// Eight rows: two sealed blocks of four, every row far over the budget.
	const rowCount = 8
	records := make([]types.Record, rowCount)
	for i := range records {
		records[i] = types.Record{"i": int64(i), "payload": strings.Repeat("q", 5000)}
	}
	if _, err := engine.Append(ctx, namespace, records); err != nil {
		t.Fatalf("append: %v", err)
	}

	var offset int64
	for i := 0; i < rowCount; i++ {
		result, err := engine.ReadWithOptions(ctx, namespace, offset, 1000, ReadOptions{MaxBytes: 1})
		if err != nil {
			t.Fatalf("read at %d: %v", offset, err)
		}
		if len(result.Records) != 1 {
			t.Fatalf("read at %d answered %d rows, want exactly 1 (the floor, and no more)", offset, len(result.Records))
		}
		if result.Records[0]["i"].(int64) != int64(i) {
			t.Fatalf("read at %d answered row i=%v, want %d", offset, result.Records[0]["i"], i)
		}

		wantMore := i < rowCount-1
		if result.HasMore != wantMore {
			t.Fatalf("read at %d: HasMore = %v, want %v", offset, result.HasMore, wantMore)
		}

		offset = result.NextOffset
	}

	if offset != rowCount {
		t.Fatalf("walk ended at %d, want %d", offset, rowCount)
	}
}

// TestReadMaxBytesZeroIsUnbounded pins that the budget is opt-in: MaxBytes
// 0 must answer exactly what Read answers, whatever the rows cost.
func TestReadMaxBytesZeroIsUnbounded(t *testing.T) {
	engine := newPagingEngine(t)
	ctx := context.Background()
	namespace := "unbounded"

	const rowCount = 10
	for i := 0; i < rowCount; i++ {
		record := types.Record{"i": int64(i), "payload": strings.Repeat("r", 2000)}
		if _, err := engine.Append(ctx, namespace, []types.Record{record}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	bounded, err := engine.ReadWithOptions(ctx, namespace, 0, rowCount, ReadOptions{MaxBytes: 0})
	if err != nil {
		t.Fatalf("read with options: %v", err)
	}
	plain, err := engine.Read(ctx, namespace, 0, rowCount)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if len(bounded.Records) != rowCount || len(plain.Records) != rowCount {
		t.Fatalf("MaxBytes=0 answered %d rows and Read answered %d, want %d each",
			len(bounded.Records), len(plain.Records), rowCount)
	}
	if bounded.HasMore != plain.HasMore || bounded.NextOffset != plain.NextOffset {
		t.Fatalf("MaxBytes=0 diverged from Read: %+v vs %+v", bounded, plain)
	}
}

// TestReadMaxBytesDecodesABlockInBatches pins the decode batching of a
// byte-budgeted read: a block larger than one batch is resumed from inside
// the same block, never skipped ahead to the next one, so one page still
// carries every row once and in order. Two blocks of ten and seven rows, a
// batch of three, and a budget roomy enough to take them all.
func TestReadMaxBytesDecodesABlockInBatches(t *testing.T) {
	previous := boundedReadBatchRows
	boundedReadBatchRows = 3
	t.Cleanup(func() { boundedReadBatchRows = previous })

	directory := t.TempDir()
	config := DefaultConfig()
	config.LocalPath = directory + "/blocks"
	config.ManifestPath = directory + "/statefs.db"
	engine, err := NewEngine(config, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { engine.Close() })

	ctx := context.Background()
	for _, batch := range [][2]int{{0, 10}, {10, 7}} {
		if _, err := engine.Append(ctx, "batched", makeRecs(batch[0], batch[1])); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	want, err := engine.Read(ctx, "batched", 0, 100)
	if err != nil || len(want.Records) != 17 {
		t.Fatalf("unbounded read: %d rows, %v", len(want.Records), err)
	}

	got, err := engine.ReadWithOptions(ctx, "batched", 0, 100, ReadOptions{MaxBytes: 1 << 20})
	if err != nil {
		t.Fatalf("bounded read: %v", err)
	}
	if len(got.Records) != 17 || got.HasMore || got.NextOffset != 17 {
		t.Fatalf("bounded read: %d rows, has_more=%v, next=%d; want 17, false, 17", len(got.Records), got.HasMore, got.NextOffset)
	}
	for index := range want.Records {
		if fmt.Sprint(got.Records[index]) != fmt.Sprint(want.Records[index]) {
			t.Fatalf("row %d differs: got %v, want %v", index, got.Records[index], want.Records[index])
		}
	}
}

// blindManifest counts a namespace's rows truthfully and lists no block for
// them: the state a damaged namespace is in (kind rig, 2026-09-19, after a
// fork truncation), and for a moment a seal in flight.
type blindManifest struct {
	types.Manifest
}

func (b *blindManifest) ListBlocksInRange(context.Context, string, int64, int64) ([]*types.Block, error) {
	return nil, nil
}

// TestReadWithOptionsRefusesAnEmptyPageThatHasMore pins RFC-0022 §6.3's
// "never an empty page with has_more": rows the manifest counts and nothing
// serves are refused with ErrRowsUnavailable, where readRows (the engine's
// own callers) keeps answering the empty page it always has.
func TestReadWithOptionsRefusesAnEmptyPageThatHasMore(t *testing.T) {
	directory := t.TempDir()
	config := DefaultConfig()
	config.LocalPath = directory + "/blocks"
	config.ManifestPath = directory + "/statefs.db"

	sqlite, err := manifest.NewSQLiteManifest(config.ManifestPath)
	if err != nil {
		t.Fatalf("new manifest: %v", err)
	}
	local, err := tier.NewLocalStorage(config.LocalPath)
	if err != nil {
		t.Fatalf("new local storage: %v", err)
	}
	engine, err := newEngineWithDeps(config, testLogger(), &blindManifest{Manifest: sqlite}, local)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { engine.Close() })

	ctx := context.Background()
	if _, err := engine.Append(ctx, "damaged", makeRecs(0, 5)); err != nil {
		t.Fatalf("append: %v", err)
	}

	_, err = engine.ReadWithOptions(ctx, "damaged", 0, 10, ReadOptions{})
	if !errors.Is(err, ErrRowsUnavailable) {
		t.Fatalf("ReadWithOptions: want ErrRowsUnavailable, got %v", err)
	}

	head, err := engine.ReadWithOptions(ctx, "damaged", 0, 0, ReadOptions{})
	if err != nil || head.TotalRows != 5 || head.HasMore {
		t.Fatalf("a zero-limit read must still answer the head: %+v, %v", head, err)
	}

	legacy, err := engine.Read(ctx, "damaged", 0, 10)
	if err != nil || len(legacy.Records) != 0 {
		t.Fatalf("Read keeps its old answer for the engine's own callers: %+v, %v", legacy, err)
	}
}
