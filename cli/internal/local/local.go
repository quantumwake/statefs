//go:build !windows

// Package local is `statefs local`: the storage engine run in-process
// against a data directory on this machine — no server, no cluster, no
// network, no context. A developer uses it to try the engine or inspect a
// data directory by hand.
//
//	statefs local append  <namespace>  < records.json
//	statefs local read    <namespace> [offset] [limit]
//	statefs local schema  <namespace>
//	statefs local compact <namespace>
//	   --data-dir / -d <dir>   default ./data (blocks/ and statefs.db inside)
//
// These are the verbs of the old root-module cmd/statefs, with the same
// output (results as JSON on stdout, engine logs on stderr) and the same
// default place: ./data/blocks and ./data/statefs.db. Three things the old
// tool got wrong are fixed here:
//
//   - The command is parsed before the engine opens, so --help, a typo or a
//     missing argument never touch the disk (the old tool opened the engine
//     first, so even its usage failed in a fresh folder).
//   - The data directory is a flag with a default shown in --help.
//   - The directory is created when missing; the old tool failed with
//     "ping sqlite: unable to open database file: out of memory (14)" until
//     ./data existed. If it cannot be created, the error says so plainly.
//
// The engine's other STATEFS_* variables (engine.ApplyEnv: WAL, block
// size, …) still apply. Without --data-dir, STATEFS_LOCAL_PATH and
// STATEFS_MANIFEST_PATH still override the two paths, as they did; with
// it, the flag wins.
//
// It lives in its own package so that only `statefs` links the engine;
// statefs-admin stays small. The engine does not build for Windows
// (pkg/engine/metrics and pkg/diskcache use Unix syscalls), so there
// `local` is a stub that says so (local_windows.go) and the rest of
// statefs works as everywhere else.
package local

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// NewCmd builds `local` and its four verbs.
func NewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "local",
		Short: "Run the storage engine in-process on a local data directory (no server, no context)",
		Long: `The storage engine, in-process, on a data directory: no server, no cluster,
no login. The directory (--data-dir, default ./data) holds blocks/ and
statefs.db and is created when missing. Results are JSON on stdout; engine
logs go to stderr. The engine's STATEFS_* variables (WAL, block size, …)
apply as they do to a member.`,
	}

	var dataDir string
	cmd.PersistentFlags().StringVarP(&dataDir, "data-dir", "d", DefaultDir, "data directory: blocks/ and statefs.db (created when missing)")
	withEngine := func(run verb) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error {
			e, err := Open(dataDir, cmd.Flags().Changed("data-dir"), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			defer e.Close()

			return run(cmd.Context(), e, cmd, args)
		}
	}

	cmd.AddCommand(
		&cobra.Command{
			Use:   "append <namespace>",
			Short: "Append records from stdin (a JSON array of objects)",
			Args:  cobra.ExactArgs(1),
			RunE: withEngine(func(ctx context.Context, e *engine.Engine, cmd *cobra.Command, args []string) error {
				records, err := decodeRecords(cmd.InOrStdin())
				if err != nil {
					return fmt.Errorf("parse json: %w", err)
				}

				result, err := e.Append(ctx, args[0], records)
				if err != nil {
					return fmt.Errorf("append: %w", err)
				}

				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}),
		},
		&cobra.Command{
			Use:   "read <namespace> [offset] [limit]",
			Short: "Read rows (default offset 0, limit 100)",
			Args:  cobra.RangeArgs(1, 3),
			RunE: withEngine(func(ctx context.Context, e *engine.Engine, cmd *cobra.Command, args []string) error {
				offset, err := intArg(args, 1, 0)
				if err != nil {
					return err
				}

				limit, err := intArg(args, 2, 100)
				if err != nil {
					return err
				}

				result, err := e.Read(ctx, args[0], offset, limit)
				if err != nil {
					return fmt.Errorf("read: %w", err)
				}

				return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
			}),
		},
		&cobra.Command{
			Use:   "schema <namespace>",
			Short: "Show the schema the engine discovered",
			Args:  cobra.ExactArgs(1),
			RunE: withEngine(func(ctx context.Context, e *engine.Engine, cmd *cobra.Command, args []string) error {
				schema, err := e.Schema(ctx, args[0])
				if err != nil {
					return fmt.Errorf("schema: %w", err)
				}

				return json.NewEncoder(cmd.OutOrStdout()).Encode(schema)
			}),
		},
		&cobra.Command{
			Use:   "compact <namespace>",
			Short: "Compact the namespace's blocks",
			Args:  cobra.ExactArgs(1),
			RunE: withEngine(func(ctx context.Context, e *engine.Engine, cmd *cobra.Command, args []string) error {
				if err := e.Compact(ctx, args[0]); err != nil {
					return fmt.Errorf("compact: %w", err)
				}

				fmt.Fprintln(cmd.ErrOrStderr(), "compaction complete")
				return nil
			}),
		},
	)

	return cmd
}

// verb is a local verb's body, given an open engine.
type verb func(ctx context.Context, e *engine.Engine, cmd *cobra.Command, args []string) error

// DefaultDir is where the engine's own defaults put its files
// (./data/blocks, ./data/statefs.db).
const DefaultDir = "./data"

// Open opens the engine on dir, logging to logs at debug level as the old
// cmd/statefs did. explicit is whether dir was named (--data-dir); when it
// was not, STATEFS_LOCAL_PATH and STATEFS_MANIFEST_PATH may still move the
// two paths. Every directory the paths need is created first, so a fresh
// folder works; one that cannot be created is refused by name.
func Open(dir string, explicit bool, logs io.Writer) (*engine.Engine, error) {
	cfg := engine.ApplyEnv(engine.DefaultConfig())
	blocks, manifest := filepath.Join(dir, "blocks"), filepath.Join(dir, "statefs.db")
	if !explicit && os.Getenv("STATEFS_LOCAL_PATH") != "" {
		blocks = cfg.LocalPath
	}

	if !explicit && os.Getenv("STATEFS_MANIFEST_PATH") != "" {
		manifest = cfg.ManifestPath
	}

	for _, d := range []string{blocks, filepath.Dir(manifest)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("data directory %s cannot be created (%v); pass --data-dir with a directory you can write", d, err)
		}
	}

	cfg.LocalPath, cfg.ManifestPath = blocks, manifest
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return engine.NewEngine(cfg, logger)
}

// intArg answers args[i] as an int64, or def when it is absent.
func intArg(args []string, i int, def int64) (int64, error) {
	if len(args) <= i {
		return def, nil
	}

	v, err := strconv.ParseInt(args[i], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a number", args[i])
	}

	return v, nil
}

// decodeRecords reads a JSON array of records with every number exact
// (types.DecodeRecord): an integer beyond 2^53 is stored as the int64 it
// is, not rounded to a float64.
func decodeRecords(in io.Reader) ([]types.Record, error) {
	var raw []json.RawMessage
	if err := json.NewDecoder(in).Decode(&raw); err != nil {
		return nil, err
	}

	records := make([]types.Record, len(raw))
	for i, element := range raw {
		record, err := types.DecodeRecord(element)
		if err != nil {
			return nil, fmt.Errorf("record %d: %w", i, err)
		}

		records[i] = record
	}

	return records, nil
}
