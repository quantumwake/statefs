package engine

import (
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// segFixture builds a memtable-backed segment (no WAL writer) for pure nsView
// logic tests.
func segFixture(start, n int) *segment {
	return &segment{
		rowStart: int64(start),
		batches:  [][]types.Record{makeRecs(start, n)},
		rowCount: n,
	}
}

func TestNsViewNil(t *testing.T) {
	var v *nsView
	if v.watermark() != rowMax {
		t.Fatalf("nil watermark = %d, want rowMax", v.watermark())
	}
	if _, ok := v.totalRows(); ok {
		t.Fatal("nil totalRows should report ok=false")
	}
	if v.segmentFor(0) != nil {
		t.Fatal("nil segmentFor should be nil")
	}
	if v.allSegments() != nil {
		t.Fatal("nil allSegments should be nil")
	}
	if v.activeOrNil() != nil {
		t.Fatal("nil activeOrNil should be nil")
	}
}

func TestNsViewPendingOnly(t *testing.T) {
	v := &nsView{pending: []*segment{segFixture(0, 10), segFixture(10, 5)}}
	if v.watermark() != 0 {
		t.Fatalf("watermark = %d, want 0", v.watermark())
	}
	tot, ok := v.totalRows()
	if !ok || tot != 15 {
		t.Fatalf("totalRows = (%d,%v), want (15,true)", tot, ok)
	}
	if s := v.segmentFor(12); s == nil || s.rowStart != 10 {
		t.Fatalf("segmentFor(12) wrong: %+v", s)
	}
	if v.activeOrNil() != nil {
		t.Fatal("pending-only activeOrNil should be nil")
	}
	if len(v.allSegments()) != 2 {
		t.Fatalf("allSegments = %d, want 2", len(v.allSegments()))
	}
}

func TestNsViewActive(t *testing.T) {
	v := &nsView{pending: []*segment{segFixture(0, 10)}, active: segFixture(10, 5)}
	if v.watermark() != 0 {
		t.Fatalf("watermark = %d, want 0 (pending[0])", v.watermark())
	}
	tot, _ := v.totalRows()
	if tot != 15 {
		t.Fatalf("totalRows = %d, want 15 (active end)", tot)
	}
	if v.segmentFor(12) != v.active {
		t.Fatal("segmentFor(12) should be the active segment")
	}
	if v.segmentFor(100) != nil {
		t.Fatal("segmentFor beyond the tail should be nil")
	}
	if len(v.allSegments()) != 2 {
		t.Fatalf("allSegments = %d, want 2", len(v.allSegments()))
	}
}

// maxPending falls back to the default when MaxPendingSegments is unset.
func TestMaxPendingDefault(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxPendingSegments = 0
	e := openEngine(t, cfg)
	defer e.Close()
	if e.maxPending() != defaultMaxPendingSegments {
		t.Fatalf("maxPending() = %d, want default %d", e.maxPending(), defaultMaxPendingSegments)
	}
}

// minSealRows falls back to 1 when FlushThreshold is unset.
func TestMinSealRowsDefault(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.FlushThreshold = 0
	e := openEngine(t, cfg)
	defer e.Close()
	if e.minSealRows() != 1 {
		t.Fatalf("minSealRows() = %d, want 1", e.minSealRows())
	}
}
