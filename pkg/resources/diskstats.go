package resources

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// diskstatsInFlightField and diskstatsIOTimeMsField are 0-based indices
// among /proc/diskstats' fields AFTER the three that name the device
// ("major minor name reads_completed reads_merged sectors_read ms_reading
// writes_completed writes_merged sectors_written ms_writing in_flight
// io_ticks time_in_queue"). Documentation/admin-guide/iostats.rst numbers
// those from 1 starting at reads_completed, so its field 9 (I/Os currently
// in progress) is index 8 here and its field 10 (ms spent doing I/Os) is
// index 9 (RFC-0020 amendment §14, D-R10).
const (
	diskstatsInFlightField = 8
	diskstatsIOTimeMsField = 9

	// diskstatsMinStatFields is how many stat fields a line must carry for
	// both readings to exist -- the eleven of the oldest documented format
	// is more than enough, but ten is what is actually indexed.
	diskstatsMinStatFields = 10
)

// sampleDiskstats fills in-flight I/O count and cumulative I/O time for the
// data directory's OWN device, matched by major:minor against
// /proc/diskstats -- host-wide, like steal: diskstats has no notion of
// cgroup or pod, only devices. Absent when no line matches (an overlay
// filesystem, or a device diskstats does not enumerate).
func (c *ProcessCollector) sampleDiskstats(r *Resources, absent []string) []string {
	if !c.probes.procDiskstats {
		return append(absent, SourceDiskstats)
	}

	major, minor, err := c.dataDirectoryDevice()
	if err != nil {
		c.logOnce(SourceDiskstats, err)
		return append(absent, SourceDiskstats)
	}

	inFlight, ioTimeMs, found, err := readDiskstats(filepath.Join(c.root, "proc/diskstats"), major, minor)
	if err != nil {
		c.logOnce(SourceDiskstats, err)
		return append(absent, SourceDiskstats)
	}

	if !found {
		// Not a read failure -- a legitimate case (overlay filesystems have
		// no backing block device diskstats enumerates) -- still absent.
		return append(absent, SourceDiskstats)
	}

	r.DiskInFlight = &inFlight
	r.DiskIOTimeMs = &ioTimeMs
	return absent
}

// dataDirectoryDevice is deviceNumber memoized for the process: the data
// directory's device cannot change under a running member (the volume is
// mounted before it starts), and stat() on a stalled device blocks for the
// same reason statfs does -- which is why the disk reading only runs every
// diskSampleEvery ticks. Resolving once keeps this reading off that clock
// without paying a syscall per sample. Retried until it succeeds, because
// a member may be constructed before its data directory exists.
func (c *ProcessCollector) dataDirectoryDevice() (major, minor uint32, err error) {
	if c.haveDeviceNumber {
		return c.deviceMajor, c.deviceMinor, nil
	}

	major, minor, err = deviceNumber(c.dataDirectory)
	if err != nil {
		return 0, 0, err
	}

	c.deviceMajor, c.deviceMinor, c.haveDeviceNumber = major, minor, true
	return major, minor, nil
}

// deviceNumber stat()s path and returns its device's major:minor, decoded
// with Linux's dev_t layout (glibc's gnu_dev_major/gnu_dev_minor) -- the
// only layout /proc/diskstats' own major:minor columns use, so this must
// match it exactly on the platform this runs in production (Linux).
func deviceNumber(path string) (major, minor uint32, err error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, 0, err
	}

	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, fmt.Errorf("resources: no Stat_t for %s", path)
	}

	major, minor = devMajorMinor(uint64(st.Dev))
	return major, minor, nil
}

// devMajorMinor decodes a raw dev_t the way Linux's <sys/sysmacros.h> does.
func devMajorMinor(dev uint64) (major, minor uint32) {
	major = uint32((dev&0x00000000000fff00)>>8 | (dev&0xfffff00000000000)>>32)
	minor = uint32((dev&0x00000000000000ff)>>0 | (dev&0x00000ffffff00000)>>12)
	return major, minor
}

// readDiskstats scans /proc/diskstats for the line whose major:minor
// matches, returning its in-flight and cumulative I/O-time fields.
// found=false (err=nil) means no line matched -- not a read failure.
func readDiskstats(path string, wantMajor, wantMinor uint32) (inFlight, ioTimeMs int64, found bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, false, err
	}

	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 3+diskstatsMinStatFields {
			continue
		}

		major, err1 := strconv.ParseUint(fields[0], 10, 32)
		minor, err2 := strconv.ParseUint(fields[1], 10, 32)
		if err1 != nil || err2 != nil {
			continue
		}

		if uint32(major) != wantMajor || uint32(minor) != wantMinor {
			continue
		}

		stats := fields[3:]
		inFlight, err1 = strconv.ParseInt(stats[diskstatsInFlightField], 10, 64)
		ioTime, err2 := strconv.ParseInt(stats[diskstatsIOTimeMsField], 10, 64)
		if err1 != nil || err2 != nil {
			return 0, 0, false, fmt.Errorf("resources: parse diskstats line %q", sc.Text())
		}

		return inFlight, ioTime, true, nil
	}

	if err := sc.Err(); err != nil {
		return 0, 0, false, err
	}

	return 0, 0, false, nil
}
