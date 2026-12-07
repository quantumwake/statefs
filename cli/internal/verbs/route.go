// The route verb: ask the directory which group serves a namespace and
// where its leader answers right now — the same read-only resolution
// export uses (it never places a namespace; unknown = not pinned).
package verbs

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
)

func NewRouteCmd() *cobra.Command {
	var (
		namespace string
		asJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "route",
		Short: "Resolve which group and leader serve a namespace",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if namespace == "" {
				return fmt.Errorf("--namespace is required")
			}

			c := ClientTimeout(30 * time.Second)
			t, err := c.Route(cmd.Context(), namespace)
			if err != nil {
				return err
			}

			if asJSON {
				return json.NewEncoder(os.Stdout).Encode(t)
			}

			fmt.Printf("namespace  %s\ngroup      %s\nleader     %s\ngroup URL  %s\n", t.Namespace, t.NodeID, t.Primary, t.BaseURL)
			return nil
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace to resolve (required)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the raw routing answer as JSON")
	return cmd
}
