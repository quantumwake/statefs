package procsession

import (
	"testing"
)

// The golden ids pin the hash: the same machine id, pid and start time
// give the id parley's own pkg/procsession gave before the move (parley
// origin/main da79be8). A change here orphans every live session's
// cursors and pins (ruling 3).
func TestIDMatchesParleyGolden(t *testing.T) {
	for _, g := range []struct {
		machine string
		pid     int
		start   string
		want    string
	}{
		{"machine-a", 4242, "1733400000.123456", "b3872b02-5181-821b-a446-b18f5e4b0d7e"},
		{"0f1e2d3c4b5a69788796a5b4c3d2e1f0", 1, "", "0d3b8d2b-c177-8fc4-a40a-b732db1e2a11"},
		{"host:build-7", 99999, "1733390000123456", "ee952df5-eca8-82be-96ec-e8d7003311e1"},
	} {
		if got := ID(g.machine, g.pid, g.start); got != g.want {
			t.Errorf("ID(%q, %d, %q) = %s, want %s (the parley-session-v1 hash changed)", g.machine, g.pid, g.start, got, g.want)
		}
	}
}

// STATEFS_SESSION wins over PARLEY_SESSION, which wins over every agent
// host's variable (ruling 4).
func TestHostVariableOrder(t *testing.T) {
	env := map[string]string{
		"CLAUDE_CODE_SESSION_ID": "claude-1",
		"CODEX_THREAD_ID":        "codex-1",
		AntigravityVar:           `{"tool":{"conversationId":"ag-1"}}`,
	}
	get := func(k string) string { return env[k] }

	if id, k := hostFrom(get); id != "claude-1" || k != "CLAUDE_CODE_SESSION_ID" {
		t.Fatalf("host vars: %q from %q", id, k)
	}

	env["PARLEY_SESSION"] = "parley-1"
	if id, k := hostFrom(get); id != "parley-1" || k != "PARLEY_SESSION" {
		t.Fatalf("PARLEY_SESSION: %q from %q", id, k)
	}

	env["STATEFS_SESSION"] = "  statefs-1 "
	if id, k := hostFrom(get); id != "statefs-1" || k != "STATEFS_SESSION" {
		t.Fatalf("STATEFS_SESSION: %q from %q", id, k)
	}
}

// Antigravity's id comes out of its JSON, and only when it is there.
func TestHostAntigravity(t *testing.T) {
	for meta, want := range map[string]string{
		`{"tool":{"conversationId":"ag-7"}}`: "ag-7",
		`{"tool":{"conversationId":""}}`:     "",
		`not json`:                           "",
		``:                                   "",
	} {
		get := func(k string) string {
			if k == AntigravityVar {
				return meta
			}

			return ""
		}

		if id, _ := hostFrom(get); id != want {
			t.Errorf("%q: got %q, want %q", meta, id, want)
		}
	}
}

// Current takes a host's id when one is set, and derives one otherwise.
func TestCurrent(t *testing.T) {
	for _, k := range HostVars {
		t.Setenv(k, "")
	}

	t.Setenv(AntigravityVar, "")
	id, source := Current()
	self, o := Self()
	if id != self || source != o.Describe() {
		t.Fatalf("no host var: %q (%q), want the derived %q", id, source, self)
	}

	t.Setenv("STATEFS_SESSION", "fixed-job")
	if id, source := Current(); id != "fixed-job" || source != "from STATEFS_SESSION" {
		t.Fatalf("STATEFS_SESSION: %q (%q)", id, source)
	}
}
