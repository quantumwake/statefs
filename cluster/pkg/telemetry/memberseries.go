package telemetry

import (
	"time"

	"github.com/quantumwake/statefs/pkg/resources"
)

// counter names every cumulative member reading the sampler differences.
// They live in ONE array on resourceRates rather than as named fields so
// that one helper -- resourceSeries.delta -- owns the whole delta rule for
// every series: the first-tick skip, the restart clamp, the "this member
// did not report this counter last time" skip, and the ΔSampledAt rule
// (RFC-0020 amendment §14, finding 4). The build this replaced hand-copied
// that block five times (written, io bytes, throttled, network, disk io
// ms) and the copies had already drifted apart.
type counter int

const (
	counterIOBytes             counter = iota // proc/self/io read + write
	counterCPUPeriods                         // cpu.stat nr_periods
	counterCPUThrottledPeriods                // cpu.stat nr_throttled
	counterNetworkBytes                       // proc/net/dev rx + tx
	counterDiskIOTimeMs                       // diskstats field 10
	counterPressureCPUSomeUs                  // cpu.pressure some total_us
	counterPressureMemorySomeUs
	counterPressureIOSomeUs

	// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
	// retransmits, connections.
	counterTcpOutSegs         // snmp Tcp OutSegs
	counterTcpRetransSegs     // snmp Tcp RetransSegs
	counterTcpListenOverflows // netstat TcpExt ListenOverflows + ListenDrops, summed
	counterNetworkDropped     // proc/net/dev rx_dropped + tx_dropped, summed
	counterSoftnetDropped     // softnet_stat dropped, HOST-WIDE
	counterCount
)

// resourceRates is one member's previous resources block, reduced to the
// cumulative counters the sampler differences and the block's OWN
// SampledAt -- the timestamp every delta divides by (finding 4). The
// collector, the heartbeat loop and the sampler each tick on their own ~2s
// clock, so the DIRECTORY's tick-to-tick gap does not measure how much time
// the member's counters actually advanced: the same block can be seen twice
// in a row (a zero-width gap that must emit nothing, not a rate of zero
// smeared over 2s) and then once two ticks newer (a ~4s gap that must not
// be counted as 2s). present distinguishes "this member reported 0" from
// "this member reported nothing", so a source that blinks absent for one
// tick costs a skipped point rather than a fabricated spike from zero.
type resourceRates struct {
	sampledAt time.Time
	values    [counterCount]int64
	present   [counterCount]bool

	// tcpQueuesSampledAt is the member's last-EMITTED
	// Resources.TcpQueuesSampledAt (2026-09-14): the
	// own-socket pass behind tcp_send_queue_bytes, tcp_receive_queue_bytes
	// and tcp_close_wait runs on its own cadence, slower than this
	// sampler's tick, and every tick in between carries the SAME cached
	// reading forward under a fresher block SampledAt. Tracking this
	// separately from sampledAt above -- which the sampler's DELTA series
	// key their own gap on -- lets sampleTCPQueueGauges gate on whether
	// the PASS actually moved, not on whether the tick did.
	tcpQueuesSampledAt time.Time
}

// resourceSeries is one member's slot on one sampler tick: the identity
// every Sample it emits shares (the bucket time, the group, the member's
// FULL instance id), the previous reading's counters, the next reading
// being accumulated for the following tick, and the member's own elapsed
// time since that previous reading.
type resourceSeries struct {
	at       time.Time
	group    string
	instance string

	prev    resourceRates
	next    resourceRates
	gap     float64 // seconds between this block's SampledAt and prev's
	haveGap bool
}

// newResourceSeries opens one member's slot for this tick, resolving the
// member's own SampledAt gap once so every delta below shares it.
func newResourceSeries(at time.Time, group, instance string, sampledAt time.Time, prev resourceRates, havePrev bool) *resourceSeries {
	gap, haveGap := gapSeconds(sampledAt, prev.sampledAt, havePrev)
	return &resourceSeries{
		at:       at,
		group:    group,
		instance: instance,
		prev:     prev,
		// tcpQueuesSampledAt carries the previous value forward by
		// default: a tick whose block never reaches sampleTCPQueueGauges
		// (e.g. the whole source absent) must not lose the member's
		// last-known pass time.
		next:    resourceRates{sampledAt: sampledAt, tcpQueuesSampledAt: prev.tcpQueuesSampledAt},
		gap:     gap,
		haveGap: haveGap,
	}
}

// emit appends one sample for this member.
func (t *resourceSeries) emit(samples []Sample, metric string, value float64) []Sample {
	return append(samples, Sample{At: t.at, Group: t.group, Instance: t.instance, Metric: metric, Value: value})
}

// delta records current as this counter's baseline for the NEXT tick and
// answers its rise since the previous reading, clamped at zero so a
// restarted counter charts zero rather than a negative spike (S12). ok is
// false -- the caller emits NOTHING at all, never a rate of zero -- when
// this member has no previous reading of this counter, or when its own
// SampledAt has not advanced past that reading (finding 4).
func (t *resourceSeries) delta(c counter, current int64) (int64, bool) {
	previous, hadPrevious := t.prev.values[c], t.prev.present[c]
	t.next.values[c], t.next.present[c] = current, true
	if !t.haveGap || !hadPrevious {
		return 0, false
	}

	return risen(previous, current), true
}

// perSecond is delta expressed over the member's own gap, in seconds.
func (t *resourceSeries) perSecond(c counter, current int64) (float64, bool) {
	rise, ok := t.delta(c, current)
	if !ok {
		return 0, false
	}

	return float64(rise) / t.gap, true
}

// busyRatio is delta expressed as the share of the member's own gap the
// counter's unit measures, clamped to [0, 1]: unitsPerSecond converts the
// gap into the counter's own unit (1000 for milliseconds, 1e6 for the PSI
// files' microseconds).
func (t *resourceSeries) busyRatio(c counter, current int64, unitsPerSecond float64) (float64, bool) {
	rise, ok := t.delta(c, current)
	if !ok {
		return 0, false
	}

	return clamp01(float64(rise) / (t.gap * unitsPerSecond)), true
}

// sample emits every RFC-0020 series this member's block supports, and
// answers the counters to hold as the next tick's baseline.
func (t *resourceSeries) sample(samples []Sample, res *resources.Resources) ([]Sample, resourceRates) {
	samples = t.sampleBlockRatios(samples, res)
	samples = t.sampleCounters(samples, res)
	samples = t.samplePressure(samples, res)
	samples = t.sampleDirect(samples, res)
	samples = t.sampleNetworkAmendment(samples, res)
	return samples, t.next
}

// sampleBlockRatios emits the three series read straight off the block with
// no previous reading needed -- §6.2's cpu percent and the memory and disk
// fullness ratios.
func (t *resourceSeries) sampleBlockRatios(samples []Sample, res *resources.Resources) []Sample {
	samples = t.emit(samples, MetricCPUPercent, res.CPUPercentCore)

	if res.MemoryLimitBytes != nil && res.MemoryUsedBytes != nil && *res.MemoryLimitBytes > 0 {
		samples = t.emit(samples, MetricMemoryUsedRatio, float64(*res.MemoryUsedBytes)/float64(*res.MemoryLimitBytes))
	}

	if res.DiskTotalBytes > 0 {
		samples = t.emit(samples, MetricDiskUsedRatio, float64(res.DiskTotalBytes-res.DiskFreeBytes)/float64(res.DiskTotalBytes))
	}

	return samples
}

// sampleCounters emits every series derived from a rise in the member's own
// cumulative counters: input/output bytes, network bytes, the data
// directory device's busy share, and the CPU throttled ratio.
func (t *resourceSeries) sampleCounters(samples []Sample, res *resources.Resources) []Sample {
	if res.ReadBytes != nil && res.WriteBytes != nil {
		if rate, ok := t.perSecond(counterIOBytes, *res.ReadBytes+*res.WriteBytes); ok {
			samples = t.emit(samples, MetricIOBytesRate, rate)
		}
	}

	if res.NetworkRxBytes != nil && res.NetworkTxBytes != nil {
		if rate, ok := t.perSecond(counterNetworkBytes, *res.NetworkRxBytes+*res.NetworkTxBytes); ok {
			samples = t.emit(samples, MetricNetworkBytesRate, rate)
		}
	}

	if res.DiskIOTimeMs != nil {
		if ratio, ok := t.busyRatio(counterDiskIOTimeMs, *res.DiskIOTimeMs, millisecondsPerSecond); ok {
			samples = t.emit(samples, MetricDiskIOBusyRatio, ratio)
		}
	}

	return t.sampleThrottledRatio(samples, res)
}

// sampleThrottledRatio emits cpu_throttled_ratio: enforcement periods the
// cgroup was throttled in over enforcement periods elapsed (finding 1),
// never throttled TIME over wall time -- throttled_usec sums across every
// CPU a multi-core member has, so it routinely exceeds the wall-clock gap
// and pins the ratio at its 1.0 clamp instead of reading the true share.
//
// A gap in which NO enforcement period elapsed charts a measured zero
// rather than dividing: nr_periods stays at 0 for the whole life of a
// cgroup with no cpu.max quota, and "the kernel never took this container
// off the run queue" is exactly what that member's throttling reading is.
func (t *resourceSeries) sampleThrottledRatio(samples []Sample, res *resources.Resources) []Sample {
	if res.CPUPeriods == nil || res.CPUThrottledPeriods == nil {
		return samples
	}

	elapsed, haveElapsed := t.delta(counterCPUPeriods, *res.CPUPeriods)
	throttled, haveThrottled := t.delta(counterCPUThrottledPeriods, *res.CPUThrottledPeriods)
	if !haveElapsed || !haveThrottled {
		return samples
	}

	var ratio float64
	if elapsed > 0 {
		ratio = clamp01(float64(throttled) / float64(elapsed))
	}

	return t.emit(samples, MetricCPUThrottledRatio, ratio)
}

// samplePressure emits pressure_cpu_some / pressure_memory_some /
// pressure_io_some from the pressure object's cumulative *_total_us
// counters (finding 5), never from the block's avg10 values: avg10 is the
// KERNEL's own smoothed average over the last ten seconds, not a value two
// readings can be differenced into a rate on the sampler's own tick. Each
// is Δtotal_us / Δwall_us over the member's own SampledAt gap, in [0, 1].
func (t *resourceSeries) samplePressure(samples []Sample, res *resources.Resources) []Sample {
	if res.Pressure == nil {
		return samples
	}

	for _, series := range []struct {
		metric  string
		counter counter
		totalUs int64
	}{
		{MetricPressureCPUSome, counterPressureCPUSomeUs, res.Pressure.CPUSomeTotalUs},
		{MetricPressureMemorySome, counterPressureMemorySomeUs, res.Pressure.MemorySomeTotalUs},
		{MetricPressureIOSome, counterPressureIOSomeUs, res.Pressure.IOSomeTotalUs},
	} {
		ratio, ok := t.busyRatio(series.counter, series.totalUs, microsecondsPerSecond)
		if !ok {
			continue
		}

		samples = t.emit(samples, series.metric, ratio)
	}

	return samples
}

// sampleDirect emits the two amendment series that need no previous
// reading: steal, which the member derives over its own gap (Q16) and the
// sampler passes through, and the GC pause p99, which is a lifetime figure
// the member reports outright. Both are pointers, so a member on an older
// build that carries neither key charts no series rather than a false zero
// (finding 9).
func (t *resourceSeries) sampleDirect(samples []Sample, res *resources.Resources) []Sample {
	if res.CPUStealPercent != nil {
		samples = t.emit(samples, MetricCPUStealPercent, *res.CPUStealPercent)
	}

	if res.GCPauseP99Ns != nil {
		samples = t.emit(samples, MetricGCPauseP99, float64(*res.GCPauseP99Ns)/nanosecondsPerMillisecond)
	}

	return samples
}

// sampleNetworkAmendment emits the RFC-0020 §15 amendment's eight
// network/TCP series (2026-09-14) -- "what about the network recv/tx
// queues?" (user direction, 2026-09-14). tcp_retransmit_ratio,
// tcp_listen_overflows_s and network_drops_s are delta-based, the same
// rule as every other counter in this file; tcp_established is a gauge
// emitted straight off the block whenever it carries one -- no previous
// reading needed, since sampleResources' own staleness gate already keeps
// a stale block from being charted at all. tcp_send_queue_bytes,
// tcp_receive_queue_bytes and tcp_close_wait are gauges too, but gated on
// TcpQueuesSampledAt moving (2026-09-14; see
// sampleTCPQueueGauges) since their own-socket pass runs on a slower
// cadence than this sampler's tick. Scope varies (history response
// "scopes" map, `cluster/pkg/api/telemetryhistory.go`): softnet_dropped_s
// is HOST-WIDE; tcp_send_queue_bytes, tcp_receive_queue_bytes and
// tcp_close_wait are "process" -- the own-socket join's sum over THIS
// process's sockets, narrower than the pod's network namespace
// (2026-09-14); every other series here is "pod".
func (t *resourceSeries) sampleNetworkAmendment(samples []Sample, res *resources.Resources) []Sample {
	samples = t.sampleTCPRetransmitRatio(samples, res)
	samples = t.sampleTCPListenOverflowsRate(samples, res)
	samples = t.sampleNetworkDropsRate(samples, res)
	samples = t.sampleTCPQueueGauges(samples, res)
	samples = t.sampleTCPConnectionGauges(samples, res)
	samples = t.sampleSoftnetDroppedRate(samples, res)
	return samples
}

// sampleTCPRetransmitRatio emits tcp_retransmit_ratio: Δretrans_segs /
// Δout_segs (/proc/net/snmp's Tcp section), clamped to [0, 1]. Nothing at
// all -- never a ratio of zero -- when Δout_segs is zero: a member sending
// no traffic in the gap has no denominator, not a perfect
// retransmit-free reading.
func (t *resourceSeries) sampleTCPRetransmitRatio(samples []Sample, res *resources.Resources) []Sample {
	if res.TcpOutSegs == nil || res.TcpRetransSegs == nil {
		return samples
	}

	outDelta, haveOut := t.delta(counterTcpOutSegs, *res.TcpOutSegs)
	retransDelta, haveRetrans := t.delta(counterTcpRetransSegs, *res.TcpRetransSegs)
	if !haveOut || !haveRetrans || outDelta == 0 {
		return samples
	}

	return t.emit(samples, MetricTCPRetransmitRatio, clamp01(float64(retransDelta)/float64(outDelta)))
}

// sampleTCPListenOverflowsRate emits tcp_listen_overflows_s: Δ
// ListenDrops per second (/proc/net/netstat's TcpExt section), falling
// back to Δ ListenOverflows only when ListenDrops is absent. Reviewer
// finding (2026-09-14, verified on a 6.12 kernel): the two counters do
// NOT name independent events -- the kernel bumps ListenDrops every time
// it bumps ListenOverflows, so ListenDrops is a SUPERSET (it also counts
// SYN drops with no matching overflow). Summing both, as this used to,
// double-counted every overflow. ListenDrops alone is what a kernel new
// enough to report either counter provides; ListenOverflows is read only
// when an older kernel's TcpExt header omits ListenDrops (I-8) -- still
// undercounting relative to ListenDrops, but the only signal available.
func (t *resourceSeries) sampleTCPListenOverflowsRate(samples []Sample, res *resources.Resources) []Sample {
	total, ok := firstPresent(res.TcpListenDrops, res.TcpListenOverflows)
	if !ok {
		return samples
	}

	rate, ok := t.perSecond(counterTcpListenOverflows, total)
	if !ok {
		return samples
	}

	return t.emit(samples, MetricTCPListenOverflowsRate, rate)
}

// firstPresent answers the first non-nil counter in order, and whether
// one was found -- used where two counters name overlapping events rather
// than independent ones (RFC-0020 §15.6's ListenDrops/ListenOverflows
// rule), so they must not be summed.
func firstPresent(counters ...*int64) (int64, bool) {
	for _, c := range counters {
		if c != nil {
			return *c, true
		}
	}

	return 0, false
}

// sampleNetworkDropsRate emits network_drops_s: Δ(rx_dropped + tx_dropped)
// per second (/proc/net/dev). Both counters are required, unlike the
// listen-overflow pair above: they come off ONE line of ONE file in ONE
// parse, so a block carrying one without the other did not happen, and
// treating a missing half as zero would only hide a parser bug.
func (t *resourceSeries) sampleNetworkDropsRate(samples []Sample, res *resources.Resources) []Sample {
	if res.NetworkRxDropped == nil || res.NetworkTxDropped == nil {
		return samples
	}

	rate, ok := t.perSecond(counterNetworkDropped, *res.NetworkRxDropped+*res.NetworkTxDropped)
	if !ok {
		return samples
	}

	return t.emit(samples, MetricNetworkDropsRate, rate)
}

// sampleTCPQueueGauges emits tcp_send_queue_bytes, tcp_receive_queue_bytes
// and tcp_close_wait -- gauges off the own-socket pass, which runs on its
// OWN cadence (pkg/resources/collector.go's tcpQueueSampleEvery), slower
// than this sampler's tick. Reviewer finding (2026-09-14): a tick in
// between passes carries the SAME cached reading forward inside a block
// stamped with the CURRENT SampledAt, so emitting on every tick that
// merely carries a non-nil value re-charts one measurement under a series
// of fresh timestamps, showing a reading as current when it can be up to
// tcpQueueSampleEvery-1 ticks stale. TcpQueuesSampledAt is the pass's OWN
// last-success time (distinct from the block's SampledAt); these three
// gauges emit only when it has moved past the member's last-emitted
// value, so the history series carries one point per actual pass.
func (t *resourceSeries) sampleTCPQueueGauges(samples []Sample, res *resources.Resources) []Sample {
	if res.TcpQueuesSampledAt == nil {
		return samples
	}

	sampledAt := *res.TcpQueuesSampledAt
	t.next.tcpQueuesSampledAt = sampledAt
	if !sampledAt.After(t.prev.tcpQueuesSampledAt) {
		return samples
	}

	if res.TcpSendQueueBytes != nil {
		samples = t.emit(samples, MetricTCPSendQueueBytes, float64(*res.TcpSendQueueBytes))
	}

	if res.TcpReceiveQueueBytes != nil {
		samples = t.emit(samples, MetricTCPReceiveQueueBytes, float64(*res.TcpReceiveQueueBytes))
	}

	if res.TcpSocketsCloseWait != nil {
		samples = t.emit(samples, MetricTCPCloseWait, float64(*res.TcpSocketsCloseWait))
	}

	return samples
}

// sampleTCPConnectionGauges emits tcp_established: the network namespace's
// live established-connection count (/proc/net/snmp's CurrEstab -- every
// container sharing this pod's namespace, not just this process). Unlike
// the own-socket gauges in sampleTCPQueueGauges, this reading comes off
// every collector sample with no cadence of its own, so it needs no
// staleness gate.
func (t *resourceSeries) sampleTCPConnectionGauges(samples []Sample, res *resources.Resources) []Sample {
	if res.TcpCurrentEstablished != nil {
		samples = t.emit(samples, MetricTCPEstablished, float64(*res.TcpCurrentEstablished))
	}

	return samples
}

// sampleSoftnetDroppedRate emits softnet_dropped_s: Δsoftnet dropped
// packets per second (/proc/net/softnet_stat) -- HOST-WIDE, unlike every
// other series in this function, since softnet_stat has no notion of
// network namespace at all.
func (t *resourceSeries) sampleSoftnetDroppedRate(samples []Sample, res *resources.Resources) []Sample {
	if res.SoftnetDropped == nil {
		return samples
	}

	rate, ok := t.perSecond(counterSoftnetDropped, *res.SoftnetDropped)
	if !ok {
		return samples
	}

	return t.emit(samples, MetricSoftnetDroppedRate, rate)
}

// Unit conversions the ratios above divide by, named rather than spelled as
// bare literals at the division.
const (
	millisecondsPerSecond     = 1e3
	microsecondsPerSecond     = 1e6
	nanosecondsPerMillisecond = 1e6
)

// gapSeconds is how much of a member's OWN clock elapsed between the
// previous reading the sampler holds for it and this one -- the divisor
// every rate in this package uses, rather than the directory's own
// tick-to-tick clock (finding 4). false (emit nothing) when there is no
// previous reading, or when the member's clock has not moved forward:
// the "same block seen on two consecutive ticks" case is a zero-width gap,
// and a rate over an interval that did not happen is not a reading.
func gapSeconds(current, previous time.Time, havePrevious bool) (float64, bool) {
	if !havePrevious || !current.After(previous) {
		return 0, false
	}

	return current.Sub(previous).Seconds(), true
}

// risen is how far a cumulative counter moved, and zero when it moved
// backwards instead -- RFC-0020's restart clamp (S12): a member that
// restarts gets a fresh counter, and the first derived value after that
// must be zero, never a negative spike.
func risen(previous, current int64) int64 {
	return max64(0, current-previous)
}

// clamp01 bounds v to [0, 1] -- a ratio built from two counters and a clock
// can land outside its own physical range when either moves the wrong way,
// and charting the boundary is better than charting an impossibility.
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}

	if v > 1 {
		return 1
	}

	return v
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}

	return b
}
