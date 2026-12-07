package stats

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/stats/statspb"
)

// Sampler collects UNITLESS value samples for one named distribution (batch
// sizes, queue depths, ...) — the value twin of Recorder. Hosts Record on
// their own paths; each snapshot drains the window into a Distribution
// (mean, stddev, p50/p90/p95/p99, max) plus a cross-window EWMA.
//
// Same cost contract as Recorder: one atomic load when capture is off.
type Sampler struct {
	enabled *atomic.Bool // the owning collector's capture gate

	mu      sync.Mutex
	samples []float64

	// Cross-window damped mean state.
	ewma     float64
	lastAt   time.Time
	ewmaInit bool
}

// Record adds one value sample to the current window.
func (s *Sampler) Record(v float64) {
	// Capture off: stay off the caller's path entirely.
	if !s.enabled.Load() {
		return
	}

	s.mu.Lock()
	s.samples = append(s.samples, v)
	s.mu.Unlock()
}

// Drain summarizes and resets the window; empty windows carry the EWMA.
func (s *Sampler) Drain(now time.Time) *statspb.Distribution {
	s.mu.Lock()
	window := s.samples
	s.samples = nil
	s.mu.Unlock()

	out := &statspb.Distribution{Count: int64(len(window))}

	// Nothing this window: report the damped baseline only.
	if len(window) == 0 {
		out.Ewma = s.ewma
		return out
	}

	// Sort once; percentiles and max fall out of the order statistics.
	sort.Float64s(window)

	pct := func(q float64) float64 {
		idx := int(math.Ceil(q*float64(len(window)))) - 1
		if idx < 0 {
			idx = 0
		}

		return window[idx]
	}

	// Mean + standard deviation over the window.
	var sum, sumSq float64
	for _, v := range window {
		sum += v
		sumSq += v * v
	}

	n := float64(len(window))
	mean := sum / n
	variance := sumSq/n - mean*mean
	if variance < 0 {
		variance = 0 // guard tiny negative from float rounding
	}

	out.Mean = mean
	out.Stddev = math.Sqrt(variance)
	out.P50 = pct(0.50)
	out.P90 = pct(0.90)
	out.P95 = pct(0.95)
	out.P99 = pct(0.99)
	out.Max = window[len(window)-1]

	// Fold this window's mean into the damped baseline.
	dt := now.Sub(s.lastAt).Seconds()
	if !s.ewmaInit || dt <= 0 {
		dt = 1
	}

	s.ewma = ewmaStep(s.ewma, mean, dt, s.ewmaInit)
	s.ewmaInit = true
	s.lastAt = now
	out.Ewma = s.ewma

	return out
}
