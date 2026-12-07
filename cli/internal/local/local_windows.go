//go:build windows

// The Windows `statefs local`: the storage engine does not build for
// Windows (it uses Unix syscalls), so the verb exists and says so. See
// local.go for the real one.
package local

import (
	"errors"

	"github.com/spf13/cobra"
)

// NewCmd builds a `local` that refuses on Windows.
func NewCmd() *cobra.Command {
	return &cobra.Command{
		Use:                "local",
		Short:              "Run the storage engine in-process on a local data directory (not on Windows)",
		DisableFlagParsing: true,
		RunE: func(*cobra.Command, []string) error {
			return errors.New("statefs local needs the storage engine, which does not build for Windows; run it on Linux or macOS (WSL works)")
		},
	}
}
