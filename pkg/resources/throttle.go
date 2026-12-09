package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// sampleThrottle fills CPU throttling from cgroup v2's cpu.stat, read from
// the member's OWN resolved cgroup directory (finding 2), never the mount
// root directly: how many enforcement periods have elapsed, how many of
// them the cgroup was throttled in, and for how long. Cumulative counters,
// reported raw -- the sampler derives cpu_throttled_ratio from the
// throttled-periods delta over the elapsed-periods delta (finding 1), never
// from throttled_usec over wall time, which sums across every CPU a
// multi-core member has and so can exceed one period's wall time many
// times over.
func (c *ProcessCollector) sampleThrottle(r *Resources, absent []string) []string {
	if !c.probes.cgroupCPUStat {
		return append(absent, SourceCgroupCPUStat)
	}

	elapsedPeriods, throttledPeriods, throttledNs, err := readCgroupCPUStat(c.probes.cgroupDir)
	if err != nil {
		c.logOnce(SourceCgroupCPUStat, err)
		return append(absent, SourceCgroupCPUStat)
	}

	r.CPUPeriods = &elapsedPeriods
	r.CPUThrottledPeriods = &throttledPeriods
	r.CPUThrottledNs = &throttledNs
	return absent
}

// readCgroupCPUStat parses cpu.stat's "key value" lines for nr_periods (the
// enforcement periods elapsed), nr_throttled (how many of those the cgroup
// was throttled in) and throttled_usec (cumulative throttled time,
// converted to nanoseconds to match every other *Ns field here). dir is the
// member's own resolved cgroup directory, not necessarily the cgroup mount
// root (finding 2).
func readCgroupCPUStat(dir string) (elapsedPeriods, throttledPeriods, throttledNs int64, err error) {
	f, err := os.Open(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return 0, 0, 0, err
	}

	defer f.Close()

	sawPeriods, sawThrottled, sawUsec := false, false, false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, value, ok := splitCgroupStatLine(sc.Text())
		if !ok {
			continue
		}

		switch key {
		case "nr_periods":
			elapsedPeriods = value
			sawPeriods = true
		case "nr_throttled":
			throttledPeriods = value
			sawThrottled = true
		case "throttled_usec":
			throttledNs = value * 1000
			sawUsec = true
		}
	}

	if err := sc.Err(); err != nil {
		return 0, 0, 0, err
	}

	if !sawPeriods || !sawThrottled || !sawUsec {
		return 0, 0, 0, fmt.Errorf("resources: cpu.stat missing nr_periods, nr_throttled or throttled_usec")
	}

	return elapsedPeriods, throttledPeriods, throttledNs, nil
}

// splitCgroupStatLine parses one "key value" line, the shape cpu.stat and
// memory.events both use (space-separated, unlike proc/self/io's "key:
// value").
func splitCgroupStatLine(line string) (key string, value int64, ok bool) {
	fields := strings.Fields(line)
	if len(fields) != 2 {
		return "", 0, false
	}

	v, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return "", 0, false
	}

	return fields[0], v, true
}
