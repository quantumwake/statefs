// Index verbs (statefs): list, add, drop and rebuild the indexes of a
// namespace you own (or administer), through the directory's
// one-index-at-a-time routes (cluster/pkg/api/indexmanage.go).
//
//	statefs index list    -n <ns>
//	statefs index add     -n <ns> <name> --type hash|btree|vector --column <field> [--wait]
//	statefs index drop    -n <ns> <name>
//	statefs index rebuild -n <ns> <name> [--wait]
//
// An index added to a namespace that already holds rows is built over
// those rows by every member. A small backlog is built at once; a large
// one is built in the background, and the index answers reads only when
// it is ready. --wait follows that build: one progress line per index,
// redrawn in place on a terminal, until every live member reports ready.
package verbs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// indexWaitPoll is how often --wait asks the directory again.
const indexWaitPoll = time.Second

// NewIndexCmd is `statefs index` and its four verbs.
func NewIndexCmd() *cobra.Command {
	var namespace string
	cmd := &cobra.Command{
		Use:   "index",
		Short: "List, add, drop and rebuild a namespace's indexes",
	}

	cmd.PersistentFlags().StringVarP(&namespace, "namespace", "n", "", "the namespace (required)")
	cmd.AddCommand(newIndexListCmd(&namespace), newIndexAddCmd(&namespace), newIndexDropCmd(&namespace), newIndexRebuildCmd(&namespace))
	return cmd
}

// requireNamespace refuses a verb run without -n.
func requireNamespace(namespace string) error {
	if namespace == "" {
		return fmt.Errorf("--namespace (-n) is required")
	}

	return nil
}

func newIndexListCmd(namespace *string) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the namespace's indexes with each member's state and progress",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := requireNamespace(*namespace); err != nil {
				return err
			}

			detail, err := Client().IndexDetail(cmd.Context(), *namespace)
			if err != nil {
				return err
			}

			if asJSON {
				encoder := json.NewEncoder(cmd.OutOrStdout())
				encoder.SetIndent("", "  ")
				return encoder.Encode(detail)
			}

			printIndexDetail(cmd.OutOrStdout(), detail)
			return nil
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print the directory's answer as JSON")
	return cmd
}

func newIndexAddCmd(namespace *string) *cobra.Command {
	var (
		definition client.IndexDefinition
		wait       bool
		timeout    time.Duration
	)

	cmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Declare an index; every member builds it over the existing rows",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireNamespace(*namespace); err != nil {
				return err
			}

			if definition.Column == "" {
				return fmt.Errorf("--column is required")
			}

			definition.Name = args[0]
			if err := Client().AddIndex(cmd.Context(), *namespace, definition); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "index %s (%s on %s) declared on %s\n", definition.Name, definition.Type, definition.Column, *namespace)
			return waitIfAsked(cmd, wait, *namespace, definition.Name, timeout)
		},
	}

	cmd.Flags().StringVar(&definition.Type, "type", "hash", "hash | btree | vector")
	cmd.Flags().StringVar(&definition.Column, "column", "", "the top-level field to index (required)")
	cmd.Flags().IntVar(&definition.Dimensions, "dimensions", 0, "vector only: the vector length")
	cmd.Flags().StringVar(&definition.Metric, "metric", "", "vector only: cosine | dot | l2")
	cmd.Flags().StringVar(&definition.Model, "model", "", "vector only: the model that produced the vectors")
	addWaitFlags(cmd, &wait, &timeout)
	return cmd
}

func newIndexDropCmd(namespace *string) *cobra.Command {
	return &cobra.Command{
		Use:   "drop <name>",
		Short: "Remove an index; every member deletes what it built",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireNamespace(*namespace); err != nil {
				return err
			}

			if err := Client().DropIndex(cmd.Context(), *namespace, args[0]); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "index %s dropped from %s\n", args[0], *namespace)
			return nil
		},
	}
}

func newIndexRebuildCmd(namespace *string) *cobra.Command {
	var (
		wait    bool
		timeout time.Duration
	)

	cmd := &cobra.Command{
		Use:   "rebuild <name>",
		Short: "Drop an index's built data on every member and build it again from the first row",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := requireNamespace(*namespace); err != nil {
				return err
			}

			if err := Client().RebuildIndex(cmd.Context(), *namespace, args[0]); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "index %s rebuilding on %s\n", args[0], *namespace)
			return waitIfAsked(cmd, wait, *namespace, args[0], timeout)
		},
	}

	addWaitFlags(cmd, &wait, &timeout)
	return cmd
}

func addWaitFlags(cmd *cobra.Command, wait *bool, timeout *time.Duration) {
	cmd.Flags().BoolVar(wait, "wait", false, "show the build's progress until every member reports ready")
	cmd.Flags().DurationVar(timeout, "timeout", 30*time.Minute, "with --wait: stop waiting after this long (the build goes on)")
}

// waitIfAsked follows one index's build when --wait was given.
func waitIfAsked(cmd *cobra.Command, wait bool, namespace, name string, timeout time.Duration) error {
	if !wait {
		return nil
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
	defer cancel()
	return waitForIndex(ctx, cmd.OutOrStdout(), namespace, name)
}

// waitForIndex polls the detail until every live member reports the index
// ready, drawing one progress line per poll (in place on a terminal).
func waitForIndex(ctx context.Context, out io.Writer, namespace, name string) error {
	inPlace := isTerminal(out)
	ticker := time.NewTicker(indexWaitPoll)
	defer ticker.Stop()

	for {
		detail, err := Client().IndexDetail(ctx, namespace)
		if err != nil {
			return err
		}

		progress, found := indexProgressOf(detail, name)
		if !found {
			return fmt.Errorf("index %s is no longer declared on %s", name, namespace)
		}

		drawProgress(out, inPlace, progress.line())
		if progress.ready {
			if inPlace {
				fmt.Fprintln(out)
			}

			return nil
		}

		select {
		case <-ctx.Done():
			if inPlace {
				fmt.Fprintln(out)
			}

			return fmt.Errorf("stopped waiting for %s: %w (the build goes on; `statefs index list -n %s` shows it)", name, ctx.Err(), namespace)
		case <-ticker.C:
		}
	}
}

// isTerminal reports whether out is a terminal, where a progress line is
// redrawn in place rather than printed once per poll.
func isTerminal(out io.Writer) bool {
	file, ok := out.(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

func drawProgress(out io.Writer, inPlace bool, line string) {
	if inPlace {
		fmt.Fprintf(out, "\r\033[K%s", line)
		return
	}

	fmt.Fprintln(out, line)
}

// indexProgress is one index's build across the live members: the
// slowest member's rows indexed, the namespace's head, and whether every
// live member reports ready.
type indexProgress struct {
	name    string
	state   string
	indexed int64
	head    *int64
	ready   bool
	err     string
}

// indexProgressOf folds one index's member reports. A dead member is left
// out: it reports nothing anyone should wait on. A live member that has
// not reported yet keeps the index from being ready.
func indexProgressOf(detail client.IndexDetail, name string) (indexProgress, bool) {
	for _, row := range detail.Indexes {
		if row.Name != name {
			continue
		}

		progress := indexProgress{name: name, head: detail.Head, ready: true, indexed: -1, state: client.IndexStateReady}
		for _, member := range row.Members {
			if strings.EqualFold(member.Status, "dead") {
				continue
			}

			progress.fold(member)
		}

		if progress.indexed < 0 {
			progress.indexed = 0
		}

		return progress, true
	}

	return indexProgress{}, false
}

// fold adds one live member's report.
func (progress *indexProgress) fold(member client.IndexMemberState) {
	if member.State != client.IndexStateReady {
		progress.ready = false
		progress.state = member.State
	}

	if member.Error != "" {
		progress.err = member.Error
	}

	indexed := int64(0)
	if member.BuiltThrough != nil {
		indexed = *member.BuiltThrough + 1
	}

	if progress.indexed < 0 || indexed < progress.indexed {
		progress.indexed = indexed
	}
}

// line is the one progress line: name, state, percent and rows.
func (progress indexProgress) line() string {
	text := fmt.Sprintf("%-20s %-10s", progress.name, progress.state)
	if progress.head != nil && *progress.head > 0 {
		indexed := min(progress.indexed, *progress.head)
		text += fmt.Sprintf(" %3d%%  %s / %s rows", indexed*100 / *progress.head, groupDigits(indexed), groupDigits(*progress.head))
	} else {
		text += fmt.Sprintf(" %s rows", groupDigits(progress.indexed))
	}

	if progress.err != "" {
		text += "  last error: " + progress.err
	}

	return text
}

// printIndexDetail prints one row per (index, member).
func printIndexDetail(out io.Writer, detail client.IndexDetail) {
	if len(detail.Indexes) == 0 {
		fmt.Fprintf(out, "%s declares no indexes\n", detail.Namespace)
		return
	}

	head := "unknown"
	if detail.Head != nil {
		head = groupDigits(*detail.Head)
	}

	fmt.Fprintf(out, "%s: %d index(es), head %s rows\n", detail.Namespace, len(detail.Indexes), head)
	writer := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(writer, "INDEX\tTYPE\tCOLUMN\tMEMBER\tROLE\tSTATE\tINDEXED\tBEHIND")
	for _, row := range detail.Indexes {
		if len(row.Members) == 0 {
			fmt.Fprintf(writer, "%s\t%s\t%s\t-\t-\t-\t-\t-\n", row.Name, row.Type, row.Column)
		}

		for _, member := range row.Members {
			fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", row.Name, row.Type, row.Column,
				member.InstanceID, strings.ToLower(member.Role), memberStateWord(member), indexedWord(member.BuiltThrough), optionalCount(member.Behind))
		}
	}

	writer.Flush()
}

// memberStateWord is the member's state, with the reason for silence.
func memberStateWord(member client.IndexMemberState) string {
	if member.Reason != "" {
		return member.State + " (" + strings.ReplaceAll(member.Reason, "_", " ") + ")"
	}

	return member.State
}

func indexedWord(builtThrough *int64) string {
	if builtThrough == nil {
		return "-"
	}

	return groupDigits(*builtThrough + 1)
}

func optionalCount(count *int64) string {
	if count == nil {
		return "-"
	}

	return groupDigits(*count)
}

// groupDigits writes n with thousands separators: 1000000 -> 1,000,000.
func groupDigits(n int64) string {
	sign := ""
	if n < 0 {
		sign, n = "-", -n
	}

	digits := fmt.Sprint(n)
	for i := len(digits) - 3; i > 0; i -= 3 {
		digits = digits[:i] + "," + digits[i:]
	}

	return sign + digits
}
