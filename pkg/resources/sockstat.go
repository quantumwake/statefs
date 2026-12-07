package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// readSockstatTCPLine parses /proc/net/sockstat's "TCP:" line -- unlike
// netstat/snmp's header-then-value pairs, sockstat prints inline "key value
// key value ..." pairs on one line ("TCP: inuse 5 orphan 0 tw 3 alloc 8
// mem 4"). Only orphan and tw are read here; the rest (inuse, alloc, mem)
// have no consumer, the same reasoning /proc/net/dev's unread packet
// columns follow (D-R7).
func readSockstatTCPLine(path string) (map[string]int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || fields[0] != "TCP:" {
			continue
		}

		return sockstatPairs(fields[1:])
	}

	if err := sc.Err(); err != nil {
		return nil, err
	}

	return nil, fmt.Errorf("resources: %s has no TCP: line", path)
}

// sockstatPairs turns "key value key value ..." fields into a map. An odd
// field count or a value that will not parse is a malformed line -- the
// whole source goes absent, never a partially-filled map.
func sockstatPairs(fields []string) (map[string]int64, error) {
	if len(fields)%2 != 0 {
		return nil, fmt.Errorf("resources: /proc/net/sockstat TCP: line has an odd field count (%d)", len(fields))
	}

	result := make(map[string]int64, len(fields)/2)
	for i := 0; i < len(fields); i += 2 {
		v, err := strconv.ParseInt(fields[i+1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("resources: parse /proc/net/sockstat %s: %w", fields[i], err)
		}

		result[fields[i]] = v
	}

	return result, nil
}

// sampleSockstat fills the two TCP socket-count gauges from
// /proc/net/sockstat's "TCP:" line. orphan is sockets with no file
// descriptor left holding them (already past close(), still finishing
// teardown); tw is sockets in TIME_WAIT. Only tw is per pod (same
// network-namespace reasoning as /proc/net/dev) -- orphan is HOST-WIDE:
// measured on a 6.12 kernel, orphan (like alloc and mem, both unread) has
// no network-namespace scoping in the kernel's sockstat implementation, so
// every container on the host reads the same global count.
func (c *ProcessCollector) sampleSockstat(r *Resources, absent []string) []string {
	if !c.probes.procNetSockstat {
		return append(absent, SourceProcNetSockstat)
	}

	values, err := readSockstatTCPLine(filepath.Join(c.root, "proc/net/sockstat"))
	if err != nil {
		c.logOnce(SourceProcNetSockstat, err)
		return append(absent, SourceProcNetSockstat)
	}

	setFromKeyed(&r.TcpSocketsOrphaned, values, "orphan")
	setFromKeyed(&r.TcpSocketsTimeWait, values, "tw")
	return absent
}
