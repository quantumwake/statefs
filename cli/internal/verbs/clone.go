// The clone verb: copy one namespace's rows into another — a SNAPSHOT,
// not a mirror. The source range pins to the head at clone start (an
// append-only log makes this exact: rows are immutable and ordered, so
// the clone is precisely the prefix [start, head) as of that moment);
// writes landing after the clone begins are not part of the snapshot.
// Staying in sync is replication's job, not clone's.
package verbs

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/types"
)

func NewCloneCmd() *cobra.Command {
	var (
		from  string
		to    string
		start int64
		end   int64
		page  int64
	)

	cmd := &cobra.Command{
		Use:   "clone",
		Short: "Snapshot-copy a namespace range into another namespace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if from == "" || to == "" {
				return fmt.Errorf("--from and --to are required")
			}

			if from == to {
				return fmt.Errorf("--from and --to must differ")
			}

			c := ClientTimeout(60 * time.Second)
			ctx := cmd.Context()

			// Source: read-only routing. Destination: placing resolve (a
			// new namespace gets pinned) + leadership-following appender.
			src, err := c.Route(ctx, from)
			if err != nil {
				return fmt.Errorf("route %s: %w", from, err)
			}

			app, err := c.Appender(ctx, to)
			if err != nil {
				return err
			}

			started := time.Now()
			rows, err := c.Scan(ctx, src.ReadURL(), from, client.ScanOptions{Start: start, End: end, Page: page},
				func(offset int64, records []types.Record) error {
					if _, err := app.Append(ctx, records); err != nil {
						return err
					}

					fmt.Fprintf(os.Stderr, "\r%d rows…", offset+int64(len(records))-start)
					return nil
				})
			if err != nil {
				return err
			}

			fmt.Fprintf(os.Stderr, "\rsnapshot %s[%d..%d) -> %s: %d rows in %s\n",
				from, start, start+rows, to, rows, time.Since(started).Round(time.Millisecond))
			return nil
		},
	}

	cmd.Flags().StringVar(&from, "from", "", "source namespace (required)")
	cmd.Flags().StringVar(&to, "to", "", "destination namespace (required; created/placed if new)")
	cmd.Flags().Int64Var(&start, "start", 0, "first source row")
	cmd.Flags().Int64Var(&end, "end", 0, "one past the last source row (0 = head at clone start)")
	cmd.Flags().Int64Var(&page, "page", 2048, "rows per scan/append batch")
	return cmd
}
