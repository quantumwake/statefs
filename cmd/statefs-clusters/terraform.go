package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// invocation is one external command the tool runs: its argv, the
// working directory, and the environment it adds or removes. The
// environment the tool adds holds paths only; secrets reach Terraform
// from the caller's own environment, untouched and never printed.
type invocation struct {
	Argv  []string
	Dir   string
	Env   []string // KEY=value pairs added (they win over the caller's)
	Unset []string // keys removed from the caller's environment
	// StdoutTo, when set, receives the command's standard output in a
	// new file of mode 0600 (doctl prints a kubeconfig).
	StdoutTo string
	// SecretEnv are NAME=value pairs from the folder's secrets.env. They
	// are added to the environment (and win over the caller's) and are
	// never printed: String shows their names only.
	SecretEnv []string
	// Stdin, when set, is the command's standard input (terraform console).
	Stdin string
}

// kubeEnv names what is removed from every command the tool runs:
// KUBECONFIG and every KUBE_* variable (the Kubernetes and Helm
// providers read KUBE_CONFIG_PATH, KUBE_CTX, KUBE_HOST, KUBE_TOKEN and
// more). No command may fall back to an ambient kubeconfig, context or
// cluster. Terraform's own providers take the new cluster's endpoint
// from the configuration. The dry run prints these keys as "env -u".
var kubeEnv = []string{"KUBECONFIG", "KUBE_*"}

// dropped reports whether key matches one of the patterns: a name, or
// a prefix ending in "*".
func dropped(key string, patterns []string) bool {
	for _, p := range patterns {
		if prefix, ok := strings.CutSuffix(p, "*"); ok && strings.HasPrefix(key, prefix) {
			return true
		}
		if key == p {
			return true
		}
	}
	return false
}

// childEnv is the caller's environment without kubeEnv: the
// environment of every child process the tool starts (terraform,
// doctl, aws, kind, docker, git).
func childEnv() []string {
	return invocation{Unset: kubeEnv}.environ(os.Environ())
}

// terraformPlan builds the commands of plan, apply or destroy for a
// folder: `init`, then the action, against deploy/terraform/<cloud>
// with the folder's var file, state file and data dir. extra goes to
// the action after the tool's own arguments.
func terraformPlan(tf, repo string, f *folder, cloud, action string, extra []string) ([]invocation, error) {
	switch action {
	case "plan", "apply", "destroy", "console":
	default:
		return nil, fmt.Errorf("unknown terraform action %q", action)
	}
	if !isCloud(cloud) {
		return nil, fmt.Errorf("cluster %s: unknown cloud %q (cluster.json, or a state with a digitalocean or aws resource)", f.Name, cloud)
	}
	if !fileExists(f.varsPath()) {
		return nil, fmt.Errorf("cluster %s: no %s in %s (a copied-in state can be viewed, not planned)", f.Name, varsFile, f.Dir)
	}
	root := filepath.Join(repo, "deploy", "terraform", cloud)
	env := []string{"TF_DATA_DIR=" + f.dataDir()}
	chdir := "-chdir=" + root

	initCmd := invocation{
		Argv:  []string{tf, chdir, "init", "-input=false"},
		Dir:   f.Dir,
		Env:   env,
		Unset: kubeEnv,
	}
	args := []string{tf, chdir, action,
		"-var-file=" + f.varsPath(),
		"-state=" + f.statePath(),
	}
	args = append(args, extra...)
	run := invocation{Argv: args, Dir: f.Dir, Env: env, Unset: kubeEnv}
	if action == "console" {
		// Read only: it evaluates the expression against the folder's
		// var file and state, and changes nothing. It gets no secret:
		// every secret name is removed from its environment, and each
		// write-only variable gets a placeholder so that the
		// validations of variables.tf pass. The chart values hold none
		// of them.
		run.Argv = []string{tf, chdir, "console", "-no-color", "-var-file=" + f.varsPath(), "-state=" + f.statePath()}
		run.Stdin = "module.install.statefs_values\n"
		for _, s := range secretSpecs {
			run.Unset = append(run.Unset, s.Env)
			if s.Var != "" {
				run.Env = append(run.Env, s.Env+"="+consolePlaceholder)
			}
		}
	}
	return []invocation{initCmd, run}, nil
}

// consolePlaceholder stands in for a write-only variable in terraform
// console. It is not a secret.
const consolePlaceholder = "placeholder-for-console"

func isCloud(c string) bool {
	for _, x := range clouds {
		if c == x {
			return true
		}
	}
	return false
}

// environ returns the environment of inv: the caller's, without
// inv.Unset and the keys of inv.Env and inv.SecretEnv, plus inv.Env and
// inv.SecretEnv.
func (inv invocation) environ(base []string) []string {
	drop := append([]string{}, inv.Unset...)
	for _, kv := range append(append([]string{}, inv.Env...), inv.SecretEnv...) {
		drop = append(drop, strings.SplitN(kv, "=", 2)[0])
	}
	var out []string
	for _, kv := range base {
		if dropped(strings.SplitN(kv, "=", 2)[0], drop) {
			continue
		}
		out = append(out, kv)
	}
	out = append(out, inv.Env...)
	return append(out, inv.SecretEnv...)
}

// String prints inv as a shell line. Only the paths the tool sets are
// shown; no value of the caller's environment is.
func (inv invocation) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "(cd %s && ", shellQuote(inv.Dir))
	if len(inv.Unset) > 0 {
		fmt.Fprintf(&b, "env")
		for _, k := range unsetKeys(inv.Unset, os.Environ()) {
			fmt.Fprintf(&b, " -u %s", k)
		}
		b.WriteString(" ")
	}
	for _, kv := range inv.Env {
		k, v, _ := strings.Cut(kv, "=")
		fmt.Fprintf(&b, "%s=%s ", k, shellQuote(v))
	}
	for i, a := range inv.Argv {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(shellQuote(a))
	}
	if inv.StdoutTo != "" {
		fmt.Fprintf(&b, " > %s", shellQuote(inv.StdoutTo))
	}
	if inv.Stdin != "" {
		fmt.Fprintf(&b, " <<< %s", shellQuote(strings.TrimSpace(inv.Stdin)))
	}
	b.WriteString(")")
	if len(inv.SecretEnv) > 0 {
		names := make([]string, len(inv.SecretEnv))
		for i, kv := range inv.SecretEnv {
			names[i] = strings.SplitN(kv, "=", 2)[0]
		}
		fmt.Fprintf(&b, "  # plus from %s: %s", secretsFile, strings.Join(names, " "))
	}
	return b.String()
}

// unsetKeys returns KUBECONFIG and the keys of base that match the
// patterns, for the dry run's "env -u" list. It prints names only.
func unsetKeys(patterns, base []string) []string {
	keys := []string{"KUBECONFIG"}
	for _, kv := range base {
		k := strings.SplitN(kv, "=", 2)[0]
		if k != "KUBECONFIG" && dropped(k, patterns) {
			keys = append(keys, k)
		}
	}
	return keys
}

// argRE is what a cluster name or a region from a state may look like
// before it becomes an argument of doctl or aws.
var argRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// runner runs invocations. dryRun prints them instead.
type runner struct {
	dryRun bool
	stdout io.Writer
	stderr io.Writer
	stdin  io.Reader
}

func (r *runner) run(inv invocation) error {
	if r.dryRun {
		fmt.Fprintln(r.stdout, inv.String())
		return nil
	}
	cmd := inv.command()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r.stdin, r.stdout, r.stderr
	if inv.Stdin != "" {
		cmd.Stdin = strings.NewReader(inv.Stdin)
	}
	if inv.StdoutTo == "" {
		return cmd.Run()
	}
	cmd.Stdout = nil
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	return os.WriteFile(inv.StdoutTo, out, 0o600)
}

func (inv invocation) command() *exec.Cmd {
	cmd := exec.Command(inv.Argv[0], inv.Argv[1:]...)
	cmd.Dir = inv.Dir
	cmd.Env = inv.environ(os.Environ())
	return cmd
}

// output runs inv and returns its standard output and error together.
// It never runs in a dry run.
func (r *runner) output(inv invocation) ([]byte, error) {
	cmd := inv.command()
	if inv.Stdin != "" {
		cmd.Stdin = strings.NewReader(inv.Stdin)
	}
	return cmd.CombinedOutput()
}

// kubeconfigPlan builds the command that writes a cluster's kubeconfig
// into its folder. It is built from the cloud, the cluster name and the
// region, never from a command string stored in the state.
//
// DigitalOcean: doctl prints the kubeconfig; the tool writes it (0600).
// AWS: the aws CLI writes the file named by --kubeconfig, and only it.
func kubeconfigPlan(v *clusterView, f *folder, vars map[string]string) (invocation, error) {
	name := v.Facts["cluster_name"]
	if name == "" {
		return invocation{}, fmt.Errorf("cluster %s: no cluster_name in its state (not applied yet?)", v.Name)
	}
	// Both values come from a state file, which may be a copy from
	// anywhere: they become arguments only when they look like a name.
	if !argRE.MatchString(name) {
		return invocation{}, fmt.Errorf("cluster %s: cluster_name %q is not a cluster name", v.Name, name)
	}
	if v.Region != "" && !argRE.MatchString(v.Region) {
		return invocation{}, fmt.Errorf("cluster %s: region %q is not a region", v.Name, v.Region)
	}
	inv := invocation{Dir: f.Dir, Unset: kubeEnv}
	switch v.Cloud {
	case cloudDigitalOcean:
		inv.Argv = []string{"doctl", "kubernetes", "cluster", "kubeconfig", "show", name}
		inv.StdoutTo = f.kubeconfigPath()
		return inv, nil
	case cloudAWS:
		if v.Region == "" {
			return invocation{}, errors.New("no region in the state or the tfvars file")
		}
		inv.Argv = []string{"aws", "eks", "update-kubeconfig", "--name", name, "--region", v.Region, "--kubeconfig", f.kubeconfigPath()}
		if p := vars["aws_profile"]; p != "" {
			inv.Argv = append(inv.Argv, "--profile", p)
		}
		return inv, nil
	}
	return invocation{}, fmt.Errorf("cluster %s: unknown cloud %q", v.Name, v.Cloud)
}
