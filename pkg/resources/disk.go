package resources

import (
	"syscall"
)

// sampleDisk fills the data directory's filesystem total/free bytes, at a
// lower cadence than the rest (every diskSampleEvery-th sample, RFC-0020
// §6.3): free space changes slowly and statfs can block on a stalled
// device. Between cadence ticks the last successful reading is reused
// (still honest -- disk changes slowly); a read that fails makes the disk
// absent until the NEXT cadence tick (S2), rather than being retried on
// every sample, which would put the stalled device back on the sampling
// goroutine's path fifteen times as often as intended.
//
// A stalled statfs still stalls this whole sample, and with it the CPU,
// memory and IO readings it would have published -- accepted, and drawn
// as S5: only the collector goroutine waits, Latest keeps answering the
// previous sample without blocking (I-2), heartbeats keep renewing the
// lease on time, and the block is omitted once the sample it is holding
// ages past staleAfter. Moving the disk onto a second goroutine with its
// own atomic would trade that for a second piece of shared state and a
// sample whose fields come from two different instants; §6.4's "one
// writer, one Store per tick" is the property worth keeping.
func (c *ProcessCollector) sampleDisk(r *Resources, absent []string) []string {
	due := c.diskTick%diskSampleEvery == 0
	c.diskTick++

	if !due {
		if !c.lastDiskOK {
			return append(absent, SourceDisk)
		}

		r.DiskTotalBytes, r.DiskFreeBytes = c.lastDisk.total, c.lastDisk.free
		return absent
	}

	total, free, err := c.statDisk(c.dataDirectory)
	if err != nil {
		c.logOnce(SourceDisk, err)
		c.lastDiskOK = false
		return append(absent, SourceDisk)
	}

	c.lastDisk.total, c.lastDisk.free = total, free
	c.lastDiskOK = true
	r.DiskTotalBytes, r.DiskFreeBytes = total, free
	return absent
}

// statDataDirectory returns total and free bytes for the filesystem
// containing dir -- the same statfs shape as
// pkg/diskcache/diskcache.go:252-261 (works on both linux and darwin).
func statDataDirectory(dir string) (total, free int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}

	bsize := int64(st.Bsize)
	return int64(st.Blocks) * bsize, int64(st.Bavail) * bsize, nil
}
