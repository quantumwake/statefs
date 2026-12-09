package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// sampleMemory fills the Go heap (always available), resident bytes and
// the cgroup memory limit/use (both platform-dependent, D-R3 absent when
// missing).
func (c *ProcessCollector) sampleMemory(r *Resources, absent []string) []string {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	r.HeapAllocBytes = int64(ms.Alloc)
	r.HeapSysBytes = int64(ms.Sys)
	r.Goroutines = runtime.NumGoroutine()

	absent = c.sampleResident(r, absent)
	absent = c.sampleCgroupMemory(r, absent)
	return absent
}

func (c *ProcessCollector) sampleResident(r *Resources, absent []string) []string {
	if !c.probes.procStatus {
		return append(absent, SourceResidentBytes)
	}

	rss, err := readVmRSS(filepath.Join(c.root, "proc/self/status"))
	if err != nil {
		c.logOnce(SourceResidentBytes, err)
		return append(absent, SourceResidentBytes)
	}

	r.ResidentBytes = &rss
	return absent
}

func (c *ProcessCollector) sampleCgroupMemory(r *Resources, absent []string) []string {
	if !c.probes.cgroupMemory {
		return append(absent, SourceCgroupMemory)
	}

	limit, used, ok, err := readCgroupMemory(c.probes.cgroupDir)
	if err != nil {
		c.logOnce(SourceCgroupMemory, err)
		return append(absent, SourceCgroupMemory)
	}

	if !ok {
		// memory.max reads "max" -- no limit configured; a legitimate
		// reading, not a failure, but there is no ratio to report.
		return append(absent, SourceCgroupMemory)
	}

	r.MemoryLimitBytes = &limit
	r.MemoryUsedBytes = &used
	return absent
}

// readVmRSS reads /proc/self/status's VmRSS line (kB) and returns bytes.
func readVmRSS(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}

	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 2 {
			return 0, fmt.Errorf("resources: malformed VmRSS line %q", line)
		}

		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("resources: parse VmRSS: %w", err)
		}

		return kb * 1024, nil
	}

	if err := sc.Err(); err != nil {
		return 0, err
	}

	return 0, fmt.Errorf("resources: no VmRSS line in %s", path)
}

// CgroupMemoryLimit answers this process's own cgroup v2 memory.max, in
// bytes. It reuses the same leaf-resolution and non-root trust check the
// resource collector applies (RFC-0020 amendment §14, finding 2): a
// bind-mounted host cgroup root must never be read as this process's own
// limit. ok is false when cgroups are unavailable (a non-Linux dev host),
// the resolved directory does not look like a real member leaf, or no
// limit is configured (memory.max reads "max").
//
// Exported for member startup (cmd/statefs-member/main.go: GOMEMLIMIT and
// BLOCK_LOAD_BUDGET_BYTES default from it) — the one place outside this
// package's own periodic sampler that needs "how much memory do I
// actually have" before any request has been served.
func CgroupMemoryLimit() (limitBytes int64, ok bool) {
	return cgroupMemoryLimitFrom("/")
}

// cgroupMemoryLimitFrom is CgroupMemoryLimit against an explicit root, so a
// test can point it at a fabricated tree exactly like this package's other
// fakes (see collector_test.go's fakeProcAndCgroupTree, cgroupdir_test.go).
func cgroupMemoryLimitFrom(root string) (limitBytes int64, ok bool) {
	dir := resolveCgroupDirectory(root)
	if !cgroupDirectoryHasMarker(dir) {
		return 0, false
	}

	limit, _, found, err := readCgroupMemory(dir)
	if err != nil || !found {
		return 0, false
	}

	return limit, true
}

// readCgroupMemory reads cgroup v2's memory.max and memory.current from
// dir -- the member's OWN resolved cgroup directory (finding 2), never the
// mount root directly. ok=false, err=nil means memory.max reads "max" --
// no limit configured, not a failure.
func readCgroupMemory(dir string) (limitBytes, usedBytes int64, ok bool, err error) {
	maxRaw, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		return 0, 0, false, err
	}

	maxStr := strings.TrimSpace(string(maxRaw))
	if maxStr == "max" {
		return 0, 0, false, nil
	}

	limit, err := strconv.ParseInt(maxStr, 10, 64)
	if err != nil {
		return 0, 0, false, err
	}

	curRaw, err := os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return 0, 0, false, err
	}

	used, err := strconv.ParseInt(strings.TrimSpace(string(curRaw)), 10, 64)
	if err != nil {
		return 0, 0, false, err
	}

	return limit, used, true, nil
}
