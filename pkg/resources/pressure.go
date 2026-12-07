package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// psiLine is one PSI file's "some" or "full" line: the avg10 the console's
// tiles show, and the cumulative total (microseconds) the sampler derives
// pressure_*_some from (finding 5) -- avg10 is a kernel-smoothed average
// good for a snapshot, never for a rate; total is the raw stall clock a
// delta over two readings turns into one.
type psiLine struct {
	avg10   float64
	totalUs int64
}

// psiReading is one PSI file's two lines: the "some" line the kernel always
// prints, and the "full" line it sometimes does not.
type psiReading struct {
	some psiLine
	full *psiLine
}

// samplePressure fills pressure stall information from cgroup v2's
// cpu.pressure, memory.pressure and io.pressure, read from the member's OWN
// resolved cgroup directory (finding 2), never the mount root directly --
// PER CONTAINER, the member's own cgroup, which is the whole reason these
// are worth carrying where a load average is not (RFC-0020 amendment §14,
// D-R6). The kernel's own avg10 and total numbers, unmodified.
//
// All three files must exist for the source to be present at all -- a
// cgroup hierarchy either has PSI accounting or it does not. cpu.pressure
// alone is allowed to omit its "full" line: "full" means every runnable
// task stalled at once, which is not a state the CPU scheduler can put a
// cgroup in, and several kernels therefore never write one (S10). memory
// and io.pressure always print both, so a missing "full" line there is a
// malformed source, not a legitimate omission.
func (c *ProcessCollector) samplePressure(r *Resources, absent []string) []string {
	if !c.probes.cgroupPressure {
		return append(absent, SourcePSI)
	}

	cpu, err := readPressureFile(filepath.Join(c.probes.cgroupDir, "cpu.pressure"))
	if err != nil {
		c.logOnce(SourcePSI, err)
		return append(absent, SourcePSI)
	}

	memory, err := readPressureFile(filepath.Join(c.probes.cgroupDir, "memory.pressure"))
	if err != nil {
		c.logOnce(SourcePSI, err)
		return append(absent, SourcePSI)
	}

	io, err := readPressureFile(filepath.Join(c.probes.cgroupDir, "io.pressure"))
	if err != nil {
		c.logOnce(SourcePSI, err)
		return append(absent, SourcePSI)
	}

	if memory.full == nil || io.full == nil {
		c.logOnce(SourcePSI, fmt.Errorf("resources: memory.pressure or io.pressure has no \"full\" line"))
		return append(absent, SourcePSI)
	}

	pressure := &Pressure{
		CPUSomeAvg10:      cpu.some.avg10,
		CPUSomeTotalUs:    cpu.some.totalUs,
		MemorySomeAvg10:   memory.some.avg10,
		MemorySomeTotalUs: memory.some.totalUs,
		MemoryFullAvg10:   memory.full.avg10,
		MemoryFullTotalUs: memory.full.totalUs,
		IOSomeAvg10:       io.some.avg10,
		IOSomeTotalUs:     io.some.totalUs,
		IOFullAvg10:       io.full.avg10,
		IOFullTotalUs:     io.full.totalUs,
	}

	if cpu.full != nil {
		fullAvg10 := cpu.full.avg10
		fullTotalUs := cpu.full.totalUs
		pressure.CPUFullAvg10 = &fullAvg10
		pressure.CPUFullTotalUs = &fullTotalUs
	}

	r.Pressure = pressure
	return absent
}

// readPressureFile parses one PSI file's "some ..." and "full ..." lines,
// each "avg10=X avg60=Y avg300=Z total=N" (N is cumulative microseconds). A
// missing "full" line reads back as a nil full -- whether that is
// legitimate is the caller's policy, not this parser's.
func readPressureFile(path string) (psiReading, error) {
	f, err := os.Open(path)
	if err != nil {
		return psiReading{}, err
	}

	defer f.Close()

	var reading psiReading
	sawSome := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		values, ok, perr := parsePSILine(line)
		if perr != nil {
			return psiReading{}, perr
		}

		if !ok {
			continue
		}

		if strings.HasPrefix(line, "some ") {
			reading.some = values
			sawSome = true
			continue
		}

		full := values
		reading.full = &full
	}

	if err := sc.Err(); err != nil {
		return psiReading{}, err
	}

	if !sawSome {
		return psiReading{}, fmt.Errorf("resources: %s has no \"some\" line", path)
	}

	return reading, nil
}

// parsePSILine extracts the avg10=X and total=N fields from one PSI line
// ("some avg10=0.00 avg60=0.00 avg300=0.00 total=0"). ok is false for a
// line that is neither "some" nor "full"; a line that IS one of those and
// is missing either field is malformed, and errors.
func parsePSILine(line string) (values psiLine, ok bool, err error) {
	if !strings.HasPrefix(line, "some ") && !strings.HasPrefix(line, "full ") {
		return psiLine{}, false, nil
	}

	sawAvg10, sawTotal := false, false
	for _, field := range strings.Fields(line) {
		if raw, found := strings.CutPrefix(field, "avg10="); found {
			v, perr := strconv.ParseFloat(raw, 64)
			if perr != nil {
				return psiLine{}, false, fmt.Errorf("resources: parse %q: %w", line, perr)
			}

			values.avg10 = v
			sawAvg10 = true
			continue
		}

		if raw, found := strings.CutPrefix(field, "total="); found {
			v, perr := strconv.ParseInt(raw, 10, 64)
			if perr != nil {
				return psiLine{}, false, fmt.Errorf("resources: parse %q: %w", line, perr)
			}

			values.totalUs = v
			sawTotal = true
		}
	}

	if !sawAvg10 || !sawTotal {
		return psiLine{}, false, fmt.Errorf("resources: line %q missing avg10 or total field", line)
	}

	return values, true, nil
}
