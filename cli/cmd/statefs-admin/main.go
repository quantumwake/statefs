// Command statefs-admin is the CLI for operators of an installation:
// tenants, namespaces in ANY tenant, and the groups that store them. It
// never holds a tenant identity; tenant work is `statefs`.
//
//	statefs-admin login https://console.example.com --user ops     console door
//	statefs-admin login --kube-context my-cluster                   kube door
//	statefs-admin login --domain abc.inst.example.com --user ops    console door, by domain
//	statefs-admin login --domain abc.inst.example.com --kubeconfig ./kubeconfig
//	                                                                kube door, own kubeconfig
//	statefs-admin tenants
//	statefs-admin namespaces find --name orders --tenant demo
//	statefs-admin namespaces delete -n <ns> --tenant demo
//	statefs-admin namespaces trash --tenant demo
//	statefs-admin namespaces restore -n <ns> --tenant demo
//	statefs-admin namespaces cordon -n <ns> --context my-cluster/statefs
//	statefs-admin groups
//
// It accepts both operator doors (verbs.DoorOf, doors.go): the console
// door (a cluster context — basic auth at the console ingress, whose nginx
// adds the cluster token) and the kube door (a surface context — the
// cluster token is read from the chart's Secret at run time). Each verb
// declares the door it needs and refuses the other by name:
//
//	console door   tenants; namespaces find|create|scope|durability|route|delete|restore|trash
//	kube door      namespaces cordon|uncordon; groups
//	either         login; context
//
// Run as sfsadm/statefsadm/sfsops/statefsops (retired names; the
// installers remove them, but a link someone made by hand still works) it
// prints one deprecation line on
// stderr and runs the same verb at its old path (`sfsadm find` is
// `namespaces find`); the removed `secrets` and `s3` verbs say where they
// went. See cli/internal/legacy.
package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/cli/internal/legacy"
	"github.com/quantumwake/statefs/cli/internal/verbs"
	"github.com/quantumwake/statefs/cli/internal/version"
	"github.com/quantumwake/statefs/pkg/contexts"
)

const (
	console = contexts.KindCluster
	kube    = contexts.KindSurface
)

func main() {
	invoked := legacy.Invoked(os.Args[0])
	root := newRoot(invoked)
	if legacy.Retired(invoked) {
		found, _, _ := root.Find(os.Args[1:])
		fmt.Fprintln(os.Stderr, legacy.Notice(invoked, found))
	}

	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "statefs-admin:", err)
		os.Exit(1)
	}
}

// newRoot builds the statefs-admin command tree. invoked is the name the
// binary was run as; a retired name adds that tool's old verb paths,
// hidden.
func newRoot(invoked string) *cobra.Command {
	var contextName string
	root := &cobra.Command{
		Use:           "statefs-admin",
		Short:         "statefs administration — tenants, namespaces in any tenant, groups",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			door := verbs.DoorOf(cmd)
			if door == "" {
				verbs.Conn.Context = contextName
				return applyFlagOverrides(cmd)
			}

			name, x, err := contexts.Resolve(contextName, "")
			if err != nil {
				return fmt.Errorf("%w — `%s` needs %s", err, cmd.CommandPath(), verbs.DoorHelp(cmd.Root().Name(), door))
			}

			if err := verbs.CheckDoor(cmd, name, x, door); err != nil {
				return err
			}

			verbs.Apply(name, x)
			verbs.Surface = x.Surface
			if v, _ := cmd.Flags().GetString("tenant"); v != "" {
				verbs.Conn.Tenant = v
			}

			return applyFlagOverrides(cmd)
		},
	}

	pf := root.PersistentFlags()
	pf.StringVar(&contextName, "context", "", "context to act as (default $STATEFS_CONTEXT, then the current one)")
	pf.String("directory", "", "console URL (console door) or directory URL (kube door); overrides the context")
	pf.String("tenant", "", "act inside this tenant on namespace verbs (default: the context's)")
	pf.String("domain", "", "installation domain: login names console.<domain> (console door) or directory.<domain> (kube door) from it; with --ingress, the *.<domain> hosts dialled through it")
	pf.String("ingress", "", "address serving *.<domain> hosts (kind: 127.0.0.1:80)")

	namespaces := &cobra.Command{
		Use:   "namespaces",
		Short: "Namespaces in any tenant: find, create, scope, durability, route, delete, restore, trash (console door); cordon, uncordon (kube door)",
	}
	namespaces.AddCommand(namespaceVerbs()...)
	namespaces.AddCommand(
		verbs.OnDoor(console, verbs.NewRestoreCmd()),
		verbs.OnDoor(console, verbs.NewTrashCmd()),
	)

	root.AddCommand(
		verbs.NewOperatorLoginCmd(legacy.KubeByDefault(invoked)),
		verbs.NewContextCmd(console, kube),
		verbs.OnDoor(console, verbs.NewTenantsCmd()),
		namespaces,
		verbs.OnDoor(kube, verbs.NewGroupsCmd()),
	)
	version.Attach(root)

	if !legacy.Retired(invoked) {
		return root
	}

	// The old tools' top-level verbs, hidden, at the paths their scripts use.
	if legacy.KubeByDefault(invoked) {
		legacy.OldOpsFlags(root)
	}

	for _, v := range namespaceVerbs() {
		root.AddCommand(legacy.Moved("namespaces "+v.Name(), v))
	}

	root.AddCommand(
		legacy.Removed("secrets", legacy.ChartValues),
		legacy.Removed("s3", legacy.ChartValues),
	)

	return root
}

// namespaceVerbs builds the namespace verbs, each marked with its door.
// Called twice under a retired name: once for `namespaces`, once for the
// hidden old top-level paths (a cobra command has one parent).
func namespaceVerbs() []*cobra.Command {
	return []*cobra.Command{
		verbs.OnDoor(console, verbs.NewFindCmd()),
		verbs.OnDoor(console, verbs.NewCreateCmd()),
		verbs.OnDoor(console, verbs.NewScopeCmd()),
		verbs.OnDoor(console, verbs.NewDurabilityCmd()),
		verbs.OnDoor(console, verbs.NewRouteCmd()),
		verbs.OnDoor(console, verbs.NewDeleteCmd()),
		verbs.OnDoor(kube, verbs.NewCordonCmd(true)),
		verbs.OnDoor(kube, verbs.NewCordonCmd(false)),
	}
}

// applyFlagOverrides lets explicit connection flags win over the context.
func applyFlagOverrides(cmd *cobra.Command) error {
	f := cmd.Flags()
	if v, _ := f.GetString("directory"); v != "" {
		verbs.Conn.Directory = v
	}

	if v, _ := f.GetString("domain"); v != "" {
		verbs.Conn.Domain = v
	}

	if f.Changed("ingress") {
		verbs.Conn.Ingress, _ = f.GetString("ingress")
	}

	return nil
}
