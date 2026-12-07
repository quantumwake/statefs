// Package stats is the per-component observability face. Each component of the
// system (a primary node, each replica, later the cluster) owns ONE Collector
// and exposes its snapshots over BOTH gRPC (statspb.Stats: Get / Watch stream)
// and HTTP (GET /stats, ?watch=1 for ndjson) — dashboards and operators pull
// from these endpoints instead of reaching into the component's internals.
//
// A snapshot draws from three real sources:
//   - the OS + Go runtime (pid, goroutines, heap, GC, process CPU)
//   - the engine's own WALMetrics (append counters, resident bytes, EWMA)
//   - the replication layer, via a host-supplied hook (term, marks, state)
//
// # Cost contract — diagnostics must never slow reads/writes
//
// Capture is PULL-based: nothing here runs on the engine's append/read path.
// The hot path only touches counters the engine maintains for itself
// (lock-free atomics in WALMetrics); this package samples them when a client
// asks. The costs live entirely on the sampling side, bounded by:
//   - SetEnabled(false): snapshots carry identity only, sample nothing
//   - interval floors on Watch/HTTP (50ms) so a client cannot spin the sampler
//
// Known sampling costs, and the optimization path if they ever matter at
// high pull rates: runtime.ReadMemStats briefly stops the world (rate-limit /
// cache it), ListNamespaces hits the manifest DB (cache with a short TTL),
// and the host's extra hook may read the engine (keep it O(1)).
package stats

import (
	"context"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/stats/statspb"
)

// Collector samples one component. Snapshot() is safe for concurrent use; the
// windowed rates (TPS, CPU%) are computed against the PREVIOUS snapshot, so a
// single poller (or the Watch stream) gets clean per-interval rates.
type Collector struct {
	component string
	role      string
	engine    *engine.Engine
	start     time.Time

	// extra lets the host fill role-specific fields (replication term, marks,
	// follower state) — the collector itself stays role-agnostic.
	extra func(*statspb.Snapshot)

	// enabled gates diagnostic capture: off means snapshots carry identity
	// only and NOTHING is sampled (no ReadMemStats, no manifest reads).
	enabled atomic.Bool

	// Window state for rate computation (previous sample).
	mu          sync.Mutex
	lastAt      time.Time
	lastAppends int64
	lastRows    int64
	lastCPU     time.Duration

	// Damped rate baselines (τ per recorder.go).
	ewmaAppendTps float64
	ewmaRowTps    float64
	ewmaInit      bool

	// Per-namespace window state: previous head, for per-ns ingestion rates.
	lastHeads map[string]int64

	// Namespace list cache (ListNamespaces is a manifest/SQLite query; at
	// high pull rates it would dominate sampling cost — 2s staleness is
	// fine for an observability endpoint).
	nsCache   []string
	nsCacheAt time.Time

	// Named seam recorders + value samplers, drained at each snapshot.
	recMu     sync.Mutex
	recorders map[string]*Recorder
	samplers  map[string]*Sampler
}

// NewCollector wires a collector to a component's engine. extra may be nil.
// Capture starts ENABLED; toggle with SetEnabled.
func NewCollector(component, role string, engine *engine.Engine, extra func(*statspb.Snapshot)) *Collector {
	c := &Collector{
		component: component,
		role:      role,
		engine:    engine,
		start:     time.Now(),
		extra:     extra,
		recorders: make(map[string]*Recorder),
		samplers:  make(map[string]*Sampler),
		lastHeads: make(map[string]int64),
	}
	c.enabled.Store(true)

	return c
}

// Recorder returns (creating on first use) the named seam recorder. The host
// records durations into it on its own path; snapshots carry the summarized
// window under this name in Snapshot.latencies.
func (c *Collector) Recorder(name string) *Recorder {
	c.recMu.Lock()
	defer c.recMu.Unlock()

	r, ok := c.recorders[name]
	if !ok {
		r = &Recorder{enabled: &c.enabled}
		c.recorders[name] = r
	}

	return r
}

// SetEnabled turns diagnostic capture on or off at runtime. Off is the
// zero-overhead mode: endpoints still answer (so "diagnostics are off" is
// itself observable), but nothing is sampled.
func (c *Collector) SetEnabled(on bool) { c.enabled.Store(on) }

// Enabled reports whether diagnostic capture is on.
func (c *Collector) Enabled() bool { return c.enabled.Load() }

// Sampler returns (creating on first use) the named value sampler; its
// window appears in Snapshot.distributions under this name.
func (c *Collector) Sampler(name string) *Sampler {
	c.recMu.Lock()
	defer c.recMu.Unlock()

	sm, ok := c.samplers[name]
	if !ok {
		sm = &Sampler{enabled: &c.enabled}
		c.samplers[name] = sm
	}

	return sm
}

// Snapshot samples everything NOW. Best-effort by design: a transient engine
// error drops the affected section rather than failing the whole snapshot —
// an observability endpoint should degrade, not error.
func (c *Collector) Snapshot(ctx context.Context) *statspb.Snapshot {
	now := time.Now()

	snap := &statspb.Snapshot{
		Component:   c.component,
		Role:        c.role,
		AtUnixNanos: now.UnixNano(),
	}

	// Capture disabled: identity only, sample nothing (the cheap path).
	if !c.enabled.Load() {
		return snap
	}

	snap.DiagnosticsEnabled = true
	snap.Process = c.processStats(now)
	snap.Engine = c.engineStats(ctx, now)
	snap.Replication = &statspb.ReplicationStats{}
	snap.Latencies = c.drainRecorders(now)
	snap.Distributions = c.drainSamplers(now)

	// Let the host fill role-specific replication fields.
	if c.extra != nil {
		c.extra(snap)
	}

	return snap
}

// drainSamplers summarizes every named value distribution for this snapshot.
func (c *Collector) drainSamplers(now time.Time) map[string]*statspb.Distribution {
	c.recMu.Lock()
	defer c.recMu.Unlock()

	if len(c.samplers) == 0 {
		return nil
	}

	out := make(map[string]*statspb.Distribution, len(c.samplers))
	for name, sm := range c.samplers {
		out[name] = sm.Drain(now)
	}

	return out
}

// drainRecorders summarizes every named seam's window for this snapshot.
func (c *Collector) drainRecorders(now time.Time) map[string]*statspb.LatencyStats {
	c.recMu.Lock()
	defer c.recMu.Unlock()

	if len(c.recorders) == 0 {
		return nil
	}

	out := make(map[string]*statspb.LatencyStats, len(c.recorders))
	for name, r := range c.recorders {
		out[name] = r.Drain(now)
	}

	return out
}

// processStats reads the OS + Go runtime: pid, goroutines, heap, GC, and
// process CPU% over the window since the previous snapshot.
func (c *Collector) processStats(now time.Time) *statspb.ProcessStats {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	p := &statspb.ProcessStats{
		Pid:            int32(os.Getpid()),
		UptimeMs:       now.Sub(c.start).Milliseconds(),
		Goroutines:     int32(runtime.NumGoroutine()),
		HeapAllocBytes: ms.HeapAlloc,
		HeapSysBytes:   ms.HeapSys,
		NumGc:          ms.NumGC,
		GcPauseTotalMs: float64(ms.PauseTotalNs) / 1e6,
		NumCpu:         int32(runtime.NumCPU()),
	}

	// Process CPU% = rusage delta over wall-clock delta (100 = one full core).
	cpu := processCPU()

	c.mu.Lock()
	if !c.lastAt.IsZero() {
		wall := now.Sub(c.lastAt)
		if wall > 0 {
			p.CpuPercent = 100 * float64(cpu-c.lastCPU) / float64(wall)
		}
	}

	c.lastCPU = cpu
	c.mu.Unlock()

	return p
}

// engineStats reads the engine's own WALMetrics and per-namespace positions,
// and computes windowed TPS against the previous snapshot's counters.
func (c *Collector) engineStats(ctx context.Context, now time.Time) *statspb.EngineStats {
	m := c.engine.Metrics()

	es := &statspb.EngineStats{
		AppendsTotal:    m.Appends,
		RowsTotal:       m.RowsAppended,
		SealsTotal:      m.Seals,
		SealFailures:    m.SealFailures,
		ResidentBytes:   m.ResidentBytes,
		PendingSegments: m.PendingSegments,
		ActiveSegments:  m.ActiveSegments,
		EngineCpu_1M:    m.CPU1m,
		EngineMem_1M:    m.Mem1m,
		Namespaces:      make(map[string]*statspb.NamespaceStats),
	}

	// Windowed rates (counter delta / wall delta since the previous snapshot)
	// plus their damped EWMA baselines.
	c.mu.Lock()
	wall := 0.0
	if !c.lastAt.IsZero() {
		wall = now.Sub(c.lastAt).Seconds()
		if wall > 0 {
			es.AppendTps = float64(m.Appends-c.lastAppends) / wall
			es.RowTps = float64(m.RowsAppended-c.lastRows) / wall

			c.ewmaAppendTps = ewmaStep(c.ewmaAppendTps, es.AppendTps, wall, c.ewmaInit)
			c.ewmaRowTps = ewmaStep(c.ewmaRowTps, es.RowTps, wall, c.ewmaInit)
			c.ewmaInit = true
		}
	}

	es.AppendTpsEwma = c.ewmaAppendTps
	es.RowTpsEwma = c.ewmaRowTps
	c.lastAt = now
	c.lastAppends = m.Appends
	c.lastRows = m.RowsAppended
	c.mu.Unlock()

	// Per-namespace positions: head (next row) + replication floor. The list
	// comes from the manifest, so a namespace with only unsealed rows may not
	// show until its first seal — acceptable for an observability endpoint.
	c.mu.Lock()
	names := c.nsCache
	stale := now.Sub(c.nsCacheAt) > 2*time.Second
	c.mu.Unlock()

	if stale {
		fresh, err := c.engine.ListNamespaces(ctx)
		if err != nil {
			return es
		}

		names = fresh
		c.mu.Lock()
		c.nsCache, c.nsCacheAt = fresh, now
		c.mu.Unlock()
	}

	for _, ns := range names {
		st := &statspb.NamespaceStats{}

		if head, err := c.engine.Head(ctx, ns); err == nil {
			st.Head = head
		}

		if floor, ok := c.engine.ReplicationFloor(ns); ok {
			st.Floor = floor
			st.FloorSet = true
		}

		// Per-namespace ingestion rate: head delta over the same window.
		c.mu.Lock()
		if prev, ok := c.lastHeads[ns]; ok && wall > 0 {
			st.RowTps = float64(st.Head-prev) / wall
		}

		c.lastHeads[ns] = st.Head
		c.mu.Unlock()

		es.Namespaces[ns] = st
	}

	return es
}

// processCPU returns cumulative user+system CPU time for this process,
// straight from the kernel (getrusage).
func processCPU() time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}

	user := time.Duration(ru.Utime.Sec)*time.Second + time.Duration(ru.Utime.Usec)*time.Microsecond
	sys := time.Duration(ru.Stime.Sec)*time.Second + time.Duration(ru.Stime.Usec)*time.Microsecond

	return user + sys
}
