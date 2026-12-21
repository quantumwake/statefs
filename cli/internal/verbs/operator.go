// Operator-side verbs (statefs-admin): one login that records either
// operator door, and tenants. RFC-0015 §3.1: several doors, one context
// file. The doors themselves, and which verb needs which, are doors.go.
package verbs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/pkg/contexts"
)

// Surface is the install surface the current context names (the kube
// door). A main sets it from a surface context before a verb runs.
var Surface *contexts.Surface

// operatorLogin is what `statefs-admin login` was given.
type operatorLogin struct {
	// console door
	user   string
	tenant string
	// kube door
	kube        bool
	kubeconfig  string
	kubeContext string
	namespace   string
	release     string
	directory   string
	// both
	name string
}

// NewOperatorLoginCmd records an operator door as a context:
//
//	login [console-url] --user ops      the console door (basic auth at the
//	                                    console ingress) → a cluster context
//	login --kube-context <ctx>          the kube door (an install surface)
//	login --kube                        the kube door, chosen from kubectl's
//	                                    contexts → a surface context
//	login --kubeconfig <file>           the kube door through that file
//	                                    only (one file per installation)
//	login --domain <domain> ...         either door: name the installation
//	                                    by its domain (console.<domain>,
//	                                    directory.<domain>)
//
// kubeByDefault makes a bare `login` take the kube door; only the retired
// sfsops/statefsops names set it, so their muscle memory still works.
func NewOperatorLoginCmd(kubeByDefault bool) *cobra.Command {
	var o operatorLogin
	cmd := &cobra.Command{
		Use:   "login [console-url]",
		Short: "Record an operator door as a context: the console (--user; default " + ConsoleHint() + ") or the kube surface (--kube-context / --kube / --kubeconfig)",
		Long: `Two doors reach an installation, and each verb needs one of them:

  console door   login https://console.<domain> --user ops
                 basic auth at the console ingress; the password is prompted
                 and stored in the context file (0600). tenants and
                 namespaces find|create|scope|durability|route|delete use it.

  kube door      login --kube-context <ctx> [--namespace statefs]
                 (or --kube to choose from kubectl's contexts)
                 the kube context the cluster is installed in; the cluster
                 token is read from the chart's Secret at run time and never
                 stored. namespaces cordon|uncordon and groups use it.
                 --kubeconfig <file> pins the kubeconfig file: every kubectl
                 call of this context reads that file only.

Several installations: name each one by its domain and give each its own
kubeconfig file. Never merge a new cluster into your default kubeconfig.

  login --domain abc.inst.example.com --user ops
      console door: https://console.abc.inst.example.com,
      context console.abc.inst.example.com/ops
  login --domain abc.inst.example.com --kubeconfig ./kubeconfig --namespace statefs
      kube door: directory https://directory.abc.inst.example.com,
      context abc.inst.example.com/kube

A *.localhost domain (a kind rig) is plain http through 127.0.0.1:80.

Keep one context per door and pick per call with --context, or switch with
'context use'.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			kubeFlags := o.kube || o.kubeContext != "" || o.kubeconfig != "" || f.Changed("namespace") || f.Changed("release")
			kube := kubeFlags || kubeByDefault && len(args) == 0 && o.user == ""
			if kube && (len(args) == 1 || o.user != "" || o.tenant != "") {
				return fmt.Errorf("a console URL, --user and --tenant are the console door; --kube, --kube-context, --kubeconfig, --namespace and --release are the kube door; log in to one at a time")
			}

			if kube {
				return loginSurface(cmd, o)
			}

			return loginConsole(cmd, args, o)
		},
	}

	f := cmd.Flags()
	f.StringVar(&o.user, "user", "", "console door: the basic-auth user at the console ingress")
	f.StringVar(&o.tenant, "tenant", "", "console door: default --tenant for namespace verbs")
	f.BoolVar(&o.kube, "kube", false, "kube door: choose the kube context from a list")
	f.StringVar(&o.kubeconfig, "kubeconfig", "", "kube door: kubeconfig file of this installation; every kubectl call of the context reads it only (default: kubectl's own)")
	f.StringVar(&o.kubeContext, "kube-context", "", "kube door: kubectl context the cluster runs in")
	f.StringVar(&o.namespace, "namespace", "statefs", "kube door: kubernetes namespace the charts live in")
	f.StringVar(&o.release, "release", "", "kube door: helm release prefix")
	f.StringVar(&o.directory, "directory", "", "kube door: directory URL for the surface verbs (default: https://directory.<domain> with --domain, else found from the ingress)")
	f.StringVar(&o.name, "name", "", "context name (default <console-host>/<user>; kube door: <domain>/kube with --domain, else <kube-context>/<namespace>)")
	return cmd
}

// loginConsole records the console host + basic-auth user as a cluster
// context, after proving the pair opens the door. The cluster token never
// leaves the cluster: the console's nginx adds it on its proxy hop.
func loginConsole(cmd *cobra.Command, args []string, o operatorLogin) error {
	console := DefaultConsole()
	if domain := loginDomain(cmd); domain != "" {
		console = hostURL("console", domain)
		localIngress(domain)
	}

	if len(args) == 1 {
		console = strings.TrimRight(args[0], "/")
	}

	if console == "" {
		return ErrNoConsole
	}

	if o.user == "" {
		return fmt.Errorf("--user is required (the console's basic-auth user), or --kube-context for the kube door")
	}

	pass, err := promptSecret("password for " + o.user + "@" + contexts.Installation(console) + ": ")
	if err != nil {
		return err
	}

	Conn.Directory = console
	Conn.BasicAuth = &contexts.BasicAuth{User: o.user, Password: pass}
	if _, err := Client().Groups(cmd.Context()); err != nil {
		return fmt.Errorf("the console door refused: %w", err)
	}

	cfg, err := contexts.Load()
	if err != nil {
		return err
	}

	name := o.name
	if name == "" {
		name = contexts.ContextName(contexts.Installation(console), o.user)
	}

	cfg.Set(name, contexts.Context{Kind: contexts.KindCluster, Directory: console, Tenant: o.tenant, BasicAuth: Conn.BasicAuth, Ingress: Conn.Ingress, Domain: Conn.Domain})
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "context %s (current) → %s as %s (stored in %s, mode 0600)\n", name, console, o.user, contexts.Path())
	return nil
}

// loginSurface records where the cluster is installed as a surface
// context, after proving kubectl can reach it.
func loginSurface(cmd *cobra.Command, o operatorLogin) error {
	if o.kubeconfig != "" {
		var err error
		if o.kubeconfig, err = kubeconfigPath(o.kubeconfig); err != nil {
			return err
		}
	}

	// No --kube-context: offer the kubeconfig's contexts, then that
	// context's namespaces.
	if o.kubeContext == "" {
		var err error
		if o.kubeContext, err = pickKubeContext(o.kubeconfig); err != nil {
			return err
		}

		if !cmd.Flags().Changed("namespace") {
			if o.namespace, err = pickKubeNamespace(o.kubeconfig, o.kubeContext); err != nil {
				return err
			}
		}
	}

	if out, err := kubectlCmd(o.kubeconfig, "--context", o.kubeContext, "-n", o.namespace, "get", "deploy", "-o", "name").CombinedOutput(); err != nil {
		return fmt.Errorf("kubectl cannot reach %s/%s: %s", o.kubeContext, o.namespace, strings.TrimSpace(string(out)))
	}

	// The directory URL: --directory, else directory.<domain> with
	// --domain, else the rig's own ingress host named directory.<domain>.
	// A *.localhost host is a kind rig — dialled through 127.0.0.1:80.
	domain := loginDomain(cmd)
	directory := o.directory
	switch {
	case directory != "":
	case domain != "":
		directory = hostURL("directory", domain)
		localIngress(domain)
	default:
		directory = directoryFromIngress(o.kubeconfig, o.kubeContext, o.namespace)
		if strings.HasSuffix(directory, ".localhost") {
			localIngress(strings.TrimPrefix(contexts.Installation(directory), "directory."))
		}
	}

	cfg, err := contexts.Load()
	if err != nil {
		return err
	}

	name := o.name
	switch {
	case name != "":
	case domain != "":
		name = domain + "/kube"
	default:
		name = o.kubeContext + "/" + o.namespace
	}

	cfg.Set(name, contexts.Context{
		Kind: contexts.KindSurface, Directory: directory, Ingress: Conn.Ingress, Domain: Conn.Domain,
		Surface: &contexts.Surface{Kind: "kube", KubeContext: o.kubeContext, Namespace: o.namespace, Release: o.release, Kubeconfig: o.kubeconfig},
	})
	if err := cfg.Use(name); err != nil {
		return err
	}

	if err := cfg.Save(); err != nil {
		return err
	}

	fmt.Fprintf(cmd.OutOrStdout(), "context %s (current) → kube %s ns %s · kubeconfig %s · directory %s\n", name, o.kubeContext, o.namespace, kubeconfigWord(o.kubeconfig), orNone(directory))
	return nil
}

// loginDomain answers the installation domain given with --domain (the
// root flag), or "".
func loginDomain(cmd *cobra.Command) string {
	f := cmd.Flags().Lookup("domain")
	if f == nil {
		return ""
	}

	return strings.TrimSuffix(strings.TrimSpace(f.Value.String()), ".")
}

// localIngress dials a kind rig's *.localhost hosts through
// 127.0.0.1:80, unless --ingress already names an address. Other domains
// use plain DNS.
func localIngress(domain string) {
	if !isLocalhost(domain) || Conn.Ingress != "" {
		return
	}

	Conn.Ingress, Conn.Domain = "127.0.0.1:80", domain
}

// kubeconfigPath answers the absolute path of a kubeconfig file, and
// refuses one that does not exist: kubectl would only fail later, on
// every call.
func kubeconfigPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("--kubeconfig %s: %w", path, err)
	}

	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("--kubeconfig %s: no such file", abs)
	}

	if info.IsDir() {
		return "", fmt.Errorf("--kubeconfig %s: is a directory, not a kubeconfig file", abs)
	}

	return abs, nil
}

// checkKubeconfig refuses a surface whose kubeconfig file is gone (moved
// or deleted since login), before any kubectl call: kubectl's own error
// names neither the context nor the login that fixes it.
func checkKubeconfig(name string, s *contexts.Surface) error {
	if s == nil || s.Kubeconfig == "" {
		return nil
	}

	if _, err := os.Stat(s.Kubeconfig); err == nil {
		return nil
	}

	return fmt.Errorf("context %q: its kubeconfig %s no longer exists — log in again with the file's new path: statefs-admin login --kubeconfig <file> --kube-context %s --namespace %s --name %s",
		name, s.Kubeconfig, s.KubeContext, s.Namespace, name)
}

// kubeconfigWord names a context's kubeconfig for output.
func kubeconfigWord(path string) string {
	if path == "" {
		return "(kubectl default)"
	}

	return path
}

// directoryFromIngress finds the directory host among the namespace's
// ingresses ("" when none).
func directoryFromIngress(kubeconfig, kubeContext, namespace string) string {
	out, err := kubectlCmd(kubeconfig, "--context", kubeContext, "-n", namespace, "get", "ingress", "-o", "jsonpath={range .items[*]}{range .spec.rules[*]}{.host}{\"\\n\"}{end}{end}").Output()
	if err != nil {
		return ""
	}

	for _, h := range strings.Fields(string(out)) {
		if !strings.HasPrefix(h, "directory.") {
			continue
		}

		if strings.HasSuffix(h, ".localhost") {
			return "http://" + h
		}

		return "https://" + h
	}

	return ""
}

// pickKubeContext offers the contexts of a kubeconfig file (""
// = kubectl's default); the current one is marked.
func pickKubeContext(kubeconfig string) (string, error) {
	out, err := kubectlCmd(kubeconfig, "config", "get-contexts", "-o", "name").Output()
	if err != nil {
		return "", fmt.Errorf("kubectl config get-contexts: %w", err)
	}

	names := strings.Fields(string(out))
	if len(names) == 0 {
		return "", fmt.Errorf("kubectl knows no contexts in kubeconfig %s", kubeconfigWord(kubeconfig))
	}

	cur, _ := kubectlCmd(kubeconfig, "config", "current-context").Output()
	current := strings.TrimSpace(string(cur))
	labels := make([]string, 0, len(names))
	for _, n := range names {
		mark := "  "
		if n == current {
			mark = "* "
		}

		labels = append(labels, mark+n)
	}

	return pickOne("kube context", labels, names)
}

// pickKubeNamespace offers the namespaces of a kube context.
func pickKubeNamespace(kubeconfig, kubeContext string) (string, error) {
	out, err := kubectlCmd(kubeconfig, "--context", kubeContext, "get", "ns", "-o", "jsonpath={.items[*].metadata.name}").Output()
	if err != nil {
		return "", fmt.Errorf("kubectl get ns: %w", err)
	}

	names := strings.Fields(string(out))
	if len(names) == 0 {
		return "", fmt.Errorf("no namespaces in %s", kubeContext)
	}

	return pickOne("namespace in "+kubeContext, names, names)
}

func orNone(s string) string {
	if s == "" {
		return "(none found — pass --directory for cordon/uncordon/groups)"
	}

	return s
}

// TokenFromSurface reads the cluster token from the surface's Secret so a
// cluster-plane verb can run without the token in any environment.
func TokenFromSurface() error {
	if Conn.Token != "" || Surface == nil {
		return nil
	}

	if err := checkKubeconfig(Conn.Context, Surface); err != nil {
		return err
	}

	k := kube{config: Surface.Kubeconfig, ctx: Surface.KubeContext, ns: Surface.Namespace}
	if data, err := k.secretData(clusterSecretName); err == nil && len(data["registerToken"]) > 0 {
		Conn.Token = string(data["registerToken"])
		return nil
	}

	// A rig installed with --set registerToken (kind) has no Secret: the
	// directory Deployment carries the value in its env.
	out, err := k.run("get", "deploy", "-o",
		`jsonpath={range .items[*]}{.spec.template.spec.containers[*].env[?(@.name=="CLUSTER_REGISTER_TOKEN")].value}{"\n"}{end}`)
	if err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if v := strings.TrimSpace(line); v != "" {
				Conn.Token = v
				return nil
			}
		}
	}

	return fmt.Errorf("no cluster token: neither Secret %s nor a CLUSTER_REGISTER_TOKEN env in %s/%s", clusterSecretName, k.ctx, k.ns)
}

// NewTenantsCmd lists / creates / deletes tenants (statefs-admin, the
// console door).
func NewTenantsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "tenants",
		Short: "List tenants (create and delete are its subcommands)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ts, err := Client().Tenants(cmd.Context())
			if err != nil {
				return err
			}

			for _, t := range ts {
				fmt.Fprintf(cmd.OutOrStdout(), "%-24s %s\n", t.Slug, t.DisplayName+t.Name)
			}

			return nil
		},
	}

	var (
		slug, tname, admin string
	)
	create := &cobra.Command{
		Use:   "create",
		Short: "Create a tenant, optionally with its first admin (password prompted)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if slug == "" {
				return fmt.Errorf("--slug is required")
			}

			var pass string
			if admin != "" {
				var err error
				if pass, err = promptSecret("password for " + admin + " (empty if the username exists already): "); err != nil {
					return err
				}
			}

			out, err := Client().CreateTenant(cmd.Context(), slug, tname, admin, pass)
			if err != nil {
				return err
			}

			fmt.Fprintf(cmd.OutOrStdout(), "created tenant %v\n", out["slug"])
			return nil
		},
	}
	create.Flags().StringVar(&slug, "slug", "", "tenant slug")
	create.Flags().StringVar(&tname, "name", "", "display name")
	create.Flags().StringVar(&admin, "admin", "", "first admin's username")
	cmd.AddCommand(create)

	var yes bool
	del := &cobra.Command{
		Use:   "delete <slug>",
		Short: "Delete a tenant (its identities' seats and grants)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !yes {
				return fmt.Errorf("pass --yes to delete tenant %s", args[0])
			}

			return Client().DeleteTenant(cmd.Context(), args[0])
		},
	}
	del.Flags().BoolVarP(&yes, "yes", "y", false, "confirm")
	cmd.AddCommand(del)
	return cmd
}
