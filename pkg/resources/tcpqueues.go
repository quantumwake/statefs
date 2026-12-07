package resources

import (
	"bufio"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// procNetTCPStateField, procNetTCPQueuesField and procNetTCPInodeField are
// 0-based indices among /proc/net/tcp's (and tcp6's) whitespace-split
// columns: "sl local_address rem_address st tx_queue:rx_queue
// tr:tm->when retrnsmt uid timeout inode ...". tx_queue and rx_queue are
// one hex:hex column, not two. inode is the join key back to this
// process's own sockets (see ownSocketInodes): /proc/net/tcp is scoped to
// a NETWORK NAMESPACE, not to one process, so every container sharing this
// pod's namespace has rows in the same file, and without the join a
// sidecar's connections would pollute every sum and count below.
const (
	procNetTCPStateField  = 3
	procNetTCPQueuesField = 4
	procNetTCPInodeField  = 9
)

// TCP connection states this file's readers key rows on
// (include/net/tcp_states.h, the hex values /proc/net/tcp's st column
// prints).
const (
	tcpStateEstablished = "01"
	tcpStateCloseWait   = "08" // the leak signal: the peer closed and this side never called close()
	tcpStateListen      = "0A"
)

// tcpQueueTotals is the /proc/net/tcp[6] pass's result, restricted to the
// caller's own sockets: the queue-byte sums and the ESTABLISHED/CLOSE_WAIT
// row counts.
type tcpQueueTotals struct {
	txQueue, rxQueue       uint64
	established, closeWait int64
}

// maxSocketScanEntries bounds the /proc/self/fd links read (this
// process's own fd table) and, separately, the number of MATCHED own rows
// the /proc/net/tcp[6] pass accumulates. It is the cap Q21 names -- the
// one reading in this design whose cost grows with the member's own
// workload rather than with a fixed-size file. Past it the reader gives
// up and reports the whole source ABSENT rather than a partial sum,
// because a partial sum of a GAUGE is a wrong number, not a smaller one (a
// half-counted send queue reads as a member that is fine). 65536 is above
// any file-descriptor limit a member runs with, so the cap is a bound on
// the pathological case and inert in every ordinary one.
//
// Reviewer finding (2026-09-14): this cap used to count EVERY line of
// /proc/net/tcp[6], not just the ones that matched an own inode -- so a
// churning POD (many sockets belonging to OTHER containers sharing the
// namespace) could exhaust it and take this member's own reading absent,
// even though this member's own row count never came close. It now counts
// only matched own rows; maxNetnsLinesScanned below is the separate,
// higher ceiling on the raw line count.
const maxSocketScanEntries = 65536

// maxNetnsLinesScanned bounds the raw number of lines read out of
// /proc/net/tcp[6], matched or not. The
// netns-wide line count is unbounded work in the sense that a pod's
// namespace can hold any number of sockets belonging to sockets other
// than this member's own, but it is NOT the cap that protects this
// member's reading -- an unmatched line costs a field split and an inode
// lookup, not the hex parse and accumulation a matched one costs, so a
// much higher ceiling is enough to keep a corrupted or pathological file
// from scanning forever without punishing an ordinary busy pod.
const maxNetnsLinesScanned = 1 << 20 // 1,048,576

// errSocketScanTooLarge is what the socket-scan halves of the pass answer
// past maxSocketScanEntries (own /proc/self/fd links, or matched own rows
// in /proc/net/tcp[6]). errNetnsScanTooLarge is the separate answer past
// maxNetnsLinesScanned. Both travel the same route any other read error
// does: logged once, source named in absent, no field written.
var errSocketScanTooLarge = fmt.Errorf("resources: socket scan exceeded %d own entries (RFC-0020 §15 Q21)", maxSocketScanEntries)
var errNetnsScanTooLarge = fmt.Errorf("resources: /proc/net/tcp[6] exceeded %d lines (RFC-0020 §15 Q21)", maxNetnsLinesScanned)

// ownSocketInodes reads root's own /proc/self/fd directory and returns the
// set of socket inodes this process holds open, by following each fd's
// magic symlink with Stat: a socket fd resolves to fs.ModeSocket with the
// kernel's own inode on Stat_t.Ino, anything else (a pipe, a regular file,
// a directory) resolves to some other mode and is not a socket.
// /proc/net/tcp has no notion of "which process" a row belongs to; this is
// the only join key that does. Production entry point for
// ownSocketInodesStat below, wired to the real os.Stat.
func ownSocketInodes(root string) (map[uint64]bool, error) {
	return ownSocketInodesStat(root, os.Stat)
}

// ownSocketInodesStat is ownSocketInodes with stat injectable, so a test
// can prove a socket fd's mode+inode are read and a non-socket fd's mode
// is skipped, without a real kernel to Stat-follow a magic symlink into an
// actual socket (RFC-0020 §15).
//
// Reviewer finding (2026-09-14, measured on a 6.12 kernel): the previous
// version Lstat'd each entry first, on the theory that a non-socket fd
// could be skipped before paying a Readlink -- but every /proc/self/fd
// entry IS a symlink regardless of what it points at, so that pre-filter
// (fs.ModeSymlink|fs.ModeSocket) never actually excluded anything, and
// Readlink plus the "socket:[N]" string parse ran on every fd in the
// table (measured: 20,000 regular-file fds + 10,000 sockets -> 30,007
// readlinks, 65ms, two syscalls per fd). Stat -- which FOLLOWS the magic
// symlink -- reports a socket fd's mode as fs.ModeSocket directly and
// supplies its inode on Stat_t.Ino: one syscall, no string parsing, and a
// non-socket fd is skipped on the mode check alone.
func ownSocketInodesStat(root string, stat func(string) (fs.FileInfo, error)) (map[uint64]bool, error) {
	dir := filepath.Join(root, "proc/self/fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	if len(entries) > maxSocketScanEntries {
		return nil, errSocketScanTooLarge
	}

	inodes := make(map[uint64]bool, len(entries))
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())

		info, statErr := stat(path)
		if statErr != nil {
			continue // the fd closed between ReadDir and Stat -- not fatal
		}

		if info.Mode().Type()&fs.ModeSocket == 0 {
			continue
		}

		statT, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			continue // no Stat_t source on this platform -- nothing to join on
		}

		inodes[statT.Ino] = true
	}

	return inodes, nil
}

// readTCPQueues sums tx_queue/rx_queue and counts ESTABLISHED/CLOSE_WAIT
// rows over every socket line, in every path given, whose inode is in
// ownInodes -- /proc/net/tcp and /proc/net/tcp6 reflect the caller's own
// network namespace (per pod, same reasoning as /proc/net/dev), but every
// container sharing that namespace has rows in the same file, so ownInodes
// is what keeps a sidecar's sockets out of the result. A path that does not
// exist is skipped rather than failing the read: a member with IPv6
// disabled has no tcp6 file, and that is not a reason to report the whole
// source absent when tcp alone answers the question. The queue sums run
// over uint64 and are clamped to int64 only at the very end, so a single
// overflowing add cannot wrap negative first.
func readTCPQueues(paths []string, ownInodes map[uint64]bool) (tcpQueueTotals, error) {
	var total tcpQueueTotals
	sawAnyFile := false

	// matched and lines both run ACROSS every path (tcp then tcp6), not
	// reset per file -- a member split across both files must not be able
	// to scan up to the cap in each one and end up at twice the intended
	// bound.
	matched, lines := 0, 0

	for _, path := range paths {
		f, openErr := os.Open(path)
		if openErr != nil {
			if os.IsNotExist(openErr) {
				continue
			}

			return tcpQueueTotals{}, openErr
		}

		sawAnyFile = true
		fileTotal, newMatched, newLines, readErr := sumTCPQueueFile(f, ownInodes, matched, lines)
		f.Close()
		if readErr != nil {
			return tcpQueueTotals{}, readErr
		}
		matched, lines = newMatched, newLines

		total.txQueue += fileTotal.txQueue
		total.rxQueue += fileTotal.rxQueue
		total.established += fileTotal.established
		total.closeWait += fileTotal.closeWait
	}

	if !sawAnyFile {
		return tcpQueueTotals{}, fmt.Errorf("resources: none of %v exist", paths)
	}

	return total, nil
}

// sumTCPQueueFile sums one already-open /proc/net/tcp[6]'s tx_queue and
// rx_queue columns and counts its ESTABLISHED/CLOSE_WAIT rows, restricted
// to ownInodes: the header line and every row whose inode is not this
// process's own are skipped, and LISTEN sockets are excluded from the
// receive sum (a LISTEN socket's rx_queue is its accept backlog COUNT, not
// bytes).
//
// matchedIn and linesIn are the running counts from any file already
// scanned earlier in this pass (tcp before tcp6), so both caps apply
// across the whole pass, not reset per file; matchedOut/linesOut carry the
// updated counts back out the same way regardless of outcome. Two
// independent bounds apply: linesOut past
// maxNetnsLinesScanned fails the read with errNetnsScanTooLarge (the raw,
// possibly netns-wide, line count -- cheap per line, bounded high only to
// stop a corrupted or pathological file), and matchedOut past
// maxSocketScanEntries fails it with errSocketScanTooLarge (rows that are
// actually this process's own -- the count Q21's cap is meant to bound).
// Either failure reports a partial sum, which the caller must discard: a
// half-counted GAUGE is a wrong number, not a smaller one.
func sumTCPQueueFile(f *os.File, ownInodes map[uint64]bool, matchedIn, linesIn int) (total tcpQueueTotals, matchedOut, linesOut int, err error) {
	matchedOut, linesOut = matchedIn, linesIn

	sc := bufio.NewScanner(f)
	fileLine := 0
	for sc.Scan() {
		fileLine++
		if fileLine == 1 {
			continue // header
		}

		linesOut++
		if linesOut > maxNetnsLinesScanned {
			return tcpQueueTotals{}, matchedOut, linesOut, errNetnsScanTooLarge
		}

		fields := strings.Fields(sc.Text())
		if len(fields) <= procNetTCPInodeField {
			continue
		}

		inode, perr := strconv.ParseUint(fields[procNetTCPInodeField], 10, 64)
		if perr != nil || !ownInodes[inode] {
			continue
		}

		matchedOut++
		if matchedOut > maxSocketScanEntries {
			return tcpQueueTotals{}, matchedOut, linesOut, errSocketScanTooLarge
		}

		tx, rx, qerr := parseTCPQueuePair(fields[procNetTCPQueuesField])
		if qerr != nil {
			return tcpQueueTotals{}, matchedOut, linesOut, qerr
		}

		state := fields[procNetTCPStateField]
		total.txQueue += tx
		if state != tcpStateListen {
			total.rxQueue += rx
		}

		switch state {
		case tcpStateEstablished:
			total.established++
		case tcpStateCloseWait:
			total.closeWait++
		}
	}

	if err := sc.Err(); err != nil {
		return tcpQueueTotals{}, matchedOut, linesOut, err
	}

	return total, matchedOut, linesOut, nil
}

// parseTCPQueuePair splits one "tx_queue:rx_queue" column (both hex) into
// its two values.
func parseTCPQueuePair(column string) (tx, rx uint64, err error) {
	parts := strings.SplitN(column, ":", 2)
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("resources: /proc/net/tcp queue column %q is not tx:rx", column)
	}

	tx, err = strconv.ParseUint(parts[0], 16, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("resources: parse /proc/net/tcp tx_queue %q: %w", parts[0], err)
	}

	rx, err = strconv.ParseUint(parts[1], 16, 64)
	if err != nil {
		return 0, 0, fmt.Errorf("resources: parse /proc/net/tcp rx_queue %q: %w", parts[1], err)
	}

	return tx, rx, nil
}

// clampUint64ToInt64 caps a summed counter at math.MaxInt64 rather than
// wrapping negative: the sums in this package run over an unsigned type
// specifically so a single overflowing add cannot wrap, but Resources'
// fields are *int64 like every other counter in this package, so the
// final value must still fit.
func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}

	return int64(v)
}

// sampleTCPQueues fills the queue-byte gauges and the own-process
// connection-state gauges from one pass over /proc/net/tcp and
// /proc/net/tcp6, restricted to this process's own sockets (RFC-0020
// amendment §15, D-R13; own-socket join added 2026-09-14). Needs both procNetTCP (the sockets themselves) and procFD
// (/proc/self/fd, to know which inodes are this process's own) -- either
// missing reports the whole source absent, since without the join the
// sums would silently include every other container in the pod's network
// namespace.
//
// The scan itself runs only every tcpQueueSampleEvery-th sample (reviewer
// finding, 2026-09-14: measured at 35-44ms at 10,000 connections, about 2%
// of a core at the default 2s interval) -- the same cadence-and-cache
// pattern sampleDisk uses for statfs, applied here because this reading's
// cost scales with the member's own connection count rather than a
// fixed-size file. Every sample in between serves the last successful
// reading, still honest (queue depth and connection-state counts do not
// usually swing wildly inside one cadence window); a scan that fails makes
// the reading absent until the NEXT cadence tick, never retried on every
// off-cadence sample.
func (c *ProcessCollector) sampleTCPQueues(r *Resources, absent []string) []string {
	due := c.tcpQueueTick%tcpQueueSampleEvery == 0
	c.tcpQueueTick++

	if !due {
		if !c.lastTCPQueueOK {
			return append(absent, SourceProcNetTCP)
		}

		send, receive := c.lastTCPQueue.send, c.lastTCPQueue.receive
		established, closeWait := c.lastTCPQueue.establishedOwn, c.lastTCPQueue.closeWait
		sampledAt := c.lastTCPQueue.sampledAt
		r.TcpSendQueueBytes = &send
		r.TcpReceiveQueueBytes = &receive
		r.TcpSocketsEstablishedOwn = &established
		r.TcpSocketsCloseWait = &closeWait
		r.TcpQueuesSampledAt = &sampledAt
		return absent
	}

	if !c.probes.procNetTCP || !c.probes.procFD {
		c.lastTCPQueueOK = false
		return append(absent, SourceProcNetTCP)
	}

	ownInodes, err := c.scanOwnSockets(c.root)
	if err != nil {
		c.logOnce(SourceProcNetTCP, err)
		c.lastTCPQueueOK = false
		return append(absent, SourceProcNetTCP)
	}

	paths := []string{
		filepath.Join(c.root, "proc/net/tcp"),
		filepath.Join(c.root, "proc/net/tcp6"),
	}

	totals, err := c.readTCPQueuesFn(paths, ownInodes)
	if err != nil {
		c.logOnce(SourceProcNetTCP, err)
		c.lastTCPQueueOK = false
		return append(absent, SourceProcNetTCP)
	}

	send := clampUint64ToInt64(totals.txQueue)
	receive := clampUint64ToInt64(totals.rxQueue)
	established := totals.established
	closeWait := totals.closeWait

	c.lastTCPQueue.send, c.lastTCPQueue.receive = send, receive
	c.lastTCPQueue.establishedOwn, c.lastTCPQueue.closeWait = established, closeWait
	c.lastTCPQueue.sampledAt = r.SampledAt
	c.lastTCPQueueOK = true

	sampledAt := c.lastTCPQueue.sampledAt
	r.TcpSendQueueBytes = &send
	r.TcpReceiveQueueBytes = &receive
	r.TcpSocketsEstablishedOwn = &established
	r.TcpSocketsCloseWait = &closeWait
	r.TcpQueuesSampledAt = &sampledAt
	return absent
}
