package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// clusterView is what `list`, `show` and the portal show for one
// cluster. Every field comes from cluster.json, the tfvars file's plain
// strings, the file times, or the state summary (non-sensitive outputs
// only). It never holds a secret.
type clusterView struct {
	Name          string            `json:"name"`
	Dir           string            `json:"dir"`
	Cloud         string            `json:"cloud"`
	Region        string            `json:"region,omitempty"`
	Domain        string            `json:"domain,omitempty"`
	Instance      string            `json:"instance,omitempty"`
	Created       *time.Time        `json:"created,omitempty"`
	Changed       *time.Time        `json:"changed,omitempty"`
	SourceCommit  string            `json:"source_commit,omitempty"`
	LastApply     *time.Time        `json:"last_apply,omitempty"`
	Resources     int               `json:"resources"`
	HiddenOutputs int               `json:"hidden_outputs"`
	Serial        int64             `json:"serial"`
	TFVersion     string            `json:"terraform_version,omitempty"`
	StateFile     string            `json:"state_file,omitempty"`
	CopiedIn      bool              `json:"copied_in"`
	HasVars       bool              `json:"has_vars"`
	HasKubeconfig bool              `json:"has_kubeconfig"`
	Status        string            `json:"status"`
	Problem       string            `json:"problem,omitempty"`
	Links         []link            `json:"links"`
	Facts         map[string]string `json:"facts"`
	Commands      []command         `json:"commands"`
}

// link is one endpoint of a cluster, with the path the health check
// asks for. ProbeAddr and ProbeHost are set for the kind demo, whose
// host names resolve only in a browser: the check dials ProbeAddr and
// sends ProbeHost.
type link struct {
	Role      string `json:"role"`
	Label     string `json:"label"`
	URL       string `json:"url"`
	ProbePath string `json:"-"`
	ProbeAddr string `json:"-"`
	ProbeHost string `json:"-"`
	Domain    string `json:"-"` // the instance's domain: the check probes only hosts under it
}

type command struct {
	Label string `json:"label"`
	Text  string `json:"text"`
}

// urlRoles orders and names the keys of the urls output, with the path
// the health check reads. A key not listed here is shown after these,
// under its own name.
var urlRoles = []struct{ key, label, probe string }{
	{"console", "operator console", "/"},
	{"home", "home portal", "/"},
	{"directory", "directory API", "/api/v1/version"},
	{"query", "query (SQL)", "/health"},
	{"first_member", "first member", "/health"},
	{"home_signin", "key sign-in", ""},
}

// factOutputs are the scalar outputs shown as facts. kubeconfig_command
// and console_password_command are left out: the tool writes its own
// commands, with an absolute kubeconfig path and an explicit context.
var factOutputs = []string{"domain", "ingress_ip", "ingress_hostname", "cluster_name", "database_host", "database_dsn_redacted", "bucket", "sso_redirect_uri"}

// view builds the clusterView of a folder. self is the command line
// that runs this tool, for the commands it prints; the commands name
// paths relative to repo when they are under it (they run from the
// repository root), else absolute paths.
func view(f *folder, self, repo string) *clusterView {
	v := &clusterView{
		Name:      f.Name,
		Dir:       f.Dir,
		StateFile: f.State,
		CopiedIn:  f.Meta == nil,
		Facts:     map[string]string{},
		Links:     []link{},
	}
	if f.Meta != nil {
		v.Cloud = f.Meta.Cloud
		v.SourceCommit = f.Meta.SourceCommit
		v.Created = timePtr(f.Meta.Created)
		v.LastApply = timePtr(f.Meta.LastApply)
	}
	vars := readTFVars(f.varsPath())
	v.HasVars = vars != nil
	v.Region = vars["region"]
	v.HasKubeconfig = fileExists(f.kubeconfigPath())

	v.Status = "not applied"
	if f.State != "" {
		v.applyState(f)
	}
	if f.MetaErr != "" {
		v.Problem = strings.TrimSpace(f.MetaErr + "; " + v.Problem)
		v.Problem = strings.TrimSuffix(v.Problem, ";")
	}
	v.Commands = commandsFor(v, f, self, repo)
	return v
}

// applyState fills the view from the folder's state file.
func (v *clusterView) applyState(f *folder) {
	if fi, err := os.Stat(f.State); err == nil {
		v.Changed = timePtr(fi.ModTime())
	}
	s, err := readState(f.State)
	if err != nil {
		v.Status = "unreadable state"
		v.Problem = err.Error()
		return
	}
	if v.Cloud == "" {
		v.Cloud = s.Cloud
	}
	if s.Region != "" {
		v.Region = s.Region
	}
	v.Resources = s.Resources
	v.HiddenOutputs = s.HiddenOutputs
	v.Serial = s.Serial
	v.TFVersion = s.TerraformVersion
	v.Domain = s.outputString("domain")
	v.Instance = s.outputString("instance")
	v.Links = linksOf(s.outputMap("urls"))
	for i := range v.Links {
		v.Links[i].Domain = v.Domain
	}
	for _, name := range factOutputs {
		if val := s.outputString(name); val != "" {
			v.Facts[name] = val
		}
	}
	if ns := parseNamespace(s.outputString("console_password_command")); ns != "" {
		v.Facts["namespace"] = ns
	}
	if s.ClusterName != "" && v.Facts["cluster_name"] == "" {
		v.Facts["cluster_name"] = s.ClusterName
	}
	if s.ClusterARN != "" {
		v.Facts["cluster_arn"] = s.ClusterARN
	}
	v.Status = "applied"
	if v.Resources == 0 {
		v.Status = "empty state"
	}
}

// linksOf turns the urls output into ordered links.
func linksOf(urls map[string]string) []link {
	out := []link{}
	seen := map[string]bool{}
	for _, r := range urlRoles {
		u, ok := urls[r.key]
		if !ok {
			continue
		}
		seen[r.key] = true
		out = append(out, link{Role: r.key, Label: r.label, URL: u, ProbePath: r.probe})
	}
	var rest []string
	for k := range urls {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		out = append(out, link{Role: k, Label: strings.ReplaceAll(k, "_", " "), URL: urls[k], ProbePath: "/"})
	}
	return out
}

var namespaceOK = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

var namespaceRE = regexp.MustCompile(`\s-n\s+([a-z0-9-]+)\s`)

// parseNamespace reads `-n <namespace>` from the console password
// command output. It reads the namespace only: the tool never runs a
// command that comes from a state file.
func parseNamespace(cmd string) string {
	m := namespaceRE.FindStringSubmatch(cmd)
	if m == nil {
		return ""
	}
	return m[1]
}

// contextOf returns the kube context of the cluster's own kubeconfig:
// its current-context when the file exists, else the name the cloud's
// CLI gives it (doctl: do-<region>-<name>; aws: the cluster ARN).
func contextOf(v *clusterView, kubeconfig string) string {
	if c := currentContext(kubeconfig); c != "" {
		return c
	}
	switch {
	case v.Cloud == cloudDigitalOcean && v.Region != "" && v.Facts["cluster_name"] != "":
		return fmt.Sprintf("do-%s-%s", v.Region, v.Facts["cluster_name"])
	case v.Cloud == cloudAWS && v.Facts["cluster_arn"] != "":
		return v.Facts["cluster_arn"]
	}
	return ""
}

var currentContextRE = regexp.MustCompile(`(?m)^current-context:\s*"?([^"\s]+)"?\s*$`)

// currentContext reads current-context from a kubeconfig file, or "".
func currentContext(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	m := currentContextRE.FindSubmatch(b)
	if m == nil {
		return ""
	}
	return string(m[1])
}

// commandsFor returns the commands to copy for a cluster. They are
// commands only: the portal never runs them, and none prints a secret
// by itself except the last, which the reader runs on purpose.
func commandsFor(v *clusterView, f *folder, self, repo string) []command {
	var out []command
	if v.HasVars {
		out = append(out, command{"Plan a change", fmt.Sprintf("%s plan %s", self, shellQuote(v.Name))})
	}
	if v.Status != "applied" {
		return out
	}
	out = append(out, command{"Write the kubeconfig into the cluster folder", fmt.Sprintf("%s kubeconfig %s", self, shellQuote(v.Name))})

	ctx := contextOf(v, f.kubeconfigPath())
	kc := f.kubeconfigPath()
	if repo != "" {
		kc = relTo(repo, kc)
	}
	if ctx == "" {
		return out
	}
	ns := v.Facts["namespace"]
	if ns == "" {
		ns = statefsNamespace
	}
	if !namespaceOK.MatchString(ns) {
		ns = statefsNamespace
	}
	kubectl := fmt.Sprintf("kubectl --kubeconfig %s --context %s", shellQuote(kc), shellQuote(ctx))
	out = append(out,
		command{"See the pods", fmt.Sprintf("%s -n %s get pods", kubectl, ns)},
		command{"Print the operator console password (user ops)", fmt.Sprintf("%s -n %s get secret directory-console-basic-auth -o jsonpath='{.data.password}' | base64 --decode; echo", kubectl, ns)},
	)
	return out
}

// shellQuote quotes s for a POSIX shell when it needs quoting.
func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\$`;&|<>()*?[]{}~#!") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// relTo returns p relative to base when p is under base, else p.
func relTo(base, p string) string {
	r, err := filepath.Rel(base, p)
	if err != nil || strings.HasPrefix(r, "..") {
		return p
	}
	return r
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
