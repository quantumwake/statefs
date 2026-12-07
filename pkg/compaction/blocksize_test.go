package compaction

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/cache"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

// TestPlanningUsesTheRecordedByteSize pins PERF-6: a planning pass over
// blocks whose size the manifest recorded makes NO tier metadata call
// (before, every pass did one os.Stat / S3 HeadObject per block, no-op or
// not); a block recorded before sizes existed (ByteSize 0) still falls back
// to exactly one call.
func TestPlanningUsesTheRecordedByteSize(t *testing.T) {
	ctx := context.Background()
	m := testManifest(t)
	tier := newMockTierStorage()

	write := func(i int, record bool) {
		data, err := parquet.NewWriter().WriteBlock([]types.Record{{"i": int64(i)}})
		if err != nil {
			t.Fatal(err)
		}
		path := fmt.Sprintf("ns/%d.parquet", i)
		if _, err := tier.Write(ctx, path, bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		b := &types.Block{ID: fmt.Sprint(i), Namespace: "ns", Tier: types.TierLocal, Path: path,
			RowStart: int64(i), RowEnd: int64(i), RowCount: 1, Status: types.BlockStatusActive, CreatedAt: time.Now().UTC()}
		if record {
			b.ByteSize = int64(len(data))
		}
		if err := m.InsertBlock(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		write(i, true)
	}

	cfg := DefaultConfig()
	cfg.MinBlocksToCompact = 2
	cfg.MaxRowsPerFile = 1 // every block is already at the row target: the pass plans and merges nothing
	c := NewCompactor(m, tier, nil, cache.NewLRU(10, time.Minute), testIDGen, cfg, testLogger())
	if err := c.Compact(ctx, "ns"); err != nil {
		t.Fatal(err)
	}
	if tier.sizeCalls != 0 {
		t.Fatalf("a no-op pass over 4 blocks with recorded sizes made %d tier metadata calls, want 0", tier.sizeCalls)
	}

	write(4, false) // an older block: no recorded size
	if err := c.Compact(ctx, "ns"); err != nil {
		t.Fatal(err)
	}
	if tier.sizeCalls != 1 {
		t.Fatalf("with one unsized block the pass made %d tier metadata calls, want exactly 1 (the fallback)", tier.sizeCalls)
	}
}
