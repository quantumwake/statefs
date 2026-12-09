package stats

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/stats/statspb"
)

// ewmaTau is the time constant for all damped means in this package (latency
// EWMAs and TPS EWMAs): a spike decays to ~37% influence after 10s.
const ewmaTau = 10 * time.Second

// ewmaStep folds one window observation into a damped mean, weighting by how
// much wall time the window covered (irregular snapshot intervals stay fair).
func ewmaStep(prev, sample, dtSeconds float64, init bool) float64 {
	if !init {
		return sample
	}

	alpha := 1 - math.Exp(-dtSeconds/ewmaTau.Seconds())

	return prev + alpha*(sample-prev)
}

// Recorder collects duration samples for ONE named seam (an append ack, an
// apply, a freshness probe). The host calls Record on its own path; the
// collector drains the window at each snapshot into full distribution stats
// (mean, stddev, p50/p90/p95/p99, max) plus a cross-window EWMA.
//
// Cost contract: Record is one atomic load + a short mutex append; when the
// owning collector is disabled it is a single atomic load and nothing more.
type Recorder struct {
	enabled *atomic.Bool // the owning collector's capture gate

	mu      sync.Mutex
	samples []time.Duration

	// Cross-window damped mean state.
	ewmaUs   float64
	lastAt   time.Time
	ewmaInit bool
}

// Record adds one duration sample to the current window.
func (r *Recorder) Record(d time.Duration) {
	// Capture off: stay off the caller's path entirely.
	if !r.enabled.Load() {
		return
	}

	r.mu.Lock()
	r.samples = append(r.samples, d)
	r.mu.Unlock()
}

// NewRecorder builds a standalone recorder (always enabled) — for hosts that
// want a lifetime record to summarize once, outside any collector.
func NewRecorder() *Recorder {
	on := &atomic.Bool{}
	on.Store(true)

	return &Recorder{enabled: on}
}

// Drain summarizes and resets the window. An empty window still carries the
// EWMA forward so the smoothed baseline never blinks out between samples.
func (r *Recorder) Drain(now time.Time) *statspb.LatencyStats {
	r.mu.Lock()
	window := r.samples
	r.samples = nil
	r.mu.Unlock()

	out := &statspb.LatencyStats{Count: int64(len(window))}

	// Nothing this window: report the damped baseline only.
	if len(window) == 0 {
		out.EwmaUs = r.ewmaUs
		return out
	}

	// Sort once; percentiles and max fall out of the order statistics.
	sort.Slice(window, func(i, j int) bool { return window[i] < window[j] })

	pct := func(q float64) float64 {
		idx := int(math.Ceil(q*float64(len(window)))) - 1
		if idx < 0 {
			idx = 0
		}

		return float64(window[idx].Microseconds())
	}

	// Mean + standard deviation over the window.
	var sum, sumSq float64
	for _, d := range window {
		us := float64(d.Microseconds())
		sum += us
		sumSq += us * us
	}

	n := float64(len(window))
	mean := sum / n
	variance := sumSq/n - mean*mean
	if variance < 0 {
		variance = 0 // guard tiny negative from float rounding
	}

	out.MeanUs = mean
	out.StddevUs = math.Sqrt(variance)
	out.P50Us = pct(0.50)
	out.P90Us = pct(0.90)
	out.P95Us = pct(0.95)
	out.P99Us = pct(0.99)
	out.MaxUs = float64(window[len(window)-1].Microseconds())

	// Fold this window's mean into the damped baseline.
	dt := now.Sub(r.lastAt).Seconds()
	if !r.ewmaInit || dt <= 0 {
		dt = 1
	}

	r.ewmaUs = ewmaStep(r.ewmaUs, mean, dt, r.ewmaInit)
	r.ewmaInit = true
	r.lastAt = now
	out.EwmaUs = r.ewmaUs

	return out
}
