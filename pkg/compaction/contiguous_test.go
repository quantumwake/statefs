package compaction

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestPlanMergeOnlyBlocksThatFollowEachOther: a merge over a gap, an overlap,
// a block with a wrong row count or a block that is large enough already would
// move rows to other positions.
func TestPlanMergeOnlyBlocksThatFollowEachOther(t *testing.T) {
	c := NewCompactor(nil, nil, nil, nil, nil, Config{MaxRowsPerFile: 100}, slog.New(slog.DiscardHandler))
	span := func(start, end int64) *types.Block {
		return &types.Block{RowStart: start, RowEnd: end, RowCount: int(end - start + 1), ByteSize: 1}
	}
	counted := func(start, end int64, rows int) *types.Block {
		b := span(start, end)
		b.RowCount = rows
		return b
	}

	for _, tc := range []struct {
		name   string
		blocks []*types.Block
		want   [][]int64 // the first rows of each batch
	}{
		{"no gap", []*types.Block{span(0, 9), span(10, 19), span(20, 29)}, [][]int64{{0, 10, 20}}},
		{"gap", []*types.Block{span(0, 9), span(10, 19), span(30, 39), span(40, 49)}, [][]int64{{0, 10}, {30, 40}}},
		{"gap leaves single blocks", []*types.Block{span(0, 9), span(20, 29)}, nil},
		{"overlap", []*types.Block{span(0, 29), span(20, 39), span(40, 59)}, [][]int64{{20, 40}}},
		{"same rows two times", []*types.Block{span(0, 9), span(0, 9), span(10, 19)}, [][]int64{{0, 10}}},
		{"one inside another", []*types.Block{span(0, 29), span(10, 19), span(30, 39)}, nil},
		{"more rows than positions", []*types.Block{span(0, 9), counted(10, 19, 15), span(20, 29), span(30, 39)}, [][]int64{{20, 30}}},
		{"fewer rows than positions", []*types.Block{counted(0, 9, 5), span(10, 19), span(20, 29)}, [][]int64{{10, 20}}},
		{"over a large block", []*types.Block{span(0, 9), span(10, 209), span(210, 219)}, nil},
		{"around a large block", []*types.Block{span(0, 9), span(10, 19), span(20, 219), span(220, 229), span(230, 239)}, [][]int64{{0, 10}, {220, 230}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got [][]int64
			for _, batch := range c.planMerge(context.Background(), tc.blocks) {
				var starts []int64
				for _, b := range batch {
					starts = append(starts, b.RowStart)
				}
				got = append(got, starts)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("batches %v, want %v", got, tc.want)
			}
		})
	}
}

// TestUnmergeableBlocksAreReportedOnce: a pass each few minutes over a
// namespace that stays as it is does not repeat the line. A namespace made
// again under the name has its own.
func TestUnmergeableBlocksAreReportedOnce(t *testing.T) {
	var out bytes.Buffer
	c := NewCompactor(nil, nil, nil, nil, nil, Config{}, slog.New(slog.NewTextHandler(&out, nil)))
	blocks := []*types.Block{
		{ID: "a", RowStart: 0, RowEnd: 9, RowCount: 10},
		{ID: "b", RowStart: 20, RowEnd: 29, RowCount: 10},
		{ID: "c", RowStart: 30, RowEnd: 39, RowCount: 12},
		{ID: "d", RowStart: 35, RowEnd: 44, RowCount: 10},
	}
	count := func() (int, int) {
		return strings.Count(out.String(), "do not follow"), strings.Count(out.String(), "one row for each position")
	}

	for range 3 {
		c.reportUnmergeable("ns", blocks)
	}
	if gaps, rows := count(); gaps != 2 || rows != 1 {
		t.Fatalf("%d lines for two breaks, %d for one bad block\n%s", gaps, rows, out.String())
	}

	c.ForgetNamespace("ns")
	c.reportUnmergeable("ns", blocks)
	if gaps, rows := count(); gaps != 4 || rows != 2 {
		t.Fatalf("after the namespace went: %d and %d lines", gaps, rows)
	}
}

// TestMergeStopsWhenTheFilesHaveOtherRows: the manifest says 3 rows and the
// file has 2. The merged file would be short by one position, so it goes and
// the sources stay.
func TestMergeStopsWhenTheFilesHaveOtherRows(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	ls := testLocal(t)
	first := writeBlock(t, ctx, m, ls, "ns", []types.Record{{"i": int64(0)}, {"i": int64(1)}}, 0)
	second := *writeBlock(t, ctx, m, ls, "other", []types.Record{{"i": int64(2)}, {"i": int64(3)}}, 2)
	second.ID, second.Namespace, second.RowEnd, second.RowCount = "short", "ns", 4, 3
	if err := m.InsertBlock(ctx, &second); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	err := newCompactor(m, ls, cfg).Compact(ctx, "ns")
	if err == nil || !strings.Contains(err.Error(), "rows 0 to 4 have 4 rows") {
		t.Fatalf("compact: %v", err)
	}

	blocks, err := m.ListBlocks(ctx, "ns")
	if err != nil || len(blocks) != 2 || blocks[0].ID != first.ID || blocks[1].ID != "short" {
		t.Fatalf("blocks after the refused merge: %v, %v", blocks, err)
	}
	if files, err := ls.List(ctx, ""); err != nil || len(files) != 2 {
		t.Fatalf("files after the refused merge: %v, %v", files, err)
	}
}
