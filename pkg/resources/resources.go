// Package resources samples a process's own CPU, memory, disk and
// input/output use. Sampling runs on its own goroutine and publishes whole
// samples; nothing here runs on an append, read or query path (RFC-0020
// §6.3, I-1). A member and the directory each run one Collector; the
// console, the directory's metrics route, and any exporter added later all
// read the same sample, so they can never disagree (I-5).
package resources

import "time"

// Source names an absent reading MAY carry in Resources.Absent (D-R3, Q9):
// a fixed vocabulary so a reader can translate it, rather than free text.
const (
	SourceCgroupCPU     = "cgroup_cpu"
	SourceCgroupMemory  = "cgroup_memory"
	SourceResidentBytes = "resident_bytes"
	SourceOpenFDs       = "open_file_descriptors"
	SourceProcIO        = "proc_io"
	SourceDisk          = "disk"

	// RFC-0020 amendment (2026-09-14): pressure, throttling, steal,
	// network, memory events, disk in-flight.
	SourceCgroupCPUStat      = "cgroup_cpu_stat"      // cpu.stat: nr_periods, nr_throttled, throttled_usec (per container)
	SourcePSI                = "psi"                  // cpu.pressure, memory.pressure, io.pressure (per container)
	SourceProcStat           = "proc_stat"            // /proc/stat's cpu line (steal) -- HOST-WIDE
	SourceCgroupMemoryEvents = "cgroup_memory_events" // memory.events: oom_kill, oom, max (per container)
	SourceProcNetDev         = "proc_net_dev"         // /proc/net/dev (per pod: containers in a pod share one netns)
	SourceDiskstats          = "diskstats"            // /proc/diskstats, the data directory's device -- HOST-WIDE

	// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
	// retransmits, connections. All per pod except softnet (host-wide,
	// softnet_stat has no notion of network namespace) and sockstat's
	// orphan count (host-wide, measured on a 6.12 kernel: only inuse and
	// tw are namespace-scoped in /proc/net/sockstat -- orphan, alloc, and
	// mem are global across every network namespace on the host).
	SourceProcNetNetstat  = "proc_net_netstat"  // /proc/net/netstat's TcpExt section (per pod)
	SourceProcNetSnmp     = "proc_net_snmp"     // /proc/net/snmp's Tcp section (per pod)
	SourceProcNetSockstat = "proc_net_sockstat" // /proc/net/sockstat's TCP: line (tw per pod, orphan HOST-WIDE)
	SourceProcNetTCP      = "proc_net_tcp"      // /proc/net/tcp and tcp6 (per pod)
	SourceProcNetSoftnet  = "proc_net_softnet"  // /proc/net/softnet_stat (HOST-WIDE)
)

// Resources is one member's last resource sample (RFC-0020 §6.2). A nil
// pointer field is an ABSENT reading -- a source this platform does not
// have -- named in Absent; it is never reported as zero.
type Resources struct {
	SampledAt time.Time `json:"sampled_at"`
	Platform  string    `json:"platform"`         // runtime.GOOS
	Absent    []string  `json:"absent,omitempty"` // source names with no reader here

	// CPU. PercentCore is the process's own CPU as a percentage of ONE
	// core (100 = one core saturated); PercentLimit is the same number
	// against the cgroup cpu.max quota, absent when there is no quota.
	CPUPercentCore  float64  `json:"cpu_percent_core"`
	CPUPercentLimit *float64 `json:"cpu_percent_limit,omitempty"`
	NumCPU          int      `json:"num_cpu"`

	// Memory. HeapAlloc and HeapSys come from the Go runtime;
	// ResidentBytes from the operating system; LimitBytes and UsedBytes
	// from the cgroup, which is what "available" means under Kubernetes.
	HeapAllocBytes      int64  `json:"heap_alloc_bytes"`
	HeapSysBytes        int64  `json:"heap_sys_bytes"`
	ResidentBytes       *int64 `json:"resident_bytes,omitempty"`
	MemoryLimitBytes    *int64 `json:"memory_limit_bytes,omitempty"`
	MemoryUsedBytes     *int64 `json:"memory_used_bytes,omitempty"`
	Goroutines          int    `json:"goroutines"`
	OpenFileDescriptors *int   `json:"open_file_descriptors,omitempty"`

	// The data directory's filesystem (blocks, WAL, manifest, indexes).
	DiskTotalBytes int64 `json:"disk_total_bytes"`
	DiskFreeBytes  int64 `json:"disk_free_bytes"`

	// Cumulative input and output for this process. Rates are derived by
	// the directory's sampler from consecutive reports, never here.
	ReadBytes  *int64 `json:"read_bytes,omitempty"`
	WriteBytes *int64 `json:"write_bytes,omitempty"`
	ReadOps    *int64 `json:"read_ops,omitempty"`
	WriteOps   *int64 `json:"write_ops,omitempty"`

	// The engine's durability step, straight from its own histogram. Zero
	// when the caller has no engine (the directory) or the WAL is off --
	// a measured zero, not an absent reading: there are no syncs.
	FsyncCount int64 `json:"fsync_count"`
	FsyncP50Ns int64 `json:"fsync_p50_ns"`
	FsyncP99Ns int64 `json:"fsync_p99_ns"`

	// RFC-0020 amendment (2026-09-14): "why is it slow" -- pressure,
	// throttling, steal, network, memory events, GC, disk in-flight.
	// Cumulative counters (throttled/memory-events/network/disk) are
	// reported raw; the sampler derives rates and ratios from them the
	// same way it already does for ReadBytes/WriteBytes.

	// CPU throttling, cgroup v2's cpu.stat (per container). CPUPeriods is
	// nr_periods, the enforcement periods elapsed; CPUThrottledPeriods is
	// nr_throttled, how many of those the cgroup was throttled in -- the
	// pair the sampler derives cpu_throttled_ratio from (Δthrottled /
	// Δperiods, finding 1), never from CPUThrottledNs over wall time, which
	// sums across every CPU a multi-core member has and so routinely
	// exceeds one period's wall time. CPUThrottledNs stays a raw reading.
	CPUPeriods          *int64 `json:"cpu_periods,omitempty"`
	CPUThrottledPeriods *int64 `json:"cpu_throttled_periods,omitempty"`
	CPUThrottledNs      *int64 `json:"cpu_throttled_ns,omitempty"`

	// CPU steal, /proc/stat's first cpu line -- host-wide (the hypervisor
	// steals from the HOST's CPUs, not from one cgroup), already expressed
	// as a percentage: the delta of steal over the delta of total jiffies
	// across the sample gap, computed by the collector the same way
	// CPUPercentCore is. guest and guest_nice are excluded from the total
	// jiffy count -- the kernel already counts them inside user and nice,
	// so summing all ten fields would double count them.
	CPUStealPercent *float64 `json:"cpu_steal_percent,omitempty"`

	// Pressure stall information, cgroup v2's cpu/memory/io.pressure (per
	// container), read from the member's own resolved cgroup directory,
	// never a bind-mounted host root (finding 2). Nil when the whole PSI
	// source is absent, or when the directory resolved from
	// /proc/self/cgroup carries none of the non-root markers finding 2
	// requires; CPUFullAvg10/CPUFullTotalUs inside it may themselves be
	// nil even when Pressure is present (some kernels never write a
	// "full" line for cpu.pressure).
	Pressure *Pressure `json:"pressure,omitempty"`

	// Memory events, cgroup v2's memory.events (per container): cumulative
	// counts, never decreasing for the cgroup's lifetime. MemoryOOMKills
	// (oom_kill) is a task actually killed -- the unconditional ERROR
	// event. MemoryOOMEvents (the distinct "oom" key) is usage reaching
	// the limit with reclaim FAILING -- the kernel entered the OOM path,
	// whether or not a kill followed -- the rate-limited WARN event
	// (finding 3). MemoryLimitHits (max) is usage merely reaching the
	// limit; reclaim succeeds far more often than it fails, so a healthy
	// member's page cache can sit at its ceiling in steady state and this
	// counter climbs continuously without anything being wrong -- a
	// reading only, never an event.
	MemoryOOMKills  *int64 `json:"memory_oom_kills,omitempty"`
	MemoryOOMEvents *int64 `json:"memory_oom_events,omitempty"`
	MemoryLimitHits *int64 `json:"memory_limit_hits,omitempty"`

	// Network, /proc/net/dev summed over every interface but lo (per POD:
	// containers in a pod share one network namespace, unlike the cgroup
	// readings above, which are per container). Bytes only: the
	// packet counts the original build also carried had no consumer --
	// no series, no tile, and no rationale in D-R7 for what a reader would
	// do with them -- and a field on the wire that nothing reads is a
	// field that can drift wrong unnoticed.
	NetworkRxBytes *int64 `json:"network_rx_bytes,omitempty"`
	NetworkTxBytes *int64 `json:"network_tx_bytes,omitempty"`

	// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
	// retransmits, connections -- "what about the network recv/tx queues?"
	// (user direction, 2026-09-14). Every field below is per POD unless
	// noted host-wide, same reasoning as NetworkRxBytes/NetworkTxBytes
	// above: these files all reflect the caller's own network namespace,
	// which every container in a pod shares.

	// /proc/net/dev's drop/error/fifo columns, same read and same "every
	// interface but lo" sum as the byte counters above.
	NetworkRxDropped *int64 `json:"network_rx_dropped,omitempty"`
	NetworkTxDropped *int64 `json:"network_tx_dropped,omitempty"`
	NetworkRxErrors  *int64 `json:"network_rx_errors,omitempty"`
	NetworkTxErrors  *int64 `json:"network_tx_errors,omitempty"`
	NetworkRxFifo    *int64 `json:"network_rx_fifo,omitempty"`

	// /proc/net/netstat's TcpExt section: accept-queue overflows, receive-
	// buffer pressure, and retransmit-timeout counters. Cumulative, raw.
	TcpListenOverflows *int64 `json:"tcp_listen_overflows,omitempty"`
	TcpListenDrops     *int64 `json:"tcp_listen_drops,omitempty"`
	TcpBacklogDrops    *int64 `json:"tcp_backlog_drops,omitempty"`
	TcpPruneCalled     *int64 `json:"tcp_prune_called,omitempty"`
	TcpRcvCollapsed    *int64 `json:"tcp_rcv_collapsed,omitempty"`
	TcpTimeouts        *int64 `json:"tcp_timeouts,omitempty"`
	TcpAbortOnTimeout  *int64 `json:"tcp_abort_on_timeout,omitempty"`

	// /proc/net/snmp's Tcp section: segment counters the sampler derives
	// tcp_retransmit_ratio from (RetransSegs over OutSegs), plus
	// connection-attempt/reset counters. CurrEstab is a gauge -- the
	// kernel's own live established-connection count for the WHOLE network
	// namespace (every container sharing this pod's namespace, not just
	// this process) -- copied as-is. The kernel's CurrEstab INCLUDES
	// sockets in CLOSE_WAIT, not just ESTABLISHED (measured
	// 2026-09-14: 198 = 190 ESTABLISHED + 5 CLOSE_WAIT + 3 in a
	// sidecar), so this is "established + close_wait", pod-wide, never
	// "established" alone. TcpSocketsEstablishedOwn below is the narrower,
	// own-process-only count from the /proc/net/tcp pass.
	TcpInSegs             *int64 `json:"tcp_in_segs,omitempty"`
	TcpOutSegs            *int64 `json:"tcp_out_segs,omitempty"`
	TcpRetransSegs        *int64 `json:"tcp_retrans_segs,omitempty"`
	TcpAttemptFails       *int64 `json:"tcp_attempt_fails,omitempty"`
	TcpEstabResets        *int64 `json:"tcp_estab_resets,omitempty"`
	TcpCurrentEstablished *int64 `json:"tcp_current_established,omitempty"`

	// /proc/net/sockstat's "TCP:" line: orphan (sockets with no fd left
	// holding them, still finishing teardown) and tw (TIME_WAIT sockets).
	// Gauges. TcpSocketsOrphaned is HOST-WIDE, not per pod -- measured on a
	// 6.12 kernel: orphan (like alloc and mem) is a global kernel counter
	// with no network-namespace scoping, so every pod on the host reads
	// the same value (one container observed another container's 200
	// orphans). TcpSocketsTimeWait (tw) IS namespace-scoped and stays per
	// pod. No history series exists for TcpSocketsOrphaned, so this does
	// not change any scopes.
	TcpSocketsOrphaned *int64 `json:"tcp_sockets_orphaned,omitempty"`
	TcpSocketsTimeWait *int64 `json:"tcp_sockets_time_wait,omitempty"`

	// One pass over /proc/net/tcp and /proc/net/tcp6, restricted to the
	// sockets THIS PROCESS holds open (joined by inode against
	// /proc/self/fd -- both files are scoped to the network namespace, not
	// to one process, so a sidecar's connections would otherwise pollute
	// every field below). Every field in this block is a sum over THIS
	// PROCESS's own sockets, not the pod's:
	// the history series scope for TcpSendQueueBytes, TcpReceiveQueueBytes
	// and TcpSocketsCloseWait is "process", narrower than the pod-wide
	// "pod" scope every other §15 series uses
	// (cluster/pkg/api/telemetryhistory.go). TcpSendQueueBytes is
	// write_seq - snd_una: bytes WRITTEN but not yet acknowledged by the
	// peer (unsent plus in flight), not "sent but not yet acknowledged" --
	// a fast writer with a slow-acking peer shows a high send queue even
	// for bytes the kernel has not put on the wire yet.
	// TcpReceiveQueueBytes sums rx_queue, skipping LISTEN sockets (a
	// LISTEN socket's rx_queue is its accept backlog COUNT, not bytes).
	// TcpSocketsEstablishedOwn and TcpSocketsCloseWait count this
	// process's own rows in state ESTABLISHED (01) and CLOSE_WAIT (08) --
	// CLOSE_WAIT is the leak signal: the peer closed and this side never
	// called close(). All gauges, and all STALE by up to
	// tcpQueueSampleEvery-1 samples (pkg/resources/collector.go): the pass
	// itself runs only every tcpQueueSampleEvery-th sample and the reading
	// is cached between (measured at
	// 35-44ms at 10,000 connections, about 2% of a core at the default 2s
	// interval).
	//
	// TcpQueuesSampledAt is the time of the own-socket pass's last SUCCESS:
	// distinct from the block's own
	// SampledAt above, which advances on every collector sample regardless
	// of whether this particular pass ran. Every off-cadence sample copies
	// the cached fields above into a block stamped with the CURRENT
	// SampledAt; without this field a reader cannot tell a fresh reading
	// from a copy up to tcpQueueSampleEvery-1 samples old. Nil exactly
	// when the block's other own-socket fields are (the pass has never
	// succeeded).
	TcpSendQueueBytes        *int64     `json:"tcp_send_queue_bytes,omitempty"`
	TcpReceiveQueueBytes     *int64     `json:"tcp_receive_queue_bytes,omitempty"`
	TcpSocketsEstablishedOwn *int64     `json:"tcp_sockets_established_own,omitempty"`
	TcpSocketsCloseWait      *int64     `json:"tcp_sockets_close_wait,omitempty"`
	TcpQueuesSampledAt       *time.Time `json:"tcp_queues_sampled_at,omitempty"`

	// /proc/net/softnet_stat, summed over every CPU line -- HOST-WIDE: this
	// file is a per-CPU kernel structure with no notion of network
	// namespace, unlike every other field in this block. Each per-CPU
	// column is a u32: a wrap on one busy
	// CPU, or a CPU going offline between samples, LOWERS the sum the next
	// tick reads, and softnet_dropped_s's restart clamp then reports zero
	// for that tick rather than a negative rate -- a real drop can read as
	// "no drops" on the one tick the wrap or hot-unplug lands on.
	SoftnetDropped     *int64 `json:"softnet_dropped,omitempty"`
	SoftnetTimeSqueeze *int64 `json:"softnet_time_squeeze,omitempty"`

	// The data directory's device, /proc/diskstats fields 9 and 10 --
	// host-wide (diskstats has no notion of cgroup or container), absent
	// when no line matches the device (overlay filesystems).
	DiskInFlight *int64 `json:"disk_in_flight,omitempty"`
	DiskIOTimeMs *int64 `json:"disk_io_time_ms,omitempty"`

	// Go runtime GC, runtime/metrics. Pointers with omitempty (finding 9):
	// an old member still running the pre-rollout build sends neither key
	// at all, and the sampler must chart no series for it rather than a
	// false zero -- so "never absent" is no longer expressed in the type;
	// THIS build's own collector always fills both. GCPauseP99Ns is
	// cumulative over the process lifetime (the histogram never resets).
	// GCCPUShare is GC's share of the PROCESS's own CPU (getrusage
	// user+system) over the sample gap, 0 on the first sample (no gap
	// yet) -- not runtime/metrics' own CPU-seconds denominator, which
	// grows at GOMAXPROCS × wall clock and understates the share on every
	// multi-core member (finding 7; JSON key renamed from gc_cpu_fraction
	// to force the meaning).
	GCPauseP99Ns *int64   `json:"gc_pause_p99_ns,omitempty"`
	GCCPUShare   *float64 `json:"gc_cpu_share,omitempty"`
}

// Pressure is one container's PSI snapshot -- the kernel's own avg10
// numbers (percent of the last ten seconds some/all tasks spent stalled),
// for the console's tiles, and the cumulative *_total_us counters
// (microseconds) the sampler derives the pressure_*_some series from
// (Δtotal / Δwall over the member's own SampledAt gap, finding 5) --
// avg10 is a kernel-smoothed average, never a value two readings can be
// differenced to produce a rate from. CPUFullAvg10/CPUFullTotalUs are
// pointers because "full" applies only when more than one task can be
// stalled independently of the CPU scheduler, which some kernels never
// report for cpu.pressure at all; the other fields are always present
// together with Pressure itself.
type Pressure struct {
	CPUSomeAvg10   float64  `json:"cpu_some_avg10"`
	CPUSomeTotalUs int64    `json:"cpu_some_total_us"`
	CPUFullAvg10   *float64 `json:"cpu_full_avg10,omitempty"`
	CPUFullTotalUs *int64   `json:"cpu_full_total_us,omitempty"`

	MemorySomeAvg10   float64 `json:"memory_some_avg10"`
	MemorySomeTotalUs int64   `json:"memory_some_total_us"`
	MemoryFullAvg10   float64 `json:"memory_full_avg10"`
	MemoryFullTotalUs int64   `json:"memory_full_total_us"`

	IOSomeAvg10   float64 `json:"io_some_avg10"`
	IOSomeTotalUs int64   `json:"io_some_total_us"`
	IOFullAvg10   float64 `json:"io_full_avg10"`
	IOFullTotalUs int64   `json:"io_full_total_us"`
}

// Collector is the port both node/ and cluster/ read a sample through
// (RFC-0020 §6.3). Latest MUST NOT block and MUST NOT sample.
type Collector interface {
	Latest() (Resources, bool)
}
