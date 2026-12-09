package resources

// RFC-0020 amendment §14, finding 2: the collector must resolve its own
// cgroup v2 leaf from /proc/self/cgroup rather than assume the mount root.
// Three /proc/self/cgroup shapes matter: a PRIVATE cgroup namespace
// ("0::/", the ordinary container case -- covered by fakeProcAndCgroupTree
// in collector_test.go, which every other amendment test already runs
// against); a HOST namespace, where the pointer names a nested path
// several levels down (a bind-mounted host cgroupfs, or a privileged pod);
// and a ROOT cgroup mount with no non-root marker, which must be refused
// rather than trusted.

import (
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// TestCgroupDirectoryFollowsProcSelfCgroup pins the host-namespace case: a
// /proc/self/cgroup pointer naming a NESTED path is followed there, not
// read off the naive mount root -- a decoy cpu.stat sitting at the mount
// root (what a mount exposing the host's whole cgroup hierarchy would put
// there) is never the one read.
func TestCgroupDirectoryFollowsProcSelfCgroup(t *testing.T) {
	root := t.TempDir()

	writeFile(t, filepath.Join(root, "proc/self/cgroup"), "0::/kubepods/besteffort/pod123/container456\n")

	nested := filepath.Join(root, "sys/fs/cgroup/kubepods/besteffort/pod123/container456")
	writeFile(t, filepath.Join(nested, "memory.current"), "1000\n") // the non-root marker
	writeFile(t, filepath.Join(nested, "cpu.stat"), ""+
		"nr_periods 10\n"+
		"nr_throttled 2\n"+
		"throttled_usec 500\n")

	// The decoy: what a naive "root + sys/fs/cgroup/cpu.stat" read (the
	// pre-fix behaviour) would find instead.
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.stat"), ""+
		"nr_periods 999\n"+
		"nr_throttled 999\n"+
		"throttled_usec 999000\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.CPUPeriods == nil || *r.CPUPeriods != 10 {
		t.Fatalf("cpu periods = %v, want 10 (the resolved leaf's value, not the mount-root decoy's 999)", r.CPUPeriods)
	}

	if r.CPUThrottledPeriods == nil || *r.CPUThrottledPeriods != 2 {
		t.Fatalf("cpu throttled periods = %v, want 2 (the resolved leaf's value, not the mount-root decoy's 999)", r.CPUThrottledPeriods)
	}

	if slices.Contains(r.Absent, SourceCgroupCPUStat) {
		t.Fatalf("cgroup_cpu_stat reported absent despite a trustworthy resolved leaf")
	}
}

// TestCgroupLimitsFollowProcSelfCgroup pins finding 2's CPU/memory LIMIT
// half: cpu.max and memory.max/memory.current are read from the resolved
// cgroupDir, not the naive mount root -- under --cgroupns=host the mount
// root is the HOST's own cgroup hierarchy, and a root read would report
// the host's quota/limit as this member's own even though throttling and
// pressure (already resolved-directory readers before this fix) are the
// container's. A decoy cpu.max/memory.max/memory.current pair sits at the
// mount root; only the resolved leaf's numbers must come back.
func TestCgroupLimitsFollowProcSelfCgroup(t *testing.T) {
	root := t.TempDir()

	writeFile(t, filepath.Join(root, "proc/self/cgroup"), "0::/kubepods/besteffort/pod123/container456\n")

	nested := filepath.Join(root, "sys/fs/cgroup/kubepods/besteffort/pod123/container456")
	writeFile(t, filepath.Join(nested, "memory.current"), "536870912\n") // also the non-root marker
	writeFile(t, filepath.Join(nested, "memory.max"), "1073741824\n")
	writeFile(t, filepath.Join(nested, "cpu.max"), "50000 100000\n")

	// The decoy: the HOST's own numbers, sitting at the naive mount root
	// that --cgroupns=host would expose (the pre-fix read).
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.max"), "999999999999\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.current"), "888888888888\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.max"), "999000 100000\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.MemoryLimitBytes == nil || *r.MemoryLimitBytes != 1073741824 {
		t.Fatalf("memory limit = %v, want 1073741824 (the resolved leaf's value, not the mount-root decoy's 999999999999)", r.MemoryLimitBytes)
	}

	if r.MemoryUsedBytes == nil || *r.MemoryUsedBytes != 536870912 {
		t.Fatalf("memory used = %v, want 536870912 (the resolved leaf's value, not the mount-root decoy's 888888888888)", r.MemoryUsedBytes)
	}

	if r.CPUPercentLimit == nil {
		t.Fatalf("cpu percent limit = nil, want a reading (the resolved leaf's cpu.max configures a 0.5-core quota)")
	}

	if slices.Contains(r.Absent, SourceCgroupCPU) || slices.Contains(r.Absent, SourceCgroupMemory) {
		t.Fatalf("absent = %v, want neither cgroup_cpu nor cgroup_memory absent (trustworthy resolved leaf)", r.Absent)
	}
}

// TestRootCgroupWithoutMarkersIsAbsent pins the untrusted-root case: a
// private namespace correctly reports "0::/", but the mount itself is the
// literal cgroup ROOT -- cpu.stat and every *.pressure file exist there,
// but none of the three non-root markers do (a real cgroup v2 hierarchy's
// top carries none of them). Both cpu_throttled_periods/cpu_throttled_ns
// and pressure must report absent rather than reading the HOST's own
// throttling and pressure as this member's own.
func TestRootCgroupWithoutMarkersIsAbsent(t *testing.T) {
	root := t.TempDir()

	writeFile(t, filepath.Join(root, "proc/self/cgroup"), "0::/\n")

	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.stat"), ""+
		"nr_periods 10\n"+
		"nr_throttled 2\n"+
		"throttled_usec 500\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.pressure"), ""+
		"some avg10=1.00 avg60=1.00 avg300=1.00 total=0\n"+
		"full avg10=0.50 avg60=0.50 avg300=0.50 total=0\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.pressure"), ""+
		"some avg10=2.00 avg60=2.00 avg300=2.00 total=0\n"+
		"full avg10=1.00 avg60=1.00 avg300=1.00 total=0\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/io.pressure"), ""+
		"some avg10=3.00 avg60=3.00 avg300=3.00 total=0\n"+
		"full avg10=1.50 avg60=1.50 avg300=1.50 total=0\n")
	// Deliberately no memory.current, cpu.max or memory.events anywhere
	// under root -- no marker exists.

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.CPUPeriods != nil || r.CPUThrottledPeriods != nil || r.CPUThrottledNs != nil {
		t.Fatalf("cpu throttled fields = %v/%v/%v, want nil/nil/nil (untrusted root cgroup)", r.CPUPeriods, r.CPUThrottledPeriods, r.CPUThrottledNs)
	}

	if !slices.Contains(r.Absent, SourceCgroupCPUStat) {
		t.Fatalf("absent = %v, want it to name %q", r.Absent, SourceCgroupCPUStat)
	}

	if r.Pressure != nil {
		t.Fatalf("pressure = %+v, want nil (untrusted root cgroup)", r.Pressure)
	}

	if !slices.Contains(r.Absent, SourcePSI) {
		t.Fatalf("absent = %v, want it to name %q", r.Absent, SourcePSI)
	}
}

// TestCgroupDirectoryUsesOnlyTheUnifiedLine pins the HYBRID case: a system
// running cgroup v1 controllers beside the v2 unified hierarchy prints one
// "N:controller:path" line per v1 controller and exactly one "0::path"
// line for the unified tree. Only the unified line describes the tree the
// amendment's readers open, and its path may differ from every v1 path on
// the same system -- following a v1 line instead would read another
// cgroup's counters entirely.
func TestCgroupDirectoryUsesOnlyTheUnifiedLine(t *testing.T) {
	root := t.TempDir()

	writeFile(t, filepath.Join(root, "proc/self/cgroup"), ""+
		"12:pids:/v1-decoy\n"+
		"11:cpu,cpuacct:/v1-decoy\n"+
		"0::/unified/leaf\n"+
		"1:name=systemd:/v1-decoy\n")

	unified := filepath.Join(root, "sys/fs/cgroup/unified/leaf")
	writeFile(t, filepath.Join(unified, "memory.current"), "1000\n") // the non-root marker
	writeFile(t, filepath.Join(unified, "cpu.stat"), ""+
		"nr_periods 7\n"+
		"nr_throttled 1\n"+
		"throttled_usec 100\n")

	// What following a v1 line would have read instead.
	decoy := filepath.Join(root, "sys/fs/cgroup/v1-decoy")
	writeFile(t, filepath.Join(decoy, "memory.current"), "1000\n")
	writeFile(t, filepath.Join(decoy, "cpu.stat"), ""+
		"nr_periods 888\n"+
		"nr_throttled 888\n"+
		"throttled_usec 888000\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.CPUPeriods == nil || *r.CPUPeriods != 7 {
		t.Fatalf("cpu periods = %v, want 7 (the 0:: unified line's leaf, not a v1 controller's path)", r.CPUPeriods)
	}
}

// TestCgroupDirectoryFallsBackWithoutAUnifiedLine pins the other half of
// the same rule: a /proc/self/cgroup carrying ONLY v1 lines (a pure cgroup
// v1 system) names no unified tree at all, so the resolution falls back to
// the mount root -- and the marker rule then decides, which for a root
// mount with no marker means both sources report absent rather than
// reading the host's numbers as this member's own.
func TestCgroupDirectoryFallsBackWithoutAUnifiedLine(t *testing.T) {
	root := t.TempDir()

	writeFile(t, filepath.Join(root, "proc/self/cgroup"), ""+
		"11:cpu,cpuacct:/somewhere\n"+
		"1:name=systemd:/somewhere\n")

	writeFile(t, filepath.Join(root, "sys/fs/cgroup/cpu.stat"), ""+
		"nr_periods 10\n"+
		"nr_throttled 2\n"+
		"throttled_usec 500\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.CPUPeriods != nil {
		t.Fatalf("cpu periods = %v, want nil (mount-root fallback carries no non-root marker)", r.CPUPeriods)
	}

	if !slices.Contains(r.Absent, SourceCgroupCPUStat) {
		t.Fatalf("absent = %v, want it to name %q", r.Absent, SourceCgroupCPUStat)
	}
}
