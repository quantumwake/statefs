package resources

// RFC-0020 amendment (2026-09-14): pressure, throttling, steal, network,
// memory events, GC, disk in-flight. Each new probe gets its own claim
// against the fake tree fakeProcAndCgroupTree builds on (collector_test.go),
// the same way every existing probe is proven, plus one test proving the
// whole batch is named absent together when the cgroup tree is missing.

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestThrottleReadsCPUStat pins cpu.stat's nr_periods/nr_throttled/
// throttled_usec parse, and the usec→ns conversion.
func TestThrottleReadsCPUStat(t *testing.T) {
	root := fakeProcAndCgroupTree(t)
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.stat"), ""+
		"usage_usec 900000\n"+
		"user_usec 800000\n"+
		"system_usec 100000\n"+
		"nr_periods 42\n"+
		"nr_throttled 7\n"+
		"throttled_usec 5000\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.CPUPeriods == nil || *r.CPUPeriods != 42 {
		t.Fatalf("cpu periods = %v, want 42", r.CPUPeriods)
	}

	if r.CPUThrottledPeriods == nil || *r.CPUThrottledPeriods != 7 {
		t.Fatalf("cpu throttled periods = %v, want 7", r.CPUThrottledPeriods)
	}

	if r.CPUThrottledNs == nil || *r.CPUThrottledNs != 5000*1000 {
		t.Fatalf("cpu throttled ns = %v, want %d (5000us)", r.CPUThrottledNs, 5000*1000)
	}

	if slices.Contains(r.Absent, SourceCgroupCPUStat) {
		t.Fatalf("cgroup_cpu_stat reported absent despite a fake cpu.stat")
	}
}

// writePSIFile writes one PSI file's "some"/"full" lines. full == "" omits
// the full line entirely (tolerated for cpu.pressure).
func writePSIFile(t *testing.T, path string, someAvg10 float64, full string) {
	t.Helper()

	content := fmt.Sprintf("some avg10=%.2f avg60=%.2f avg300=%.2f total=0\n", someAvg10, someAvg10, someAvg10)
	if full != "" {
		content += full + "\n"
	}

	writeFile(t, path, content)
}

// TestPressureReadsAllThreeFiles pins the ordinary case: cpu, memory and io
// pressure all present with both "some" and "full" lines.
func TestPressureReadsAllThreeFiles(t *testing.T) {
	root := fakeProcAndCgroupTree(t)
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.pressure"), 1.5, "full avg10=0.50 avg60=0.50 avg300=0.50 total=0")
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/memory.pressure"), 2.5, "full avg10=1.25 avg60=1.25 avg300=1.25 total=0")
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/io.pressure"), 3.5, "full avg10=2.25 avg60=2.25 avg300=2.25 total=0")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.Pressure == nil {
		t.Fatalf("pressure = nil, want a reading (all three PSI files present)")
	}

	if r.Pressure.CPUSomeAvg10 != 1.5 {
		t.Fatalf("cpu some avg10 = %v, want 1.5", r.Pressure.CPUSomeAvg10)
	}

	if r.Pressure.CPUFullAvg10 == nil || *r.Pressure.CPUFullAvg10 != 0.50 {
		t.Fatalf("cpu full avg10 = %v, want 0.50", r.Pressure.CPUFullAvg10)
	}

	if r.Pressure.MemorySomeAvg10 != 2.5 || r.Pressure.MemoryFullAvg10 != 1.25 {
		t.Fatalf("memory pressure = {some=%v full=%v}, want {2.5 1.25}", r.Pressure.MemorySomeAvg10, r.Pressure.MemoryFullAvg10)
	}

	if r.Pressure.IOSomeAvg10 != 3.5 || r.Pressure.IOFullAvg10 != 2.25 {
		t.Fatalf("io pressure = {some=%v full=%v}, want {3.5 2.25}", r.Pressure.IOSomeAvg10, r.Pressure.IOFullAvg10)
	}

	if slices.Contains(r.Absent, SourcePSI) {
		t.Fatalf("psi reported absent despite all three fake pressure files")
	}
}

// TestPressureToleratesMissingCPUFull pins the kernel behaviour cpu.pressure
// alone is allowed: no "full" line at all. memory/io.pressure still carry
// theirs, and the source stays present.
func TestPressureToleratesMissingCPUFull(t *testing.T) {
	root := fakeProcAndCgroupTree(t)
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.pressure"), 4.0, "") // no full line
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/memory.pressure"), 0, "full avg10=0.00 avg60=0.00 avg300=0.00 total=0")
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/io.pressure"), 0, "full avg10=0.00 avg60=0.00 avg300=0.00 total=0")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.Pressure == nil {
		t.Fatalf("pressure = nil, want a reading (a missing cpu full line must not sink the whole source)")
	}

	if r.Pressure.CPUFullAvg10 != nil {
		t.Fatalf("cpu full avg10 = %v, want nil (cpu.pressure had no full line)", *r.Pressure.CPUFullAvg10)
	}

	if r.Pressure.CPUSomeAvg10 != 4.0 {
		t.Fatalf("cpu some avg10 = %v, want 4.0", r.Pressure.CPUSomeAvg10)
	}

	if slices.Contains(r.Absent, SourcePSI) {
		t.Fatalf("psi reported absent over a missing cpu \"full\" line, which must be tolerated")
	}
}

// writeProcStatCPU writes /proc/stat's cpu line with the ten standard
// fields (user nice system idle iowait irq softirq steal guest guest_nice).
func writeProcStatCPU(t *testing.T, root string, user, nice, system, idle, iowait, irq, softirq, steal, guest, guestNice int64) {
	t.Helper()
	writeFile(t, filepath.Join(root, "proc/stat"), fmt.Sprintf(
		"cpu  %d %d %d %d %d %d %d %d %d %d\n"+
			"cpu0 %d %d %d %d %d %d %d %d %d %d\n",
		user, nice, system, idle, iowait, irq, softirq, steal, guest, guestNice,
		user, nice, system, idle, iowait, irq, softirq, steal, guest, guestNice))
}

// TestStealIsADeltaOverTheGap pins S3-style behaviour for a POINTER field:
// the first sample has no history yet (reported as a measured 0, not
// absent, since /proc/stat itself is readable); the second sample against
// a rewritten /proc/stat is the delta of steal over the delta of total
// jiffies across the two reads.
func TestStealIsADeltaOverTheGap(t *testing.T) {
	root := t.TempDir()
	writeProcStatCPU(t, root, 100, 0, 100, 700, 0, 0, 0, 100, 0, 0) // total=1000, steal=100

	c := newCollector(t.TempDir(), nil, root)
	first := c.sample(time.Now())

	if first.CPUStealPercent == nil {
		t.Fatalf("cpu steal percent = nil on the first sample, want a measured 0 (proc_stat is readable)")
	}

	if *first.CPUStealPercent != 0 {
		t.Fatalf("cpu steal percent = %v on the first sample, want 0 (no gap yet)", *first.CPUStealPercent)
	}

	writeProcStatCPU(t, root, 200, 0, 200, 700, 0, 0, 0, 200, 0, 0) // total=1300, steal=200
	second := c.sample(time.Now())

	// deltaSteal=100, deltaTotal=300 -> 33.333...%
	want := 100.0 / 300.0 * 100
	if second.CPUStealPercent == nil || math.Abs(*second.CPUStealPercent-want) > 0.001 {
		t.Fatalf("cpu steal percent = %v, want ~%v (delta steal 100 / delta total 300 * 100)", second.CPUStealPercent, want)
	}
}

// TestStealTotalExcludesGuestAndGuestNice pins finding 8's fix: guest and
// guest_nice are excluded from the total jiffy count, because the kernel
// already counts a guest VCPU's time inside user (or nice) -- summing all
// ten fields would double-count it and dilute steal's share.
func TestStealTotalExcludesGuestAndGuestNice(t *testing.T) {
	root := t.TempDir()
	writeProcStatCPU(t, root, 100, 0, 100, 700, 0, 0, 0, 100, 0, 0) // total(excl guest)=1000, steal=100

	c := newCollector(t.TempDir(), nil, root)
	c.sample(time.Now())

	// steal/other fields move exactly as TestStealIsADeltaOverTheGap's do
	// (steal +100, total +300 excluding guest), but guest and guest_nice
	// jump by a huge, unrelated amount -- if they leaked into the total the
	// ratio below would collapse toward zero instead of holding at 33.33%.
	writeProcStatCPU(t, root, 200, 0, 200, 700, 0, 0, 0, 200, 5_000_000, 5_000_000)
	second := c.sample(time.Now())

	want := 100.0 / 300.0 * 100
	if second.CPUStealPercent == nil || math.Abs(*second.CPUStealPercent-want) > 0.001 {
		t.Fatalf("cpu steal percent = %v, want ~%v (guest/guest_nice must not dilute the total)", second.CPUStealPercent, want)
	}
}

// TestNetworkSumsEveryInterfaceButLoopback pins the /proc/net/dev parse and
// the "skip lo" rule. Bytes only: the packet columns are parsed by nothing
// and carried by nothing -- the original build serialised them with no
// consumer anywhere, and they were dropped rather than left as a wire
// field no reader could act on.
func TestNetworkSumsEveryInterfaceButLoopback(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/dev"), ""+
		"Inter-|   Receive                                                |  Transmit\n"+
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n"+
		"    lo: 1000      10    0    0    0     0          0         0     1000      10    0    0    0     0       0          0\n"+
		"  eth0: 5000      50    0    0    0     0          0         0     3000      30    0    0    0     0       0          0\n"+
		"  eth1: 2000      20    0    0    0     0          0         0     1000      10    0    0    0     0       0          0\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.NetworkRxBytes == nil || *r.NetworkRxBytes != 7000 {
		t.Fatalf("network rx bytes = %v, want 7000 (eth0+eth1, lo excluded)", r.NetworkRxBytes)
	}

	if r.NetworkTxBytes == nil || *r.NetworkTxBytes != 4000 {
		t.Fatalf("network tx bytes = %v, want 4000", r.NetworkTxBytes)
	}

}

// TestMemoryEventsReadsOOMKillsAndLimitHits pins memory.events' key names:
// oom_kill feeds MemoryOOMKills, the distinct "oom" key feeds
// MemoryOOMEvents (finding 3 — reclaim failed, whether or not a kill
// followed), and max still feeds MemoryLimitHits (kept as a reading only —
// no event derives from it).
func TestMemoryEventsReadsOOMKillsAndLimitHits(t *testing.T) {
	root := fakeProcAndCgroupTree(t)
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.events"), ""+
		"low 0\n"+
		"high 0\n"+
		"max 3\n"+
		"oom 4\n"+
		"oom_kill 2\n"+
		"oom_group_kill 0\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.MemoryOOMKills == nil || *r.MemoryOOMKills != 2 {
		t.Fatalf("memory oom kills = %v, want 2 (from oom_kill)", r.MemoryOOMKills)
	}

	if r.MemoryOOMEvents == nil || *r.MemoryOOMEvents != 4 {
		t.Fatalf("memory oom events = %v, want 4 (from oom, distinct from oom_kill)", r.MemoryOOMEvents)
	}

	if r.MemoryLimitHits == nil || *r.MemoryLimitHits != 3 {
		t.Fatalf("memory limit hits = %v, want 3 (from max)", r.MemoryLimitHits)
	}
}

// diskstatsLine renders one /proc/diskstats line with 10 stat fields after
// major/minor/name — enough for diskstatsMinFields, with inFlight and
// ioTimeMs at their documented positions (fields 9 and 10).
func diskstatsLine(major, minor uint32, name string, inFlight, ioTimeMs int64) string {
	return fmt.Sprintf("%d %d %s 111 222 333 444 555 666 777 888 %d %d\n",
		major, minor, name, inFlight, ioTimeMs)
}

// TestDiskstatsMatchesTheDataDirectoryDevice pins the major:minor match: the
// data directory's OWN device, resolved via stat(), against a fabricated
// /proc/diskstats carrying exactly that major:minor.
func TestDiskstatsMatchesTheDataDirectoryDevice(t *testing.T) {
	dataDir := t.TempDir()
	major, minor, err := deviceNumber(dataDir)
	if err != nil {
		t.Fatalf("deviceNumber(%s): %v", dataDir, err)
	}

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/diskstats"), ""+
		diskstatsLine(major+1, minor, "sdx", 99, 9999)+ // a decoy, must not match
		diskstatsLine(major, minor, "sda", 4, 9000))

	c := newCollector(dataDir, nil, root)
	r := c.sample(time.Now())

	if r.DiskInFlight == nil || *r.DiskInFlight != 4 {
		t.Fatalf("disk in flight = %v, want 4", r.DiskInFlight)
	}

	if r.DiskIOTimeMs == nil || *r.DiskIOTimeMs != 9000 {
		t.Fatalf("disk io time ms = %v, want 9000", r.DiskIOTimeMs)
	}

	if slices.Contains(r.Absent, SourceDiskstats) {
		t.Fatalf("diskstats reported absent despite a matching fake line")
	}
}

// TestDiskstatsAbsentWhenNoDeviceMatches pins the overlay-filesystem case:
// /proc/diskstats exists (the source is structurally present) but no line
// names the data directory's device — absent, not an error, not zero.
func TestDiskstatsAbsentWhenNoDeviceMatches(t *testing.T) {
	dataDir := t.TempDir()
	major, minor, err := deviceNumber(dataDir)
	if err != nil {
		t.Fatalf("deviceNumber(%s): %v", dataDir, err)
	}

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/diskstats"), diskstatsLine(major+1000, minor+1000, "sdx", 4, 9000))

	c := newCollector(dataDir, nil, root)
	r := c.sample(time.Now())

	if r.DiskInFlight != nil || r.DiskIOTimeMs != nil {
		t.Fatalf("disk in flight/io time = %v/%v, want nil/nil (no matching device line)", r.DiskInFlight, r.DiskIOTimeMs)
	}

	if !slices.Contains(r.Absent, SourceDiskstats) {
		t.Fatalf("absent = %v, want it to name %q", r.Absent, SourceDiskstats)
	}
}

// TestGCShareIsZeroOnTheFirstSample pins the GC CPU share's S3 behaviour:
// no gap yet on the first sample, a measured 0 — GCPauseP99Ns and
// GCCPUShare are filled by THIS collector on every sample regardless of the
// probe tree (finding 9's pointer type is for an OLD member's block, never
// for this collector's own readings).
func TestGCShareIsZeroOnTheFirstSample(t *testing.T) {
	c := newCollector(t.TempDir(), nil, t.TempDir())
	r := c.sample(time.Now())

	if r.GCCPUShare == nil || *r.GCCPUShare != 0 {
		t.Fatalf("gc cpu share = %v on the first sample, want 0 (no gap yet)", r.GCCPUShare)
	}

	if r.GCPauseP99Ns == nil || *r.GCPauseP99Ns < 0 {
		t.Fatalf("gc pause p99 ns = %v, want a non-negative reading", r.GCPauseP99Ns)
	}
}

// TestGCCPUShareFormula pins finding 7's fix with fixed inputs, independent
// of any real getrusage/runtime-metrics reading: the denominator is the
// PROCESS's own CPU-seconds delta, not runtime/metrics' own
// /cpu/classes/total:cpu-seconds, whose GOMAXPROCS × wall-clock growth
// would understate the share on a multi-core member. On a hypothetical
// 8-core member where the process itself used 1 real CPU-second in the gap
// and GC took 0.5s of it, the old (wrong) denominator would report roughly
// 0.5/8 = 6.25%; the fixed formula reports the true 50%.
func TestGCCPUShareFormula(t *testing.T) {
	cases := []struct {
		name                   string
		gcCPUSecondsDelta      float64
		processCPUSecondsDelta float64
		want                   float64
	}{
		{"half of the process's own CPU went to GC", 0.5, 1.0, 0.5},
		{"no process CPU gap yet (first sample)", 0.1, 0, 0},
		{"a negative process CPU gap (counter reset) reports zero, not negative", 0.1, -1, 0},
		{"a ratio over 1 (a bad reading) clamps to 1", 2.0, 1.0, 1.0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := gcCPUShare(tc.gcCPUSecondsDelta, tc.processCPUSecondsDelta)
			if got != tc.want {
				t.Fatalf("gcCPUShare(%v, %v) = %v, want %v", tc.gcCPUSecondsDelta, tc.processCPUSecondsDelta, got, tc.want)
			}
		})
	}
}

// TestGCShareUsesProcessCPUNotSampleGap proves the collector plugs
// processCPUTime's delta into gc_cpu_share rather than any other clock: two
// samples with a fixed, injected process-CPU delta of 2 real seconds and a
// GC delta (from the real runtime) produce a share matching
// gcCPUShare's own formula over that same delta, whatever the actual gap
// between the two c.sample() calls turned out to be.
func TestGCShareUsesProcessCPUNotSampleGap(t *testing.T) {
	c := newCollector(t.TempDir(), nil, t.TempDir())

	nanos := int64(1_000_000_000)
	c.processCPUTime = func() int64 { return nanos }
	c.sample(time.Now())

	nanos += 2_000_000_000 // +2 real process-CPU seconds, however long the wall gap was
	r := c.sample(time.Now())

	if r.GCCPUShare == nil {
		t.Fatalf("gc cpu share = nil on the second sample, want a reading")
	}

	if *r.GCCPUShare < 0 || *r.GCCPUShare > 1 {
		t.Fatalf("gc cpu share = %v, want a value in [0, 1]", *r.GCCPUShare)
	}
}

// TestNewSourcesAbsentWithoutCgroup proves every new source this amendment
// adds is named absent — and its field(s) nil, never zero — on a completely
// empty fake tree, the same claim TestAbsentSourceIsAbsentNotZero makes for
// the original five.
func TestNewSourcesAbsentWithoutCgroup(t *testing.T) {
	root := t.TempDir()    // empty -- no proc/, no sys/fs/cgroup/
	dataDir := t.TempDir() // a real directory; deviceNumber still resolves,
	// but procDiskstats is absent regardless (no proc/diskstats at all)

	c := newCollector(dataDir, nil, root)
	r := c.sample(time.Now())

	wantAbsent := []string{SourceCgroupCPUStat, SourcePSI, SourceProcStat, SourceCgroupMemoryEvents, SourceProcNetDev, SourceDiskstats}
	for _, source := range wantAbsent {
		if !slices.Contains(r.Absent, source) {
			t.Fatalf("absent = %v, want it to include %q", r.Absent, source)
		}
	}

	if r.CPUPeriods != nil || r.CPUThrottledPeriods != nil || r.CPUThrottledNs != nil {
		t.Fatalf("cpu throttled fields = %v/%v/%v, want nil/nil/nil", r.CPUPeriods, r.CPUThrottledPeriods, r.CPUThrottledNs)
	}

	if r.CPUStealPercent != nil {
		t.Fatalf("cpu steal percent = %v, want nil (proc_stat absent)", *r.CPUStealPercent)
	}

	if r.Pressure != nil {
		t.Fatalf("pressure = %v, want nil", r.Pressure)
	}

	if r.MemoryOOMKills != nil || r.MemoryOOMEvents != nil || r.MemoryLimitHits != nil {
		t.Fatalf("memory event fields = %v/%v/%v, want nil/nil/nil", r.MemoryOOMKills, r.MemoryOOMEvents, r.MemoryLimitHits)
	}

	if r.NetworkRxBytes != nil || r.NetworkTxBytes != nil {
		t.Fatalf("network fields not all nil: rx=%v tx=%v", r.NetworkRxBytes, r.NetworkTxBytes)
	}

	if r.DiskInFlight != nil || r.DiskIOTimeMs != nil {
		t.Fatalf("diskstats fields = %v/%v, want nil/nil", r.DiskInFlight, r.DiskIOTimeMs)
	}

	// GC is never absent, regardless of the probe tree.
	if slices.Contains(r.Absent, "gc") {
		t.Fatalf("absent contains a gc source name, but GC fields are never absent")
	}
}

// TestMalformedSourceIsAbsentAndLoggedOnce proves the two halves of the
// parse-failure rule for the amendment's readers, on cpu.stat as the
// representative: a file that EXISTS but does not parse (here, truncated
// to one key when the reader needs two) leaves both its fields nil and
// names its source in `absent` — never a zero — and it is logged at most
// once per source per process lifetime however many samples fail
// (RFC-0020 §6.3, I-3), so a permanently broken source cannot flood a
// member's log at the sample cadence.
func TestMalformedSourceIsAbsentAndLoggedOnce(t *testing.T) {
	root := fakeProcAndCgroupTree(t)
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.stat"), "nr_periods 42\n") // no nr_throttled, no throttled_usec

	c := newCollector(t.TempDir(), nil, root)
	for sample := range 3 {
		r := c.sample(time.Now())
		if r.CPUThrottledPeriods != nil || r.CPUThrottledNs != nil {
			t.Fatalf("sample %d: throttled fields = %v/%v, want nil/nil on a malformed cpu.stat", sample, r.CPUThrottledPeriods, r.CPUThrottledNs)
		}

		if !slices.Contains(r.Absent, SourceCgroupCPUStat) {
			t.Fatalf("sample %d: absent = %v, want it to name %q", sample, r.Absent, SourceCgroupCPUStat)
		}
	}

	if !c.loggedSources[SourceCgroupCPUStat] {
		t.Fatalf("loggedSources = %v, want %q marked logged", c.loggedSources, SourceCgroupCPUStat)
	}

	if len(c.loggedSources) != 1 {
		t.Fatalf("loggedSources = %v, want exactly one entry after three failing samples (logged once per source)", c.loggedSources)
	}
}

// TestPressureAbsentWhenMemoryFullLineIsMissing proves the other side of
// S10's tolerance: cpu.pressure may omit its "full" line, but
// memory.pressure and io.pressure always print one, so a missing one there
// is a malformed source — the whole reading is absent and named, never
// half-reported with a fabricated zero for the missing half.
func TestPressureAbsentWhenMemoryFullLineIsMissing(t *testing.T) {
	root := fakeProcAndCgroupTree(t)
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.pressure"), 1.0, "full avg10=0.00 avg60=0.00 avg300=0.00 total=0")
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/memory.pressure"), 2.0, "") // no full line
	writePSIFile(t, filepath.Join(root, "sys/fs/cgroup/io.pressure"), 3.0, "full avg10=0.00 avg60=0.00 avg300=0.00 total=0")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.Pressure != nil {
		t.Fatalf("pressure = %+v, want nil (memory.pressure had no full line)", r.Pressure)
	}

	if !slices.Contains(r.Absent, SourcePSI) {
		t.Fatalf("absent = %v, want it to name %q", r.Absent, SourcePSI)
	}
}

// TestDataDirectoryDeviceResolvedOnce proves the diskstats reader costs no
// stat() per sample: the data directory's device is resolved on the first
// sample that needs it and cached for the process, because a mounted
// volume's major:minor cannot change under a running member and stat() on
// a stalled device blocks (I-2's reason the disk reading runs on a
// cadence).
func TestDataDirectoryDeviceResolvedOnce(t *testing.T) {
	dataDir := t.TempDir()
	major, minor, err := deviceNumber(dataDir)
	if err != nil {
		t.Fatalf("deviceNumber(%s): %v", dataDir, err)
	}

	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/diskstats"), diskstatsLine(major, minor, "sda", 4, 9000))

	c := newCollector(dataDir, nil, root)
	c.sample(time.Now())

	if !c.haveDeviceNumber || c.deviceMajor != major || c.deviceMinor != minor {
		t.Fatalf("cached device = %d:%d (have=%v), want %d:%d cached after the first sample",
			c.deviceMajor, c.deviceMinor, c.haveDeviceNumber, major, minor)
	}

	// Removing the data directory must not lose the reading: the device is
	// already known, and nothing re-stats it.
	if err := os.RemoveAll(dataDir); err != nil {
		t.Fatalf("remove %s: %v", dataDir, err)
	}

	r := c.sample(time.Now())
	if r.DiskInFlight == nil || *r.DiskInFlight != 4 {
		t.Fatalf("disk in flight = %v after the data directory went away, want 4 from the cached device", r.DiskInFlight)
	}
}
