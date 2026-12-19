// teams.go is `statefs teams`: the teams of this organization
// (RFC-0039). An administrator with manage sees every team and may
// change them. Another seat sees the teams it is in.
package verbs

import (
	"fmt"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
)

// NewTeamsCmd is `statefs teams` and its create, rename, delete, members
// and grants commands.
func NewTeamsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "teams",
		Short: "List the teams in this organization",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return teamsList(cmd)
		},
	}

	cmd.AddCommand(&cobra.Command{
		Use: "create <name>", Short: "Make a team", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if err := Client().CreateTeam(cmd.Context(), name); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "team %s created\n", name)
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "rename <name> <new-name>", Short: "Rename a team", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			name, next := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
			if err := Client().RenameTeam(cmd.Context(), name, next); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "team %s renamed to %s\n", name, next)
			return nil
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use: "delete <name>", Short: "Delete a team, its seats and its grants", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			if err := Client().DeleteTeam(cmd.Context(), name); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "team %s deleted\n", name)
			return nil
		},
	})

	members := &cobra.Command{Use: "members", Short: "Add or remove a seat"}
	members.AddCommand(&cobra.Command{
		Use: "add <team> <username>", Short: "Put a seat on a team", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			team, user := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
			if err := Client().AddTeamMember(cmd.Context(), team, user); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s is on team %s\n", user, team)
			return nil
		},
	})
	members.AddCommand(&cobra.Command{
		Use: "remove <team> <username>", Short: "Take a seat off a team", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			team, user := strings.TrimSpace(args[0]), strings.TrimSpace(args[1])
			if err := Client().RemoveTeamMember(cmd.Context(), team, user); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "%s is off team %s\n", user, team)
			return nil
		},
	})
	cmd.AddCommand(members)

	var (
		namespace string
		access    string
		kinds     []string
	)
	set := &cobra.Command{
		Use: "set <team>", Short: "Set a team's access on a namespace", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if namespace == "" {
				return fmt.Errorf("--namespace is required")
			}

			if access != "read" && access != "write" {
				return fmt.Errorf("--access must be read or write")
			}

			var sent *[]string
			if cmd.Flags().Changed("kind") {
				sent = &kinds
			}

			team := strings.TrimSpace(args[0])
			if err := Client().SetTeamGrant(cmd.Context(), team, namespace, access, sent); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "team %s may now %s %s\n", team, access, namespace)
			return nil
		},
	}
	set.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace")
	set.Flags().StringVar(&access, "access", "read", "read | write")
	set.Flags().StringArrayVar(&kinds, "kind", nil, "a kind on a write grant; repeat the flag for each kind")

	remove := &cobra.Command{
		Use: "remove <team>", Short: "Remove a team's grant on a namespace", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if namespace == "" {
				return fmt.Errorf("--namespace is required")
			}

			team := strings.TrimSpace(args[0])
			if err := Client().DeleteTeamGrant(cmd.Context(), team, namespace); err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "team %s no longer grants %s\n", team, namespace)
			return nil
		},
	}
	remove.Flags().StringVarP(&namespace, "namespace", "n", "", "the namespace")

	grants := &cobra.Command{Use: "grants", Short: "Set or remove a team grant"}
	grants.AddCommand(set, remove)
	cmd.AddCommand(grants)
	return cmd
}

func teamsList(cmd *cobra.Command) error {
	list, err := Client().ListTeams(cmd.Context())
	if err != nil {
		return err
	}

	w := tabwriter.NewWriter(os.Stdout, 2, 4, 2, ' ', 0)
	fmt.Fprintln(w, "TEAM\tSEATS\tGRANTS\tMEMBERS")
	for _, team := range list {
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\n", team.Name, team.SeatCount, team.GrantCount, strings.Join(team.Seats, ", "))
	}

	return w.Flush()
}
