package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// procStatStealField, procStatGuestField and procStatGuestNiceField are
// 0-based indices among /proc/stat's cpu line fields (user nice system
// idle iowait irq softirq STEAL GUEST GUEST_NICE).
const (
	procStatStealField     = 7
	procStatGuestField     = 8
	procStatGuestNiceField = 9
)

// sampleSteal fills CPU steal time from /proc/stat's first "cpu " line --
// host-wide: the hypervisor steals cycles from the HOST's CPUs, not from
// one cgroup, so there is no per-pod reading to take (RFC-0020 amendment
// §14). It is a delta of steal jiffies over a delta of total jiffies across
// the sample gap, computed here the same way sampleCPU computes
// CPUPercentCore: the first sample has no gap yet, so it reports a measured
// zero (S3), never absent, as long as /proc/stat itself is readable.
func (c *ProcessCollector) sampleSteal(r *Resources, absent []string) []string {
	if !c.probes.procStat {
		return append(absent, SourceProcStat)
	}

	steal, total, err := readProcStatCPU(filepath.Join(c.root, "proc/stat"))
	if err != nil {
		c.logOnce(SourceProcStat, err)
		return append(absent, SourceProcStat)
	}

	var percent float64
	if c.haveStealBaseline {
		dSteal := risenBy(c.lastStealJiffies, steal)
		dTotal := risenBy(c.lastTotalJiffies, total)
		if dTotal > 0 {
			percent = clamp(float64(dSteal)/float64(dTotal)*100, 0, 100)
		}
	}

	c.lastStealJiffies, c.lastTotalJiffies = steal, total
	c.haveStealBaseline = true

	r.CPUStealPercent = &percent
	return absent
}

// risenBy is how far a monotone counter moved from previous to current,
// and 0 when it moved backwards instead: a counter reset never happens for
// /proc/stat without a reboot, but a fabricated test tree can do it, and an
// unsigned subtraction the wrong way round reads as an astronomical rise.
func risenBy(previous, current uint64) uint64 {
	if current < previous {
		return 0
	}

	return current - previous
}

// readProcStatCPU parses /proc/stat's first line ("cpu  user nice system
// idle iowait irq softirq steal guest guest_nice") and returns the steal
// field and the sum of every field (the jiffy total the ratio is over).
func readProcStatCPU(path string) (steal, total uint64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}

	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "cpu ") && !strings.HasPrefix(line, "cpu\t") {
			continue
		}

		fields := strings.Fields(line)[1:] // drop the "cpu" label
		if len(fields) <= procStatStealField {
			return 0, 0, fmt.Errorf("resources: /proc/stat cpu line has %d field(s), want > %d", len(fields), procStatStealField)
		}

		for i, f := range fields {
			v, err := strconv.ParseUint(f, 10, 64)
			if err != nil {
				return 0, 0, fmt.Errorf("resources: parse /proc/stat field %d: %w", i, err)
			}

			// guest and guest_nice are excluded from the total: the kernel
			// already counts a guest VCPU's time inside user (or nice, for
			// guest_nice) — summing all ten fields would double-count it
			// and understate steal's true share of the total (finding 8).
			if i == procStatGuestField || i == procStatGuestNiceField {
				continue
			}

			total += v
			if i == procStatStealField {
				steal = v
			}
		}

		return steal, total, nil
	}

	if err := sc.Err(); err != nil {
		return 0, 0, err
	}

	return 0, 0, fmt.Errorf("resources: /proc/stat has no cpu line")
}
