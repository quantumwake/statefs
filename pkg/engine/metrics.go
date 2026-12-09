package engine

import (
	"github.com/quantumwake/statefs/pkg/engine/metrics"
)

// startMetrics constructs the metrics accumulator (wired to residentSnapshot)
// and starts its EWMA sampler.
func (e *Engine) startMetrics() {
	e.metrics = metrics.New(e.residentSnapshot)
}

// stopMetrics stops the EWMA sampler goroutine and waits for it to exit.
// No-op when metrics never started; the metrics state itself stays readable.
func (e *Engine) stopMetrics() {
	e.metrics.Stop()
}

// residentSnapshot sums resident unsealed-tail bytes + segment counts across all
// namespaces (for the memory EWMA and the live gauges). Evicted segments report 0
// bytes, so this reflects actual resident memory.
func (e *Engine) residentSnapshot() (residentBytes, pending, active int64) {
	e.segments.Range(func(_, v any) bool {
		view := v.(*nsHandle).view.Load()
		if view == nil {
			return true
		}

		for _, s := range view.pending {
			residentBytes += s.bytes()
			pending++
		}

		if view.active != nil {
			residentBytes += view.active.bytes()
			active++
		}

		return true
	})

	return residentBytes, pending, active
}

// Metrics returns a snapshot of WAL/engine observability signals (RFC §6.15).
// Returns the zero value when the WAL is disabled.
func (e *Engine) Metrics() metrics.Snapshot {
	if e.metrics == nil {
		return metrics.Snapshot{}
	}

	return e.metrics.Snapshot()
}
