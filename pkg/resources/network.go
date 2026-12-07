package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// procNetDev* are 0-based indices among /proc/net/dev's per-interface
// fields, after the "iface:" column:
// rx_bytes rx_packets rx_errs rx_drop rx_fifo rx_frame rx_compressed
// rx_multicast tx_bytes tx_packets tx_errs tx_drop tx_fifo tx_colls
// tx_carrier tx_compressed. Only the columns the amendment's fields name
// are carried: rx_packets, rx_frame/compressed/multicast and every tx
// column past tx_drop are read by nothing -- the original build already
// found that a wire field with no reader drifts wrong unnoticed (D-R7),
// and the 2026-09-14 amendment adds exactly the five drop/error/fifo
// counters listed there, no more.
const (
	procNetDevRxBytesField    = 0
	procNetDevRxErrsField     = 2
	procNetDevRxDropField     = 3
	procNetDevRxFifoField     = 4
	procNetDevTxBytesField    = 8
	procNetDevTxErrsField     = 10
	procNetDevTxDropField     = 11
	procNetDevMinFieldsToRead = 12 // one past tx_drop
)

// netDevCounters is one sample's sum, across every interface but lo, of
// /proc/net/dev's byte, drop, error and (receive-only) fifo counters.
type netDevCounters struct {
	rxBytes, txBytes     int64
	rxDropped, txDropped int64
	rxErrors, txErrors   int64
	rxFifo               int64
}

// sampleNetwork fills cumulative network counters from /proc/net/dev,
// summed over every interface but lo -- per POD, since /proc/net/dev
// reflects the caller's own network namespace, and under Kubernetes every
// container in a pod shares that one namespace (RFC-0020 amendment §14,
// extended §15 for drops/errors/fifo). Reported raw; the sampler derives
// network_bytes_s and network_drops_s from the deltas over the sample gap.
func (c *ProcessCollector) sampleNetwork(r *Resources, absent []string) []string {
	if !c.probes.procNetDev {
		return append(absent, SourceProcNetDev)
	}

	counters, err := readProcNetDev(filepath.Join(c.root, "proc/net/dev"))
	if err != nil {
		c.logOnce(SourceProcNetDev, err)
		return append(absent, SourceProcNetDev)
	}

	r.NetworkRxBytes = &counters.rxBytes
	r.NetworkTxBytes = &counters.txBytes
	r.NetworkRxDropped = &counters.rxDropped
	r.NetworkTxDropped = &counters.txDropped
	r.NetworkRxErrors = &counters.rxErrors
	r.NetworkTxErrors = &counters.txErrors
	r.NetworkRxFifo = &counters.rxFifo
	return absent
}

// readProcNetDev parses /proc/net/dev's two header lines then one line per
// interface ("iface: n n n ..."), summing every interface except lo (the
// loopback counters are self-traffic, not network use).
func readProcNetDev(path string) (netDevCounters, error) {
	f, err := os.Open(path)
	if err != nil {
		return netDevCounters{}, err
	}

	defer f.Close()

	var total netDevCounters
	sc := bufio.NewScanner(f)
	line := 0
	for sc.Scan() {
		line++
		if line <= 2 {
			continue // the two header lines
		}

		iface, fields, ok := splitProcNetDevLine(sc.Text())
		if !ok || iface == "lo" {
			continue
		}

		counters, perr := parseProcNetDevCounters(fields)
		if perr != nil {
			return netDevCounters{}, perr
		}

		total.rxBytes += counters.rxBytes
		total.txBytes += counters.txBytes
		total.rxDropped += counters.rxDropped
		total.txDropped += counters.txDropped
		total.rxErrors += counters.rxErrors
		total.txErrors += counters.txErrors
		total.rxFifo += counters.rxFifo
	}

	if err := sc.Err(); err != nil {
		return netDevCounters{}, err
	}

	return total, nil
}

// splitProcNetDevLine splits one interface line ("  eth0: 123 4 0 ...")
// into its interface name and the fields after the colon.
func splitProcNetDevLine(line string) (iface string, fields []string, ok bool) {
	parts := strings.SplitN(line, ":", 2)
	if len(parts) != 2 {
		return "", nil, false
	}

	return strings.TrimSpace(parts[0]), strings.Fields(parts[1]), true
}

// parseProcNetDevCounters reads one interface line's byte, drop, error and
// receive-fifo counters, leaving every other column (packet counts, frame,
// compressed, multicast, collisions, carrier, transmit fifo) unparsed --
// nothing reads them, and a value this parser cannot make sense of in a
// column nobody uses is not a reason to drop the whole source.
func parseProcNetDevCounters(fields []string) (netDevCounters, error) {
	if len(fields) < procNetDevMinFieldsToRead {
		return netDevCounters{}, fmt.Errorf("resources: /proc/net/dev line has %d field(s), want >= %d", len(fields), procNetDevMinFieldsToRead)
	}

	var c netDevCounters
	for _, field := range []struct {
		index int
		into  *int64
	}{
		{procNetDevRxBytesField, &c.rxBytes},
		{procNetDevRxErrsField, &c.rxErrors},
		{procNetDevRxDropField, &c.rxDropped},
		{procNetDevRxFifoField, &c.rxFifo},
		{procNetDevTxBytesField, &c.txBytes},
		{procNetDevTxErrsField, &c.txErrors},
		{procNetDevTxDropField, &c.txDropped},
	} {
		v, perr := strconv.ParseInt(fields[field.index], 10, 64)
		if perr != nil {
			return netDevCounters{}, fmt.Errorf("resources: parse /proc/net/dev field %d: %w", field.index, perr)
		}

		*field.into = v
	}

	return c, nil
}
