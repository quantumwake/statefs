package resources

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// sampleCPU fills the process CPU fields. PercentCore is a delta over wall
// clock since the previous sample (zero on the first sample -- a measured
// zero over a zero-width window, S3, not an absent reading); PercentLimit
// is the same delta expressed against the cgroup v2 quota, when one is
// configured.
func (c *ProcessCollector) sampleCPU(r *Resources, absent []string) []string {
	cpuNanos := c.processCPUTime()
	wallNanos := r.SampledAt.UnixNano()

	if c.lastWall != 0 {
		dtWall := wallNanos - c.lastWall
		if dtWall > 0 {
			frac := float64(cpuNanos-c.lastCPUNanos) / float64(dtWall)
			// Clamped to [0, 100*NumCPU]: a counter that went backwards
			// (a getrusage failure reading zero) must not chart as
			// negative, and a wall clock that stepped backwards must not
			// chart more CPU than the machine physically has.
			r.CPUPercentCore = clamp(frac*100, 0, 100*float64(r.NumCPU))
		}
	}

	c.lastWall, c.lastCPUNanos = wallNanos, cpuNanos

	if !c.probes.cgroupCPU {
		return append(absent, SourceCgroupCPU)
	}

	limitCores, ok, err := readCgroupCPULimit(c.probes.cgroupDir)
	if err != nil {
		c.logOnce(SourceCgroupCPU, err)
		return append(absent, SourceCgroupCPU)
	}

	if !ok {
		// The quota file reads "max" -- no limit configured. A legitimate
		// reading, not an error; still absent (no ratio is meaningful).
		return append(absent, SourceCgroupCPU)
	}

	// CPUPercentCore is already percent-of-one-core (100 = one core); the
	// quota is limitCores cores, so dividing by it expresses the same
	// usage as a percentage of what the quota allows. It inherits
	// CPUPercentCore's clamp: bounded above by 100*NumCPU/limitCores,
	// which is the most a quota-limited process can physically burn in a
	// window, and never negative.
	limit := r.CPUPercentCore / limitCores
	r.CPUPercentLimit = &limit
	return absent
}

// clamp bounds v to [lo, hi]. A measurement built from two counters and a
// clock can land outside its own physical range when either goes
// backwards; charting that is worse than charting the boundary.
func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}

	if v > hi {
		return hi
	}

	return v
}

// processCPUNanos returns cumulative process CPU time (user+sys) in
// nanoseconds -- the same getrusage shape as
// pkg/engine/metrics/metrics.go:267-278.
func processCPUNanos() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}

	u := time.Duration(ru.Utime.Sec)*time.Second + time.Duration(ru.Utime.Usec)*time.Microsecond
	s := time.Duration(ru.Stime.Sec)*time.Second + time.Duration(ru.Stime.Usec)*time.Microsecond

	return int64(u + s)
}

// readCgroupCPULimit reads cgroup v2's cpu.max ("$quota $period", or "max
// $period" for no limit) from dir -- the member's OWN resolved cgroup
// directory (finding 2), never the mount root directly -- and returns the
// limit in fractional cores. ok=false, err=nil means "max" -- no limit
// configured, not a failure.
func readCgroupCPULimit(dir string) (limitCores float64, ok bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
	if err != nil {
		return 0, false, err
	}

	fields := strings.Fields(string(raw))
	if len(fields) == 0 || fields[0] == "max" {
		return 0, false, nil
	}

	quota, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return 0, false, err
	}

	period := int64(100000)
	if len(fields) > 1 {
		if p, perr := strconv.ParseInt(fields[1], 10, 64); perr == nil && p > 0 {
			period = p
		}
	}

	if period <= 0 || quota <= 0 {
		return 0, false, nil
	}

	return float64(quota) / float64(period), true, nil
}
