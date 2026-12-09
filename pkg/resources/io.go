package resources

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// sampleIO fills open file descriptors and cumulative read/write bytes and
// operations -- both Linux-only (/proc), D-R3 absent elsewhere.
func (c *ProcessCollector) sampleIO(r *Resources, absent []string) []string {
	absent = c.sampleOpenFDs(r, absent)
	absent = c.sampleProcIO(r, absent)
	return absent
}

func (c *ProcessCollector) sampleOpenFDs(r *Resources, absent []string) []string {
	if !c.probes.procFD {
		return append(absent, SourceOpenFDs)
	}

	n, err := countOpenFileDescriptors(filepath.Join(c.root, "proc/self/fd"))
	if err != nil {
		c.logOnce(SourceOpenFDs, err)
		return append(absent, SourceOpenFDs)
	}

	r.OpenFileDescriptors = &n
	return absent
}

func (c *ProcessCollector) sampleProcIO(r *Resources, absent []string) []string {
	if !c.probes.procIO {
		return append(absent, SourceProcIO)
	}

	readBytes, writeBytes, readOps, writeOps, err := readProcIO(filepath.Join(c.root, "proc/self/io"))
	if err != nil {
		c.logOnce(SourceProcIO, err)
		return append(absent, SourceProcIO)
	}

	r.ReadBytes = &readBytes
	r.WriteBytes = &writeBytes
	r.ReadOps = &readOps
	r.WriteOps = &writeOps
	return absent
}

// countOpenFileDescriptors counts entries under /proc/self/fd.
func countOpenFileDescriptors(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}

	return len(entries), nil
}

// readProcIO parses /proc/self/io's "key: value" lines for the four
// counters this design carries: read_bytes/write_bytes (actual storage
// I/O) and syscr/syscw (read/write operation counts).
func readProcIO(path string) (readBytes, writeBytes, readOps, writeOps int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, 0, err
	}

	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		key, value, ok := splitProcIOLine(sc.Text())
		if !ok {
			continue
		}

		switch key {
		case "read_bytes":
			readBytes = value
		case "write_bytes":
			writeBytes = value
		case "syscr":
			readOps = value
		case "syscw":
			writeOps = value
		}
	}

	return readBytes, writeBytes, readOps, writeOps, sc.Err()
}

func splitProcIOLine(line string) (key string, value int64, ok bool) {
	parts := strings.SplitN(line, ":", 2)
	if len(parts) != 2 {
		return "", 0, false
	}

	v, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
	if err != nil {
		return "", 0, false
	}

	return strings.TrimSpace(parts[0]), v, true
}
