package resources

import (
	"math"
	"runtime/metrics"
)

// gcPauseHistogramMetric and gcCPUMetric are runtime/metrics' own names
// (metrics.All() documents them) -- always readable on every platform Go
// runs on, which is why THIS collector always fills GCPauseP99Ns and
// GCCPUShare; they are pointers on Resources only so an OLD member's block
// (the pre-rollout build, which sends neither key) charts no GC series
// rather than a false zero (finding 9).
const (
	gcPauseHistogramMetric = "/gc/pauses:seconds"
	gcCPUMetric            = "/cpu/classes/gc/total:cpu-seconds"
)

// sampleGC fills the Go runtime's own GC cost: pause p99 (cumulative over
// the process lifetime -- the histogram runtime/metrics hands back never
// resets) and GC's share of the PROCESS's own CPU (a delta over the sample
// gap, 0 on the first sample, same shape as CPUPercentCore's S3).
//
// The share's denominator is getrusage's user+system delta (processCPUNanos,
// the same source CPUPercentCore uses), not runtime/metrics' own
// /cpu/classes/total:cpu-seconds: that denominator grows at GOMAXPROCS ×
// wall clock, so on every multi-core member it understates GC's true share
// of the process's own CPU time (finding 7).
func (c *ProcessCollector) sampleGC(r *Resources) {
	samples := []metrics.Sample{{Name: gcPauseHistogramMetric}, {Name: gcCPUMetric}}
	metrics.Read(samples)

	pauseP99Ns := gcPauseP99Ns(samples[0])
	r.GCPauseP99Ns = &pauseP99Ns

	// KindBad is what runtime/metrics answers for a name this Go build does
	// not have. Float64() PANICS on it, so it is checked rather than
	// assumed: a future Go renaming this metric must cost a zero share,
	// never the sampling goroutine.
	gcCPUSeconds, gcOK := float64Metric(samples[1])
	processCPUNs := c.processCPUTime()

	var share float64
	if c.haveGCBaseline && gcOK {
		dGC := gcCPUSeconds - c.lastGCCPUSeconds
		dProcess := float64(processCPUNs-c.lastGCProcessCPUNanos) / 1e9
		share = gcCPUShare(dGC, dProcess)
	}

	c.lastGCCPUSeconds = gcCPUSeconds
	c.lastGCProcessCPUNanos = processCPUNs
	c.haveGCBaseline = gcOK
	r.GCCPUShare = &share
}

// gcCPUShare is the pure arithmetic behind sampleGC's ratio, factored out so
// finding 7's formula can be pinned with fixed inputs rather than real
// getrusage/runtime-metrics readings: GC's CPU-seconds delta divided by the
// PROCESS's own CPU-seconds delta over the same gap, clamped to [0, 1] and
// zero when there is no positive process-CPU gap to divide by (the first
// sample, or a counter that moved backwards).
func gcCPUShare(gcCPUSecondsDelta, processCPUSecondsDelta float64) float64 {
	if processCPUSecondsDelta <= 0 {
		return 0
	}

	return clamp(gcCPUSecondsDelta/processCPUSecondsDelta, 0, 1)
}

// float64Metric reads one float64 sample, false when this Go build does
// not have that metric (KindBad, whose Float64 would panic).
func float64Metric(sample metrics.Sample) (float64, bool) {
	if sample.Value.Kind() != metrics.KindFloat64 {
		return 0, false
	}

	return sample.Value.Float64(), true
}

// gcPauseP99Ns finds the p99 bucket's upper bound (ns) in the cumulative
// /gc/pauses:seconds histogram -- the same "report the bucket's upper
// bound" approach pkg/engine/metrics' latencyHist.quantile uses for fsync,
// just over runtime/metrics' variable-width buckets instead of fixed log2
// ones. Zero when the process has not GC'd yet (an empty histogram).
func gcPauseP99Ns(sample metrics.Sample) int64 {
	if sample.Value.Kind() != metrics.KindFloat64Histogram {
		return 0
	}

	h := sample.Value.Float64Histogram()
	if h == nil || len(h.Counts) == 0 {
		return 0
	}

	var total uint64
	for _, count := range h.Counts {
		total += count
	}

	if total == 0 {
		return 0
	}

	target := uint64(math.Ceil(0.99 * float64(total)))
	if target < 1 {
		target = 1
	}

	var cum uint64
	for i, count := range h.Counts {
		cum += count
		if cum < target {
			continue
		}

		upper := h.Buckets[i+1] // bucket i covers [Buckets[i], Buckets[i+1])
		if math.IsInf(upper, 1) {
			upper = h.Buckets[i] // the open-ended top bucket: report its floor
		}

		return int64(upper * 1e9)
	}

	return int64(h.Buckets[len(h.Buckets)-1] * 1e9)
}
