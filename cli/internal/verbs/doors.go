// Doors: how statefs-admin reaches an installation. There are two
// operator doors, and each verb declares the one it needs:
//
//	console door   a cluster context (contexts.KindCluster): basic auth at
//	               the console ingress; the console's nginx adds the cluster
//	               token on its proxy hop. tenants and the namespace verbs
//	               that act in any tenant go this way.
//	kube door      a surface context (contexts.KindSurface): the kube
//	               context the cluster is installed in; the cluster token is
//	               read from the chart's Secret at run time (TokenFromSurface).
//	               cordon, uncordon, and groups go this way.
//
// A verb run with the other door's context is refused by name, with the
// login that would open the right one. login and context need no door.
package verbs

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/pkg/contexts"
)

// doorAnnotation carries a command's door in cobra's Annotations.
const doorAnnotation = "statefs.door"

// OnDoor marks cmd as needing door (contexts.KindCluster or
// contexts.KindSurface) and answers it, for chaining in AddCommand.
func OnDoor(door contexts.Kind, cmd *cobra.Command) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}

	cmd.Annotations[doorAnnotation] = string(door)
	return cmd
}

// DoorOf answers the door a command needs — its own mark, else the
// nearest marked ancestor's; "" when it needs none.
func DoorOf(cmd *cobra.Command) contexts.Kind {
	for c := cmd; c != nil; c = c.Parent() {
		if d := c.Annotations[doorAnnotation]; d != "" {
			return contexts.Kind(d)
		}
	}

	return ""
}

// CheckDoor refuses context x (named name) when it is not the door cmd
// needs, saying which door that is and how to open it.
func CheckDoor(cmd *cobra.Command, name string, x contexts.Context, door contexts.Kind) error {
	if x.Kind == door {
		return nil
	}

	if x.Kind == contexts.KindTenant {
		return fmt.Errorf("context %q is a tenant seat — tenant work is `statefs`; `%s` needs %s", name, cmd.CommandPath(), DoorHelp(cmd.Root().Name(), door))
	}

	return fmt.Errorf("`%s` needs %s; context %q is the %s", cmd.CommandPath(), DoorHelp(cmd.Root().Name(), door), name, doorWord(x.Kind))
}

// DoorHelp names a door and the login that opens it.
func DoorHelp(tool string, door contexts.Kind) string {
	if door == contexts.KindSurface {
		return "the kube door (a surface context: `" + tool + " login --kube-context <ctx>`, or `" + tool + " login --kubeconfig <file> --kube-context <ctx>` (or --domain <domain>) for an installation with its own kubeconfig, then --context <name> or `" + tool + " context use`)"
	}

	return "the console door (a console context: `" + tool + " login https://console.<domain> --user <you>`, then --context <name> or `" + tool + " context use`)"
}

func doorWord(k contexts.Kind) string {
	switch k {
	case contexts.KindSurface:
		return "kube door (a surface context)"
	case contexts.KindCluster:
		return "console door (a console context)"
	}

	return string(k) + " context"
}
