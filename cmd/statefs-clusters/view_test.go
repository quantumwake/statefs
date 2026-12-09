package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixtureDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.Abs(fixtures)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestListFolders(t *testing.T) {
	folders, err := listFolders(fixtureDir(t))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range folders {
		names = append(names, f.Name)
	}
	// notacluster holds neither cluster.json nor a state file.
	if got := strings.Join(names, ","); got != "aws-copied,do-demo,fresh" {
		t.Fatalf("folders = %s", got)
	}
}

func TestListFoldersMissingRoot(t *testing.T) {
	folders, err := listFolders(filepath.Join(t.TempDir(), "nope"))
	if err != nil || len(folders) != 0 {
		t.Fatalf("%v %v", folders, err)
	}
}

// A folder that holds only a state file someone copied in, under any
// *.tfstate name, is a cluster: cloud, region and links come from the
// state alone.
func TestViewCopiedInState(t *testing.T) {
	f, err := findFolder(fixtureDir(t), "aws-copied")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(f.State) != "prod-copy.tfstate" || f.Meta != nil {
		t.Fatalf("state %q meta %v", f.State, f.Meta)
	}
	v := view(f, "statefs-clusters", "")
	if !v.CopiedIn || v.Cloud != cloudAWS || v.Region != "us-east-1" || v.Status != "applied" {
		t.Errorf("view = %+v", v)
	}
	if v.Instance != "awsdemo" || v.Domain != "awsdemo.inst.example.com" {
		t.Errorf("instance, domain = %q, %q", v.Instance, v.Domain)
	}
	if v.Facts["namespace"] != "statefs-alt" {
		t.Errorf("namespace = %q", v.Facts["namespace"])
	}
	if v.Created != nil || v.Changed == nil {
		t.Errorf("created %v changed %v", v.Created, v.Changed)
	}
	// No tfvars: nothing to plan, but the kubeconfig commands are there.
	if v.HasVars || len(v.Commands) == 0 || strings.Contains(v.Commands[0].Text, " plan ") {
		t.Errorf("commands = %+v", v.Commands)
	}
	pw := v.Commands[len(v.Commands)-1].Text
	want := "--context arn:aws:eks:us-east-1:123456789012:cluster/statefs-awsdemo -n statefs-alt get secret"
	if !strings.Contains(pw, want) {
		t.Errorf("password command = %s", pw)
	}
}

func TestViewDigitalOcean(t *testing.T) {
	f, err := findFolder(fixtureDir(t), "do-demo")
	if err != nil {
		t.Fatal(err)
	}
	v := view(f, "statefs-clusters", "")
	if v.Cloud != cloudDigitalOcean || v.Region != "nyc3" || v.Resources != 8 || v.HiddenOutputs != 2 {
		t.Errorf("view = %+v", v)
	}
	if v.Created == nil || v.SourceCommit != "8effb5e0c1a2" {
		t.Errorf("meta not read: %+v", v)
	}
	var roles []string
	for _, l := range v.Links {
		roles = append(roles, l.Role)
	}
	if got := strings.Join(roles, ","); got != "console,home,directory,query,first_member,home_signin" {
		t.Errorf("link order = %s", got)
	}
	if v.Links[2].ProbePath != "/api/v1/version" {
		t.Errorf("directory probe = %q", v.Links[2].ProbePath)
	}
	if _, ok := v.Facts["kubeconfig_command"]; ok {
		t.Error("the state's kubeconfig_command is shown; the tool's own command replaces it")
	}
	// Every kubectl line names this folder's kubeconfig and an explicit
	// context; none can fall back to the ambient one.
	kc := filepath.Join(f.Dir, "kubeconfig")
	for _, c := range v.Commands {
		if !strings.HasPrefix(c.Text, "kubectl") {
			continue
		}
		if !strings.Contains(c.Text, "--kubeconfig "+kc+" --context do-nyc3-statefs-do-demo ") {
			t.Errorf("kubectl command without its own kubeconfig and context: %s", c.Text)
		}
	}
}

func TestViewNotApplied(t *testing.T) {
	f, err := findFolder(fixtureDir(t), "fresh")
	if err != nil {
		t.Fatal(err)
	}
	v := view(f, "statefs-clusters", "")
	if v.Status != "not applied" || v.Cloud != cloudAWS || v.Region != "us-west-2" || v.Changed != nil {
		t.Errorf("view = %+v", v)
	}
	if len(v.Commands) != 1 || v.Commands[0].Text != "statefs-clusters plan fresh" {
		t.Errorf("commands = %+v", v.Commands)
	}
}

func TestViewUnreadableState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "bad")
	os.Mkdir(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "terraform.tfstate"), []byte("{"), 0o600)
	f, err := loadFolder(dir)
	if err != nil {
		t.Fatal(err)
	}
	v := view(f, "x", "")
	if v.Status != "unreadable state" || v.Problem == "" {
		t.Errorf("view = %+v", v)
	}
}

func TestViewKubeconfigContextWins(t *testing.T) {
	root := t.TempDir()
	copyTree(t, filepath.Join(fixtures, "do-demo"), filepath.Join(root, "do-demo"))
	os.WriteFile(filepath.Join(root, "do-demo", "kubeconfig"), []byte("apiVersion: v1\ncurrent-context: do-nyc3-renamed\n"), 0o600)
	f, _ := findFolder(root, "do-demo")
	v := view(f, "x", "")
	if !v.HasKubeconfig || !strings.Contains(v.Commands[len(v.Commands)-1].Text, "--context do-nyc3-renamed ") {
		t.Errorf("commands = %+v", v.Commands)
	}
}

func TestViewsHoldNoSecret(t *testing.T) {
	folders, err := listFolders(fixtureDir(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range folders {
		b, _ := json.Marshal(view(f, "x", ""))
		if bytes.Contains(b, []byte(secretMarker)) {
			t.Errorf("%s: view holds a secret: %s", f.Name, b)
		}
	}
}

func TestFindFolderRefusesPaths(t *testing.T) {
	for _, n := range []string{"", "..", "../do-demo", "a/b", ".hidden"} {
		if _, err := findFolder(fixtureDir(t), n); err == nil {
			t.Errorf("%q: no error", n)
		}
	}
	if _, err := findFolder(fixtureDir(t), "notacluster"); err == nil || !strings.Contains(err.Error(), "no cluster") {
		t.Errorf("notacluster: %v", err)
	}
}

func TestSetInstance(t *testing.T) {
	ex := "a = 1\n# The instance label.\n# instance = \"demo\"\nb = 2\n"
	got := setInstance(ex, "mine")
	if !strings.Contains(got, "\ninstance = \"mine\"\nb = 2") || strings.Contains(got, "demo") {
		t.Errorf("replace: %q", got)
	}
	got = setInstance("a = 1", "mine")
	if !strings.HasSuffix(got, "instance = \"mine\"\n") {
		t.Errorf("append: %q", got)
	}
}

func TestSetInstanceOnTheRealExamples(t *testing.T) {
	repo, err := findRepo(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range clouds {
		b, err := os.ReadFile(filepath.Join(repo, "deploy", "terraform", c, "terraform.tfvars.example"))
		if err != nil {
			t.Fatal(err)
		}
		out := setInstance(string(b), "mine")
		if strings.Count(out, "instance = \"mine\"") != 1 {
			t.Errorf("%s: instance line not set once:\n%s", c, out)
		}
		if readTFVars(writeTemp(t, out))["instance"] != "mine" {
			t.Errorf("%s: readTFVars does not see the instance", c)
		}
	}
}

func TestReadTFVars(t *testing.T) {
	p := writeTemp(t, "region = \"nyc3\" # comment\n  aws_profile=\"dev\"\n# parent_domain = \"x\"\nnodes = 3\noidc = {\n  issuer = \"nested\"\n}\n")
	got := readTFVars(p)
	if got["region"] != "nyc3" || got["aws_profile"] != "dev" || got["parent_domain"] != "" {
		t.Errorf("%v", got)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"plain":       "plain",
		"/a b/c":      "'/a b/c'",
		"it's":        `'it'\''s'`,
		"":            "''",
		"arn:aws:eks": "arn:aws:eks",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func writeTemp(t *testing.T, s string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "x.tfvars")
	if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestCorruptClusterJSONIsShown(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "broken"), 0o700)
	os.WriteFile(filepath.Join(root, "broken", "cluster.json"), []byte("{"), 0o600)
	folders, err := listFolders(root)
	if err != nil || len(folders) != 1 {
		t.Fatalf("%v %v", folders, err)
	}
	if v := view(folders[0], "x", ""); !strings.Contains(v.Problem, "cluster.json does not parse") {
		t.Errorf("problem = %q", v.Problem)
	}
}

func TestCommandsQuoteOddFolderNames(t *testing.T) {
	root := t.TempDir()
	copyTree(t, filepath.Join(fixtures, "do-demo"), filepath.Join(root, "x;rm -rf ~"))
	f, err := findFolder(root, "x;rm -rf ~")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range view(f, "statefs-clusters", "").Commands {
		if strings.Contains(c.Text, " x;rm") {
			t.Errorf("unquoted: %s", c.Text)
		}
	}
}

func TestCleanStripsControlCharacters(t *testing.T) {
	if got := clean("ok\x1b]0;pwned\x07\u009b2J"); got != "ok]0;pwned2J" {
		t.Errorf("clean = %q", got)
	}
}
