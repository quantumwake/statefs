package resources

// RFC-0020 §15 amendment (2026-09-14): network queues, drops, retransmits,
// connections. Each new probe gets its own claim against a fabricated
// /proc tree, the same way the §14 amendment's probes are proven in
// amendment_test.go, plus one test proving the whole batch is named absent
// together when /proc/net is missing.

import (
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestNetDevReadsDropsErrorsAndFifo pins /proc/net/dev's drop/error/fifo
// columns (extending the existing byte-counter read) and the "skip lo"
// rule those new counters inherit.
func TestNetDevReadsDropsErrorsAndFifo(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/dev"), ""+
		"Inter-|   Receive                                                |  Transmit\n"+
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n"+
		"    lo: 1000      10 999999 999999 999999     0          0         0     1000      10 999999 999999    0     0       0          0\n"+
		"  eth0: 5000      50    2    3    4     0          0         0     3000      30    5    6    0     0       0          0\n"+
		"  eth1: 2000      20   10   20   30     0          0         0     1000      10   40   50    0     0       0          0\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	cases := []struct {
		name string
		got  *int64
		want int64
	}{
		{"rx dropped", r.NetworkRxDropped, 3 + 20},
		{"tx dropped", r.NetworkTxDropped, 6 + 50},
		{"rx errors", r.NetworkRxErrors, 2 + 10},
		{"tx errors", r.NetworkTxErrors, 5 + 40},
		{"rx fifo", r.NetworkRxFifo, 4 + 30},
	}
	for _, tc := range cases {
		if tc.got == nil || *tc.got != tc.want {
			t.Fatalf("%s = %v, want %d (eth0+eth1, lo excluded despite its huge counters)", tc.name, tc.got, tc.want)
		}
	}
}

// TestNetDevMalformedColumnFailsWholeSource pins the rule that keeps a
// cumulative sum honest: one unparseable column fails the WHOLE
// /proc/net/dev reading, naming the source, rather than summing the
// interfaces that did parse. A partial sum of a cumulative counter reads
// as a DROP on the next sample, which the sampler's restart clamp then
// turns into a confident zero -- "no drops" said about a member that is
// dropping.
func TestNetDevMalformedColumnFailsWholeSource(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/dev"), ""+
		"Inter-|   Receive                                                |  Transmit\n"+
		" face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed\n"+
		"  eth0: 5000      50    2    3    4     0          0         0     3000      30    5    6    0     0       0          0\n"+
		// eth1's rx_drop column is not a number.
		"  eth1: 2000      20   10    ?   30     0          0         0     1000      10   40   50    0     0       0          0\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if !slices.Contains(r.Absent, SourceProcNetDev) {
		t.Fatalf("absent = %v, want proc_net_dev named (one malformed column fails the whole source)", r.Absent)
	}

	for _, f := range []struct {
		name string
		got  *int64
	}{
		{"network_rx_bytes", r.NetworkRxBytes},
		{"network_rx_dropped", r.NetworkRxDropped},
		{"network_tx_dropped", r.NetworkTxDropped},
	} {
		if f.got != nil {
			t.Fatalf("%s = %v, want nil (eth0's half of the sum is not a reading)", f.name, *f.got)
		}
	}
}

// TestNetstatShortValueLineIsAbsentSource pins the other half of I-8: a
// missing NAME costs one field, but a value line that does not reach its
// header's width is a MALFORMED section, and the whole source goes absent
// rather than pairing names with the wrong columns.
func TestNetstatShortValueLineIsAbsentSource(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/netstat"), ""+
		"TcpExt: ListenOverflows ListenDrops TCPBacklogDrop PruneCalled TCPRcvCollapsed TCPTimeouts TCPAbortOnTimeout\n"+
		"TcpExt: 7 8 9\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if !slices.Contains(r.Absent, SourceProcNetNetstat) {
		t.Fatalf("absent = %v, want proc_net_netstat named (value line shorter than its header)", r.Absent)
	}

	if r.TcpListenOverflows != nil {
		t.Fatalf("tcp listen overflows = %v, want nil (no field is read out of a malformed section)", *r.TcpListenOverflows)
	}
}

// TestNetstatMapsHeaderNamesToValues pins /proc/net/netstat's header/value
// line-pair parse for the TcpExt section: names matched to values by
// POSITION, not by which section (TcpExt vs IpExt) happens to come first.
func TestNetstatMapsHeaderNamesToValues(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/netstat"), ""+
		"TcpExt: SyncookiesSent ListenOverflows ListenDrops TCPBacklogDrop PruneCalled TCPRcvCollapsed TCPTimeouts TCPAbortOnTimeout\n"+
		"TcpExt: 0 7 8 9 10 11 12 13\n"+
		"IpExt: InNoRoutes InTruncatedPkts\n"+
		"IpExt: 1 2\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	cases := []struct {
		name string
		got  *int64
		want int64
	}{
		{"listen overflows", r.TcpListenOverflows, 7},
		{"listen drops", r.TcpListenDrops, 8},
		{"backlog drops", r.TcpBacklogDrops, 9},
		{"prune called", r.TcpPruneCalled, 10},
		{"rcv collapsed", r.TcpRcvCollapsed, 11},
		{"timeouts", r.TcpTimeouts, 12},
		{"abort on timeout", r.TcpAbortOnTimeout, 13},
	}
	for _, tc := range cases {
		if tc.got == nil || *tc.got != tc.want {
			t.Fatalf("%s = %v, want %d", tc.name, tc.got, tc.want)
		}
	}

	if slices.Contains(r.Absent, SourceProcNetNetstat) {
		t.Fatalf("proc_net_netstat reported absent despite a fake netstat file")
	}
}

// TestNetstatMissingNameIsAbsentFieldNotSource pins the parsing rule a
// running kernel that does not print one counter name must follow: that
// ONE field goes absent (nil), but the source stays present and every
// OTHER field on the same line still reads out.
func TestNetstatMissingNameIsAbsentFieldNotSource(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/netstat"), ""+
		// TCPRcvCollapsed is missing from this kernel's TcpExt header.
		"TcpExt: ListenOverflows ListenDrops TCPBacklogDrop PruneCalled TCPTimeouts TCPAbortOnTimeout\n"+
		"TcpExt: 7 8 9 10 12 13\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.TcpRcvCollapsed != nil {
		t.Fatalf("tcp rcv collapsed = %v, want nil (this kernel's TcpExt header carries no TCPRcvCollapsed)", *r.TcpRcvCollapsed)
	}

	if r.TcpListenOverflows == nil || *r.TcpListenOverflows != 7 {
		t.Fatalf("tcp listen overflows = %v, want 7 (a present name on the same line)", r.TcpListenOverflows)
	}

	if slices.Contains(r.Absent, SourceProcNetNetstat) {
		t.Fatalf("proc_net_netstat reported absent over one missing counter NAME -- the source itself is present")
	}
}

// TestSnmpTcpCounters pins /proc/net/snmp's Tcp section parse, including
// the negative MaxConn value (RFC 1213 defines -1 as "no limit", and the
// header/value pairing must not choke on a signed field it does not read).
func TestSnmpTcpCounters(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/snmp"), ""+
		"Ip: Forwarding DefaultTTL\n"+
		"Ip: 1 64\n"+
		"Tcp: RtoAlgorithm RtoMin RtoMax MaxConn ActiveOpens PassiveOpens AttemptFails EstabResets CurrEstab InSegs OutSegs RetransSegs InErrs OutRsts InCsumErrors\n"+
		"Tcp: 1 200 120000 -1 10 20 30 40 50 1000 2000 15 0 0 0\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	cases := []struct {
		name string
		got  *int64
		want int64
	}{
		{"in segs", r.TcpInSegs, 1000},
		{"out segs", r.TcpOutSegs, 2000},
		{"retrans segs", r.TcpRetransSegs, 15},
		{"attempt fails", r.TcpAttemptFails, 30},
		{"estab resets", r.TcpEstabResets, 40},
		{"current established", r.TcpCurrentEstablished, 50},
	}
	for _, tc := range cases {
		if tc.got == nil || *tc.got != tc.want {
			t.Fatalf("%s = %v, want %d", tc.name, tc.got, tc.want)
		}
	}

	if slices.Contains(r.Absent, SourceProcNetSnmp) {
		t.Fatalf("proc_net_snmp reported absent despite a fake snmp file")
	}
}

// TestSockstatOrphanAndTimeWait pins /proc/net/sockstat's inline "TCP: key
// value key value ..." parse.
func TestSockstatOrphanAndTimeWait(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/sockstat"), ""+
		"sockets: used 123\n"+
		"TCP: inuse 5 orphan 7 tw 9 alloc 12 mem 20\n"+
		"UDP: inuse 2\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.TcpSocketsOrphaned == nil || *r.TcpSocketsOrphaned != 7 {
		t.Fatalf("tcp sockets orphaned = %v, want 7", r.TcpSocketsOrphaned)
	}

	if r.TcpSocketsTimeWait == nil || *r.TcpSocketsTimeWait != 9 {
		t.Fatalf("tcp sockets time wait = %v, want 9", r.TcpSocketsTimeWait)
	}
}

// writeSocketFD symlinks one /proc/self/fd entry at a socket inode, the
// shape ownSocketInodes reads ("socket:[N]"). writeNonSocketFD symlinks one
// at something else, to prove it is ignored.
func writeSocketFD(t *testing.T, fdDir, name string, inode int) {
	t.Helper()

	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", fdDir, err)
	}

	if err := os.Symlink(fmt.Sprintf("socket:[%d]", inode), filepath.Join(fdDir, name)); err != nil {
		t.Fatalf("symlink %s/%s: %v", fdDir, name, err)
	}
}

func writeNonSocketFD(t *testing.T, fdDir, name, target string) {
	t.Helper()

	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", fdDir, err)
	}

	if err := os.Symlink(target, filepath.Join(fdDir, name)); err != nil {
		t.Fatalf("symlink %s/%s: %v", fdDir, name, err)
	}
}

// fakeFDStat is a synthetic fs.FileInfo standing in for what a real
// kernel's followed Stat reports on a /proc/self/fd/N magic symlink
// (RFC-0020 §15): a plain symlink in a
// fabricated tree under a temp directory cannot be Stat-followed into an
// actual socket the way a real kernel's magic symlink can (its target
// text, e.g. "socket:[100]", names no real file), so every test below
// that needs ownSocketInodesStat to see a socket goes through this fake
// instead of a real os.Stat.
type fakeFDStat struct {
	mode fs.FileMode
	ino  uint64
}

func (f fakeFDStat) Name() string       { return "" }
func (f fakeFDStat) Size() int64        { return 0 }
func (f fakeFDStat) Mode() fs.FileMode  { return f.mode }
func (f fakeFDStat) ModTime() time.Time { return time.Time{} }
func (f fakeFDStat) IsDir() bool        { return false }
func (f fakeFDStat) Sys() any           { return &syscall.Stat_t{Ino: f.ino} }

// fakeProcFDStat reads the raw target text of the fixture symlinks
// writeSocketFD and writeNonSocketFD write ("socket:[N]" or something
// else) and reports the fakeFDStat a real kernel's followed Stat would
// have reported for that fd, without needing the target to exist as an
// actual file. A fd entry that is not a symlink at all (this file's
// TestSocketSumsAbsentWithoutOwnFDs fixture, for instance) falls back to
// the real Lstat.
func fakeProcFDStat(path string) (fs.FileInfo, error) {
	target, readErr := os.Readlink(path)
	if readErr != nil {
		return os.Lstat(path)
	}

	rest, ok := strings.CutPrefix(target, "socket:[")
	if !ok {
		return fakeFDStat{mode: 0}, nil
	}

	rest, ok = strings.CutSuffix(rest, "]")
	if !ok {
		return fakeFDStat{mode: 0}, nil
	}

	inode, err := strconv.ParseUint(rest, 10, 64)
	if err != nil {
		return fakeFDStat{mode: 0}, nil
	}

	return fakeFDStat{mode: fs.ModeSocket, ino: inode}, nil
}

// withFakeSocketScan wires c's own-socket scan to fakeProcFDStat instead
// of production's real os.Stat, for tests whose fixture is a fabricated
// /proc/self/fd tree of plain symlinks (RFC-0020 §15; see
// fakeProcFDStat).
func withFakeSocketScan(c *ProcessCollector) *ProcessCollector {
	c.scanOwnSockets = func(root string) (map[uint64]bool, error) {
		return ownSocketInodesStat(root, fakeProcFDStat)
	}
	return c
}

// tcpLine renders one /proc/net/tcp[6] socket row with sl/local/rem/st/
// queues/inode at their documented positions, and enough trailing filler
// fields (tr:tm->when, retrnsmt, uid, timeout, then inode, then the fields
// past it) that a real kernel's line length is not a coincidence unique to
// this fixture.
func tcpLine(sl, local, rem, state, queues string, inode int) string {
	return fmt.Sprintf("%s %s %s %s %s 00:00000000 00000000 0 0 %d 1 0000000000000000 20 4 30 10 -1",
		sl, local, rem, state, queues, inode)
}

// TestTCPQueuesSumHexAndSkipListen pins three rules at once: tx_queue/
// rx_queue are hex, a LISTEN socket's rx_queue is excluded from the
// receive sum, and the whole pass is restricted to the CALLER's own
// sockets (joined by inode against /proc/self/fd) -- a foreign socket row
// with a huge queue must not leak into either sum, and its state
// (ESTABLISHED here) must not be counted either.
func TestTCPQueuesSumHexAndSkipListen(t *testing.T) {
	root := t.TempDir()
	fdDir := filepath.Join(root, "proc/self/fd")
	writeSocketFD(t, fdDir, "3", 100) // own, ESTABLISHED
	writeSocketFD(t, fdDir, "4", 101) // own, LISTEN
	writeNonSocketFD(t, fdDir, "5", "pipe:[55]")

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	writeFile(t, filepath.Join(root, "proc/net/tcp"), header+"\n"+
		tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "00000010:00000020", 100)+"\n"+
		tcpLine("1:", "0100007F:0051", "00000000:0000", tcpStateListen, "00000000:00000005", 101)+"\n"+
		// A FOREIGN socket (some other container in this pod's netns):
		// huge queues and an inode this process does not own.
		tcpLine("2:", "0100007F:0052", "00000000:0000", tcpStateEstablished, "FFFFFFFF:FFFFFFFF", 999)+"\n")

	c := withFakeSocketScan(newCollector(t.TempDir(), nil, root))
	r := c.sample(time.Now())

	if r.TcpSendQueueBytes == nil || *r.TcpSendQueueBytes != 0x10 {
		t.Fatalf("tcp send queue bytes = %v, want %d (0x10 from the owned ESTABLISHED row; the LISTEN row's tx is 0, the foreign row excluded)", r.TcpSendQueueBytes, 0x10)
	}

	if r.TcpReceiveQueueBytes == nil || *r.TcpReceiveQueueBytes != 0x20 {
		t.Fatalf("tcp receive queue bytes = %v, want %d (0x20 from the owned ESTABLISHED row; the owned LISTEN row's rx_queue is excluded, the foreign row excluded)", r.TcpReceiveQueueBytes, 0x20)
	}

	if r.TcpSocketsEstablishedOwn == nil || *r.TcpSocketsEstablishedOwn != 1 {
		t.Fatalf("tcp sockets established own = %v, want 1 (only the owned ESTABLISHED row; the foreign ESTABLISHED row is not this process's)", r.TcpSocketsEstablishedOwn)
	}

	if r.TcpSocketsCloseWait == nil || *r.TcpSocketsCloseWait != 0 {
		t.Fatalf("tcp sockets close wait = %v, want 0", r.TcpSocketsCloseWait)
	}

	if slices.Contains(r.Absent, SourceProcNetTCP) {
		t.Fatalf("proc_net_tcp reported absent despite a fake tcp file and fd tree")
	}
}

// TestTCPQueuesClampOnOverflow pins the overflow rule: sums run
// over uint64 (so a single field at uint64's own max does not wrap), and
// are clamped to int64's max only once, at the very end, since Resources'
// gauge fields are *int64 like every other counter in this package.
func TestTCPQueuesClampOnOverflow(t *testing.T) {
	root := t.TempDir()
	fdDir := filepath.Join(root, "proc/self/fd")
	writeSocketFD(t, fdDir, "3", 100)

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	writeFile(t, filepath.Join(root, "proc/net/tcp"), header+"\n"+
		tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "0000000000000001:FFFFFFFFFFFFFFFF", 100)+"\n")

	c := withFakeSocketScan(newCollector(t.TempDir(), nil, root))
	r := c.sample(time.Now())

	if r.TcpReceiveQueueBytes == nil || *r.TcpReceiveQueueBytes != math.MaxInt64 {
		t.Fatalf("tcp receive queue bytes = %v, want %d (clamped at int64's max, not wrapped negative)", r.TcpReceiveQueueBytes, int64(math.MaxInt64))
	}

	if r.TcpSendQueueBytes == nil || *r.TcpSendQueueBytes != 1 {
		t.Fatalf("tcp send queue bytes = %v, want 1 (unaffected by the receive column's overflow)", r.TcpSendQueueBytes)
	}
}

// TestSocketStateCounts pins the connection-state half of the same single
// pass (2026-09-14 design): ESTABLISHED (01) and
// CLOSE_WAIT (08) counted over the member's OWN sockets in BOTH
// /proc/net/tcp and /proc/net/tcp6, LISTEN (0A) counted as neither, and
// the two files summed into one pair of counts rather than the second
// file overwriting the first.
func TestSocketStateCounts(t *testing.T) {
	root := t.TempDir()
	fdDir := filepath.Join(root, "proc/self/fd")
	for i, inode := range []int{100, 101, 102, 200, 201} {
		writeSocketFD(t, fdDir, fmt.Sprint(3+i), inode)
	}

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	writeFile(t, filepath.Join(root, "proc/net/tcp"), header+"\n"+
		tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "00000001:00000002", 100)+"\n"+
		tcpLine("1:", "0100007F:0051", "00000000:0000", tcpStateCloseWait, "00000004:00000008", 101)+"\n"+
		tcpLine("2:", "0100007F:0052", "00000000:0000", tcpStateListen, "00000000:00000009", 102)+"\n")
	writeFile(t, filepath.Join(root, "proc/net/tcp6"), header+"\n"+
		tcpLine("0:", "00000000000000000000000001000000:0050", "00000000000000000000000000000000:0000", tcpStateEstablished, "00000010:00000020", 200)+"\n"+
		tcpLine("1:", "00000000000000000000000001000000:0051", "00000000000000000000000000000000:0000", tcpStateCloseWait, "00000040:00000080", 201)+"\n")

	c := withFakeSocketScan(newCollector(t.TempDir(), nil, root))
	r := c.sample(time.Now())

	if r.TcpSocketsEstablishedOwn == nil || *r.TcpSocketsEstablishedOwn != 2 {
		t.Fatalf("tcp sockets established own = %v, want 2 (one row in each of tcp and tcp6)", r.TcpSocketsEstablishedOwn)
	}

	if r.TcpSocketsCloseWait == nil || *r.TcpSocketsCloseWait != 2 {
		t.Fatalf("tcp sockets close wait = %v, want 2 (one row in each of tcp and tcp6; the LISTEN row is neither)", r.TcpSocketsCloseWait)
	}

	if r.TcpSendQueueBytes == nil || *r.TcpSendQueueBytes != 0x1+0x4+0x10+0x40 {
		t.Fatalf("tcp send queue bytes = %v, want %d (both files summed; the LISTEN row's tx is 0)", r.TcpSendQueueBytes, 0x1+0x4+0x10+0x40)
	}

	if r.TcpReceiveQueueBytes == nil || *r.TcpReceiveQueueBytes != 0x2+0x8+0x20+0x80 {
		t.Fatalf("tcp receive queue bytes = %v, want %d (both files summed; the LISTEN row's 0x9 backlog COUNT excluded)", r.TcpReceiveQueueBytes, 0x2+0x8+0x20+0x80)
	}
}

// TestSocketCountsOfZeroAreMeasuredNotAbsent pins D-R3's own boundary: a
// scan that SUCCEEDED and found no socket of its own reports zero, which
// is a measurement. Only a scan that could not run reports absent.
func TestSocketCountsOfZeroAreMeasuredNotAbsent(t *testing.T) {
	root := t.TempDir()
	writeNonSocketFD(t, filepath.Join(root, "proc/self/fd"), "3", "pipe:[55]")

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	writeFile(t, filepath.Join(root, "proc/net/tcp"), header+"\n"+
		// Someone else's socket, in this pod's namespace.
		tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateCloseWait, "00001000:00002000", 999)+"\n")

	c := withFakeSocketScan(newCollector(t.TempDir(), nil, root))
	r := c.sample(time.Now())

	for _, f := range []struct {
		name string
		got  *int64
	}{
		{"tcp_sockets_established_own", r.TcpSocketsEstablishedOwn},
		{"tcp_sockets_close_wait", r.TcpSocketsCloseWait},
		{"tcp_send_queue_bytes", r.TcpSendQueueBytes},
		{"tcp_receive_queue_bytes", r.TcpReceiveQueueBytes},
	} {
		if f.got == nil {
			t.Fatalf("%s = nil, want a measured 0 (the scan ran and this process owns no socket)", f.name)
		}

		if *f.got != 0 {
			t.Fatalf("%s = %d, want 0 (the only row belongs to another process in the namespace)", f.name, *f.got)
		}
	}

	if slices.Contains(r.Absent, SourceProcNetTCP) {
		t.Fatalf("absent = %v, want proc_net_tcp NOT named (the scan succeeded and counted zero)", r.Absent)
	}
}

// TestSocketSumsAbsentWithoutOwnFDs pins the deliberate refusal to fall
// back: without /proc/self/fd there is no way to tell this member's
// sockets from a sidecar's, and a namespace-wide sum would silently change
// what the number MEANS. The whole socket reading goes absent instead.
func TestSocketSumsAbsentWithoutOwnFDs(t *testing.T) {
	root := t.TempDir()
	// proc/self/fd exists (so the probe passes) but is a FILE, not a
	// directory -- the shape a sandbox that stubs /proc leaves behind.
	writeFile(t, filepath.Join(root, "proc/self/fd"), "not a directory\n")

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	writeFile(t, filepath.Join(root, "proc/net/tcp"), header+"\n"+
		tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "0000FFFF:0000FFFF", 100)+"\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if !slices.Contains(r.Absent, SourceProcNetTCP) {
		t.Fatalf("absent = %v, want proc_net_tcp named (no /proc/self/fd to join against)", r.Absent)
	}

	for _, f := range []struct {
		name string
		got  *int64
	}{
		{"tcp_send_queue_bytes", r.TcpSendQueueBytes},
		{"tcp_sockets_established_own", r.TcpSocketsEstablishedOwn},
	} {
		if f.got != nil {
			t.Fatalf("%s = %v, want nil (never the namespace-wide fallback)", f.name, *f.got)
		}
	}
}

// TestSoftnetSumsAllCPUs pins /proc/net/softnet_stat's per-CPU hex-column
// sum -- HOST-WIDE, so nothing here reads /proc/self/fd at all.
func TestSoftnetSumsAllCPUs(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/net/softnet_stat"), ""+
		"00000064 0000000a 00000003 00000000 00000000 00000000 00000000 00000000 00000000 00000000\n"+
		"00000032 00000005 00000002 00000000 00000000 00000000 00000000 00000000 00000000 00000000\n")

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if r.SoftnetDropped == nil || *r.SoftnetDropped != 0xa+0x5 {
		t.Fatalf("softnet dropped = %v, want %d (summed over both CPU lines)", r.SoftnetDropped, 0xa+0x5)
	}

	if r.SoftnetTimeSqueeze == nil || *r.SoftnetTimeSqueeze != 0x3+0x2 {
		t.Fatalf("softnet time squeeze = %v, want %d", r.SoftnetTimeSqueeze, 0x3+0x2)
	}
}

// TestNetworkSourcesAbsentWithoutProcNet proves every §15 source is named
// absent -- and its field(s) nil, never zero -- when /proc/net does not
// exist at all, the same claim TestNewSourcesAbsentWithoutCgroup makes for
// the §14 amendment.
func TestNetworkSourcesAbsentWithoutProcNet(t *testing.T) {
	root := t.TempDir() // empty -- no proc/net/* at all

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	wantAbsent := []string{
		SourceProcNetNetstat, SourceProcNetSnmp, SourceProcNetSockstat,
		SourceProcNetTCP, SourceProcNetSoftnet,
	}
	for _, source := range wantAbsent {
		if !slices.Contains(r.Absent, source) {
			t.Fatalf("absent = %v, want it to include %q", r.Absent, source)
		}
	}

	fields := []struct {
		name string
		got  *int64
	}{
		{"tcp_listen_overflows", r.TcpListenOverflows},
		{"tcp_current_established", r.TcpCurrentEstablished},
		{"tcp_sockets_orphaned", r.TcpSocketsOrphaned},
		{"tcp_send_queue_bytes", r.TcpSendQueueBytes},
		{"tcp_sockets_established_own", r.TcpSocketsEstablishedOwn},
		{"tcp_sockets_close_wait", r.TcpSocketsCloseWait},
		{"softnet_dropped", r.SoftnetDropped},
	}
	for _, f := range fields {
		if f.got != nil {
			t.Fatalf("%s = %v, want nil", f.name, *f.got)
		}
	}
}

// TestTCPQueuesSampledOnCadenceThenCached pins the every-fifth-sample
// own-socket scan cadence (RFC-0020 §15):
// measured at 35-44ms at 10,000 connections, the scan runs far less often
// than every sample, and the cached reading serves the off-cadence ones --
// the same pattern TestDiskSampledOnCadenceThenCached pins for statfs.
func TestTCPQueuesSampledOnCadenceThenCached(t *testing.T) {
	root := t.TempDir()
	fdDir := filepath.Join(root, "proc/self/fd")
	writeSocketFD(t, fdDir, "3", 100)

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	tcpPath := filepath.Join(root, "proc/net/tcp")
	writeFile(t, tcpPath, header+"\n"+
		tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "00000010:00000020", 100)+"\n")

	c := withFakeSocketScan(newCollector(t.TempDir(), nil, root))

	calls := 0
	realReadTCPQueues := c.readTCPQueuesFn
	c.readTCPQueuesFn = func(paths []string, ownInodes map[uint64]bool) (tcpQueueTotals, error) {
		calls++
		return realReadTCPQueues(paths, ownInodes)
	}

	first := c.sample(time.Now())
	if first.TcpSendQueueBytes == nil || *first.TcpSendQueueBytes != 0x10 || calls != 1 {
		t.Fatalf("first sample: tcp send queue bytes = %v after %d scan(s), want 0x10 after 1", first.TcpSendQueueBytes, calls)
	}

	// Change the underlying reading -- an off-cadence sample must keep
	// serving the FIRST reading, not the new one, and must not re-scan.
	writeFile(t, tcpPath, header+"\n"+
		tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "00000030:00000040", 100)+"\n")

	for i := 0; i < tcpQueueSampleEvery-1; i++ {
		next := c.sample(time.Now())
		if next.TcpSendQueueBytes == nil || *next.TcpSendQueueBytes != 0x10 {
			t.Fatalf("off-cadence sample %d: tcp send queue bytes = %v, want the cached 0x10", i+1, next.TcpSendQueueBytes)
		}
	}

	if calls != 1 {
		t.Fatalf("own-socket scan called %d times across one cadence window, want exactly 1", calls)
	}

	if fresh := c.sample(time.Now()); calls != 2 || fresh.TcpSendQueueBytes == nil || *fresh.TcpSendQueueBytes != 0x30 {
		t.Fatalf("the %dth sample: %d scan call(s), tcp send queue bytes = %v, want a fresh 0x30 after a 2nd scan", tcpQueueSampleEvery+1, calls, fresh.TcpSendQueueBytes)
	}
}

// TestTCPQueuesSampledAtStaysFixedAcrossCachedSamples pins the reviewer
// finding (2026-09-14): a cached reading (any sample between the own-socket
// pass's own tcpQueueSampleEvery-th ticks) must carry the sampled_at of the
// pass that actually produced it, not the CURRENT sample's time -- the bug
// this fixes showed a reading up to tcpQueueSampleEvery-1 samples old as
// though it had just been measured, because every field except the value
// itself was copied fresh.
func TestTCPQueuesSampledAtStaysFixedAcrossCachedSamples(t *testing.T) {
	root := t.TempDir()
	fdDir := filepath.Join(root, "proc/self/fd")
	writeSocketFD(t, fdDir, "3", 100)

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	writeFile(t, filepath.Join(root, "proc/net/tcp"), header+"\n"+
		tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "00000010:00000020", 100)+"\n")

	c := withFakeSocketScan(newCollector(t.TempDir(), nil, root))

	firstScanAt := time.Now()
	first := c.sample(firstScanAt)
	if first.TcpQueuesSampledAt == nil || !first.TcpQueuesSampledAt.Equal(firstScanAt) {
		t.Fatalf("first sample: tcp_queues_sampled_at = %v, want the scan's own time %v", first.TcpQueuesSampledAt, firstScanAt)
	}

	for i := 0; i < tcpQueueSampleEvery-1; i++ {
		cachedAt := firstScanAt.Add(time.Duration(i+1) * time.Second)
		next := c.sample(cachedAt)
		if next.TcpQueuesSampledAt == nil || !next.TcpQueuesSampledAt.Equal(firstScanAt) {
			t.Fatalf("off-cadence sample %d at %v: tcp_queues_sampled_at = %v, want it to stay fixed at the last real scan %v, not this sample's own time", i+1, cachedAt, next.TcpQueuesSampledAt, firstScanAt)
		}
	}

	secondScanAt := firstScanAt.Add(time.Duration(tcpQueueSampleEvery) * time.Second)
	fresh := c.sample(secondScanAt)
	if fresh.TcpQueuesSampledAt == nil || !fresh.TcpQueuesSampledAt.Equal(secondScanAt) {
		t.Fatalf("fresh sample: tcp_queues_sampled_at = %v, want the new scan's own time %v", fresh.TcpQueuesSampledAt, secondScanAt)
	}
}

// TestTCPQueuesCapCountsMatchedRowsOnly pins the finding
// (2026-09-14): the cap must count only rows that match this process's own
// inode, not every line in a churning pod's /proc/net/tcp. A namespace
// carrying far more FOREIGN rows than maxSocketScanEntries, but only a
// handful of this process's own, must still produce a reading -- the old
// per-line cap would have made the whole source absent instead.
func TestTCPQueuesCapCountsMatchedRowsOnly(t *testing.T) {
	root := t.TempDir()
	fdDir := filepath.Join(root, "proc/self/fd")
	writeSocketFD(t, fdDir, "3", 1)

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	var sb strings.Builder
	sb.WriteString(header + "\n")
	sb.WriteString(tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "00000010:00000020", 1) + "\n")
	// Far more foreign rows than maxSocketScanEntries, none of them this
	// process's own -- a churning pod's other containers.
	const foreignRows = maxSocketScanEntries + 5000
	for i := 0; i < foreignRows; i++ {
		sb.WriteString(tcpLine("1:", "0100007F:0051", "00000000:0000", tcpStateEstablished, "00000001:00000001", 1000+i) + "\n")
	}
	writeFile(t, filepath.Join(root, "proc/net/tcp"), sb.String())

	c := withFakeSocketScan(newCollector(t.TempDir(), nil, root))
	r := c.sample(time.Now())

	if slices.Contains(r.Absent, SourceProcNetTCP) {
		t.Fatalf("absent = %v, want proc_net_tcp NOT named (only 1 of %d rows is this process's own, well under the cap)", r.Absent, foreignRows+1)
	}

	if r.TcpSendQueueBytes == nil || *r.TcpSendQueueBytes != 0x10 {
		t.Fatalf("tcp send queue bytes = %v, want 0x10 (the one owned row)", r.TcpSendQueueBytes)
	}
}

// TestTCPQueuesCapFailsOnTooManyMatchedRows proves the cap still bites when
// it is THIS process's own rows that exceed it, across both /proc/net/tcp
// and /proc/net/tcp6 combined -- the cap Q21 names is about this member's
// own cost, and a member that genuinely holds that many of its own sockets
// is exactly the pathological case the cap exists for.
func TestTCPQueuesCapFailsOnTooManyMatchedRows(t *testing.T) {
	root := t.TempDir()
	fdDir := filepath.Join(root, "proc/self/fd")

	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", fdDir, err)
	}

	header := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode"
	var sb strings.Builder
	sb.WriteString(header + "\n")
	for i := 0; i < maxSocketScanEntries+1; i++ {
		if err := os.Symlink(fmt.Sprintf("socket:[%d]", i), filepath.Join(fdDir, fmt.Sprint(3+i))); err != nil {
			t.Fatalf("symlink fd %d: %v", 3+i, err)
		}
		sb.WriteString(tcpLine("0:", "0100007F:0050", "00000000:0000", tcpStateEstablished, "00000001:00000001", i) + "\n")
	}
	writeFile(t, filepath.Join(root, "proc/net/tcp"), sb.String())

	c := newCollector(t.TempDir(), nil, root)
	r := c.sample(time.Now())

	if !slices.Contains(r.Absent, SourceProcNetTCP) {
		t.Fatalf("absent = %v, want proc_net_tcp named (%d matched own rows exceeds the %d cap)", r.Absent, maxSocketScanEntries+1, maxSocketScanEntries)
	}
}

// TestOwnSocketInodesStatSkipsNonSocketFDs pins the Stat-based own-socket
// filter (measured on a 6.12 kernel): the
// prior Lstat pre-filter did nothing on a real kernel, because EVERY
// /proc/self/fd entry is a symlink regardless of what it points at, so
// Lstat's mode check let all of them through to a Readlink and string
// parse (measured: 20,000 regular-file fds + 10,000 sockets -> 30,007
// readlinks, 65ms). A followed Stat instead reports a socket fd's mode as
// fs.ModeSocket, with the kernel's own inode on Stat_t.Ino, and reports a
// non-socket fd's mode as something else -- never a socket -- so the two
// cases below are proven with an injected stat function returning each
// shape directly: a plain symlink in a fabricated tree cannot itself be
// Stat-followed into an actual socket the way a real kernel's magic
// symlink can.
func TestOwnSocketInodesStatSkipsNonSocketFDs(t *testing.T) {
	root := t.TempDir()
	fdDir := filepath.Join(root, "proc/self/fd")
	if err := os.MkdirAll(fdDir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", fdDir, err)
	}

	// The entries just need to exist for ReadDir to see them -- the
	// injected stat below is what tells ownSocketInodesStat which is a
	// socket and which is not.
	if err := os.WriteFile(filepath.Join(fdDir, "3"), nil, 0o644); err != nil {
		t.Fatalf("write fd 3: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fdDir, "4"), nil, 0o644); err != nil {
		t.Fatalf("write fd 4: %v", err)
	}

	fakeStat := func(path string) (fs.FileInfo, error) {
		switch filepath.Base(path) {
		case "3":
			// A socket fd's followed Stat: ModeSocket, with the kernel's
			// own inode available on Stat_t.Ino.
			return fakeFDStat{mode: fs.ModeSocket, ino: 100}, nil
		case "4":
			// A regular-file fd's followed Stat: some other mode -- must
			// be skipped even though its (fake) Stat_t still carries an
			// inode, because that inode belongs to a file, not a socket.
			return fakeFDStat{mode: 0, ino: 999}, nil
		default:
			t.Fatalf("unexpected stat path %q", path)
			return nil, nil
		}
	}

	inodes, err := ownSocketInodesStat(root, fakeStat)
	if err != nil {
		t.Fatalf("ownSocketInodesStat: %v", err)
	}

	if !inodes[100] {
		t.Fatalf("inodes = %v, want the socket fd's inode 100 found", inodes)
	}

	if inodes[999] {
		t.Fatalf("inodes = %v, want the regular-file fd's inode 999 NOT found despite its Stat_t carrying it", inodes)
	}

	if len(inodes) != 1 {
		t.Fatalf("inodes = %v, want exactly 1 entry", inodes)
	}
}
