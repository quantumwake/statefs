// Command statefs is the CLI for developers and tenant users: a person,
// service, or agent acting in a tenant through an identity — namespaces
// and rows in the tenant's own space, and the grants that share them —
// plus `statefs local`, the storage engine run in-process on a data
// directory. It holds no cluster credential; operators use statefs-admin.
//
//	statefs login --directory https://directory.example.com  (sign in: a device code)
//	statefs login https://directory.example.com/enroll#en_…  --username alice
//	statefs whoami
//	statefs auth id-token                (one id_token, for other tools)
//	statefs org list
//	statefs create -n orders -s team=fx
//	statefs load -n orders rows.csv
//	statefs bench write -n bench-1 --create  (write-rate ladder; deletes nothing)
//	statefs export -n orders -o rows.parquet
//	statefs grant -n orders --to bob --access read
//	statefs delete -n orders             (to the trash; asks you to type the name)
//	statefs trash                        (deleted namespaces you may restore)
//	statefs restore -n orders
//	statefs local read orders            (./data; --data-dir to move it)
//
// The seat comes from a tenant CONTEXT (~/.statefs/config.json, RFC-0014):
// --context / $STATEFS_CONTEXT / the current one. Flags override.
//
// Run as sfsctl or statefsctl (retired names; the installers remove them,
// but a link someone made by hand still works) it prints one deprecation line on stderr and runs the
// same verb; see cli/internal/legacy.
package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/cli/internal/legacy"
	"github.com/quantumwake/statefs/cli/internal/local"
	"github.com/quantumwake/statefs/cli/internal/verbs"
	"github.com/quantumwake/statefs/cli/internal/version"
	"github.com/quantumwake/statefs/pkg/contexts"
)

func main() {
	root := newRoot()
	invoked := legacy.Invoked(os.Args[0])
	if legacy.Retired(invoked) {
		found, _, _ := root.Find(os.Args[1:])
		fmt.Fprintln(os.Stderr, legacy.Notice(invoked, found))
	}

	if err := root.Execute(); err != nil {
		var exit *verbs.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.Code) // the verb already said why
		}

		fmt.Fprintln(os.Stderr, "statefs:", err)
		os.Exit(1)
	}
}

// contextFree are the top-level verbs that run before, or without, a
// tenant context. enroll is one: its token is the proof, so it must not
// sign in, and it finds its directory itself (verbs.enrollDirectory).
var contextFree = map[string]bool{"login": true, "keygen": true, "enroll": true, "context": true, "local": true, "help": true, "completion": true, "version": true}

// newRoot builds the statefs command tree.
func newRoot() *cobra.Command {
	var contextName string
	root := &cobra.Command{
		Use:           "statefs",
		Short:         "statefs for developers and tenant users — act in a tenant as an identity, or run the engine locally",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if contextFree[topLevel(cmd).Name()] {
				verbs.Conn.Context = contextName
				return applyFlagOverrides(cmd)
			}

			name, x, err := contexts.Resolve(contextName, contexts.KindTenant)
			if err != nil {
				return err
			}

			verbs.Apply(name, x)
			if verbs.Conn.Directory == "" {
				verbs.Conn.Directory = verbs.DirectoryFor(x)
			}

			if err := applyFlagOverrides(cmd); err != nil {
				return err
			}

			if verbs.Conn.Directory == "" {
				return verbs.ErrNoDirectory
			}

			return nil
		},
	}

	pf := root.PersistentFlags()
	pf.StringVar(&contextName, "context", "", "context to act as (default $STATEFS_CONTEXT, then the current one)")
	pf.String("directory", "", "directory URL (overrides the context; default "+verbs.DirectoryHint()+")")
	pf.StringP("member", "m", "", "member URL to read from directly (skips routing)")
	pf.String("domain", "", "ingress hostname suffix (kind rigs)")
	pf.String("ingress", "", "address serving *.<domain> hosts (kind: 127.0.0.1:80)")

	root.AddCommand(
		verbs.NewLoginCmd(),
		verbs.NewLogoutCmd(),
		verbs.NewContextCmd(contexts.KindTenant),
		verbs.NewWhoamiCmd(),
		verbs.NewAuthCmd(),
		verbs.NewOrgCmd(),
		verbs.NewKeygenCmd(),
		verbs.NewEnrollCmd(),
		verbs.NewCreateCmd(),
		verbs.NewFindCmd(),
		verbs.NewScopeCmd(),
		verbs.NewDurabilityCmd(),
		verbs.NewIndexCmd(),
		verbs.NewDeleteCmd(),
		verbs.NewRestoreCmd(),
		verbs.NewTrashCmd(),
		verbs.NewGrantCmd(),
		verbs.NewRevokeCmd(),
		verbs.NewGrantsCmd(),
		verbs.NewTeamsCmd(),
		verbs.NewLoadCmd(),
		verbs.NewBenchCmd(),
		verbs.NewExportCmd(),
		verbs.NewCloneCmd(),
		verbs.NewRouteCmd(),
		local.NewCmd(),
	)
	version.Attach(root)

	return root
}

// topLevel answers the root's child that cmd sits under (cmd itself when
// it is one; the root for the root).
func topLevel(cmd *cobra.Command) *cobra.Command {
	for cmd.HasParent() && cmd.Parent().HasParent() {
		cmd = cmd.Parent()
	}

	return cmd
}

// applyFlagOverrides lets explicit connection flags win over the context.
func applyFlagOverrides(cmd *cobra.Command) error {
	f := cmd.Flags()
	if v, _ := f.GetString("directory"); v != "" {
		verbs.Conn.Directory = v
	}

	if v, _ := f.GetString("member"); v != "" {
		verbs.Conn.Member = v
	}

	if v, _ := f.GetString("domain"); v != "" {
		verbs.Conn.Domain = v
	}

	if f.Changed("ingress") {
		verbs.Conn.Ingress, _ = f.GetString("ingress")
	}

	return nil
}
