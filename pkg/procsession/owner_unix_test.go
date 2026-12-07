//go:build unix

package procsession

import "testing"

// Pid 1 owns a run only when it is not an init: a container's shell or
// entrypoint is its run; launchd, systemd, tini and an unreadable pid 1
// are everyone's parent.
func TestPid1OwnsARunOnlyWhenItIsNoInit(t *testing.T) {
	for name, init := range map[string]bool{
		"":              true,
		"launchd":       true,
		"systemd":       true,
		"init":          true,
		"tini":          true,
		"docker-init":   true,
		"dumb-init":     true,
		"sh":            false,
		"bash":          false,
		"entrypoint.sh": false,
		"node":          false,
	} {
		if got := isInit(name); got != init {
			t.Errorf("isInit(%q) = %v, want %v", name, got, init)
		}
	}

	if !canOwn(4242) || canOwn(0) || canOwn(-1) {
		t.Fatal("any pid above 1 owns a run; 0 and below never do")
	}
}
