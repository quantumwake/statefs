// groups: the operator's storage view, one row per group.
package verbs

import (
	"encoding/json"
	"fmt"
	"os"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

// NewGroupsCmd lists replication groups with their storage totals
// (namespaces, rows, blocks, bytes). Per-namespace listing was dropped
// on purpose: tens of thousands of rows tell an operator nothing —
// finding namespaces is `statefs-admin namespaces find` (tenant, name,
// scope).
func NewGroupsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "groups",
		Short: "List groups with storage totals (namespaces, rows, blocks, size)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := TokenFromSurface(); err != nil {
				return err
			}

			c := ClientTimeout(30 * time.Second)
			ctx := cmd.Context()
			gs, err := c.Groups(ctx)
			if err != nil {
				return err
			}

			type row struct {
				Group      string `json:"group"`
				Status     string `json:"status"`
				Namespaces int    `json:"namespaces"`
				Rows       int64  `json:"rows"`
				Blocks     int64  `json:"blocks"`
				Bytes      int64  `json:"bytes"`
				WAL        int64  `json:"wal_bytes"`
			}

			var rows []row
			for _, g := range gs {
				infos, err := c.GroupNamespaces(ctx, g.NodeID)
				if err != nil {
					return fmt.Errorf("%s: %w", g.NodeID, err)
				}

				r := row{Group: g.NodeID, Status: g.Status, Namespaces: len(infos)}
				for _, n := range infos {
					r.Rows += n.Rows
					r.Blocks += n.Blocks
					r.Bytes += n.TotalBytes
					r.WAL += n.WALBytes
				}

				rows = append(rows, r)
			}

			if asJSON {
				return json.NewEncoder(os.Stdout).Encode(rows)
			}

			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			fmt.Fprintln(w, "GROUP\tSTATUS\tNAMESPACES\tROWS\tBLOCKS\tSIZE\tWAL")
			for _, r := range rows {
				fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%d\t%s\t%s\n", r.Group, r.Status, r.Namespaces, r.Rows, r.Blocks, fmtBytes(r.Bytes), fmtBytes(r.WAL))
			}

			return w.Flush()
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print rows as JSON")
	return cmd
}

// fmtBytes renders a byte count at a human scale.
func fmtBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}

	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}

	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}
