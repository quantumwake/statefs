// Package metrics is the engine's self-contained observability accumulator:
// atomic counters, a fixed-bucket fsync latency histogram, and Unix
// load-average-style EWMA gauges for CPU and resident memory, plus the
// background sampler that drives the gauges. It is decoupled from the engine
// by a single residentFn callback (New's argument) that snapshots the live
// unsealed-tail gauges — everything else here is pure and standalone.
package metrics

import (
	"math"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// SampleInterval is how often the background sampler updates the EWMA
// utilization gauges.
const SampleInterval = 10 * time.Second

// Snapshot is a point-in-time copy of WAL/engine observability signals
// (RFC §6.15). All fields are plain values, safe to read after Snapshot returns.
type Snapshot struct {
	// EWMA utilization, Unix load-average style (exponentially damped, NOT a flat
	// window mean), at 1m/5m/15m time constants. CPU is a fraction of one core
	// (process-wide; >1 on multiple cores). Mem is resident unsealed-tail bytes.
	CPU1m, CPU5m, CPU15m float64
	Mem1m, Mem5m, Mem15m float64

	// Instantaneous gauges.
	ResidentBytes   int64 // Σ resident pending+active memtable bytes across namespaces
	PendingSegments int64 // Σ frozen SEALING segments
	ActiveSegments  int64

	// Cumulative counters.
	Appends       int64
	RowsAppended  int64
	Seals         int64
	SealFailures  int64
	PressureSeals int64 // small segments sealed early to free the write budget
	Evictions     int64
	RecoveredRows int64
	RecoveryNanos int64
	// MixedColumns counts the columns a seal stored as a JSON column because
	// the segment held values of different kinds in them (pkg/parquet
	// columns.go). No value changed; the count says a column's type did.
	MixedColumns int64

	// Durability-step latency (the WAL Sync under WALSync="always"/"interval", or the
	// buffer Flush under "off"), approximate quantiles from a fixed-bucket histogram (ns).
	FsyncCount int64
	FsyncP50   int64
	FsyncP99   int64
}

// ewma3 holds three exponentially-weighted moving averages with 1m/5m/15m time
// constants (the kernel's load-average model): avg += (sample-avg)·(1-e^(-Δ/τ)).
type ewma3 struct {
	v1, v5, v15 float64
	started     bool
}

// update folds one sample into the three averages; dtSec is the elapsed time
// since the previous sample. The first sample seeds all three (no warm-up from
// zero). Caller synchronizes (State.mu).
func (e *ewma3) update(sample, dtSec float64) {
	if !e.started {
		e.v1, e.v5, e.v15 = sample, sample, sample
		e.started = true
		return
	}

	e.v1 += (sample - e.v1) * (1 - math.Exp(-dtSec/60))
	e.v5 += (sample - e.v5) * (1 - math.Exp(-dtSec/300))
	e.v15 += (sample - e.v15) * (1 - math.Exp(-dtSec/900))
}

// latencyHist is a fixed log2-bucket histogram of nanosecond latencies, used for
// approximate fsync p50/p99 without a streaming-quantile dependency. Bucket 0
// holds only 0ns; bucket i≥1 (= bits64Len(ns)) covers [2^(i-1), 2^i) ns and
// quantile() reports its upper bound 2^i.
type latencyHist struct {
	buckets [48]int64
	count   int64
}

// observe records one latency sample (ns) into its log2 bucket. Caller
// synchronizes (State.mu).
func (h *latencyHist) observe(ns int64) {
	b := 0
	if ns > 0 {
		b = bits64Len(uint64(ns))
		if b >= len(h.buckets) {
			b = len(h.buckets) - 1
		}
	}

	h.buckets[b]++
	h.count++
}

// quantile returns the upper bound (ns) of the bucket containing the q-th
// percentile (q in [0,1]).
func (h *latencyHist) quantile(q float64) int64 {
	if h.count == 0 {
		return 0
	}

	target := int64(math.Ceil(q * float64(h.count)))
	if target < 1 {
		target = 1
	}

	var cum int64
	for i, c := range h.buckets {
		cum += c
		if cum >= target {
			if i == 0 {
				return 1
			}

			return int64(1) << uint(i) // bucket upper bound
		}
	}

	return int64(1) << uint(len(h.buckets)-1)
}

// bits64Len returns the bit length of v (number of significant bits; 0 for 0)
// — a dependency-free math/bits.Len64.
func bits64Len(v uint64) int {
	n := 0
	for v > 0 {
		v >>= 1
		n++
	}

	return n
}

// State accumulates engine metrics and owns the EWMA sampler goroutine. The
// exported atomic counters are incremented directly by the engine's write/seal
// paths; the histogram and EWMAs are guarded by mu (touched on fsync and on the
// sampler tick).
type State struct {
	Appends       atomic.Int64
	Rows          atomic.Int64
	Seals         atomic.Int64
	SealFails     atomic.Int64
	PressureSeals atomic.Int64
	Evictions     atomic.Int64
	RecoveredRows atomic.Int64
	RecoveryNanos atomic.Int64
	MixedColumns  atomic.Int64

	mu        sync.Mutex
	fsync     latencyHist
	cpu       ewma3
	mem       ewma3
	lastCPUns int64
	lastWall  int64

	// residentFn snapshots the live unsealed-tail gauges (wired to the engine);
	// indirected so State is testable standalone.
	residentFn func() (residentBytes, pending, active int64)

	stop chan struct{}
	done chan struct{}
}

// New constructs a metrics State wired to residentFn and launches the EWMA
// sampler goroutine. Call Stop to halt it.
func New(residentFn func() (residentBytes, pending, active int64)) *State {
	m := &State{
		residentFn: residentFn,
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
		lastWall:   time.Now().UnixNano(),
		lastCPUns:  processCPUNanos(),
	}

	go func() {
		defer close(m.done)
		t := time.NewTicker(SampleInterval)
		defer t.Stop()
		for {
			select {
			case <-m.stop:
				return
			case <-t.C:
				m.sample(time.Now().UnixNano(), processCPUNanos())
			}
		}
	}()

	return m
}

// Stop halts the EWMA sampler goroutine and waits for it to exit. Idempotent;
// the State itself stays readable after Stop.
func (m *State) Stop() {
	if m == nil || m.stop == nil {
		return
	}

	close(m.stop)
	<-m.done
	m.stop = nil
}

// ObserveFsync records one durability-step latency sample (the WAL Sync or
// Flush on the append path) into the fsync histogram.
func (m *State) ObserveFsync(d time.Duration) {
	m.mu.Lock()
	m.fsync.observe(int64(d))
	m.mu.Unlock()
}

// sample updates the EWMA gauges from the current CPU + resident-memory readings.
func (m *State) sample(nowWall, nowCPU int64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	dt := float64(nowWall-m.lastWall) / float64(time.Second)
	if dt <= 0 {
		dt = SampleInterval.Seconds()
	}

	cpuFrac := float64(nowCPU-m.lastCPUns) / float64(nowWall-m.lastWall)
	if cpuFrac < 0 {
		cpuFrac = 0
	}

	m.lastWall, m.lastCPUns = nowWall, nowCPU
	m.cpu.update(cpuFrac, dt)

	var residentBytes int64
	if m.residentFn != nil {
		residentBytes, _, _ = m.residentFn()
	}

	m.mem.update(float64(residentBytes), dt)
}

// Snapshot assembles a point-in-time copy: the histogram/EWMA fields under mu,
// the counters via atomics (so the snapshot is not a single atomic cut across
// all fields — fine for observability).
func (m *State) Snapshot() Snapshot {
	m.mu.Lock()
	mp := Snapshot{
		CPU1m: m.cpu.v1, CPU5m: m.cpu.v5, CPU15m: m.cpu.v15,
		Mem1m: m.mem.v1, Mem5m: m.mem.v5, Mem15m: m.mem.v15,
		FsyncCount: m.fsync.count,
		FsyncP50:   m.fsync.quantile(0.50),
		FsyncP99:   m.fsync.quantile(0.99),
	}
	m.mu.Unlock()

	mp.Appends = m.Appends.Load()
	mp.RowsAppended = m.Rows.Load()
	mp.Seals = m.Seals.Load()
	mp.SealFailures = m.SealFails.Load()
	mp.PressureSeals = m.PressureSeals.Load()
	mp.Evictions = m.Evictions.Load()
	mp.RecoveredRows = m.RecoveredRows.Load()
	mp.MixedColumns = m.MixedColumns.Load()
	mp.RecoveryNanos = m.RecoveryNanos.Load()

	if m.residentFn != nil {
		mp.ResidentBytes, mp.PendingSegments, mp.ActiveSegments = m.residentFn()
	}

	return mp
}

// processCPUNanos returns cumulative process CPU time (user+sys) in nanoseconds.
func processCPUNanos() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}

	u := time.Duration(ru.Utime.Sec)*time.Second + time.Duration(ru.Utime.Usec)*time.Microsecond
	s := time.Duration(ru.Stime.Sec)*time.Second + time.Duration(ru.Stime.Usec)*time.Microsecond

	return int64(u + s)
}
