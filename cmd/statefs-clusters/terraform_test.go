package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func testRepo(t *testing.T) string {
	t.Helper()
	repo, err := findRepo(".")
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestTerraformPlanArguments(t *testing.T) {
	repo := testRepo(t)
	f, err := findFolder(fixtureDir(t), "do-demo")
	if err != nil {
		t.Fatal(err)
	}
	invs, err := terraformPlan("terraform", repo, f, cloudDigitalOcean, "plan", []string{"-target=module.dns"})
	if err != nil {
		t.Fatal(err)
	}
	if len(invs) != 2 {
		t.Fatalf("%d invocations", len(invs))
	}
	root := filepath.Join(repo, "deploy", "terraform", "digitalocean")
	wantInit := []string{"terraform", "-chdir=" + root, "init", "-input=false"}
	if !slices.Equal(invs[0].Argv, wantInit) {
		t.Errorf("init = %q", invs[0].Argv)
	}
	wantPlan := []string{"terraform", "-chdir=" + root, "plan",
		"-var-file=" + filepath.Join(f.Dir, "terraform.tfvars"),
		"-state=" + filepath.Join(f.Dir, "terraform.tfstate"),
		"-target=module.dns"}
	if !slices.Equal(invs[1].Argv, wantPlan) {
		t.Errorf("plan = %q", invs[1].Argv)
	}
	for _, inv := range invs {
		if !slices.Equal(inv.Env, []string{"TF_DATA_DIR=" + filepath.Join(f.Dir, ".terraform")}) {
			t.Errorf("env = %q", inv.Env)
		}
		if !slices.Equal(inv.Unset, []string{"KUBECONFIG", "KUBE_*"}) {
			t.Errorf("unset = %q", inv.Unset)
		}
	}
}

func TestTerraformPlanRefuses(t *testing.T) {
	repo := testRepo(t)
	copied, _ := findFolder(fixtureDir(t), "aws-copied")
	if _, err := terraformPlan("terraform", repo, copied, cloudAWS, "plan", nil); err == nil || !strings.Contains(err.Error(), "no terraform.tfvars") {
		t.Errorf("copied-in state: %v", err)
	}
	do, _ := findFolder(fixtureDir(t), "do-demo")
	if _, err := terraformPlan("terraform", repo, do, "gcp", "plan", nil); err == nil {
		t.Error("unknown cloud: no error")
	}
	if _, err := terraformPlan("terraform", repo, do, cloudDigitalOcean, "import", nil); err == nil {
		t.Error("unknown action: no error")
	}
}

// Two clusters never share a data dir or a state file.
func TestTerraformPlanSeparatesClusters(t *testing.T) {
	repo := testRepo(t)
	root := t.TempDir()
	copyTree(t, filepath.Join(fixtures, "do-demo"), filepath.Join(root, "a"))
	copyTree(t, filepath.Join(fixtures, "do-demo"), filepath.Join(root, "b"))
	fa, _ := findFolder(root, "a")
	fb, _ := findFolder(root, "b")
	ia, _ := terraformPlan("terraform", repo, fa, cloudDigitalOcean, "apply", nil)
	ib, _ := terraformPlan("terraform", repo, fb, cloudDigitalOcean, "apply", nil)
	if ia[1].Env[0] == ib[1].Env[0] || ia[1].Argv[4] == ib[1].Argv[4] {
		t.Errorf("shared: %q %q", ia[1], ib[1])
	}
}

func TestEnvironDropsKubeconfigKeepsSecrets(t *testing.T) {
	inv := invocation{Env: []string{"TF_DATA_DIR=/x/.terraform"}, Unset: kubeEnv}
	got := inv.environ([]string{"KUBECONFIG=/home/me/.kube/config", "KUBE_CTX=prod", "KUBE_HOST=https://prod", "KUBE_TOKEN=x", "TF_DATA_DIR=/elsewhere", "DIGITALOCEAN_ACCESS_TOKEN=t", "PATH=/bin", "KUBECTL_EXTERNAL_DIFF=d"})
	want := []string{"DIGITALOCEAN_ACCESS_TOKEN=t", "PATH=/bin", "KUBECTL_EXTERNAL_DIFF=d", "TF_DATA_DIR=/x/.terraform"}
	if !slices.Equal(got, want) {
		t.Errorf("environ = %q", got)
	}
}

func TestKubeconfigPlan(t *testing.T) {
	do, _ := findFolder(fixtureDir(t), "do-demo")
	v := view(do, "x", "")
	inv, err := kubeconfigPlan(v, do, nil)
	if err != nil {
		t.Fatal(err)
	}
	if inv.StdoutTo != filepath.Join(do.Dir, "kubeconfig") || !slices.Equal(inv.Argv, []string{"doctl", "kubernetes", "cluster", "kubeconfig", "show", "statefs-do-demo"}) {
		t.Errorf("do = %q %q", inv.Argv, inv.StdoutTo)
	}

	aws, _ := findFolder(fixtureDir(t), "aws-copied")
	v = view(aws, "x", "")
	inv, err = kubeconfigPlan(v, aws, map[string]string{"aws_profile": "sandbox"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"aws", "eks", "update-kubeconfig", "--name", "statefs-awsdemo", "--region", "us-east-1",
		"--kubeconfig", filepath.Join(aws.Dir, "kubeconfig"), "--profile", "sandbox"}
	if inv.StdoutTo != "" || !slices.Equal(inv.Argv, want) {
		t.Errorf("aws = %q", inv.Argv)
	}

	fresh, _ := findFolder(fixtureDir(t), "fresh")
	if _, err := kubeconfigPlan(view(fresh, "x", ""), fresh, nil); err == nil {
		t.Error("not applied: no error")
	}
}

// runTool runs the command line in-process and returns its output.
func runTool(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out, errb bytes.Buffer
	err := run(args, strings.NewReader(""), &out, &errb)
	return out.String() + errb.String(), err
}

func TestDryRunPrintsCommandsWithoutSecrets(t *testing.T) {
	t.Setenv("DIGITALOCEAN_ACCESS_TOKEN", "FIXTURE-SECRET-ENV-TOKEN")
	t.Setenv("TF_VAR_dns01_token", "FIXTURE-SECRET-ENV-DNS")
	t.Setenv("KUBECONFIG", "/nowhere/prod-config")
	out, err := runTool(t, "plan", "do-demo", "--dry-run", "--dir", fixtures)
	if err != nil {
		t.Fatal(err, out)
	}
	if strings.Contains(out, secretMarker) || strings.Contains(out, "prod-config") {
		t.Fatalf("dry run printed a secret or the ambient kubeconfig:\n%s", out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], " init -input=false") || !strings.Contains(lines[1], " plan -var-file=") {
		t.Fatalf("dry run:\n%s", out)
	}
	if !strings.Contains(lines[1], "env -u KUBECONFIG") || !strings.Contains(lines[1], "TF_DATA_DIR=") {
		t.Errorf("dry run line: %s", lines[1])
	}
}

func TestKubeconfigDryRun(t *testing.T) {
	out, err := runTool(t, "kubeconfig", "do-demo", "--dry-run", "--dir", fixtures)
	if err != nil {
		t.Fatal(err, out)
	}
	if !strings.Contains(out, "doctl kubernetes cluster kubeconfig show statefs-do-demo > ") {
		t.Errorf("out = %s", out)
	}
}

func TestNew(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "statefs-clusters")
	out, err := runTool(t, "new", "demo", "--cloud", "digitalocean", "--dir", dir)
	if err != nil {
		t.Fatal(err, out)
	}
	fi, err := os.Stat(filepath.Join(dir, "demo"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("folder: %v %v", fi, err)
	}
	gi, _ := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if !strings.Contains(string(gi), "\n*\n") {
		t.Errorf(".gitignore = %q", gi)
	}
	vars := readTFVars(filepath.Join(dir, "demo", "terraform.tfvars"))
	if vars["instance"] != "demo" || vars["parent_domain"] != "inst.example.com" {
		t.Errorf("tfvars = %v", vars)
	}
	var m meta
	b, _ := os.ReadFile(filepath.Join(dir, "demo", "cluster.json"))
	if err := json.Unmarshal(b, &m); err != nil || m.Name != "demo" || m.Cloud != "digitalocean" || m.Created.IsZero() {
		t.Errorf("cluster.json = %s (%v)", b, err)
	}

	if _, err := runTool(t, "new", "demo", "--cloud", "aws", "--dir", dir); err == nil {
		t.Error("second new demo: no error")
	}
	for _, bad := range [][]string{
		{"new", "Demo", "--cloud", "aws"},
		{"new", "-x-", "--cloud", "aws"},
		{"new", "ok", "--cloud", "gcp"},
		{"new", "toolongtoolongtoolongtoolong", "--cloud", "aws"},
	} {
		if _, err := runTool(t, append(bad, "--dir", dir)...); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
}

// new refuses a name that a copied-in state already uses as its
// instance label, under another folder name.
func TestNewRefusesTakenInstance(t *testing.T) {
	dir := t.TempDir()
	copyTree(t, filepath.Join(fixtures, "aws-copied"), filepath.Join(dir, "aws-copied"))
	_, err := runTool(t, "new", "awsdemo", "--cloud", "aws", "--dir", dir)
	if err == nil || !strings.Contains(err.Error(), "already holds an instance") {
		t.Errorf("err = %v", err)
	}
}

// End to end with a stand-in terraform that records how it was called:
// the right root, the folder's own files, no ambient kubeconfig, the
// caller's secrets passed through, and cluster.json updated on apply.
func TestApplyEndToEndWithStubTerraform(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	copyTree(t, filepath.Join(fixtures, "do-demo"), filepath.Join(dir, "do-demo"))
	record := filepath.Join(t.TempDir(), "calls")
	stub := filepath.Join(t.TempDir(), "terraform")
	os.WriteFile(stub, []byte(`#!/bin/sh
{ printf 'argv:'; for a in "$@"; do printf ' %s' "$a"; done; echo
  echo "pwd: $(pwd)"
  echo "TF_DATA_DIR: $TF_DATA_DIR"
  echo "KUBECONFIG: ${KUBECONFIG-unset}"
  echo "token set: ${DIGITALOCEAN_ACCESS_TOKEN:+yes}"
} >> "`+record+`"
`), 0o700)
	t.Setenv("TERRAFORM", stub)
	t.Setenv("KUBECONFIG", "/nowhere/prod-config")
	t.Setenv("DIGITALOCEAN_ACCESS_TOKEN", "FIXTURE-SECRET-ENV-TOKEN")

	out, err := runTool(t, "apply", "do-demo", "--dir", dir, "--", "-auto-approve")
	if err != nil {
		t.Fatal(err, out)
	}
	calls, _ := os.ReadFile(record)
	got := string(calls)
	folder := filepath.Join(dir, "do-demo")
	for _, want := range []string{
		"init -input=false",
		"apply -var-file=" + folder + "/terraform.tfvars -state=" + folder + "/terraform.tfstate -auto-approve",
		"TF_DATA_DIR: " + folder + "/.terraform",
		"KUBECONFIG: unset",
		"token set: yes",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Count(got, "KUBECONFIG: unset") != 2 {
		t.Errorf("a call saw the ambient kubeconfig:\n%s", got)
	}
	var m meta
	b, _ := os.ReadFile(filepath.Join(folder, "cluster.json"))
	json.Unmarshal(b, &m)
	if m.LastApply.IsZero() {
		t.Errorf("cluster.json not updated: %s", b)
	}
}

func TestListAndShow(t *testing.T) {
	out, err := runTool(t, "list", "--dir", fixtures)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"aws-copied", "do-demo", "fresh", "not applied", "nyc3", "us-east-1"} {
		if !strings.Contains(out, want) {
			t.Errorf("list misses %q:\n%s", want, out)
		}
	}
	out, err = runTool(t, "show", "do-demo", "--dir", fixtures)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"operator console", "https://console.do-demo.inst.example.com", "2 hidden", "--context do-nyc3-statefs-do-demo"} {
		if !strings.Contains(out, want) {
			t.Errorf("show misses %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, secretMarker) {
		t.Errorf("show printed a secret:\n%s", out)
	}
	if _, err := runTool(t, "show", "nope", "--dir", fixtures); err == nil {
		t.Error("show nope: no error")
	}
	if _, err := runTool(t, "frobnicate"); err == nil {
		t.Error("unknown command: no error")
	}
}

// Values from a copied-in state become doctl or aws arguments only when
// they look like a name: no option injection.
func TestKubeconfigPlanRefusesOddStateValues(t *testing.T) {
	do, _ := findFolder(fixtureDir(t), "do-demo")
	for _, c := range []struct{ name, region string }{
		{"--access-token=x", "nyc3"},
		{"statefs-do-demo", "-v"},
		{"a b", "nyc3"},
	} {
		v := view(do, "x", "")
		v.Facts["cluster_name"], v.Region = c.name, c.region
		if _, err := kubeconfigPlan(v, do, nil); err == nil {
			t.Errorf("%q %q: no error", c.name, c.region)
		}
	}
}
