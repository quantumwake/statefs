// Command statefs-clusters keeps the statefs cloud instances you make
// with deploy/terraform, one folder each, and shows them on a local web
// page. It is a tool for development and testing.
//
// Each cluster is a folder under statefs-clusters/ at the repository
// root (gitignored; --dir or STATEFS_CLUSTERS_DIR names another):
//
//	statefs-clusters/<name>/
//	  cluster.json        name, cloud, created time, source commit (no secret)
//	  inputs/             setup: the answers (cluster-values.yaml) and record.json
//	  rendered/           setup: terraform.tfvars rendered from the answers
//	  terraform.tfvars    new: your values (a folder made by new has no inputs/)
//	  terraform.tfstate   this cluster's state (it holds secrets: mode 0700 folder)
//	  .terraform/         this cluster's Terraform data dir (TF_DATA_DIR)
//	  history/            setup: inputs/ and rendered/ of each successful apply
//	  secrets.env         setup --save-secrets only (mode 0600)
//	  kubeconfig          written by `statefs-clusters kubeconfig <name>`
//
// setup.go has the guided setup; answers.go the order of precedence.
// A folder that holds only a state file (terraform.tfstate, or one
// *.tfstate) is a cluster too: copy any statefs state in to see it.
//
// The commands:
//
//	statefs-clusters setup <name> [--cloud c] [--values f] [--set k=v ...] [--non-interactive] [--save-secrets] [--advanced]
//	statefs-clusters render <name> [--no-terraform]
//	statefs-clusters upgrade <name> [--values f] [--set k=v ...] [--apply]
//	statefs-clusters rollback <name> [--to <history entry>]
//	statefs-clusters new <name> --cloud digitalocean|aws
//	statefs-clusters plan|apply|destroy <name> [-- terraform args]
//	statefs-clusters list
//	statefs-clusters show <name>
//	statefs-clusters kubeconfig <name>
//	statefs-clusters portal [--addr 127.0.0.1:8471]
//
// --dry-run prints the commands plan, apply, destroy and kubeconfig
// would run, and runs none.
//
// Safety rules:
//   - Secrets (DIGITALOCEAN_ACCESS_TOKEN, SPACES_*, TF_VAR_dns01_token,
//     TF_VAR_database_password, TF_VAR_image_pull_password, AWS
//     credentials) come from your environment. The tool never prints
//     them, and never forwards them anywhere but to the Terraform,
//     doctl or aws process it starts. It stores them only when you ask
//     (setup --save-secrets: secrets.env, mode 0600), and then gives
//     them to the Terraform action of plan, apply and destroy only.
//   - State is read with a whitelist: outputs marked sensitive are
//     skipped, and no resource attribute but the Kubernetes cluster's
//     name, region and ARN is decoded.
//   - No command uses the ambient kubeconfig or context: KUBECONFIG and
//     every KUBE_* variable are removed from every child process
//     (terraform, doctl, aws, kind, docker, git), and each printed
//     kubectl command names the cluster folder's own kubeconfig and an
//     explicit --context.
//   - The portal binds to a loopback address only, answers only to a
//     loopback Host header, and only reads. Its health check probes
//     only hosts under the instance's domain output.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"
)

const usage = `statefs-clusters: one folder per statefs cloud cluster, and a local portal.

  statefs-clusters setup <name> [--cloud c] [--values file] [--set key=value ...]
                         [--non-interactive] [--save-secrets] [--advanced]
  statefs-clusters render <name> [--no-terraform]
  statefs-clusters upgrade <name> [--values file] [--set key=value ...] [--apply]
  statefs-clusters rollback <name> [--to <history entry>]
  statefs-clusters new <name> --cloud digitalocean|aws
  statefs-clusters plan|apply|destroy <name> [-- terraform args]
  statefs-clusters list
  statefs-clusters show <name>
  statefs-clusters kubeconfig <name>
  statefs-clusters portal [--addr 127.0.0.1:8471]

Flags for every command:
  --dir <path>   the clusters folder (default: <repo>/statefs-clusters, or STATEFS_CLUSTERS_DIR)
  --repo <path>  the statefs checkout (default: found from the working directory)
  --dry-run      print the commands and the files, run and write none

setup and upgrade: --set beats --values beats the stored answers, then a
prompt asks for what is missing, then the defaults of variables.tf apply.
--non-interactive never prompts: it fails and names every missing value.

Guide: docs/guides/cluster-folders.md
`

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "statefs-clusters:", err)
		os.Exit(1)
	}
}

// app is one run of the tool.
type app struct {
	repo   string
	dir    string
	self   string // how to call the tool, for printed commands
	tf     string
	runner *runner
	out    io.Writer
	errOut io.Writer // prompts and notes
	prompt *prompter // made on first use
	now    func() time.Time
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprint(stdout, usage)
		return nil
	}
	cmd, rest := args[0], args[1:]

	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("dir", os.Getenv("STATEFS_CLUSTERS_DIR"), "the clusters folder")
	repo := fs.String("repo", "", "the statefs checkout")
	dryRun := fs.Bool("dry-run", false, "print the commands, run none")
	cloud := fs.String("cloud", "", "new: digitalocean or aws")
	addr := fs.String("addr", "127.0.0.1:8471", "portal: listen address (loopback only)")
	var so setupOpts
	var sets setFlags
	fs.StringVar(&so.values, "values", "", "setup, upgrade: a values file (YAML)")
	fs.Var(&sets, "set", "setup, upgrade: key=value (repeat it)")
	fs.BoolVar(&so.nonInteractive, "non-interactive", false, "setup, upgrade: never prompt")
	fs.BoolVar(&so.saveSecrets, "save-secrets", false, "setup: write the secrets to <folder>/secrets.env (0600)")
	fs.BoolVar(&so.advanced, "advanced", false, "setup, upgrade: also prompt the advanced questions")
	fs.BoolVar(&so.apply, "apply", false, "upgrade: apply, not plan")
	to := fs.String("to", "", "rollback: the history entry (default: the newest)")
	noTF := fs.Bool("no-terraform", false, "render: do not run terraform console")

	pos, extra, err := parseArgs(fs, rest)
	if err != nil {
		return err
	}

	a, err := newApp(*repo, *dir, *dryRun, stdin, stdout, stderr)
	if err != nil {
		return err
	}

	so.sets, so.cloud = sets, *cloud

	switch cmd {
	case "setup":
		return a.cmdSetup(one(pos), so)
	case "upgrade":
		return a.cmdUpgrade(one(pos), so)
	case "rollback":
		return a.cmdRollback(one(pos), *to)
	case "render":
		return a.cmdRender(one(pos), *noTF)
	case "new":
		return a.cmdNew(one(pos), *cloud)
	case "plan", "apply", "destroy":
		return a.cmdTerraform(cmd, one(pos), extra)
	case "list":
		return a.cmdList()
	case "show":
		return a.cmdShow(one(pos))
	case "kubeconfig":
		return a.cmdKubeconfig(one(pos))
	case "portal":
		return a.cmdPortal(*addr)
	}
	return fmt.Errorf("unknown command %q\n\n%s", cmd, usage)
}

// parseArgs parses flags placed anywhere among the positional
// arguments; everything after "--" is returned as extra.
func parseArgs(fs *flag.FlagSet, args []string) (pos, extra []string, err error) {
	for i, a := range args {
		if a == "--" {
			args, extra = args[:i], args[i+1:]
			break
		}
	}
	for {
		if err := fs.Parse(args); err != nil {
			return nil, nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, extra, nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

func one(pos []string) string {
	if len(pos) == 0 {
		return ""
	}
	return pos[0]
}

func newApp(repo, dir string, dryRun bool, stdin io.Reader, stdout, stderr io.Writer) (*app, error) {
	if repo == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		repo, err = findRepo(wd)
		if err != nil {
			return nil, err
		}
	}
	repo, err := filepath.Abs(repo)
	if err != nil {
		return nil, err
	}
	if dir == "" {
		dir = filepath.Join(repo, "statefs-clusters")
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	tf := os.Getenv("TERRAFORM")
	if tf == "" {
		tf = "terraform"
	}
	return &app{
		repo:   repo,
		dir:    dir,
		self:   "bin/statefs-clusters",
		tf:     tf,
		runner: &runner{dryRun: dryRun, stdin: stdin, stdout: stdout, stderr: stderr},
		out:    stdout,
		errOut: stderr,
		now:    time.Now,
	}, nil
}

// findRepo walks up from dir to the statefs checkout: the first folder
// with deploy/terraform/digitalocean/main.tf.
func findRepo(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for d := dir; ; d = filepath.Dir(d) {
		if fileExists(filepath.Join(d, "deploy", "terraform", "digitalocean", "main.tf")) {
			return d, nil
		}
		if filepath.Dir(d) == d {
			return "", errors.New("run this inside a statefs checkout, or pass --repo")
		}
	}
}

// ensureDir makes the clusters folder (0700) with a .gitignore that
// ignores everything in it: the folders hold state, and state holds
// secrets.
func (a *app) ensureDir() error {
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return err
	}
	gi := filepath.Join(a.dir, ".gitignore")
	if fileExists(gi) {
		return nil
	}
	return os.WriteFile(gi, []byte("# Cluster folders hold Terraform state, and state holds secrets. Never commit them.\n*\n"), 0o600)
}

func (a *app) cmdNew(name, cloud string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("name %q: 1-24 lowercase letters, digits or dashes, not starting or ending with a dash (it becomes the instance label)", name)
	}
	if !isCloud(cloud) {
		return fmt.Errorf("--cloud must be one of %s", strings.Join(clouds, ", "))
	}
	dir := filepath.Join(a.dir, name)
	if fileExists(dir) {
		return fmt.Errorf("%s exists: pick another name", dir)
	}
	if err := a.uniqueInstance(name); err != nil {
		return err
	}
	example, err := os.ReadFile(filepath.Join(a.repo, "deploy", "terraform", cloud, "terraform.tfvars.example"))
	if err != nil {
		return err
	}
	if err := a.ensureDir(); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, varsFile), []byte(setInstance(string(example), name)), 0o600); err != nil {
		return err
	}
	m := &meta{Name: name, Cloud: cloud, Created: a.now().UTC(), SourceCommit: gitCommit(a.repo)}
	if err := writeMeta(dir, m); err != nil {
		return err
	}
	fmt.Fprintf(a.out, `made %s

Next:
  1. Edit %s (parent_domain, image_registry, image_tag, ...).
  2. Export the secrets the %s root needs (see the comments at the end of that file).
  3. %s plan %s
`, relTo(a.repo, dir), relTo(a.repo, filepath.Join(dir, varsFile)), cloud, a.self, name)
	return nil
}

// uniqueInstance refuses a name that another folder's state already
// uses as its instance label (a copied-in state under another folder
// name).
func (a *app) uniqueInstance(name string) error {
	folders, err := listFolders(a.dir)
	if err != nil {
		return err
	}
	for _, f := range folders {
		if view(f, a.self, a.repo).Instance == name {
			return fmt.Errorf("folder %s already holds an instance labelled %q", f.Name, name)
		}
	}
	return nil
}

func (a *app) load(name string) (*folder, *clusterView, error) {
	f, err := findFolder(a.dir, name)
	if err != nil {
		return nil, nil, err
	}
	return f, view(f, a.self, a.repo), nil
}

func (a *app) cmdTerraform(action, name string, extra []string) error {
	f, v, err := a.load(name)
	if err != nil {
		return err
	}
	invs, err := terraformPlan(a.tf, a.repo, f, v.Cloud, action, extra)
	if err != nil {
		return err
	}
	secretEnv, err := a.terraformSecrets(f)
	if err != nil {
		return err
	}
	// Only the action gets the saved secrets: init needs none.
	invs[len(invs)-1].SecretEnv = secretEnv
	if f.Meta != nil && f.Meta.LastApplyFrom != "" && action != "plan" {
		if now := gitCommit(a.repo); now != "" && now != f.Meta.LastApplyFrom {
			fmt.Fprintf(a.errOut, "note: the last apply of %s used commit %s; this checkout is %s\n", name, f.Meta.LastApplyFrom, now)
		}
	}
	for _, inv := range invs {
		if err := a.runner.run(inv); err != nil {
			return fmt.Errorf("%s: %w", strings.Join(inv.Argv[:3], " "), err)
		}
	}
	if a.runner.dryRun || action != "apply" {
		return nil
	}
	if h, err := a.snapshot(f); err != nil {
		return fmt.Errorf("apply done, but the history copy failed: %w", err)
	} else if h != "" {
		fmt.Fprintf(a.out, "kept the applied inputs in %s/%s\n", historyDir, h)
	}
	if f.Meta == nil {
		return nil
	}
	f.Meta.LastApply = a.now().UTC()
	f.Meta.LastApplyFrom = gitCommit(a.repo)
	return writeMeta(f.Dir, f.Meta)
}

// terraformSecrets checks a setup folder's secrets before a Terraform
// action, and returns the pairs of its secrets.env. A folder made by
// new is not checked: its secrets are the caller's business.
func (a *app) terraformSecrets(f *folder) ([]string, error) {
	file, err := readSecretsEnv(f.Dir)
	if err != nil {
		return nil, err
	}
	if isSetupFolder(f) {
		c, err := storedAnswers(f)
		if err != nil {
			return nil, err
		}
		if miss := missingSecrets(secretStates(neededSecrets(c), file)); len(miss) > 0 {
			msg := fmt.Sprintf("cluster %s needs these secrets: %s. Export them in your shell, or keep them in %s with setup --save-secrets", f.Name, strings.Join(miss, ", "), secretsFile)
			if !a.runner.dryRun {
				return nil, errors.New(msg)
			}
			fmt.Fprintln(a.errOut, "note: "+msg)
		}
	}
	return secretEnvPairs(file), nil
}

func (a *app) cmdList() error {
	folders, err := listFolders(a.dir)
	if err != nil {
		return err
	}
	if len(folders) == 0 {
		fmt.Fprintf(a.out, "no clusters in %s\n", a.dir)
		return nil
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tCLOUD\tREGION\tSTATUS\tRESOURCES\tCHANGED\tDOMAIN")
	for _, f := range folders {
		v := view(f, a.self, a.repo)
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", clean(v.Name), dash(v.Cloud), dash(v.Region), v.Status, v.Resources, fmtTime(v.Changed), dash(v.Domain))
	}
	return w.Flush()
}

func (a *app) cmdShow(name string) error {
	_, v, err := a.load(name)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(w, "name\t%s\n", clean(v.Name))
	fmt.Fprintf(w, "folder\t%s\n", v.Dir)
	fmt.Fprintf(w, "cloud\t%s\n", dash(v.Cloud))
	fmt.Fprintf(w, "region\t%s\n", dash(v.Region))
	fmt.Fprintf(w, "status\t%s\n", v.Status)
	if v.Problem != "" {
		fmt.Fprintf(w, "problem\t%s\n", clean(v.Problem))
	}
	fmt.Fprintf(w, "created\t%s\n", fmtTime(v.Created))
	fmt.Fprintf(w, "changed\t%s\n", fmtTime(v.Changed))
	fmt.Fprintf(w, "source commit\t%s\n", dash(v.SourceCommit))
	fmt.Fprintf(w, "resources\t%d\n", v.Resources)
	fmt.Fprintf(w, "sensitive outputs\t%d hidden\n", v.HiddenOutputs)
	if v.CopiedIn {
		fmt.Fprintf(w, "note\tno cluster.json: a copied-in state (view only)\n")
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if len(v.Links) > 0 {
		fmt.Fprintln(a.out, "\nlinks")
		w = tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
		for _, l := range v.Links {
			fmt.Fprintf(w, "  %s\t%s\n", clean(l.Label), clean(l.URL))
		}
		w.Flush()
	}
	if len(v.Facts) > 0 {
		fmt.Fprintln(a.out, "\noutputs")
		w = tabwriter.NewWriter(a.out, 0, 0, 2, ' ', 0)
		for _, k := range sortedKeys(v.Facts) {
			fmt.Fprintf(w, "  %s\t%s\n", clean(k), clean(v.Facts[k]))
		}
		w.Flush()
	}
	if len(v.Commands) > 0 {
		fmt.Fprintln(a.out, "\ncommands")
		for _, c := range v.Commands {
			fmt.Fprintf(a.out, "  # %s\n  %s\n", c.Label, clean(c.Text))
		}
	}
	return nil
}

func (a *app) cmdKubeconfig(name string) error {
	f, v, err := a.load(name)
	if err != nil {
		return err
	}
	vars := readTFVars(f.varsPath())
	inv, err := kubeconfigPlan(v, f, vars)
	if err != nil {
		return err
	}
	if err := a.runner.run(inv); err != nil {
		return fmt.Errorf("%s: %w", inv.Argv[0], err)
	}
	if a.runner.dryRun {
		return nil
	}
	if err := os.Chmod(f.kubeconfigPath(), 0o600); err != nil {
		return err
	}
	ctx := currentContext(f.kubeconfigPath())
	fmt.Fprintf(a.out, "wrote %s\nuse it with: kubectl --kubeconfig %s --context %s ...\n",
		f.kubeconfigPath(), shellQuote(f.kubeconfigPath()), shellQuote(ctx))
	return nil
}

// checkoutImageTag is the image tag that matches this checkout: its
// release tag (v*) when HEAD is exactly on one, else its 7-character
// short commit. deploy/clusters.mk tags the images it builds the same
// way, so the default image_tag names the images built from here.
// "" when git is not there.
func checkoutImageTag(repo string) string {
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = childEnv()
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if t := git("describe", "--tags", "--exact-match", "--match", "v*", "HEAD"); t != "" {
		return t
	}
	return git("rev-parse", "--short=7", "HEAD")
}

// gitCommit returns HEAD of the checkout, with "-dirty" when it has
// uncommitted changes; "" when git is not there.
func gitCommit(repo string) string {
	git := func(args ...string) ([]byte, error) {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = childEnv()
		return cmd.Output()
	}
	out, err := git("rev-parse", "--short=12", "HEAD")
	if err != nil {
		return ""
	}
	c := strings.TrimSpace(string(out))
	st, err := git("status", "--porcelain", "--untracked-files=no")
	if err == nil && len(strings.TrimSpace(string(st))) > 0 {
		c += "-dirty"
	}
	return c
}

// dash returns s for the terminal: "-" when empty, and without
// control characters (a copied-in state could carry escape sequences).
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return clean(s)
}

func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return -1
		}
		return r
	}, s)
}

func fmtTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04")
}
