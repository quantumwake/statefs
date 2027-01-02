package main

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden files of the render tests")

// Fixture secrets. A test fails when one of them shows up in a file or
// an output where it must not be.
const (
	fxToken   = "FIXTURE-SECRET-do-token-1111"
	fxSpaceID = "FIXTURE-SECRET-spaces-id-2222"
	fxSpaceSK = "FIXTURE-SECRET-spaces-sk-3333"
	fxDNS     = "FIXTURE-SECRET-dns01-4444"
	fxDBPass  = "FIXTURE-SECRET-dbpass-5555"
	fxPull    = "FIXTURE-SECRET-pull-6666"
)

var allFixtureSecrets = []string{fxToken, fxSpaceID, fxSpaceSK, fxDNS, fxDBPass, fxPull}

// clearSecrets empties every secret name for the test.
func clearSecrets(t *testing.T) {
	t.Helper()
	for _, s := range secretSpecs {
		t.Setenv(s.Env, "")
		os.Unsetenv(s.Env)
	}
	t.Setenv("AWS_PROFILE", "")
}

func requiredSets(cloud string) []string {
	return []string{
		"cloud=" + cloud,
		"parent_domain=inst.example.com",
		"image_registry=registry.example.com/acme",
		"image_tag=v1.2.3",
		"letsencrypt_email=ops@example.com",
	}
}

// allOnSets turns every condition on and gives every question a value
// that is not its default.
func allOnSets(cloud string) []string {
	s := append(requiredSets(cloud),
		"instance=demo-1",
		"region=sfo3",
		"image_pull_secret=yes",
		"image_pull_server=registry.example.com",
		"image_pull_username=robot",
		"sign_in=oidc",
		"oidc.issuer=https://login.example.com",
		"oidc.client_id=client_01ABC",
		"oidc.signup=open",
		"oidc.cli_scope=openid email offline_access",
		"oidc.console_scope=openid email",
		"oidc.label=Acme SSO",
		"oidc.audiences=api://statefs,extra",
		"letsencrypt_staging=true",
		"members=4",
		"node_count=5",
		"member_storage=40Gi",
		"live_tail_streams=0",
		"query_cache_size=16Gi",
		"statefs_chart=/charts/statefs",
		"extra_values=a: 1",
		"db_max_open_conns=5",
		"postgres_version=17",
	)
	if cloud == cloudDigitalOcean {
		return append(s,
			"registry_integration=false",
			"database_source=existing",
			"existing_database.host=db.example.net",
			"existing_database.port=25060",
			"existing_database.name=sfs",
			"existing_database.user=sfs_user",
			"existing_database.sslmode=verify-full",
			"existing_database.dsn_secret.name=external-db",
			"existing_database.dsn_secret.key=dsn",
			"database_password_revision=2",
			"dns01_token_revision=3",
			"node_size=s-4vcpu-8gb",
			"vpc_ip_range=10.20.0.0/16",
			"kubernetes_version_prefix=1.34.",
			"ha_control_plane=true",
			"control_plane_allowed_cidrs=203.0.113.0/24",
		)
	}
	return append(s,
		"aws_profile=sandbox",
		"availability_zones=3",
		"vpc_cidr=10.50.0.0/16",
		"kubernetes_version=1.34",
		"node_instance_type=t3.xlarge",
		"db_instance_class=db.t4g.small",
		"db_allocated_storage_gib=50",
		"db_multi_az=true",
		"api_allowed_cidrs=203.0.113.0/24",
		"admin_principal_arns=arn:aws:iam::123456789012:role/ops",
	)
}

func mustResolve(t *testing.T, name string, sets ...string) *resolved {
	t.Helper()
	l, err := flagLayer(sets, "")
	if err != nil {
		t.Fatal(err)
	}
	return mustResolveLayers(t, name, l)
}

func mustResolveLayers(t *testing.T, name string, layers ...layer) *resolved {
	t.Helper()
	r, err := resolve(resolveOpts{name: name, layers: layers})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func mustParse(t *testing.T, yamlText string) layer {
	t.Helper()
	l, err := parseValues([]byte(yamlText), "values file")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func fileBody(files []renderedFile, p string) []byte {
	for _, f := range files {
		if f.Path == p {
			return f.Body
		}
	}
	return nil
}

func TestPrecedenceFlagsFileStoredPromptDefault(t *testing.T) {
	flags, _ := flagLayer([]string{"region=sfo3"}, cloudDigitalOcean)
	file := mustParse(t, `
region: ams3
node_size: s-4vcpu-8gb
parent_domain: inst.example.com
`)
	stored := mustParse(t, `
node_size: s-8vcpu-16gb
members: 5
image_registry: registry.example.com/stored
`)
	stored.quiet = true
	// The prompts answer what is still missing: image_tag and
	// letsencrypt_email. Every other answer comes from a layer, or is a
	// default the prompt shows (Enter takes it).
	script := strings.Join([]string{
		"",                // instance [demo]
		"v9.9.9",          // image tag
		"",                // registry_integration [n]
		"",                // pull secret [n]
		"",                // database [managed]
		"",                // sign-in [none]
		"ops@example.com", // email
		"",                // staging [n]
		"",                // node_count [5]
		"",                // db_size
	}, "\n") + "\n"
	var out bytes.Buffer
	r, err := resolve(resolveOpts{name: "demo", layers: []layer{flags, file, stored}, prompt: newPrompter(strings.NewReader(script), &out)})
	if err != nil {
		t.Fatal(err, out.String())
	}
	for k, want := range map[string]struct {
		v   any
		src string
	}{
		"region":            {"sfo3", "flag"},
		"node_size":         {"s-4vcpu-8gb", "values file"},
		"members":           {5, "values file"}, // the stored layer's name
		"image_registry":    {"registry.example.com/stored", "values file"},
		"image_tag":         {"v9.9.9", "prompt"},
		"letsencrypt_email": {"ops@example.com", "prompt"},
		"node_count":        {5, "prompt"},
		"db_node_count":     {1, "default"},
	} {
		if r.ans[k] != want.v {
			t.Errorf("%s = %v, want %v", k, r.ans[k], want.v)
		}
		if k == "members" || k == "image_registry" {
			if r.source[k] != stored.name {
				t.Errorf("%s from %q, want the stored layer", k, r.source[k])
			}
			continue
		}
		if r.source[k] != want.src {
			t.Errorf("%s from %q, want %q", k, r.source[k], want.src)
		}
	}
	// Prompts never ask what a layer answered.
	if strings.Contains(out.String(), "Region") || strings.Contains(out.String(), "Parent domain") {
		t.Errorf("asked an answered question:\n%s", out.String())
	}
}

func TestConditionalQuestions(t *testing.T) {
	ask := func(sets ...string) string {
		t.Helper()
		l, _ := flagLayer(append(requiredSets(cloudDigitalOcean), sets...), "")
		var out bytes.Buffer
		// Enter for everything: the defaults.
		_, err := resolve(resolveOpts{name: "demo", layers: []layer{l}, prompt: newPrompter(strings.NewReader(strings.Repeat("\n", 60)), &out)})
		if err != nil {
			t.Fatal(err, out.String())
		}
		return out.String()
	}
	managed := ask()
	for _, absent := range []string{"Database host", "Secret name", "Issuer URL", "Registry user name", "How does the directory log in"} {
		if strings.Contains(managed, absent) {
			t.Errorf("managed, no sign-in, no pull secret: asked %q", absent)
		}
	}
	if !strings.Contains(managed, "Managed PostgreSQL size") {
		t.Errorf("managed: no db_size question:\n%s", managed)
	}

	existing := ask("database_source=existing", "existing_database.host=db", "existing_database.user=u")
	for _, want := range []string{"How does the directory log in", "Database port", "Database name", "Database sslmode"} {
		if !strings.Contains(existing, want) {
			t.Errorf("existing: did not ask %q", want)
		}
	}
	if strings.Contains(existing, "Managed PostgreSQL size") || strings.Contains(existing, "Secret name") {
		t.Errorf("existing with a password: asked a managed or secret question")
	}

	secret := ask("database_source=existing", "existing_database_login=secret", "existing_database.dsn_secret.name=db")
	if strings.Contains(secret, "Database host") || !strings.Contains(secret, "Key in the Secret") {
		t.Errorf("existing with a Secret:\n%s", secret)
	}

	oidc := ask("sign_in=oidc", "oidc.issuer=https://login.example.com", "oidc.client_id=c")
	for _, want := range []string{"Sign-up", "Scope of the CLIs", "Scope of the home portal"} {
		if !strings.Contains(oidc, want) {
			t.Errorf("oidc: did not ask %q", want)
		}
	}
	if strings.Contains(oidc, "Label of the sign-in button") {
		t.Errorf("oidc: asked an advanced question without --advanced")
	}

	pull := ask("image_pull_secret=yes", "image_pull_username=robot")
	if !strings.Contains(pull, "Registry host for the pull secret [registry.example.com]") {
		t.Errorf("pull secret: no registry host question with the default:\n%s", pull)
	}
}

func TestValidationAtThePrompt(t *testing.T) {
	l, _ := flagLayer([]string{"cloud=digitalocean", "image_registry=r.example.com/a", "image_tag=v1", "letsencrypt_email=a@b.c", "members=4"}, "")
	script := strings.Join([]string{
		"",                 // region [nyc3]
		"Inst.Example.com", // refused: not lowercase
		"inst.example.com",
		"-",                // instance: null
		"", "", "", "", "", // registry integration, pull secret, database, sign-in, staging
		"",  // node size
		"3", // node_count below members: refused
		"4",
		"", // db size
	}, "\n") + "\n"
	var out bytes.Buffer
	r, err := resolve(resolveOpts{name: "demo", layers: []layer{l}, prompt: newPrompter(strings.NewReader(script), &out)})
	if err != nil {
		t.Fatal(err, out.String())
	}
	o := out.String()
	if !strings.Contains(o, "! parent_domain is a lowercase domain name") || !strings.Contains(o, "! node_count must be at least members (4)") {
		t.Errorf("no validation message:\n%s", o)
	}
	if r.ans["parent_domain"] != "inst.example.com" || r.ans["instance"] != nil || r.ans["node_count"] != 4 {
		t.Errorf("answers = %v", r.ans)
	}
}

func TestValidationOfFlagsAndFiles(t *testing.T) {
	l, _ := flagLayer(append(requiredSets(cloudDigitalOcean),
		"parent_domain=Example",
		"instance=-bad-",
		"sign_in=oidc",
		"oidc.issuer=http://login.example.com",
		"oidc.client_id=c",
		"oidc.cli_scope=profile email",
		"oidc.signup=sometimes",
		"members=3",
		"node_count=2",
		"database_source=elsewhere",
		"letsencrypt_staging=maybe",
	), "")
	_, err := resolve(resolveOpts{name: "demo", layers: []layer{l}})
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{
		"parent_domain (flag): parent_domain is a lowercase domain name",
		"instance (flag): instance is 1-24 lowercase",
		"oidc.issuer (flag): oidc.issuer starts with https://",
		"oidc.cli_scope (flag): oidc.cli_scope and oidc.console_scope must include openid",
		`oidc.signup (flag): "sometimes": one of open, invite, closed`,
		"node_count (flag): node_count must be at least members",
		`database_source (flag): "elsewhere": one of managed, existing`,
		`letsencrypt_staging (flag): "maybe": yes or no`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestNonInteractiveListsEveryMissingValue(t *testing.T) {
	l, _ := flagLayer([]string{"cloud=digitalocean", "sign_in=oidc", "database_source=existing"}, "")
	_, err := resolve(resolveOpts{name: "demo", layers: []layer{l}})
	if err == nil {
		t.Fatal("no error")
	}
	want := "missing required values: parent_domain, image_tag, existing_database.host, existing_database.user, oidc.issuer, oidc.client_id, letsencrypt_email"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("got:\n%v\nwant:\n%s", err, want)
	}
	if !strings.Contains(err.Error(), "--set parent_domain=...") {
		t.Errorf("no hint: %v", err)
	}
	// No cloud: the first thing missing is the cloud.
	_, err = resolve(resolveOpts{name: "demo"})
	if err == nil || !strings.Contains(err.Error(), "missing required values: cloud") {
		t.Errorf("no cloud: %v", err)
	}
	// Through the command line, nothing is written.
	dir := t.TempDir()
	out, err := runTool(t, "setup", "demo", "--non-interactive", "--cloud", "aws", "--dir", dir)
	// image_registry and image_tag are not missing here: the registry
	// defaults to where CI pushes, the tag to the checkout's tag.
	if err == nil || !strings.Contains(err.Error(), "parent_domain, letsencrypt_email") {
		t.Errorf("setup --non-interactive: %v\n%s", err, out)
	}
	if fileExists(filepath.Join(dir, "demo")) {
		t.Error("a failed setup made the folder")
	}
}

func TestUnknownAndOtherCloudKeys(t *testing.T) {
	l, _ := flagLayer(append(requiredSets(cloudAWS), "node_size=s-2vcpu-4gb", "regoin=x"), "")
	_, err := resolve(resolveOpts{name: "demo", layers: []layer{l}})
	if err == nil || !strings.Contains(err.Error(), "regoin (flag): not a setup key") {
		t.Errorf("typo: %v", err)
	}
	l, _ = flagLayer(append(requiredSets(cloudAWS), "node_size=s-2vcpu-4gb"), "")
	_, err = resolve(resolveOpts{name: "demo", layers: []layer{l}})
	if err == nil || !strings.Contains(err.Error(), "node_size (flag): not a aws setting") {
		t.Errorf("other cloud: %v", err)
	}
	// A key whose condition is off is not used, with a note.
	l, _ = flagLayer(append(requiredSets(cloudDigitalOcean), "database_source=managed", "existing_database.host=db"), "")
	r, err := resolve(resolveOpts{name: "demo", layers: []layer{l}})
	if err != nil || len(r.ignored) != 1 || r.ans["existing_database.host"] != nil {
		t.Errorf("condition off: %v %v", err, r)
	}
}

func TestSecretsAreNeverAnswers(t *testing.T) {
	clearSecrets(t)
	for _, src := range [][]string{
		{"--set", "dns01_token=" + fxDNS},
		{"--set", "TF_VAR_database_password=" + fxDBPass},
	} {
		out, err := runTool(t, append([]string{"setup", "demo", "--non-interactive", "--dir", t.TempDir()}, src...)...)
		if err == nil || !strings.Contains(err.Error(), "a secret is never an answer") {
			t.Errorf("%v: %v", src, err)
		}
		if strings.Contains(out+err.Error(), "FIXTURE-SECRET") {
			t.Errorf("%v: the error printed the secret", src)
		}
	}
	vf := filepath.Join(t.TempDir(), "v.yaml")
	os.WriteFile(vf, []byte("cloud: aws\nimage_pull_password: "+fxPull+"\n"), 0o600)
	_, err := runTool(t, "setup", "demo", "--non-interactive", "--values", vf, "--dir", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "image_pull_password") || strings.Contains(err.Error(), fxPull) {
		t.Errorf("values file: %v", err)
	}
}

// A token typed where a client id goes would end up in the tfvars: the
// setup refuses it, and does not print it.
func TestRenderedFilesRefuseASecretValue(t *testing.T) {
	clearSecrets(t)
	t.Setenv("DIGITALOCEAN_ACCESS_TOKEN", fxToken)
	dir := t.TempDir()
	args := []string{"setup", "demo", "--non-interactive", "--dir", dir}
	for _, s := range append(requiredSets(cloudDigitalOcean), "sign_in=oidc", "oidc.issuer=https://login.example.com", "oidc.client_id="+fxToken) {
		args = append(args, "--set", s)
	}
	out, err := runTool(t, args...)
	if err == nil || !strings.Contains(err.Error(), "would hold the value of a secret") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(out+err.Error(), fxToken) || fileExists(filepath.Join(dir, "demo")) {
		t.Errorf("printed the token or wrote the folder:\n%s", out)
	}
}

func TestRenderGolden(t *testing.T) {
	cases := map[string][]string{
		"do-minimal":    requiredSets(cloudDigitalOcean),
		"do-all":        append(allOnSets(cloudDigitalOcean), "existing_database_login=password"),
		"do-dsn-secret": append(allOnSets(cloudDigitalOcean), "existing_database_login=secret", "instance="),
		"aws-minimal":   requiredSets(cloudAWS),
		"aws-all":       allOnSets(cloudAWS),
	}
	for name, sets := range cases {
		t.Run(name, func(t *testing.T) {
			r := mustResolve(t, "demo", sets...)
			files, err := render("demo", r.ans)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range files {
				golden := filepath.Join("testdata", "golden", name, filepath.Base(f.Path))
				if *update {
					os.MkdirAll(filepath.Dir(golden), 0o755)
					if err := os.WriteFile(golden, f.Body, 0o644); err != nil {
						t.Fatal(err)
					}
					continue
				}
				want, err := os.ReadFile(golden)
				if err != nil {
					t.Fatalf("%v (run go test -run TestRenderGolden -update)", err)
				}
				if d := diffLines(golden, want, f.Body); d != "" {
					t.Errorf("render differs from the golden file (run with -update if the change is right):\n%s", d)
				}
			}
		})
	}
}

func TestHCLAndYAMLLiterals(t *testing.T) {
	for in, want := range map[string]string{
		`plain`:              `"plain"`,
		`say "hi" \ bye`:     `"say \"hi\" \\ bye"`,
		"a\nb\tc":            `"a\nb\tc"`,
		"${var.x} and %{if}": `"$${var.x} and %%{if}"`,
		"$ alone and % too":  `"$ alone and % too"`,
	} {
		if got := hclString(in); got != want {
			t.Errorf("hclString(%q) = %s, want %s", in, got, want)
		}
	}
	if got := hclLiteral([]string{"a", `b"`}); got != `["a", "b\""]` {
		t.Errorf("list: %s", got)
	}
	// A YAML literal reads back as the same value.
	for _, v := range []any{"a: b", "#x", "yes", "123", "multi\nline", nil, true, 7, []string{"x", "y, z"}} {
		l := mustParse(t, "k: "+yamlLiteral(v)+"\n")
		got := l.vals["k"]
		if s, ok := v.([]string); ok {
			q := &question{Kind: kList}
			c, _ := coerce(q, got)
			if strings.Join(c.([]string), "|") != strings.Join(s, "|") {
				t.Errorf("%v read back as %v", v, got)
			}
			continue
		}
		if got != v {
			t.Errorf("%#v read back as %#v", v, got)
		}
	}
}

func TestDiffLines(t *testing.T) {
	a := []byte("one\ntwo\nthree\nfour\nfive\nsix\nseven\n")
	b := []byte("one\ntwo\nTHREE\nfour\nfive\nsix\nseven\neight\n")
	got := diffLines("f", a, b)
	for _, want := range []string{"- three\n+ THREE\n", "+ eight\n", "@@\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if diffLines("f", a, a) != "" {
		t.Error("equal texts differ")
	}
}

func TestSecretsEnvFile(t *testing.T) {
	dir := t.TempDir()
	if err := writeSecretsEnv(dir, "demo", map[string]string{"TF_VAR_dns01_token": fxDNS, "DIGITALOCEAN_ACCESS_TOKEN": fxToken}); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, secretsFile)
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(p)
	if !strings.HasPrefix(string(b), "# secrets.env of the statefs cluster folder demo.\n#\n# SECRETS.") {
		t.Errorf("header:\n%s", b)
	}
	got, err := readSecretsEnv(dir)
	if err != nil || got["TF_VAR_dns01_token"] != fxDNS || got["DIGITALOCEAN_ACCESS_TOKEN"] != fxToken {
		t.Errorf("read back: %v", err)
	}
	os.Chmod(p, 0o644)
	if _, err := readSecretsEnv(dir); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("0644 accepted: %v", err)
	}
	os.WriteFile(p, []byte(fxToken+"\n"), 0o600)
	os.Chmod(p, 0o600)
	if _, err := readSecretsEnv(dir); err == nil || strings.Contains(err.Error(), fxToken) {
		t.Errorf("a bad line: %v", err)
	}
	if err := writeSecretsEnv(dir, "demo", map[string]string{"X": "a\nb"}); err == nil {
		t.Error("a value with a newline was written")
	}
}

// On a terminal the secret prompt reads with the echo off; the value
// is never written to the output, on a terminal or from a script.
func TestSecretPromptDoesNotEcho(t *testing.T) {
	var out bytes.Buffer
	p := newPrompter(strings.NewReader(fxDNS+"\n"), &out)
	hidden := false
	p.readHidden = func() (string, error) { hidden = true; return fxToken, nil }
	v, err := p.secret(secretSpecs[0])
	if err != nil || v != fxToken || !hidden {
		t.Errorf("terminal: %q %v hidden=%v", v, err, hidden)
	}
	p = newPrompter(strings.NewReader(fxDNS+"\n"), &out)
	if p.readHidden != nil {
		t.Fatal("a strings.Reader is a terminal?")
	}
	v, err = p.secret(secretSpecs[3])
	if err != nil || v != fxDNS {
		t.Errorf("script: %q %v", v, err)
	}
	if strings.Contains(out.String(), "FIXTURE-SECRET") {
		t.Errorf("the prompt printed a secret:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "TF_VAR_dns01_token (") || !strings.Contains(out.String(), "input hidden") {
		t.Errorf("prompt: %s", out.String())
	}
}

// stubTerraform writes a terraform stand-in that records each call: its
// arguments, its directory, and which names it saw (never values, except
// a check that a secret equals the fixture). console prints chart values.
func stubTerraform(t *testing.T) (stub, record string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	record = filepath.Join(t.TempDir(), "calls")
	stub = filepath.Join(t.TempDir(), "terraform")
	os.WriteFile(stub, []byte(`#!/bin/sh
{ printf 'argv:'; for a in "$@"; do printf ' %s' "$a"; done; echo
  echo "TF_DATA_DIR: $TF_DATA_DIR"
  echo "KUBECONFIG: ${KUBECONFIG-unset}"
  [ "$DIGITALOCEAN_ACCESS_TOKEN" = "`+fxToken+`" ] && echo "token: fixture"
  [ "$TF_VAR_dns01_token" = "`+fxDNS+`" ] && echo "dns01: fixture"
  [ "$TF_VAR_dns01_token" = "`+consolePlaceholder+`" ] && echo "dns01: placeholder"
  [ -z "$DIGITALOCEAN_ACCESS_TOKEN" ] && echo "token: none"
} >> "`+record+`"
for a in "$@"; do
  if [ "$a" = console ]; then
    read expr
    echo "stdin: $expr" >> "`+record+`"
    printf '{\n  "group" = {\n    "image" = { "tag" = "v1.2.3" }\n  }\n}\n'
  fi
done
`), 0o700)
	return stub, record
}

// The whole life of a folder, with scripted standard input and a
// terraform stand-in: setup (prompts, --save-secrets), render, plan,
// apply (history), upgrade (diff, plan), apply, rollback, destroy.
func TestSetupLifecycleEndToEnd(t *testing.T) {
	clearSecrets(t)
	stub, record := stubTerraform(t)
	t.Setenv("TERRAFORM", stub)
	t.Setenv("KUBECONFIG", "/nowhere/prod-config")
	t.Setenv("KUBE_CTX", "prod")
	// Two secrets are in the environment; the other two are typed at the
	// hidden prompts.
	t.Setenv("DIGITALOCEAN_ACCESS_TOKEN", fxToken)
	t.Setenv("SPACES_ACCESS_KEY_ID", fxSpaceID)
	dir := filepath.Join(t.TempDir(), "statefs-clusters")

	script := strings.Join([]string{
		"digitalocean",                   // cloud
		"",                               // region [nyc3]
		"inst.example.com",               // parent domain
		"",                               // instance [demo]
		"registry.digitalocean.com/acme", // registry
		"v1.2.3",                         // tag
		"",                               // registry integration [Y]
		"",                               // pull secret [N]
		"",                               // database [managed]
		"oidc",                           // sign-in
		"https://login.example.com",      // issuer
		"client_01ABC",                   // client id
		"", "", "",                       // signup, scopes
		"ops@example.com", // email
		"y",               // staging
		"", "", "", "",    // members, node size, node count, db size
		fxSpaceSK, // SPACES_SECRET_ACCESS_KEY (hidden)
		fxDNS,     // TF_VAR_dns01_token (hidden)
	}, "\n") + "\n"
	var out, errb bytes.Buffer
	if err := run([]string{"setup", "demo", "--save-secrets", "--dir", dir}, strings.NewReader(script), &out, &errb); err != nil {
		t.Fatal(err, out.String(), errb.String())
	}
	all := out.String() + errb.String()
	folder := filepath.Join(dir, "demo")

	// The files: modes, no secret, the layout.
	for _, p := range []string{"cluster.json", "inputs/cluster-values.yaml", "inputs/record.json", "rendered/terraform.tfvars", "rendered/render.json", "secrets.env"} {
		fi, err := os.Stat(filepath.Join(folder, p))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", p, fi, err)
			continue
		}
		b, _ := os.ReadFile(filepath.Join(folder, p))
		if p != "secrets.env" && bytes.Contains(b, []byte("FIXTURE-SECRET")) {
			t.Errorf("%s holds a secret", p)
		}
	}
	for _, d := range []string{"", "inputs", "rendered"} {
		if fi, _ := os.Stat(filepath.Join(folder, d)); fi == nil || fi.Mode().Perm() != 0o700 {
			t.Errorf("folder %q: %v", d, fi)
		}
	}
	sec, _ := readSecretsEnv(folder)
	for k, v := range map[string]string{"DIGITALOCEAN_ACCESS_TOKEN": fxToken, "SPACES_ACCESS_KEY_ID": fxSpaceID, "SPACES_SECRET_ACCESS_KEY": fxSpaceSK, "TF_VAR_dns01_token": fxDNS} {
		if sec[k] != v {
			t.Errorf("secrets.env %s not saved", k)
		}
	}
	if strings.Contains(all, "FIXTURE-SECRET") {
		t.Fatalf("setup printed a secret:\n%s", all)
	}
	tfvars, _ := os.ReadFile(filepath.Join(folder, "rendered/terraform.tfvars"))
	for _, want := range []string{`parent_domain = "inst.example.com"`, `instance = "demo"`, `registry_integration = true`, `client_id     = "client_01ABC"`, `letsencrypt_staging = true`} {
		if !strings.Contains(string(tfvars), want) {
			t.Errorf("tfvars has no %q:\n%s", want, tfvars)
		}
	}
	if !strings.Contains(all, "TF_VAR_dns01_token         set (secrets.env)") {
		t.Errorf("secret report:\n%s", all)
	}

	tool := func(args ...string) string {
		t.Helper()
		var o, e bytes.Buffer
		args = append(args[:2:2], append([]string{"--dir", dir}, args[2:]...)...)
		if err := run(args, strings.NewReader(""), &o, &e); err != nil {
			t.Fatalf("%v: %v\n%s%s", args, err, o.String(), e.String())
		}
		s := o.String() + e.String()
		if strings.Contains(s, "FIXTURE-SECRET") {
			t.Fatalf("%v printed a secret:\n%s", args, s)
		}
		return s
	}

	// render: the tfvars, the secrets by name, the chart values. The
	// console gets no secret: placeholders only.
	r := tool("render", "demo")
	for _, want := range []string{"== rendered/terraform.tfvars", "SPACES_SECRET_ACCESS_KEY", "set (secrets.env)", "== values for the statefs chart", `"tag" = "v1.2.3"`} {
		if !strings.Contains(r, want) {
			t.Errorf("render has no %q:\n%s", want, r)
		}
	}

	tool("plan", "demo")
	tool("apply", "demo", "--", "-auto-approve")
	hs := historyEntries(folder)
	if len(hs) != 1 || !fileExists(filepath.Join(folder, historyDir, hs[0], "rendered", varsFile)) || !fileExists(filepath.Join(folder, historyDir, hs[0], "inputs", valuesFile)) {
		t.Fatalf("history after apply: %v", hs)
	}

	// upgrade: a new tag. The diff shows it; the files change; plan runs.
	u := tool("upgrade", "demo", "--set", "image_tag=v1.3.0", "--non-interactive")
	for _, want := range []string{`- image_tag = "v1.2.3"`, `+ image_tag = "v1.3.0"`, "rollback demo"} {
		if !strings.Contains(u, want) {
			t.Errorf("upgrade has no %q:\n%s", want, u)
		}
	}
	tfvars, _ = os.ReadFile(filepath.Join(folder, "rendered/terraform.tfvars"))
	if !strings.Contains(string(tfvars), `"v1.3.0"`) {
		t.Errorf("upgrade did not write the tfvars")
	}
	// rollback before apply puts the applied copy back.
	rb := tool("rollback", "demo")
	tfvars, _ = os.ReadFile(filepath.Join(folder, "rendered/terraform.tfvars"))
	if !strings.Contains(rb, `+ image_tag = "v1.2.3"`) || !strings.Contains(string(tfvars), `"v1.2.3"`) {
		t.Errorf("rollback:\n%s", rb)
	}
	// Upgrade again, apply: a second history entry.
	tool("upgrade", "demo", "--set", "image_tag=v1.3.0", "--non-interactive")
	time.Sleep(1100 * time.Millisecond) // history names are to the second
	tool("apply", "demo", "--", "-auto-approve")
	if hs := historyEntries(folder); len(hs) != 2 {
		t.Errorf("history after the second apply: %v", hs)
	}
	// An upgrade with no change still plans, and writes nothing new.
	if u := tool("upgrade", "demo", "--non-interactive"); !strings.Contains(u, "no change in the rendered files") {
		t.Errorf("no-op upgrade:\n%s", u)
	}
	tool("destroy", "demo", "--", "-auto-approve")

	calls, _ := os.ReadFile(record)
	got := string(calls)
	for _, want := range []string{
		"console -no-color -var-file=" + folder + "/rendered/terraform.tfvars -state=" + folder + "/terraform.tfstate",
		"stdin: module.install.statefs_values",
		"dns01: placeholder",
		"plan -var-file=" + folder + "/rendered/terraform.tfvars -state=" + folder + "/terraform.tfstate",
		"apply -var-file=" + folder + "/rendered/terraform.tfvars",
		"destroy -var-file=" + folder + "/rendered/terraform.tfvars",
		"TF_DATA_DIR: " + folder + "/.terraform",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("calls have no %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "KUBECONFIG: /nowhere") {
		t.Errorf("a call saw the ambient kubeconfig:\n%s", got)
	}
	// Each call is a block that starts with argv. The Terraform actions
	// got the saved secrets; init and console got none of them.
	for _, block := range strings.Split(got, "argv:")[1:] {
		action := strings.Fields(block)[1]
		hasFixture := strings.Contains(block, "dns01: fixture")
		switch action {
		case "plan", "apply", "destroy":
			if !hasFixture || !strings.Contains(block, "token: fixture") {
				t.Errorf("%s did not get the secrets:\n%s", action, block)
			}
		case "console":
			if hasFixture || !strings.Contains(block, "token: none") {
				t.Errorf("console got a secret:\n%s", block)
			}
		}
	}
}

func TestTerraformRefusesMissingSecrets(t *testing.T) {
	clearSecrets(t)
	stub, _ := stubTerraform(t)
	t.Setenv("TERRAFORM", stub)
	dir := t.TempDir()
	args := []string{"setup", "demo", "--non-interactive", "--dir", dir}
	for _, s := range requiredSets(cloudDigitalOcean) {
		args = append(args, "--set", s)
	}
	if out, err := runTool(t, args...); err != nil {
		t.Fatal(err, out)
	}
	_, err := runTool(t, "plan", "demo", "--dir", dir)
	want := "needs these secrets: DIGITALOCEAN_ACCESS_TOKEN, SPACES_ACCESS_KEY_ID, SPACES_SECRET_ACCESS_KEY, TF_VAR_dns01_token"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v", err)
	}
	// --save-secrets with --non-interactive and nothing in the environment.
	save := []string{"setup", "demo", "--non-interactive", "--save-secrets", "--dir", t.TempDir()}
	for _, s := range requiredSets(cloudDigitalOcean) {
		save = append(save, "--set", s)
	}
	_, err = runTool(t, save...)
	if err == nil || !strings.Contains(err.Error(), "--save-secrets: no value for DIGITALOCEAN_ACCESS_TOKEN") {
		t.Errorf("save-secrets: %v", err)
	}
}

func TestUpgradeKeepsTheCloud(t *testing.T) {
	clearSecrets(t)
	dir := t.TempDir()
	args := []string{"setup", "demo", "--non-interactive", "--dir", dir}
	for _, s := range requiredSets(cloudAWS) {
		args = append(args, "--set", s)
	}
	if out, err := runTool(t, args...); err != nil {
		t.Fatal(err, out)
	}
	_, err := runTool(t, "upgrade", "demo", "--set", "cloud=digitalocean", "--non-interactive", "--dry-run", "--dir", dir)
	if err == nil || !strings.Contains(err.Error(), "cannot change the cloud") {
		t.Errorf("err = %v", err)
	}
	// A dry run writes nothing.
	before, _ := os.ReadFile(filepath.Join(dir, "demo", "rendered", varsFile))
	out, err := runTool(t, "upgrade", "demo", "--set", "members=1", "--set", "node_count=1", "--non-interactive", "--dry-run", "--dir", dir)
	after, _ := os.ReadFile(filepath.Join(dir, "demo", "rendered", varsFile))
	if err != nil || !strings.Contains(out, "+ members = 1") || !bytes.Equal(before, after) {
		t.Errorf("dry run: %v\n%s", err, out)
	}
	// A folder made by new has no inputs.
	runTool(t, "new", "old", "--cloud", "aws", "--dir", dir)
	if _, err := runTool(t, "upgrade", "old", "--non-interactive", "--dir", dir); err == nil || !strings.Contains(err.Error(), "not made by setup") {
		t.Errorf("new folder: %v", err)
	}
}

func TestSetupDryRunWritesNothing(t *testing.T) {
	clearSecrets(t)
	dir := t.TempDir()
	args := []string{"setup", "demo", "--non-interactive", "--dry-run", "--dir", dir}
	for _, s := range requiredSets(cloudDigitalOcean) {
		args = append(args, "--set", s)
	}
	out, err := runTool(t, args...)
	if err != nil {
		t.Fatal(err)
	}
	if fileExists(filepath.Join(dir, "demo")) || !strings.Contains(out, "== rendered/terraform.tfvars") || !strings.Contains(out, "TF_VAR_dns01_token") {
		t.Errorf("dry run:\n%s", out)
	}
}

// The values file a setup writes makes the same cluster again.
func TestValuesFileMakesTheSameCluster(t *testing.T) {
	clearSecrets(t)
	dir := t.TempDir()
	args := []string{"setup", "one", "--non-interactive", "--dir", dir}
	for _, s := range append(allOnSets(cloudDigitalOcean), "existing_database_login=password") {
		args = append(args, "--set", s)
	}
	if out, err := runTool(t, args...); err != nil {
		t.Fatal(err, out)
	}
	vf := filepath.Join(dir, "one", inputsDir, valuesFile)
	if out, err := runTool(t, "setup", "two", "--non-interactive", "--values", vf, "--set", "instance=demo-2", "--dir", dir); err != nil {
		t.Fatal(err, out)
	}
	a, _ := os.ReadFile(filepath.Join(dir, "one", renderedDir, varsFile))
	b, _ := os.ReadFile(filepath.Join(dir, "two", renderedDir, varsFile))
	d := diffLines("tfvars", a, b)
	// Only the names differ.
	for _, l := range strings.Split(d, "\n") {
		if (strings.HasPrefix(l, "- ") || strings.HasPrefix(l, "+ ")) && !strings.Contains(l, "one") && !strings.Contains(l, "two") && !strings.Contains(l, "demo-") {
			t.Errorf("tfvars differ:\n%s", d)
			break
		}
	}
}

func TestVarsPathPrefersRendered(t *testing.T) {
	d := t.TempDir()
	f := &folder{Name: "x", Dir: d}
	if f.varsPath() != filepath.Join(d, varsFile) {
		t.Errorf("no rendered/: %s", f.varsPath())
	}
	os.MkdirAll(filepath.Join(d, renderedDir), 0o700)
	os.WriteFile(filepath.Join(d, renderedDir, varsFile), nil, 0o600)
	if f.varsPath() != filepath.Join(d, renderedDir, varsFile) {
		t.Errorf("rendered/: %s", f.varsPath())
	}
}

// Review fixes: a YAML number for a string key, a decision implied by
// its keys, an escaped secret in a rendered file, rollback of a folder
// made by new.
func TestReviewFixes(t *testing.T) {
	clearSecrets(t)
	// 1. image_tag: 1.10 is the number 1.1 in YAML: refused.
	l := mustParse(t, "cloud: aws\nparent_domain: inst.example.com\nimage_registry: r.example.com/a\nimage_tag: 1.10\nletsencrypt_email: a@b.c\n")
	if _, err := resolve(resolveOpts{name: "demo", layers: []layer{l}}); err == nil || !strings.Contains(err.Error(), "quote it") {
		t.Errorf("float image_tag: %v", err)
	}
	// 3. oidc.* without sign_in means oidc; dsn_secret without a login
	// means secret and existing; image_pull_username means a pull secret.
	r := mustResolve(t, "demo", append(requiredSets(cloudDigitalOcean),
		"oidc.issuer=https://login.example.com", "oidc.client_id=c",
		"existing_database.dsn_secret.name=db", "image_pull_username=robot")...)
	if r.ans["sign_in"] != "oidc" || r.ans["database_source"] != "existing" || r.ans["existing_database_login"] != "secret" || r.ans["image_pull_secret"] != true {
		t.Errorf("implied decisions: %v", r.ans)
	}
	// 2. A secret with characters the templates escape is still caught.
	tok := `dop_"v1\abc${x}`
	t.Setenv("DIGITALOCEAN_ACCESS_TOKEN", tok)
	args := []string{"setup", "demo", "--non-interactive", "--dir", t.TempDir()}
	for _, s := range append(requiredSets(cloudDigitalOcean), "oidc.issuer=https://login.example.com", "oidc.client_id="+tok) {
		args = append(args, "--set", s)
	}
	if _, err := runTool(t, args...); err == nil || !strings.Contains(err.Error(), "would hold the value of a secret") {
		t.Errorf("escaped secret: %v", err)
	}
	// 5. rollback of a folder made by new restores its terraform.tfvars.
	dir := t.TempDir()
	runTool(t, "new", "old", "--cloud", "aws", "--dir", dir)
	f, _ := findFolder(dir, "old")
	a := &app{dir: dir, out: &bytes.Buffer{}, errOut: &bytes.Buffer{}, runner: &runner{}, now: time.Now, self: "x"}
	if _, err := a.snapshot(f); err != nil {
		t.Fatal(err)
	}
	vars := filepath.Join(dir, "old", varsFile)
	orig, _ := os.ReadFile(vars)
	os.WriteFile(vars, []byte("edited\n"), 0o600)
	if err := a.cmdRollback("old", ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(vars); !bytes.Equal(got, orig) {
		t.Errorf("rollback did not restore terraform.tfvars: %q", got)
	}
}

func TestImageTagDefaultsToTheCheckout(t *testing.T) {
	tag := checkoutImageTag(".")
	if tag == "" {
		t.Skip("no git checkout")
	}
	l, _ := flagLayer([]string{"cloud=digitalocean", "parent_domain=inst.example.com", "image_registry=docker.io/acme", "letsencrypt_email=ops@example.com"}, "")
	r, err := resolve(resolveOpts{name: "demo", layers: []layer{l}, imageTag: tag})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if got := r.ans["image_tag"]; got != tag || r.source["image_tag"] != "default" {
		t.Errorf("image_tag = %v (%s), want %s from the checkout", got, r.source["image_tag"], tag)
	}
}

func TestPullServerForDockerHub(t *testing.T) {
	for in, want := range map[string]string{
		"docker.io/quantumwake":          "https://index.docker.io/v1/",
		"index.docker.io/acme":           "https://index.docker.io/v1/",
		"ghcr.io/acme":                   "ghcr.io",
		"registry.digitalocean.com/acme": "registry.digitalocean.com",
	} {
		if got := pullServer(in); got != want {
			t.Errorf("pullServer(%q) = %q, want %q", in, got, want)
		}
	}
}
