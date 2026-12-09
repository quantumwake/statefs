package memlimit

import (
	"os"
	"path/filepath"
	"testing"
)

func withCgroupFile(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "memory.max")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	saved := cgroupFiles
	cgroupFiles = []string{path}
	t.Cleanup(func() { cgroupFiles = saved })
}

func TestContainerLimit(t *testing.T) {
	cases := map[string]int64{
		"805306368\n":           805306368, // 768Mi, cgroup v2
		"max\n":                 0,
		"9223372036854771712\n": 0, // cgroup v1 "no limit"
		"garbage":               0,
	}

	for content, want := range cases {
		withCgroupFile(t, content)
		if got := ContainerLimit(); got != want {
			t.Fatalf("ContainerLimit(%q) = %d, want %d", content, got, want)
		}
	}

	cgroupFiles = []string{filepath.Join(t.TempDir(), "absent")}
	if got := ContainerLimit(); got != 0 {
		t.Fatalf("no cgroup file: %d, want 0", got)
	}
}

// The production pod: 768Mi gives DuckDB 384Mi and Go 192Mi, leaving
// 192Mi of headroom.
func TestShare(t *testing.T) {
	const pod = 768 << 20
	if got := Share(pod, DefaultDuckDBFraction); got != 384<<20 {
		t.Fatalf("DuckDB share = %d, want 384Mi", got)
	}

	if got := Share(pod, DefaultGoFraction); got != 192<<20 {
		t.Fatalf("Go share = %d, want 192Mi", got)
	}

	if got := Share(0, 0.5); got != 0 {
		t.Fatalf("no limit: %d, want 0", got)
	}

	if got := Share(pod, 1.5); got != 0 {
		t.Fatalf("fraction over 1: %d, want 0", got)
	}

	if got := Share(100<<20, 0.1); got != minShare {
		t.Fatalf("tiny share: %d, want the %d floor", got, minShare)
	}
}
