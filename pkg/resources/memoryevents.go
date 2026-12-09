package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
)

// sampleMemoryEvents fills OOM counts from cgroup v2's memory.events, read
// from the member's OWN resolved cgroup directory (finding 2): cumulative
// counts of the cgroup's lifetime, so the SAMPLER -- not the collector --
// turns a rise into an event (RFC-0020 amendment §14, cluster/pkg/api's
// heartbeat handling). oom_kill (a task was actually killed) stays an
// unconditional ERROR event; oom (reclaim failed and the kernel entered the
// OOM path, whether or not it ended in a kill) is the rate-limited WARN
// event (finding 3) -- max (memory_limit_hits) earns neither: it rises
// every time usage merely REACHES the limit, which a healthy member sitting
// at its cgroup ceiling with reclaim succeeding does continuously, so it
// stays a reading only, never an event.
func (c *ProcessCollector) sampleMemoryEvents(r *Resources, absent []string) []string {
	if !c.probes.cgroupMemoryEvents {
		return append(absent, SourceCgroupMemoryEvents)
	}

	oomKills, oomEvents, limitHits, err := readCgroupMemoryEvents(c.probes.cgroupDir)
	if err != nil {
		c.logOnce(SourceCgroupMemoryEvents, err)
		return append(absent, SourceCgroupMemoryEvents)
	}

	r.MemoryOOMKills = &oomKills
	r.MemoryOOMEvents = &oomEvents
	r.MemoryLimitHits = &limitHits
	return absent
}

// readCgroupMemoryEvents parses memory.events' "key value" lines: oom_kill
// (a task in the cgroup was OOM-killed), oom (usage reached the limit and
// reclaim failed -- the kernel invoked the OOM path, whether or not a kill
// followed) and max (usage merely reached memory.max; reclaim may well have
// succeeded). dir is the member's own resolved cgroup directory, not
// necessarily the cgroup mount root (finding 2).
func readCgroupMemoryEvents(dir string) (oomKills, oomEvents, limitHits int64, err error) {
	f, err := os.Open(filepath.Join(dir, "memory.events"))
	if err != nil {
		return 0, 0, 0, err
	}

	defer f.Close()

	sawOOMKill, sawOOM, sawMax := false, false, false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, value, ok := splitCgroupStatLine(sc.Text())
		if !ok {
			continue
		}

		switch key {
		case "oom_kill":
			oomKills = value
			sawOOMKill = true
		case "oom":
			oomEvents = value
			sawOOM = true
		case "max":
			limitHits = value
			sawMax = true
		}
	}

	if err := sc.Err(); err != nil {
		return 0, 0, 0, err
	}

	if !sawOOMKill || !sawOOM || !sawMax {
		return 0, 0, 0, fmt.Errorf("resources: memory.events missing oom_kill, oom or max")
	}

	return oomKills, oomEvents, limitHits, nil
}
