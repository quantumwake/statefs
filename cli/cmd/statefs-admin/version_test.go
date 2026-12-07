package main

import (
	"bytes"
	"testing"

	"github.com/quantumwake/statefs/cli/internal/version"
	"github.com/quantumwake/statefs/pkg/contexts"
)

// `statefs-admin version` and `statefs-admin --version` print one line, with no
// context and no directory.
func TestVersion(t *testing.T) {
	t.Setenv(contexts.EnvHome, t.TempDir())
	t.Setenv(contexts.EnvContext, "")
	old := [3]string{version.Version, version.Commit, version.Date}
	version.Version, version.Commit, version.Date = "v0.7.0", "abc1234", "2026-12-05"
	t.Cleanup(func() { version.Version, version.Commit, version.Date = old[0], old[1], old[2] })

	for _, args := range [][]string{{"version"}, {"--version"}} {
		root := newRoot("statefs-admin")
		var out bytes.Buffer
		root.SetArgs(args)
		root.SetOut(&out)
		root.SetErr(&bytes.Buffer{})
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}

		if got, want := out.String(), "statefs-admin v0.7.0 (commit abc1234, built 2026-12-05)\n"; got != want {
			t.Errorf("%v printed %q, want %q", args, got, want)
		}
	}
}
