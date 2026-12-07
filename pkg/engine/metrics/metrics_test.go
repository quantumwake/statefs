package metrics

import (
	"math"
	"testing"
)

// EWMA seeds on the first sample, then faster windows track a change sooner than
// slower ones, and all converge to a constant input.
func TestEWMA3(t *testing.T) {
	var e ewma3
	e.update(100, 10) // first sample seeds all three windows
	if e.v1 != 100 || e.v5 != 100 || e.v15 != 100 {
		t.Fatalf("first sample should seed all windows to 100, got %+v", e)
	}

	// Now drive toward 0 for 60s: the 1m window decays most, 15m least.
	for i := 0; i < 6; i++ {
		e.update(0, 10)
	}
	if !(e.v1 < e.v5 && e.v5 < e.v15) {
		t.Fatalf("faster windows should decay more: v1=%.3f v5=%.3f v15=%.3f", e.v1, e.v5, e.v15)
	}
	if e.v1 >= 100 {
		t.Fatalf("v1 should have dropped below the seed, got %.3f", e.v1)
	}

	// Rising toward a constant 50 from 0: after long enough all approach 50, with
	// the fast window highest while still climbing.
	var c ewma3
	c.update(0, 10)
	for i := 0; i < 400; i++ {
		c.update(50, 10)
	}
	if math.Abs(c.v1-50) > 0.5 {
		t.Fatalf("v1 should converge to ~50, got %.3f", c.v1)
	}
	if !(c.v1 >= c.v5 && c.v5 >= c.v15) {
		t.Fatalf("rising: faster windows should be >= slower: v1=%.3f v5=%.3f v15=%.3f", c.v1, c.v5, c.v15)
	}
}

// The fixed-bucket histogram returns the bucket upper bound spanning the quantile.
func TestLatencyHistQuantile(t *testing.T) {
	var h latencyHist
	if h.quantile(0.5) != 0 {
		t.Fatal("empty histogram quantile should be 0")
	}
	for i := 0; i < 90; i++ {
		h.observe(1000) // ~1µs → bucket 10 (upper 1024)
	}
	for i := 0; i < 10; i++ {
		h.observe(1_000_000) // ~1ms → bucket 20 (upper 1<<20)
	}
	if h.count != 100 {
		t.Fatalf("count %d != 100", h.count)
	}
	if p50 := h.quantile(0.50); p50 != 1024 {
		t.Fatalf("p50 = %d, want 1024", p50)
	}
	if p99 := h.quantile(0.99); p99 != 1<<20 {
		t.Fatalf("p99 = %d, want %d", p99, 1<<20)
	}
}

// sample() computes CPU fraction from CPU/wall deltas and updates the EWMAs.
func TestMetricsSampleUpdatesEWMA(t *testing.T) {
	m := &State{}
	m.residentFn = func() (int64, int64, int64) { return 4096, 2, 1 }
	base := int64(1_000_000_000)
	m.lastWall = base
	m.lastCPUns = 0

	// +10s wall, +5s CPU → 0.5 core utilization; first sample seeds the EWMAs.
	m.sample(base+10_000_000_000, 5_000_000_000)
	s1 := m.Snapshot()
	if s1.Mem1m != 4096 {
		t.Fatalf("Mem1m seeded to %v, want 4096", s1.Mem1m)
	}
	if math.Abs(s1.CPU1m-0.5) > 1e-9 {
		t.Fatalf("CPU1m = %v, want 0.5", s1.CPU1m)
	}
	// Next +10s wall, no extra CPU → 0 utilization; 1m drops faster than 15m.
	m.sample(base+20_000_000_000, 5_000_000_000)
	s2 := m.Snapshot()
	if !(s2.CPU1m < s2.CPU15m) {
		t.Fatalf("CPU1m %v should decay below CPU15m %v", s2.CPU1m, s2.CPU15m)
	}
}

// A latency beyond the histogram range is clamped to the last bucket.
func TestLatencyHistOversizeBucket(t *testing.T) {
	var h latencyHist
	h.observe(1 << 60)
	if h.count != 1 {
		t.Fatalf("count %d != 1", h.count)
	}
	want := int64(1) << uint(len(h.buckets)-1)
	if got := h.quantile(0.5); got != want {
		t.Fatalf("quantile = %d, want %d (last bucket)", got, want)
	}
}
