package resources

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
)

// resolveCgroupDirectory finds the directory that holds THIS process's own
// cgroup v2 control files: /proc/self/cgroup's unified (0::) line joined
// onto the cgroup mount under root. A container runtime normally bind-
// mounts only the member's own leaf cgroup at /sys/fs/cgroup, in which case
// the joined path and the mount coincide -- but a mount that instead
// exposes the HOST's whole cgroup hierarchy (a hostPath mount, a privileged
// pod) makes /sys/fs/cgroup the tree's ROOT, and reading cpu.stat or
// *.pressure straight off it reports the HOST's throttling and pressure as
// the member's own (RFC-0020 amendment §14, finding 2). Following
// /proc/self/cgroup's own path resolves to the member's actual leaf either
// way, because the kernel writes it relative to the true hierarchy root
// regardless of where the mount happens to start.
//
// Falls back to the mount root itself when /proc/self/cgroup cannot be read
// or carries no unified line -- the pre-fix behaviour, for a sandbox or a
// kernel without one.
func resolveCgroupDirectory(root string) string {
	mountRoot := filepath.Join(root, "sys/fs/cgroup")

	path, err := readSelfCgroupUnifiedPath(filepath.Join(root, "proc/self/cgroup"))
	if err != nil || path == "" {
		return mountRoot
	}

	return filepath.Join(mountRoot, path)
}

// readSelfCgroupUnifiedPath extracts the "0::<path>" line from
// /proc/self/cgroup -- the unified (cgroup v2) hierarchy's own path for
// this process. A system still running cgroup v1 controllers alongside the
// v2 unified hierarchy carries other lines too ("N:controller:path"); only
// the "0::" one describes the unified tree the amendment's readers use.
func readSelfCgroupUnifiedPath(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}

	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), "0::"); ok {
			return rest, nil
		}
	}

	if err := sc.Err(); err != nil {
		return "", err
	}

	return "", nil
}

// cgroupMemberMarkers are files a member's OWN cgroup leaf carries that a
// bind-mounted host root does not: memory.current and memory.events exist
// only on a real (non-root) cgroup, and cpu.max is written by the runtime
// for every leaf it sets a quota on. Any ONE of the three is enough to
// trust the directory (RFC-0020 amendment §14, finding 2) -- requiring all
// three would make an unlimited member (no quota configured, so no
// meaningful cpu.max reading either way) read as untrustworthy despite
// being a perfectly real leaf.
var cgroupMemberMarkers = []string{"memory.current", "cpu.max", "memory.events"}

// cgroupDirectoryHasMarker reports whether dir looks like a real member
// cgroup leaf rather than an unmanaged (host) root cgroup.
func cgroupDirectoryHasMarker(dir string) bool {
	for _, name := range cgroupMemberMarkers {
		if pathExists(filepath.Join(dir, name)) {
			return true
		}
	}

	return false
}
