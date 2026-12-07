// Package telemetry is the directory's metric-history ADAPTER seam: the
// sampler EMITS samples through the Sink port and where they land is the
// sink's concern. The in-memory sink is the v1 adapter (history survives
// console refreshes; it dies with the pod); a Prometheus remote-write or an
// EXTERNAL statefs deployment plug in behind the same port.
//
// Telemetry deliberately never writes into the cluster this directory
// manages — the control plane would become a client of the data plane it
// referees (circular dependency; user decision 2026-08-09, see P13).
//
// Multi-directory note: every directory replica runs its own sampler over
// the SAME shared store, and sample times are bucket-aligned to the
// interval — so whichever replica answers a history read, the series line
// up (values may differ by the read skew inside one bucket, never by
// bucket placement).
package telemetry

import (
	"sort"
	"sync"
	"time"
)

// Metric names the sampler emits (one Series per member under each).
const (
	MetricLagRows        = "lag_rows"           // rows behind the group's most-advanced member
	MetricHeartbeatDelay = "heartbeat_delay_ms" // directory receive time − member send time
	MetricIngestRate     = "ingest_rows_s"      // written_total delta over the gap between the two heartbeats that carried it (finding 4), never the sampler's tick gap

	// the read rate (reads per second, per member):
	// the read-rate mirror of MetricIngestRate above, derived from
	// node.ReadMeter's own counters the same way and on the same tick —
	// ReadRequestsTotal/ReadRowsTotal delta over the gap between the two
	// heartbeats that carried them, never the sampler's own tick clock. A
	// read_requests_total/read_rows_total drop (a member restart) reads as
	// zero via risen, exactly as ingest_rows_s's own restart clamp.
	MetricReadRequestRate = "read_requests_s" // successful client reads per second
	MetricReadRowsRate    = "read_rows_s"     // rows those reads returned, per second

	// RFC-0020: four ratios derived from each member's last-reported
	// resources block, on the same tick as the three metrics above.
	MetricCPUPercent      = "cpu_percent"       // process CPU, percent of one core
	MetricMemoryUsedRatio = "memory_used_ratio" // cgroup used / cgroup limit, 0..1
	MetricDiskUsedRatio   = "disk_used_ratio"   // (total - free) / total, 0..1
	MetricIOBytesRate     = "io_bytes_s"        // (read + write) delta over the sample gap

	// RFC-0020 amendment (2026-09-14): eight more, same resources block,
	// same tick -- "why is it slow" (pressure, throttling, steal,
	// network, GC) plus disk in-flight busyness. Every delta below divides
	// by the MEMBER's own SampledAt gap, never the directory's own
	// tick-to-tick clock, which runs on a separate ~2s timer from the
	// collector's and the heartbeat's and would otherwise see the same
	// block twice (a zero gap) or a block two ticks newer counted as one
	// (finding 4).
	MetricCPUThrottledRatio  = "cpu_throttled_ratio"  // Δnr_throttled / Δnr_periods (cpu.stat), 0..1 -- never from throttled time over wall time, which sums across every CPU and can exceed one period (finding 1)
	MetricCPUStealPercent    = "cpu_steal_percent"    // reported as-is (already a percent; HOST-WIDE)
	MetricPressureCPUSome    = "pressure_cpu_some"    // Δcpu_some_total_us / Δwall_us (cpu.pressure), 0..1 -- derived from the cumulative total, never from the kernel's smoothed avg10 (finding 5)
	MetricPressureMemorySome = "pressure_memory_some" // Δmemory_some_total_us / Δwall_us (memory.pressure), 0..1
	MetricPressureIOSome     = "pressure_io_some"     // Δio_some_total_us / Δwall_us (io.pressure), 0..1
	MetricNetworkBytesRate   = "network_bytes_s"      // (rx + tx) delta over the sample gap
	MetricDiskIOBusyRatio    = "disk_io_busy_ratio"   // io_time_ms delta / wall ms, 0..1 -- HOST-WIDE (the data directory's device, not this member's share of it)
	MetricGCPauseP99         = "gc_pause_p99_ms"      // /gc/pauses:seconds p99, ns -> ms, reported as-is -- absent (no series) when the member's block carries no GC fields (finding 9)

	// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
	// retransmits, connections -- "what about the network recv/tx queues?"
	// (user direction, 2026-09-14). Scope "pod" for all eight (the console's
	// history endpoint labels them; see cluster/pkg/api's
	// telemetryMetricScopes), except MetricSoftnetDroppedRate, which is
	// "host" -- softnet_stat has no notion of network namespace.
	MetricTCPRetransmitRatio     = "tcp_retransmit_ratio"    // Δretrans_segs / Δout_segs (snmp Tcp), 0..1 -- nothing emitted when Δout_segs is 0
	MetricTCPListenOverflowsRate = "tcp_listen_overflows_s"  // Δ(ListenOverflows + ListenDrops) / s (netstat TcpExt) -- the accept queue was full
	MetricNetworkDropsRate       = "network_drops_s"         // Δ(rx_dropped + tx_dropped) / s (proc/net/dev)
	MetricTCPSendQueueBytes      = "tcp_send_queue_bytes"    // gauge: this process's own sockets' tx_queue, summed (proc/net/tcp[6])
	MetricTCPReceiveQueueBytes   = "tcp_receive_queue_bytes" // gauge: this process's own sockets' rx_queue, summed, LISTEN excluded (proc/net/tcp[6])
	MetricTCPEstablished         = "tcp_established"         // gauge: CurrEstab (snmp Tcp) -- the whole network namespace, not just this process
	MetricTCPCloseWait           = "tcp_close_wait"          // gauge: this process's own CLOSE_WAIT socket count (proc/net/tcp[6]) -- the leak signal; added 2026-09-14
	MetricSoftnetDroppedRate     = "softnet_dropped_s"       // Δsoftnet dropped / s (softnet_stat) -- HOST-WIDE
)

// Sample is one observation of one member's metric.
type Sample struct {
	// At is the observation time, bucket-aligned by the sampler.
	At time.Time

	// Group is the replication group (node_id) the member belongs to.
	Group string

	// Instance is the member's FULL instance id -- the series identity, and
	// the only member identity that is unique cluster-wide. An instance id
	// is "<k8s namespace>.<pod name>", so the same release deployed into two
	// namespaces registers two groups whose members share a pod name: keying
	// on the display short id ("group-b-0") merged their histories into one
	// series and cross-contaminated their counter deltas. The console
	// derives the display name from this id; the wire carries the id.
	Instance string

	// Metric is one of the Metric* names.
	Metric string

	// Value is the observation.
	Value float64
}

// Sink is the telemetry adapter port — Emit must be cheap and non-blocking
// (it runs on the sampler loop).
type Sink interface {
	Emit(samples []Sample)
}

// Point is one charted observation.
type Point struct {
	At    time.Time `json:"t"`
	Value float64   `json:"v"`
}

// Series is one member's history for one metric. ID is the member's FULL
// instance id ("<k8s namespace>.<pod name>"), never its display short id:
// short ids collide across groups, and a console that wants "group-b-0" in
// a legend derives it from this id rather than being handed an ambiguous
// one (see Sample.Instance).
type Series struct {
	ID     string  `json:"id"`
	Group  string  `json:"group"`
	Points []Point `json:"points"`
}

// MemorySink keeps a bounded per-member ring of samples per metric — the
// v1 in-memory adapter, also the history Reader the console charts from.
type MemorySink struct {
	// Retain caps the points kept per (metric, instance) series; oldest fall
	// off first. 0 ⇒ 1800 (an hour at the 2s sample interval).
	Retain int

	// IntervalSeconds is the sampler's bucket size (0 ⇒ 2) — thinning
	// anchors its stride to absolute bucket time with it.
	IntervalSeconds int64

	mu     sync.RWMutex
	series map[string]map[string]*memSeries // metric → FULL instance id → ring
}

type memSeries struct {
	group  string
	points []Point
}

// NewMemorySink builds an empty in-memory sink.
//
//	retain -- points kept per series (0 ⇒ 1800)
func NewMemorySink(retain int) *MemorySink {
	return &MemorySink{Retain: retain, series: map[string]map[string]*memSeries{}}
}

// Emit appends the samples to their rings, evicting the oldest past Retain.
func (m *MemorySink) Emit(samples []Sample) {
	retain := m.Retain
	if retain <= 0 {
		retain = 1800
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range samples {
		byInstance := m.series[s.Metric]
		if byInstance == nil {
			byInstance = map[string]*memSeries{}
			m.series[s.Metric] = byInstance
		}

		ms := byInstance[s.Instance]
		if ms == nil {
			ms = &memSeries{}
			byInstance[s.Instance] = ms
		}

		ms.group = s.Group
		ms.points = append(ms.points, Point{At: s.At, Value: s.Value})
		if len(ms.points) > retain {
			ms.points = ms.points[len(ms.points)-retain:]
		}
	}
}

// Window returns every member's series for a metric since the given time,
// thinned to at most maxPoints per series, sorted by instance id — the
// stable order chart palettes assign colors by.
//
// Thinning is anchored to ABSOLUTE bucket time, never to the window: a
// bucket is kept iff it lies on the stride grid, so the same timestamps
// survive on every poll (a sliding window must not rewrite history) and
// on every directory replica (the buckets themselves are aligned).
//
//	metric    -- one of the Metric* names
//	since     -- oldest observation to include
//	maxPoints -- per-series cap (0 ⇒ no thinning)
func (m *MemorySink) Window(metric string, since time.Time, maxPoints int) []Series {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]Series, 0, len(m.series[metric]))
	for instance, ms := range m.series[metric] {
		// The ring is append-ordered; find the window's start.
		start := sort.Search(len(ms.points), func(i int) bool { return !ms.points[i].At.Before(since) })
		pts := ms.points[start:]
		out = append(out, Series{ID: instance, Group: ms.group, Points: m.thin(pts, maxPoints)})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// thin keeps the buckets on a time-anchored stride grid (every kth
// interval of absolute time), capping the count at max. Returns copies —
// never aliases the ring.
func (m *MemorySink) thin(pts []Point, max int) []Point {
	if max <= 0 || len(pts) <= max {
		// Never nil: an empty window must serialize as [] — a null points
		// array crashes chart clients ("points is not iterable").
		return append([]Point{}, pts...)
	}

	interval := m.IntervalSeconds
	if interval <= 0 {
		interval = 2
	}

	k := int64((len(pts) + max - 1) / max) // stride, in buckets
	out := make([]Point, 0, max)
	for _, p := range pts {
		if (p.At.Unix()/interval)%k == 0 {
			out = append(out, p)
		}
	}
	return out
}
