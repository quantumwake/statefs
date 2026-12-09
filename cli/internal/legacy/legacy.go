// Package legacy keeps the retired CLI names working for one release.
//
// Until this release there were four tools: statefsctl/sfsctl (tenant),
// statefsadm/sfsadm (operator, console door), statefsops/sfsops
// (operator, kube surface) and a small local-engine `statefs`. Now there
// are two — `statefs` and `statefs-admin`. The installers
// (scripts/install-cli.sh and `make install-cli`) remove the old names,
// but a link someone made by hand still works. A binary looks at the name it was run as (argv[0]); an old
// name prints one line on stderr saying what replaced it, then runs the
// same verb:
//
//	sfsctl whoami          → statefs whoami
//	sfsadm find --name x   → statefs-admin namespaces find --name x
//	sfsops cordon -n x     → statefs-admin namespaces cordon -n x
//	sfsops secrets show    → refused: the Secrets are Helm chart values now
//
// Delete this package and the hidden verbs it marks in a later release.
package legacy

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// Names maps each retired name to the tool that replaced it.
var Names = map[string]string{
	"sfsctl":     "statefs",
	"statefsctl": "statefs",
	"sfsadm":     "statefs-admin",
	"statefsadm": "statefs-admin",
	"sfsops":     "statefs-admin",
	"statefsops": "statefs-admin",
}

// movedAnnotation names a hidden legacy verb's new path, in cobra's
// Annotations.
const movedAnnotation = "statefs.moved"

// Invoked answers the name a binary was run as: argv[0]'s base, lower
// case, without a Windows .exe (Windows names are case-insensitive, so
// SFSADM.EXE is sfsadm).
func Invoked(arg0 string) string {
	return strings.TrimSuffix(strings.ToLower(filepath.Base(arg0)), ".exe")
}

// Retired answers whether name is one of the old tool names.
func Retired(name string) bool {
	_, ok := Names[name]
	return ok
}

// KubeByDefault answers whether a bare `login` under this name takes the
// kube door — true only for the old surface tool's names.
func KubeByDefault(name string) bool {
	return name == "sfsops" || name == "statefsops"
}

// Notice answers the one stderr line a retired name prints, naming the
// verb's new path when cmd is a moved verb; "" for a current name.
func Notice(name string, cmd *cobra.Command) string {
	now, ok := Names[name]
	if !ok {
		return ""
	}

	moved := ""
	if cmd != nil && cmd.Annotations[movedAnnotation] != "" {
		moved = fmt.Sprintf(" (`%s %s` is `%s %s`)", name, cmd.Name(), now, cmd.Annotations[movedAnnotation])
	}

	return fmt.Sprintf("%s is now `%s`%s; this name is removed in the next release", name, now, moved)
}

// Moved hides a verb registered at its old top-level path and records
// where it lives now ("namespaces find"), for Notice.
func Moved(now string, cmd *cobra.Command) *cobra.Command {
	cmd.Hidden = true
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}

	cmd.Annotations[movedAnnotation] = now
	return cmd
}

// Removed is a hidden verb that only refuses, saying where its job went.
// It takes any flags and arguments, so an old script fails on the
// explanation and not on a flag parse.
func Removed(use, where string) *cobra.Command {
	return &cobra.Command{
		Use:                use,
		Hidden:             true,
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return fmt.Errorf("`%s` was removed: %s", use, where)
		},
	}
}

// OldOpsFlags accepts, and ignores, the old sfsops root flags
// --kube-context and --namespace (and their STATEFS_KUBE_CONTEXT /
// STATEFS_NAMESPACE defaults), which only the removed secrets and s3 verbs
// read; cordon and groups always used the surface context's own. An old
// `sfsops groups --kube-context x` then runs instead of failing on an
// unknown flag.
func OldOpsFlags(root *cobra.Command) {
	pf := root.PersistentFlags()
	pf.String("kube-context", "", "ignored: the surface context names the kube context")
	pf.String("namespace", "", "ignored: the surface context names the kubernetes namespace")
	_ = pf.MarkHidden("kube-context")
	_ = pf.MarkHidden("namespace")
}

// ChartValues is where the removed `secrets` and `s3` verbs went.
const ChartValues = "the cluster's Kubernetes Secrets (statefs-secrets, statefs-s3) belong to the Helm chart now — set them as chart values (deploy/charts) at install or upgrade, and the release rolls what reads them"
