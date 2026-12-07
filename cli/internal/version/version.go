// Package version holds the version a CLI binary was built as. The
// linker sets it; a plain `go build` says "dev":
//
//	go build -ldflags "-X github.com/quantumwake/statefs/cli/internal/version.Version=v0.7.0 \
//	  -X github.com/quantumwake/statefs/cli/internal/version.Commit=abc1234 \
//	  -X github.com/quantumwake/statefs/cli/internal/version.Date=2026-12-05" ./cmd/statefs
//
// deploy/ci/build-clis.sh sets all three from the release tag; `make
// install-cli` sets them from `git describe --tags --always --dirty`.
// Without a Commit, the Go toolchain's VCS stamp fills it when present.
//
// Both tools answer `<tool> --version` and `<tool> version` with one line:
//
//	statefs v0.7.0 (commit abc1234, built 2026-12-05)
package version

import (
	"fmt"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"
)

// Set at link time (-X); see the package comment.
var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

// Line answers the one-line version string for tool.
func Line(tool string) string {
	var parts []string
	if c := commit(); c != "" {
		parts = append(parts, "commit "+c)
	}

	if Date != "" {
		parts = append(parts, "built "+Date)
	}

	if len(parts) == 0 {
		return tool + " " + Version
	}

	return fmt.Sprintf("%s %s (%s)", tool, Version, strings.Join(parts, ", "))
}

// commit answers the linked Commit, else the toolchain's VCS revision
// (short), else "".
func commit() string {
	if Commit != "" {
		return Commit
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}

	for _, s := range info.Settings {
		if s.Key != "vcs.revision" {
			continue
		}

		if len(s.Value) > 7 {
			return s.Value[:7]
		}

		return s.Value
	}

	return ""
}

// Attach gives root both forms: the --version flag and a `version` verb.
func Attach(root *cobra.Command) {
	root.Version = Version
	// The template is the line itself, so escape nothing a tag could hold.
	root.SetVersionTemplate(strings.ReplaceAll(Line(root.Name()), "{{", "{{`{{`}}") + "\n")
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print the version this binary was built as",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), Line(cmd.Root().Name()))
			return err
		},
	})
}
