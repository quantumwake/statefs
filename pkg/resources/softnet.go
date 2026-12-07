package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// procNetSoftnetDroppedField and procNetSoftnetTimeSqueezeField are the
// 0-based indices of /proc/net/softnet_stat's second and third hex
// columns -- one line per CPU, no header. Column 1 (index 0, "processed")
// and every column past index 2 are read by nothing here.
const (
	procNetSoftnetDroppedField     = 1
	procNetSoftnetTimeSqueezeField = 2
)

// sampleSoftnet fills the two softnet counters from /proc/net/softnet_stat,
// summed over every CPU line -- HOST-WIDE: softnet_stat is a per-CPU kernel
// structure (the network stack's backlog processing), with no notion of
// cgroup, pod or network namespace at all, unlike every other reader in
// this file (RFC-0020 amendment §15, D-R14).
func (c *ProcessCollector) sampleSoftnet(r *Resources, absent []string) []string {
	if !c.probes.procNetSoftnet {
		return append(absent, SourceProcNetSoftnet)
	}

	dropped, timeSqueeze, err := readSoftnetStat(filepath.Join(c.root, "proc/net/softnet_stat"))
	if err != nil {
		c.logOnce(SourceProcNetSoftnet, err)
		return append(absent, SourceProcNetSoftnet)
	}

	r.SoftnetDropped = &dropped
	r.SoftnetTimeSqueeze = &timeSqueeze
	return absent
}

// readSoftnetStat sums /proc/net/softnet_stat's dropped and time_squeeze
// hex columns over every CPU line.
func readSoftnetStat(path string) (dropped, timeSqueeze int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}

	defer f.Close()

	var droppedSum, squeezeSum uint64
	sawLine := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) <= procNetSoftnetTimeSqueezeField {
			continue
		}

		drop, perr := strconv.ParseUint(fields[procNetSoftnetDroppedField], 16, 64)
		if perr != nil {
			return 0, 0, fmt.Errorf("resources: parse /proc/net/softnet_stat dropped column: %w", perr)
		}

		squeeze, perr := strconv.ParseUint(fields[procNetSoftnetTimeSqueezeField], 16, 64)
		if perr != nil {
			return 0, 0, fmt.Errorf("resources: parse /proc/net/softnet_stat time_squeeze column: %w", perr)
		}

		droppedSum += drop
		squeezeSum += squeeze
		sawLine = true
	}

	if err := sc.Err(); err != nil {
		return 0, 0, err
	}

	if !sawLine {
		return 0, 0, fmt.Errorf("resources: %s has no CPU lines", path)
	}

	return clampUint64ToInt64(droppedSum), clampUint64ToInt64(squeezeSum), nil
}
