package version

import (
	"bytes"
	"testing"

	"github.com/spf13/cobra"
)

// set swaps the link-time values for one test.
func set(t *testing.T, v, c, d string) {
	t.Helper()
	old := [3]string{Version, Commit, Date}
	Version, Commit, Date = v, c, d
	t.Cleanup(func() { Version, Commit, Date = old[0], old[1], old[2] })
}

func TestLine(t *testing.T) {
	set(t, "v0.7.0", "abc1234", "2026-12-05")
	if got, want := Line("statefs"), "statefs v0.7.0 (commit abc1234, built 2026-12-05)"; got != want {
		t.Fatalf("Line = %q, want %q", got, want)
	}

	set(t, "v0.7.0", "abc1234", "")
	if got, want := Line("statefs-admin"), "statefs-admin v0.7.0 (commit abc1234)"; got != want {
		t.Fatalf("Line = %q, want %q", got, want)
	}
}

// Both forms print the same single line.
func TestAttach(t *testing.T) {
	set(t, "v0.7.0", "abc1234", "2026-12-05")
	for _, args := range [][]string{{"version"}, {"--version"}} {
		root := &cobra.Command{Use: "statefs"}
		Attach(root)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&out)
		root.SetArgs(args)
		if err := root.Execute(); err != nil {
			t.Fatalf("%v: %v", args, err)
		}

		if got, want := out.String(), "statefs v0.7.0 (commit abc1234, built 2026-12-05)\n"; got != want {
			t.Errorf("%v printed %q, want %q", args, got, want)
		}
	}
}
