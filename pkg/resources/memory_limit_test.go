package resources

// memory_limit_test.go pins CgroupMemoryLimit — the exported reader member
// startup uses to default GOMEMLIMIT and BLOCK_LOAD_BUDGET_BYTES from the
// container's own cgroup limit (RFC-0020 amendment §14, finding 2's
// leaf-resolution and trust check apply here too: a bind-mounted host
// cgroup root must never be read as this process's own limit).

import (
	"path/filepath"
	"testing"
)

// TestCgroupMemoryLimitReadsConfiguredLimit pins the ordinary case: a real
// member cgroup leaf with a limit configured.
func TestCgroupMemoryLimitReadsConfiguredLimit(t *testing.T) {
	root := fakeProcAndCgroupTree(t) // memory.max=1073741824, "0::/" (private namespace)

	limit, ok := cgroupMemoryLimitFrom(root)
	if !ok {
		t.Fatalf("ok = false, want true")
	}
	if limit != 1073741824 {
		t.Fatalf("limit = %d, want 1073741824", limit)
	}
}

// TestCgroupMemoryLimitUnlimitedAnswersNotOK pins memory.max == "max" (no
// limit configured) as a legitimate reading, not a failure — ok must be
// false with no error to log, exactly as readCgroupMemory documents.
func TestCgroupMemoryLimitUnlimitedAnswersNotOK(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "proc/self/cgroup"), "0::/\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.max"), "max\n")
	writeFile(t, filepath.Join(root, "sys/fs/cgroup/memory.current"), "536870912\n")

	if _, ok := cgroupMemoryLimitFrom(root); ok {
		t.Fatalf("ok = true, want false (no limit configured)")
	}
}

// Note: there is no separate "untrusted root" test here (unlike
// cgroupdir_test.go's TestRootCgroupWithoutMarkersIsAbsent for CPU/
// pressure): cgroupMemberMarkers names memory.current itself as one of the
// three trust markers, and readCgroupMemory cannot answer a limit at all
// without memory.current present. So for THIS reader the trust check can
// never independently fail while the read would otherwise succeed — the
// two are structurally the same condition (confirmed by mutation: with
// the `cgroupDirectoryHasMarker` check short-circuited out, every case
// below is unchanged, because readCgroupMemory's own file requirement
// already gates it identically). The trust check earns its keep for the
// CPU/pressure probes instead, which is what cgroupdir_test.go covers.

// TestCgroupMemoryLimitMissingCgroupAnswersNotOK pins a host with no
// cgroup files at all (e.g. macOS dev) — not an error, just unavailable.
func TestCgroupMemoryLimitMissingCgroupAnswersNotOK(t *testing.T) {
	root := t.TempDir() // nothing written under it

	if _, ok := cgroupMemoryLimitFrom(root); ok {
		t.Fatalf("ok = true, want false (no cgroup tree present)")
	}
}
