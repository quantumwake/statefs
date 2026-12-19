// Grant verbs (statefs): share a namespace you own with a member of your
// tenant, or take it back. PERMISSIONS.md §5: an owner with cap own
// grants read or write, never more than their own credential holds; an
// admin with cap manage grants on any namespace.
package verbs

import (
	"fmt"
	"os"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

// NewGrantCmd: grant read|write on a namespace to a member.
func NewGrantCmd() *cobra.Command {
	var (
		namespace string
		username  string
		access    string
	)

	cmd := &cobra.Command{
		Use:   "grant",
		Short: "Share a namespace you own: grant read or write to a member of your tenant",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if namespace == "" || username == "" {
				return fmt.Errorf("--namespace and --to are required")
			}

			if access != "read" && access != "write" {
				return fmt.Errorf("--access must be read or write")
			}

			if err := Client().GrantNamespace(cmd.Context(), username, namespace, access); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s may now %s %s\n", username, access, namespace)
			return nil
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace you own")
	cmd.Flags().StringVar(&username, "to", "", "the member to share with")
	cmd.Flags().StringVar(&access, "access", "read", "read | write")
	return cmd
}

// NewRevokeCmd: remove a member's grant on a namespace.
func NewRevokeCmd() *cobra.Command {
	var (
		namespace string
		username  string
	)

	cmd := &cobra.Command{
		Use:   "revoke",
		Short: "Take back a member's access to a namespace you own",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if namespace == "" || username == "" {
				return fmt.Errorf("--namespace and --from are required")
			}

			if err := Client().RevokeNamespace(cmd.Context(), username, namespace); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s no longer has access to %s\n", username, namespace)
			return nil
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace you own")
	cmd.Flags().StringVar(&username, "from", "", "the member losing access")
	return cmd
}

// NewGrantsCmd lists grants: on what you own, or everything for an admin.
func NewGrantsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "grants",
		Short: "List grants on namespaces you own (an admin sees the whole tenant's)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			gs, err := Client().ListGrants(cmd.Context())
			if err != nil {
				return err
			}

			w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
			fmt.Fprintln(w, "NAMESPACE\tMEMBER\tACCESS\tSOURCE\tREPLACES")
			for _, g := range gs {
				replaces := ""
				if g.ReplacesTeam {
					replaces = "yes"
				}

				fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", g.Namespace, g.Username, g.Access, g.Source, replaces)
			}

			return w.Flush()
		},
	}
}
