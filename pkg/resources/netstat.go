package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// readKeyedSection parses a /proc/net/netstat- or /proc/net/snmp-shaped
// file: repeated header/value line pairs, each pair keyed by its own first
// token ("TcpExt:", "Tcp:", "Ip:", ...). It returns the FIRST pair whose key
// matches sectionKey, as a map from the header's column name to the value
// line's number in that column -- so a caller can look counters up by name
// rather than by position, and a name the running kernel does not print
// (an older kernel, a stripped-down /proc/net/netstat) is simply absent
// from the map rather than an error: only a STRUCTURAL problem (the section
// missing entirely, or a value column that will not parse) fails the read.
func readKeyedSection(path, sectionKey string) (map[string]int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	defer f.Close()

	var names []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || strings.TrimSuffix(fields[0], ":") != sectionKey {
			continue
		}

		if names == nil {
			names = fields[1:]
			continue
		}

		return keyedSectionValues(sectionKey, names, fields[1:])
	}

	if err := sc.Err(); err != nil {
		return nil, err
	}

	return nil, fmt.Errorf("resources: %s has no %q section", path, sectionKey)
}

// keyedSectionValues pairs a header line's column names with a value line's
// columns, by position. Fewer values than names, or a value that will not
// parse as an integer, is a malformed section -- the whole source goes
// absent, never a partially-filled map.
func keyedSectionValues(sectionKey string, names, values []string) (map[string]int64, error) {
	if len(values) < len(names) {
		return nil, fmt.Errorf("resources: %q section has %d value(s), want >= %d names", sectionKey, len(values), len(names))
	}

	result := make(map[string]int64, len(names))
	for i, name := range names {
		v, err := strconv.ParseInt(values[i], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("resources: parse %q section field %s: %w", sectionKey, name, err)
		}

		result[name] = v
	}

	return result, nil
}

// setFromKeyed points dst at name's value from a readKeyedSection (or
// sockstat) map when the running kernel printed that name, and leaves it
// nil -- absent for that field only, the source itself stays present --
// when it did not (RFC-0020 amendment §15's "missing name" parsing rule).
func setFromKeyed(dst **int64, values map[string]int64, name string) {
	v, ok := values[name]
	if !ok {
		return
	}

	*dst = &v
}

// sampleNetstat fills TCP counters from /proc/net/netstat's TcpExt section
// (per pod: like /proc/net/dev, this file reflects the caller's own network
// namespace). ListenOverflows/ListenDrops are the accept-queue overflow
// counters the sampler turns into tcp_listen_overflows_s; TCPBacklogDrop/
// PruneCalled/TCPRcvCollapsed are receive-buffer pressure; TCPTimeouts/
// TCPAbortOnTimeout are retransmit-timeout counters. All are cumulative,
// reported raw.
func (c *ProcessCollector) sampleNetstat(r *Resources, absent []string) []string {
	if !c.probes.procNetNetstat {
		return append(absent, SourceProcNetNetstat)
	}

	values, err := readKeyedSection(filepath.Join(c.root, "proc/net/netstat"), "TcpExt")
	if err != nil {
		c.logOnce(SourceProcNetNetstat, err)
		return append(absent, SourceProcNetNetstat)
	}

	setFromKeyed(&r.TcpListenOverflows, values, "ListenOverflows")
	setFromKeyed(&r.TcpListenDrops, values, "ListenDrops")
	setFromKeyed(&r.TcpBacklogDrops, values, "TCPBacklogDrop")
	setFromKeyed(&r.TcpPruneCalled, values, "PruneCalled")
	setFromKeyed(&r.TcpRcvCollapsed, values, "TCPRcvCollapsed")
	setFromKeyed(&r.TcpTimeouts, values, "TCPTimeouts")
	setFromKeyed(&r.TcpAbortOnTimeout, values, "TCPAbortOnTimeout")
	return absent
}

// sampleSnmpTCP fills TCP segment counters from /proc/net/snmp's Tcp
// section (per pod, same reasoning as netstat above). InSegs/OutSegs/
// RetransSegs/AttemptFails/EstabResets are cumulative, reported raw -- the
// sampler derives tcp_retransmit_ratio from RetransSegs over OutSegs.
// CurrEstab is a gauge (the kernel's own live count), copied through as-is.
func (c *ProcessCollector) sampleSnmpTCP(r *Resources, absent []string) []string {
	if !c.probes.procNetSnmp {
		return append(absent, SourceProcNetSnmp)
	}

	values, err := readKeyedSection(filepath.Join(c.root, "proc/net/snmp"), "Tcp")
	if err != nil {
		c.logOnce(SourceProcNetSnmp, err)
		return append(absent, SourceProcNetSnmp)
	}

	setFromKeyed(&r.TcpInSegs, values, "InSegs")
	setFromKeyed(&r.TcpOutSegs, values, "OutSegs")
	setFromKeyed(&r.TcpRetransSegs, values, "RetransSegs")
	setFromKeyed(&r.TcpAttemptFails, values, "AttemptFails")
	setFromKeyed(&r.TcpEstabResets, values, "EstabResets")
	setFromKeyed(&r.TcpCurrentEstablished, values, "CurrEstab")
	return absent
}
