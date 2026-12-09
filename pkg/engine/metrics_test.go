package engine

import (
	"context"
	"testing"
	"time"
)

// Engine.Metrics reflects WAL activity (counters) and exposes sane gauges.
func TestEngineMetrics(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.MaxRowsPerFile = 20
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		if _, err := e.Append(ctx, "ns", makeRecs(i*20, 20)); err != nil {
			t.Fatal(err)
		}
	}
	waitForSealed(t, e, "ns", 100) // all five 20-row segments seal
	// The seal COUNTER is bumped after the manifest write that
	// waitForSealed observes, so it can trail the row count by one for a
	// moment; wait for it too, or this test fails once in a while under
	// the race detector on a loaded runner (seen twice on CI, 2026-09-13
	// and 2026-09-14).
	waitForSeals(t, e, 5)

	m := e.Metrics()
	if m.Appends < 5 {
		t.Fatalf("Appends = %d, want >= 5", m.Appends)
	}
	if m.RowsAppended < 100 {
		t.Fatalf("RowsAppended = %d, want >= 100", m.RowsAppended)
	}
	if m.Seals < 5 {
		t.Fatalf("Seals = %d, want >= 5", m.Seals)
	}
	if m.FsyncCount < 5 { // WALSync=always → one fsync per append
		t.Fatalf("FsyncCount = %d, want >= 5", m.FsyncCount)
	}
	if m.FsyncP50 <= 0 {
		t.Fatalf("FsyncP50 = %d, want > 0", m.FsyncP50)
	}
	if m.ResidentBytes < 0 || m.PendingSegments < 0 {
		t.Fatalf("gauges should be non-negative: %+v", m)
	}
}

// With the WAL disabled, Metrics returns the zero value (no sampler, no counters).
func TestMetricsDisabledWhenWALOff(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.WALEnabled = false
	e := openEngine(t, cfg)
	defer e.Close()
	if _, err := e.Append(context.Background(), "ns", makeRecs(0, 5)); err != nil {
		t.Fatal(err)
	}
	if m := e.Metrics(); m.Appends != 0 || m.FsyncCount != 0 || m.Seals != 0 {
		t.Fatalf("WAL-disabled Metrics should be zero, got %+v", m)
	}
}

// waitForSeals polls the engine's seal counter until it reaches want or
// the deadline passes: the counter and the manifest are updated by
// different steps of the seal, so a reader that saw the rows land can
// still see the counter one behind.
func waitForSeals(t *testing.T, e *Engine, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if e.Metrics().Seals >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d seals, have %d", want, e.Metrics().Seals)
}
