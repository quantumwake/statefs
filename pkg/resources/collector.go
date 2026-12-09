package resources

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/engine/metrics"
)

// diskSampleEvery is the disk reading's cadence in sample ticks (RFC-0020
// §6.3): free space changes slowly and statfs can block on a stalled
// device, so it runs far less often than everything else.
const diskSampleEvery = 15

// tcpQueueSampleEvery is the own-socket scan's cadence in sample ticks
// (RFC-0020 §15): measured at 35-44ms at
// 10,000 connections (about 2% of a core at the default 2s interval), the
// pass is the one reading in this design whose cost scales with the
// member's own workload rather than a fixed-size file. Three ticks (6 s at
// the default 2s interval) is the same reasoning as the disk cadence,
// applied to a cost that scales with connection count instead of a
// stalled device. Three ticks, not five: a connection held open for a
// drill or a real burst can be shorter than the member's own ten-second
// header timeout, and a cadence longer than that window would let the
// own-socket gauges miss it entirely (seen on kind, 2026-09-14: a
// fifty-connection hold of eight seconds never met a ten-second scan).
// Six seconds at the default interval still keeps the measured cost
// under one percent of a core at ten thousand connections.
const tcpQueueSampleEvery = 3

// New builds the process collector for one component (RFC-0020 §6.3).
//
//	dataDirectory -- the filesystem whose free space is reported
//	engineMetrics -- the engine's own snapshot, or nil for a component
//	                 with no engine (the directory)
func New(dataDirectory string, engineMetrics func() metrics.Snapshot) *ProcessCollector {
	return newCollector(dataDirectory, engineMetrics, "/")
}

// newCollector is New with an overridable filesystem root, so tests can
// point the proc and cgroup probes at a fabricated tree under a temporary
// directory without needing Linux to run them (RFC-0020 §9). Production
// always uses "/", where root-joined paths ("/" + "proc/self/io") are the
// real absolute ones.
func newCollector(dataDirectory string, engineMetrics func() metrics.Snapshot, root string) *ProcessCollector {
	return &ProcessCollector{
		dataDirectory:   dataDirectory,
		engineMetrics:   engineMetrics,
		root:            root,
		probes:          probe(root),
		statDisk:        statDataDirectory,
		processCPUTime:  processCPUNanos,
		scanOwnSockets:  ownSocketInodes,
		readTCPQueuesFn: readTCPQueues,
		loggedSources:   map[string]bool{},
	}
}

// ProcessCollector is the Collector port's process implementation. Sampling
// state (lastCPUNanos, lastWall, diskTick, the cached disk reading, and the
// logged-once set) belongs to the sampling goroutine alone; latest is the
// one piece any number of readers may touch concurrently (RFC-0020 §6.4).
type ProcessCollector struct {
	dataDirectory string
	engineMetrics func() metrics.Snapshot
	root          string
	probes        probeSet

	// statDisk is the filesystem reading, injectable so a test can stall
	// it (proving I-2's mechanism) or count its calls (proving the
	// cadence) without a stalled device. Production is statDataDirectory.
	statDisk func(dir string) (total, free int64, err error)

	// processCPUTime is getrusage's cumulative process CPU (user+system,
	// nanoseconds), injectable so a test can hold it fixed while proving
	// gc_cpu_share's formula deterministically. Production is
	// processCPUNanos.
	processCPUTime func() int64

	// scanOwnSockets and readTCPQueuesFn are the own-socket pass's two
	// steps, injectable so a test can count calls (proving the
	// tcpQueueSampleEvery cadence, the same reason statDisk is injectable)
	// without a real /proc tree churning underneath it. Production is
	// ownSocketInodes and readTCPQueues.
	scanOwnSockets  func(root string) (map[uint64]bool, error)
	readTCPQueuesFn func(paths []string, ownInodes map[uint64]bool) (tcpQueueTotals, error)

	latest atomic.Pointer[Resources]

	// Sampling-goroutine-only state -- never read by Latest.
	lastCPUNanos  int64
	lastWall      int64
	diskTick      int64
	lastDiskOK    bool
	lastDisk      struct{ total, free int64 }
	loggedSources map[string]bool

	// tcpQueueTick, lastTCPQueueOK and lastTCPQueue are the own-socket
	// scan's cadence state (RFC-0020 §15),
	// the same pattern as diskTick/lastDiskOK/lastDisk above: the scan
	// runs every tcpQueueSampleEvery-th sample, and every sample in
	// between reuses the last successful reading. lastTCPQueue.sampledAt
	// is that reading's OWN last-success time, copied into Resources.TcpQueuesSampledAt on every
	// sample -- including the cached ones, where it stays fixed at the
	// pass that actually produced the values, never bumped to the current
	// sample's time.
	tcpQueueTick   int64
	lastTCPQueueOK bool
	lastTCPQueue   struct {
		send, receive, establishedOwn, closeWait int64
		sampledAt                                time.Time
	}

	// RFC-0020 amendment: baselines for the deltas computed inside the
	// collector itself (steal and GC CPU fraction -- everything else that
	// needs a delta, like throttled_ns, is left as a raw cumulative
	// counter for the sampler to difference).
	haveStealBaseline bool
	lastStealJiffies  uint64
	lastTotalJiffies  uint64

	haveGCBaseline        bool
	lastGCCPUSeconds      float64
	lastGCProcessCPUNanos int64

	// The data directory's device, resolved once (dataDirectoryDevice) --
	// a mounted volume's major:minor cannot change under a running member,
	// and stat() can block on a stalled device.
	haveDeviceNumber bool
	deviceMajor      uint32
	deviceMinor      uint32
}

// probeSet records, once at construction, which platform sources exist
// under root -- then constant for the collector's life (RFC-0020 §6.4). A
// source that exists but fails on a particular sample is absent for that
// sample only, never removed from here.
type probeSet struct {
	cgroupCPU    bool
	cgroupMemory bool
	procIO       bool
	procStatus   bool
	procFD       bool

	// RFC-0020 amendment (2026-09-14).
	cgroupCPUStat      bool
	cgroupPressure     bool // all three of cpu/memory/io.pressure
	cgroupMemoryEvents bool
	procStat           bool
	procNetDev         bool
	procDiskstats      bool

	// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
	// retransmits, connections.
	procNetNetstat  bool
	procNetSnmp     bool
	procNetSockstat bool
	procNetTCP      bool
	procNetSoftnet  bool

	// cgroupDir is the member's OWN cgroup leaf, resolved from
	// /proc/self/cgroup rather than assumed to be the mount root (finding
	// 2) -- every cgroup file the amendment's readers open (cpu.stat,
	// the three *.pressure files, memory.events) lives here, never under
	// root's "sys/fs/cgroup" directly.
	cgroupDir string
}

func probe(root string) probeSet {
	// cgroupDir resolution and its trust check are shared across the three
	// amendment probes below: a bind-mounted host root fails the marker
	// check once, not three times differently (RFC-0020 amendment §14,
	// finding 2).
	cgroupDir := resolveCgroupDirectory(root)
	trustedCgroupDir := cgroupDirectoryHasMarker(cgroupDir)

	return probeSet{
		// cgroupCPU and cgroupMemory read cpu.max/memory.max/memory.current
		// from the resolved cgroupDir, not root's "sys/fs/cgroup" directly,
		// and are gated by the same trust marker as cgroupCPUStat and
		// cgroupPressure just below: under --cgroupns=host the mount root
		// is the HOST's whole cgroup hierarchy, and a naive root read would
		// report the host's own quota/limit as this member's, even though
		// cgroupDir already resolves to the member's real leaf (RFC-0020
		// amendment §14, finding 2).
		cgroupCPU:    trustedCgroupDir && pathExists(filepath.Join(cgroupDir, "cpu.max")),
		cgroupMemory: trustedCgroupDir && pathExists(filepath.Join(cgroupDir, "memory.max")) && pathExists(filepath.Join(cgroupDir, "memory.current")),
		procIO:       pathExists(filepath.Join(root, "proc/self/io")),
		procStatus:   pathExists(filepath.Join(root, "proc/self/status")),
		procFD:       pathExists(filepath.Join(root, "proc/self/fd")),

		cgroupDir: cgroupDir,
		// Trust cpu.stat and *.pressure only when the resolved directory
		// carries a non-root marker -- otherwise a bind-mounted host root
		// would report the HOST's throttling and pressure as this
		// member's own (RFC-0020 amendment §14, finding 2).
		cgroupCPUStat: trustedCgroupDir && pathExists(filepath.Join(cgroupDir, "cpu.stat")),
		cgroupPressure: trustedCgroupDir &&
			pathExists(filepath.Join(cgroupDir, "cpu.pressure")) &&
			pathExists(filepath.Join(cgroupDir, "memory.pressure")) &&
			pathExists(filepath.Join(cgroupDir, "io.pressure")),
		cgroupMemoryEvents: pathExists(filepath.Join(cgroupDir, "memory.events")),
		procStat:           pathExists(filepath.Join(root, "proc/stat")),
		procNetDev:         pathExists(filepath.Join(root, "proc/net/dev")),
		procDiskstats:      pathExists(filepath.Join(root, "proc/diskstats")),

		// RFC-0020 §15 amendment (2026-09-14). Each is probed independently:
		// a kernel or sandbox can carry /proc/net/dev without netstat (a
		// minimal /proc mount), or without softnet_stat (a container
		// runtime that hides per-CPU network internals).
		procNetNetstat:  pathExists(filepath.Join(root, "proc/net/netstat")),
		procNetSnmp:     pathExists(filepath.Join(root, "proc/net/snmp")),
		procNetSockstat: pathExists(filepath.Join(root, "proc/net/sockstat")),
		procNetTCP:      pathExists(filepath.Join(root, "proc/net/tcp")),
		procNetSoftnet:  pathExists(filepath.Join(root, "proc/net/softnet_stat")),
	}
}

// Latest returns the last published sample without blocking, taking a
// lock, or touching the filesystem -- an atomic.Pointer load (RFC-0020
// §6.3, I-2).
func (c *ProcessCollector) Latest() (Resources, bool) {
	p := c.latest.Load()
	if p == nil {
		return Resources{}, false
	}

	return *p, true
}

// Run samples on interval until ctx ends. Call once, in a goroutine. An
// interval of zero means "do not sample" (Q1) -- Run returns immediately
// and Latest keeps answering false.
func (c *ProcessCollector) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r := c.sample(time.Now())
			c.latest.Store(&r)
		}
	}
}

// sample takes one reading. It never returns an error: a failing source
// becomes absent for this sample and is logged at most once per source
// per process lifetime (RFC-0020 §6.3).
func (c *ProcessCollector) sample(now time.Time) Resources {
	r := Resources{
		SampledAt: now,
		Platform:  runtime.GOOS,
		NumCPU:    runtime.NumCPU(),
	}

	var absent []string
	absent = c.sampleCPU(&r, absent)
	absent = c.sampleMemory(&r, absent)
	absent = c.sampleIO(&r, absent)
	absent = c.sampleDisk(&r, absent)
	c.sampleFsync(&r)

	// RFC-0020 amendment (2026-09-14).
	absent = c.sampleThrottle(&r, absent)
	absent = c.samplePressure(&r, absent)
	absent = c.sampleSteal(&r, absent)
	absent = c.sampleMemoryEvents(&r, absent)
	absent = c.sampleNetwork(&r, absent)
	absent = c.sampleDiskstats(&r, absent)
	c.sampleGC(&r)

	// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
	// retransmits, connections.
	absent = c.sampleNetstat(&r, absent)
	absent = c.sampleSnmpTCP(&r, absent)
	absent = c.sampleSockstat(&r, absent)
	absent = c.sampleTCPQueues(&r, absent)
	absent = c.sampleSoftnet(&r, absent)

	sort.Strings(absent)
	r.Absent = absent
	return r
}

// sampleFsync copies the engine's own durability counters. Zero when the
// caller has no engine (the directory) or the WAL is off -- a measured
// zero, not an absent reading (§6.2's fsync row).
func (c *ProcessCollector) sampleFsync(r *Resources) {
	if c.engineMetrics == nil {
		return
	}

	snap := c.engineMetrics()
	r.FsyncCount = snap.FsyncCount
	r.FsyncP50Ns = snap.FsyncP50
	r.FsyncP99Ns = snap.FsyncP99
}

// logOnce logs a source's sampling error at most once per source per
// process lifetime (RFC-0020 §6.3's normative rule) -- called only from
// the sampling goroutine, so no lock is needed.
func (c *ProcessCollector) logOnce(source string, err error) {
	if c.loggedSources[source] {
		return
	}

	c.loggedSources[source] = true
	slog.Default().Warn("resources: sampling source failed, reporting absent", "source", source, "error", err)
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
