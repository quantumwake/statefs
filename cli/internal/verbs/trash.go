// Namespace delete verbs and the trash: delete (to the trash), trash
// (list what is there), restore (take a namespace back out).
//
// Both tools register them. statefs acts as a tenant seat: the server
// lets the owner (capability own), a tenant admin (capability manage) or
// the owner's sponsor delete and restore, and refuses everyone else.
// statefs-admin acts as the operator through the console door, inside the
// tenant that --tenant names.
//
// Purge now (an irreversible removal before the purge date) is not a CLI
// verb: the directory purges a deleted namespace on its purge date.
package verbs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
)

// NewDeleteCmd deletes a namespace. The server moves it to the trash:
// writes are refused, it leaves every listing, and a restore brings it
// back until its purge date. The verb asks for the namespace name, typed
// again, unless --yes is given.
func NewDeleteCmd() *cobra.Command {
	var (
		namespace string
		yes       bool
	)

	cmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete a namespace: it moves to the trash (writes refused, restorable until its purge date)",
		Long: `Delete a namespace. The namespace moves to the trash:

  - every member refuses writes to it,
  - it leaves every listing (see it with 'trash'),
  - its owner or a tenant admin can restore it until its purge date
    (the tenant's retention window, 30 days by default).

After the purge date the directory removes its data from every member.
A directory with no trash store (in-memory development mode) removes the
data at once; the answer says so.

Who may delete: the namespace's owner, a tenant admin, or the operator.
The command asks you to type the namespace again; --yes skips the
question (for scripts).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if namespace == "" {
				return fmt.Errorf("--namespace is required")
			}

			if !yes && !confirmTyped(cmd, namespace) {
				return fmt.Errorf("aborted: the typed name did not match %s", namespace)
			}

			out, err := Client().DeleteNamespaceResult(cmd.Context(), namespace)
			if err != nil {
				return err
			}

			printDeletion(cmd.OutOrStdout(), out, siblingPath(cmd, "restore"))
			return nil
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace (required)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip the confirmation prompt")
	return cmd
}

// NewRestoreCmd takes a namespace out of the trash.
func NewRestoreCmd() *cobra.Command {
	var namespace string
	cmd := &cobra.Command{
		Use:   "restore",
		Short: "Restore a deleted namespace from the trash (before its purge date)",
		Long: `Restore a deleted namespace from the trash. The namespace takes writes
again, it is listed again, and its grants apply again. A namespace that
was cordoned before its delete stays cordoned.

Who may restore: the same people who may delete it. After the purge date
a restore is refused.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if namespace == "" {
				return fmt.Errorf("--namespace is required")
			}

			out, err := Client().RestoreNamespace(cmd.Context(), namespace)
			if err != nil {
				return err
			}

			w := cmd.OutOrStdout()
			printMembers(w, out.Members)
			if out.Cordoned {
				fmt.Fprintf(w, "%s restored (still cordoned: it was cordoned before the delete)\n", namespace)
				return nil
			}

			fmt.Fprintf(w, "%s restored\n", namespace)
			return nil
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace (required)")
	return cmd
}

// NewTrashCmd lists the deleted namespaces the caller may see, soonest
// purge first.
func NewTrashCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "trash",
		Short: "List deleted namespaces you may restore, soonest purge first",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			recs, err := Client().Trash(cmd.Context())
			if err != nil {
				return err
			}

			w := cmd.OutOrStdout()
			if asJSON {
				return json.NewEncoder(w).Encode(recs)
			}

			return printTrash(w, recs)
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// confirmTyped asks for the namespace name, typed again, on the command's
// input. Anything else (or no input) is a refusal.
func confirmTyped(cmd *cobra.Command, namespace string) bool {
	fmt.Fprintf(cmd.ErrOrStderr(), "Delete %s? It moves to the trash; its data is purged after the tenant's retention window. Type the namespace to confirm: ", namespace)
	line, err := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	if err != nil && line == "" {
		return false
	}

	return strings.TrimSpace(line) == namespace
}

// printDeletion writes the delete's answer: where the namespace went, and
// how to undo it while that is possible.
func printDeletion(w io.Writer, out client.NamespaceDeletion, restore string) {
	printMembers(w, out.Members)
	if !out.Trashed {
		fmt.Fprintf(w, "%s deleted at once: this directory keeps no trash, so it cannot be restored\n", out.Namespace)
		if !out.Complete && len(out.Pending) > 0 {
			fmt.Fprintf(w, "the delete is pending on %s (applied when they return)\n", strings.Join(out.Pending, ", "))
		}

		return
	}

	verb := "moved to the trash"
	if out.Already {
		verb = "was already in the trash"
	}

	fmt.Fprintf(w, "%s %s; restore it with `%s -n %s` until %s (%s)\n",
		out.Namespace, verb, restore, out.Namespace, out.PurgeAfter.UTC().Format(time.RFC3339), daysWord(out.DaysLeft))
}

// printMembers writes per-member outcomes, one line each, in a stable
// order.
func printMembers(w io.Writer, members map[string]string) {
	ids := make([]string, 0, len(members))
	for id := range members {
		ids = append(ids, id)
	}

	sort.Strings(ids)
	for _, id := range ids {
		fmt.Fprintf(w, "%s: %s\n", id, members[id])
	}
}

// printTrash renders the trash listing as a table.
func printTrash(w io.Writer, recs []client.TrashedNamespace) error {
	if len(recs) == 0 {
		fmt.Fprintln(w, "the trash is empty")
		return nil
	}

	tw := tabwriter.NewWriter(w, 2, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAMESPACE\tDISPLAY NAME\tDELETED\tPURGE AFTER\tDAYS LEFT")
	for _, r := range recs {
		name := r.DisplayName
		if name == "" {
			name = "-"
		}

		left := fmt.Sprint(r.DaysLeft)
		if r.PurgeStarted {
			left = "purging"
		}

		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", r.Namespace, name,
			r.DeletedAt.UTC().Format(time.RFC3339), r.PurgeAfter.UTC().Format(time.RFC3339), left)
	}

	return tw.Flush()
}

// daysWord renders a day count for a sentence.
func daysWord(n int) string {
	if n == 1 {
		return "1 day left"
	}

	return fmt.Sprintf("%d days left", n)
}

// siblingPath answers the command path of a verb registered next to cmd
// ("statefs restore", "statefs-admin namespaces restore").
func siblingPath(cmd *cobra.Command, verb string) string {
	if !cmd.HasParent() {
		return verb
	}

	return cmd.Parent().CommandPath() + " " + verb
}
