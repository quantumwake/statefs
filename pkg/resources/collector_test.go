package resources

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/engine/metrics"
)

// writeFile creates path (and its parent directories) holding contents.
func writeFile(t *testing.T, path, contents string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}

	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// fakeProcAndCgroupTree builds a fabricated /proc and cgroup v2 hierarchy
// under a fresh temporary directory, holding the numbers the assertions
// below expect back.
func fakeProcAndCgroupTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()

	writeFile(t, filepath.Join(root, "proc/self/io"), ""+
		"rchar: 123456\n"+
		"wchar: 654321\n"+
		"syscr: 5\n"+
		"syscw: 6\n"+
		"read_bytes: 4096\n"+
		"write_bytes: 8192\n"+
		"cancelled_write_bytes: 0\n")

	writeFile(t, filepath.Join(root, "proc/self/status"), ""+
		"Name:\ttest\n"+
		"VmRSS:\t    2048 kB\n")

	// open_file_descriptors: count of entries under proc/self/fd.
	for _, name := range []string{"0", "1", "2"} {
		writeFile(t, filepath.Join(root, "proc/self/fd", name), "")
	}

	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.max"), "1073741824\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.current"), "536870912\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.max"), "50000 100000\n")

	// RFC-0020 amendment §14, finding 2: the collector resolves its own
	// cgroup directory from /proc/self/cgroup rather than assuming the
	// mount root — "0::/" is a PRIVATE cgroup namespace (the ordinary
	// container case), which resolves right back to root's "sys/fs/cgroup"
	// and so keeps every path above unchanged for every test that does not
	// override this file.
	writeFile(t, filepath.Join(root, "proc/self/cgroup"), "0::/\n")

	// RFC-0020 amendment (2026-09-14): pressure, throttling, steal,
	// network, memory events, disk in-flight -- see amendment_test.go for
	// the parse claims each of these backs; every field here has a
	// value TestCollectorReadsFakeProcAndCgroupTree could assert on if it
	// grows to (deliberately left loose there, to keep that test about the
	// original five).
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.stat"), ""+
		"usage_usec 900000\n"+
		"user_usec 800000\n"+
		"system_usec 100000\n"+
		"nr_periods 42\n"+
		"nr_throttled 7\n"+
		"throttled_usec 5000\n")

	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.pressure"), ""+
		"some avg10=1.00 avg60=1.00 avg300=1.00 total=0\n"+
		"full avg10=0.50 avg60=0.50 avg300=0.50 total=0\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.pressure"), ""+
		"some avg10=2.00 avg60=2.00 avg300=2.00 total=0\n"+
		"full avg10=1.00 avg60=1.00 avg300=1.00 total=0\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/io.pressure"), ""+
		"some avg10=3.00 avg60=3.00 avg300=3.00 total=0\n"+
		"full avg10=1.50 avg60=1.50 avg300=1.50 total=0\n")

	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.events"), ""+
		"low 0\nhigh 0\nmax 0\noom 0\noom_kill 0\noom_group_kill 0\n")

	writeFile(t, filepath.Join(root, "proc/stat"), ""+
		"cpu  100 0 100 700 0 0 0 5 0 0\n"+
		"cpu0 100 0 100 700 0 0 0 5 0 0\n")

	writeFile(t, filepath.Join(root, "proc/net/dev"), ""+
		"Inter-|   Receive                                                |  Transmit\n"+
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n"+
		"    lo: 1000      10    0    0    0     0          0         0     1000      10    0    0    0     0       0          0\n"+
		"  eth0: 5000      50    0    0    0     0          0         0     3000      30    0    0    0     0       0          0\n")

	// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
	// retransmits, connections -- see networkqueues_test.go for the parse
	// claims each of these backs.
	writeFile(t, filepath.Join(root, "proc/net/netstat"), ""+
		"TcpExt: ListenOverflows ListenDrops TCPBacklogDrop PruneCalled TCPRcvCollapsed TCPTimeouts TCPAbortOnTimeout\n"+
		"TcpExt: 1 2 3 4 5 6 7\n")
	writeFile(t, filepath.Join(root, "proc/net/snmp"), ""+
		"Tcp: AttemptFails EstabResets CurrEstab InSegs OutSegs RetransSegs\n"+
		"Tcp: 1 2 3 4 5 6\n")
	writeFile(t, filepath.Join(root, "proc/net/sockstat"), "TCP: inuse 1 orphan 2 tw 3\n")
	writeFile(t, filepath.Join(root, "proc/net/tcp"), ""+
		"  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n")
	writeFile(t, filepath.Join(root, "proc/net/softnet_stat"), "00000001 00000002 00000003 0 0 0 0 0 0 0\n")

	// The diskstats line's major:minor is filled in by
	// fakeProcAndCgroupTreeWithDisk for callers that need it to match; a
	// plain fakeProcAndCgroupTree caller only needs the source PRESENT
	// (TestCollectorReadsFakeProcAndCgroupTree does not assert on
	// disk_in_flight/disk_io_time_ms), so an always-non-matching decoy
	// line is enough here.
	writeFile(t, filepath.Join(root, "proc/diskstats"), "999 999 zzz 1 1 1 1 1 1 1 1 1 1\n")

	return root
}

// TestCollectorReadsFakeProcAndCgroupTree proves the readers parse what
// Linux actually writes without needing Linux to run the test (RFC-0020
// §9).
func TestCollectorReadsFakeProcAndCgroupTree(t *testing.T) {
	root := fakeProcAndCgroupTree(t)
	dataDir := t.TempDir()

	// diskstats needs a line matching dataDir's OWN device to come back
	// present at all (RFC-0020 amendment §14) -- fakeProcAndCgroupTree's
	// default line is a decoy that never matches any real directory, so
	// this test (the one place that asserts a fully-populated Absent-less
	// sample) overwrites it with one that does.
	major, minor, err := deviceNumber(dataDir)
	if err != nil {
		t.Fatalf("deviceNumber(%s): %v", dataDir, err)
	}
	writeFile(t, filepath.Join(root, "proc/diskstats"), diskstatsLine(major, minor, "sda", 4, 9000))

	snap := metrics.Snapshot{FsyncCount: 42, FsyncP50: 100, FsyncP99: 500}
	c := newCollector(dataDir, func() metrics.Snapshot { return snap }, root)

	r := c.sample(time.Now())

	if r.Platform != runtime.GOOS {
		t.Fatalf("platform = %q, want %q", r.Platform, runtime.GOOS)
	}

	if len(r.Absent) != 0 {
		t.Fatalf("absent = %v, want none (every source has a fake reading)", r.Absent)
	}

	if r.ResidentBytes == nil || *r.ResidentBytes != 2048*1024 {
		t.Fatalf("resident bytes = %v, want 2097152", r.ResidentBytes)
	}

	if r.MemoryLimitBytes == nil || *r.MemoryLimitBytes != 1073741824 {
		t.Fatalf("memory limit = %v, want 1073741824", r.MemoryLimitBytes)
	}

	if r.MemoryUsedBytes == nil || *r.MemoryUsedBytes != 536870912 {
		t.Fatalf("memory used = %v, want 536870912", r.MemoryUsedBytes)
	}

	if r.CPUPercentLimit == nil {
		t.Fatalf("cpu percent limit = nil, want a reading (cpu.max is configured)")
	}

	if r.OpenFileDescriptors == nil || *r.OpenFileDescriptors != 3 {
		t.Fatalf("open file descriptors = %v, want 3", r.OpenFileDescriptors)
	}

	if r.ReadBytes == nil || *r.ReadBytes != 4096 {
		t.Fatalf("read bytes = %v, want 4096", r.ReadBytes)
	}

	if r.WriteBytes == nil || *r.WriteBytes != 8192 {
		t.Fatalf("write bytes = %v, want 8192", r.WriteBytes)
	}

	if r.ReadOps == nil || *r.ReadOps != 5 {
		t.Fatalf("read ops = %v, want 5", r.ReadOps)
	}

	if r.WriteOps == nil || *r.WriteOps != 6 {
		t.Fatalf("write ops = %v, want 6", r.WriteOps)
	}

	if r.FsyncCount != 42 || r.FsyncP50Ns != 100 || r.FsyncP99Ns != 500 {
		t.Fatalf("fsync = {%d %d %d}, want {42 100 500}", r.FsyncCount, r.FsyncP50Ns, r.FsyncP99Ns)
	}

	if r.DiskTotalBytes <= 0 || r.DiskFreeBytes < 0 {
		t.Fatalf("disk = {total=%d free=%d}, want a real statfs reading", r.DiskTotalBytes, r.DiskFreeBytes)
	}
}

// TestAbsentSourceIsAbsentNotZero proves I-3: with no proc/cgroup tree at
// all, every platform-specific field is nil and named in Absent, and no
// field is zero-valued in its place.
func TestAbsentSourceIsAbsentNotZero(t *testing.T) {
	root := t.TempDir()    // empty -- no proc/, no sys/fs/cgroup/
	dataDir := t.TempDir() // a real directory, so disk stays present

	c := newCollector(dataDir, nil, root)
	r := c.sample(time.Now())

	wantAbsent := []string{
		SourceCgroupCPU, SourceCgroupMemory, SourceOpenFDs, SourceProcIO, SourceResidentBytes,
		// RFC-0020 amendment (2026-09-14).
		SourceCgroupCPUStat, SourcePSI, SourceProcStat, SourceCgroupMemoryEvents, SourceProcNetDev, SourceDiskstats,
		// RFC-0020 §15 amendment (2026-09-14).
		SourceProcNetNetstat, SourceProcNetSnmp, SourceProcNetSockstat, SourceProcNetTCP, SourceProcNetSoftnet,
	}
	sort.Strings(wantAbsent)
	if fmt.Sprint(r.Absent) != fmt.Sprint(wantAbsent) {
		t.Fatalf("absent = %v, want %v", r.Absent, wantAbsent)
	}

	if r.CPUPercentLimit != nil {
		t.Fatalf("cpu percent limit = %v, want nil (absent, not zero)", *r.CPUPercentLimit)
	}

	if r.ResidentBytes != nil {
		t.Fatalf("resident bytes = %v, want nil", *r.ResidentBytes)
	}

	if r.MemoryLimitBytes != nil || r.MemoryUsedBytes != nil {
		t.Fatalf("memory limit/used = %v/%v, want nil/nil", r.MemoryLimitBytes, r.MemoryUsedBytes)
	}

	if r.OpenFileDescriptors != nil {
		t.Fatalf("open file descriptors = %v, want nil", *r.OpenFileDescriptors)
	}

	if r.ReadBytes != nil || r.WriteBytes != nil || r.ReadOps != nil || r.WriteOps != nil {
		t.Fatalf("proc io fields not all nil: read=%v write=%v readops=%v writeops=%v",
			r.ReadBytes, r.WriteBytes, r.ReadOps, r.WriteOps)
	}

	// Disk and fsync are not platform-dependent: still present.
	if r.DiskTotalBytes <= 0 {
		t.Fatalf("disk total = %d, want > 0 (dataDir is a real directory)", r.DiskTotalBytes)
	}
}

// TestLatestNeverBlocks proves I-2's mechanism: Latest answers immediately
// even while a sample is in flight behind a deliberately slowed disk
// reader (run this test with -race for the concurrency claim).
func TestLatestNeverBlocks(t *testing.T) {
	root := t.TempDir()
	dataDir := t.TempDir()

	c := newCollector(dataDir, nil, root)
	c.statDisk = func(string) (int64, int64, error) {
		time.Sleep(200 * time.Millisecond) // a stalled volume, S5
		return 1 << 30, 1 << 29, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go c.Run(ctx, 15*time.Millisecond)

	deadline := time.Now().Add(2 * time.Second)
	sawSample := false
	for time.Now().Before(deadline) {
		start := time.Now()
		_, ok := c.Latest()
		if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
			t.Fatalf("Latest took %v while a sample was in flight -- it must never block", elapsed)
		}

		if ok {
			sawSample = true
			break
		}

		time.Sleep(5 * time.Millisecond)
	}

	if !sawSample {
		t.Fatalf("collector never published a sample within the deadline")
	}
}

// TestFirstSampleReportsZeroCPUNotAbsent pins S3: the first sample has no
// previous CPU reading, so cpu_percent_core is a measured zero (a
// zero-width window), not an absent reading.
func TestFirstSampleReportsZeroCPUNotAbsent(t *testing.T) {
	root := fakeProcAndCgroupTree(t)
	c := newCollector(t.TempDir(), nil, root)

	r := c.sample(time.Now())
	if r.CPUPercentCore != 0 {
		t.Fatalf("first-sample cpu percent core = %v, want 0 (zero-width window)", r.CPUPercentCore)
	}

	for _, source := range r.Absent {
		if source == SourceCgroupCPU {
			t.Fatalf("cgroup_cpu reported absent on the first sample despite a fake cpu.max")
		}
	}
}

// TestCPUPercentClampedToThePhysicalRange: the CPU reading is two
// counters over a clock, and either can move the wrong way (a getrusage
// failure reading zero, a wall clock stepping backwards). The published
// percentage stays inside [0, 100*NumCPU] whatever the arithmetic says.
func TestCPUPercentClampedToThePhysicalRange(t *testing.T) {
	c := newCollector(t.TempDir(), nil, t.TempDir())

	now := time.Now()
	// A one-nanosecond window against the whole process's CPU so far:
	// arithmetically billions of percent, physically impossible.
	c.lastWall, c.lastCPUNanos = now.UnixNano()-1, 0
	high := c.sample(now)
	if ceiling := 100 * float64(high.NumCPU); high.CPUPercentCore != ceiling {
		t.Fatalf("cpu percent core = %v over a 1ns window, want the %v ceiling", high.CPUPercentCore, ceiling)
	}

	// A CPU counter that went BACKWARDS (the getrusage failure path
	// returns zero) must read zero, never negative.
	c.lastWall, c.lastCPUNanos = now.UnixNano(), 1<<62
	low := c.sample(now.Add(time.Second))
	if low.CPUPercentCore != 0 {
		t.Fatalf("cpu percent core = %v after a counter reset, want 0", low.CPUPercentCore)
	}
}

// TestDiskSampledOnCadenceThenCached pins the every-15th-sample disk
// cadence (RFC-0020 §6.3): statfs is CALLED once per cadence window, and
// the off-cadence samples serve the cached reading.
func TestDiskSampledOnCadenceThenCached(t *testing.T) {
	c := newCollector(t.TempDir(), nil, t.TempDir())

	calls := 0
	c.statDisk = func(string) (int64, int64, error) {
		calls++
		return 1 << 30, 1 << 29, nil
	}

	first := c.sample(time.Now())
	if first.DiskTotalBytes != 1<<30 || calls != 1 {
		t.Fatalf("first sample: disk total = %d after %d statfs call(s), want 1<<30 after 1", first.DiskTotalBytes, calls)
	}

	for i := 0; i < diskSampleEvery-1; i++ {
		next := c.sample(time.Now())
		if next.DiskTotalBytes != first.DiskTotalBytes || next.DiskFreeBytes != first.DiskFreeBytes {
			t.Fatalf("off-cadence sample %d disk changed: got {%d %d}, want the cached {%d %d}",
				i+1, next.DiskTotalBytes, next.DiskFreeBytes, first.DiskTotalBytes, first.DiskFreeBytes)
		}
	}

	if calls != 1 {
		t.Fatalf("statfs called %d times across one cadence window, want exactly 1", calls)
	}

	if next := c.sample(time.Now()); calls != 2 || next.DiskTotalBytes != 1<<30 {
		t.Fatalf("the %dth sample: %d statfs call(s), want a fresh 2nd reading", diskSampleEvery+1, calls)
	}
}

// TestFailedDiskReadingIsAbsentUntilTheNextCadenceTick pins S2 plus the
// stall budget: a statfs that fails makes the disk absent (never a
// reassuring zero) and is NOT retried on every following sample, which
// would put a stalled device back on the sampling goroutine's path
// fifteen times as often as the cadence intends.
func TestFailedDiskReadingIsAbsentUntilTheNextCadenceTick(t *testing.T) {
	c := newCollector(t.TempDir(), nil, t.TempDir())

	calls := 0
	c.statDisk = func(string) (int64, int64, error) {
		calls++
		return 0, 0, errors.New("mount is gone")
	}

	for i := 0; i < diskSampleEvery; i++ {
		r := c.sample(time.Now())
		if r.DiskTotalBytes != 0 || r.DiskFreeBytes != 0 {
			t.Fatalf("sample %d reported disk {%d %d} after a failed statfs, want zero-valued and absent", i, r.DiskTotalBytes, r.DiskFreeBytes)
		}

		if !slices.Contains(r.Absent, SourceDisk) {
			t.Fatalf("sample %d absent = %v, want it to name %q", i, r.Absent, SourceDisk)
		}
	}

	if calls != 1 {
		t.Fatalf("statfs called %d times across one cadence window after a failure, want exactly 1", calls)
	}
}
