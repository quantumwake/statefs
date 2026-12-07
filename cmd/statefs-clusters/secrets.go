package main

// Secrets: the values that never go into an answers file, a tfvars file
// or the output. By default they stay in your environment and the tool
// only checks that they are there. With --save-secrets the setup writes
// them to <folder>/secrets.env (mode 0600), and plan, apply and destroy
// put them into the environment of the Terraform action only.

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const secretsFile = "secrets.env"

// secretSpec is one secret the Terraform root reads from the environment.
type secretSpec struct {
	Env    string
	Clouds []string
	// Var is the Terraform variable the secret sets (Env is TF_VAR_<Var>);
	// "" for a provider credential.
	Var  string
	What string
	When func(c *ctx) bool // nil: always
	// Optional secrets are never required. AWS credentials can also
	// come from aws_profile, AWS_PROFILE, SSO or ~/.aws.
	Optional bool
}

var secretSpecs = []secretSpec{
	{Env: "DIGITALOCEAN_ACCESS_TOKEN", Clouds: do, What: "DigitalOcean API token (Terraform and doctl)"},
	{Env: "SPACES_ACCESS_KEY_ID", Clouds: do, What: "Spaces access key id (the bucket)"},
	{Env: "SPACES_SECRET_ACCESS_KEY", Clouds: do, What: "Spaces secret key (the bucket)"},
	{Env: "TF_VAR_dns01_token", Var: "dns01_token", Clouds: do, What: "cert-manager's DNS-01 token (domain scopes only)"},
	{Env: "TF_VAR_database_password", Var: "database_password", Clouds: do, When: dbPassword, What: "password of existing_database.user"},
	{Env: "TF_VAR_image_pull_password", Var: "image_pull_password", When: pullSecret, What: "password or token of the registry user"},
	{Env: "AWS_ACCESS_KEY_ID", Clouds: aws, Optional: true, What: "AWS access key (or use aws_profile)"},
	{Env: "AWS_SECRET_ACCESS_KEY", Clouds: aws, Optional: true, What: "AWS secret key (or use aws_profile)"},
	{Env: "AWS_SESSION_TOKEN", Clouds: aws, Optional: true, What: "AWS session token (temporary keys only)"},
}

func (s secretSpec) applies(c *ctx) bool {
	if s.Clouds != nil && !contains(s.Clouds, c.cloud()) {
		return false
	}
	return s.When == nil || s.When(c)
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if x == y {
			return true
		}
	}
	return false
}

// neededSecrets returns the secrets that apply to the answers.
func neededSecrets(c *ctx) []secretSpec {
	var out []secretSpec
	for _, s := range secretSpecs {
		if s.applies(c) {
			out = append(out, s)
		}
	}
	return out
}

// isSecretKey reports whether an answer key names a secret: a Terraform
// variable that only the environment may set, or an environment name.
func isSecretKey(key string) (secretSpec, bool) {
	for _, s := range secretSpecs {
		if key == s.Env || (s.Var != "" && key == s.Var) {
			return s, true
		}
	}
	return secretSpec{}, false
}

// secretState is where one needed secret is, by name only.
type secretState struct {
	Spec  secretSpec
	Where string // "environment", "secrets.env", "" (missing)
}

func secretStates(specs []secretSpec, file map[string]string) []secretState {
	out := make([]secretState, 0, len(specs))
	for _, s := range specs {
		st := secretState{Spec: s}
		switch {
		case file[s.Env] != "":
			st.Where = secretsFile
		case os.Getenv(s.Env) != "":
			st.Where = "environment"
		}
		out = append(out, st)
	}
	return out
}

// missingSecrets returns the names of the required secrets that are in
// neither the environment nor the file.
func missingSecrets(states []secretState) []string {
	var out []string
	for _, st := range states {
		if st.Where == "" && !st.Spec.Optional {
			out = append(out, st.Spec.Env)
		}
	}
	return out
}

// printSecretStates writes the names and where each one is. It never
// writes a value.
func printSecretStates(w *strings.Builder, states []secretState) {
	if len(states) == 0 {
		w.WriteString("  (none)\n")
		return
	}
	width := 0
	for _, st := range states {
		width = max(width, len(st.Spec.Env))
	}
	for _, st := range states {
		where := "MISSING"
		switch {
		case st.Where != "":
			where = "set (" + st.Where + ")"
		case st.Spec.Optional:
			where = "not set (optional)"
		}
		fmt.Fprintf(w, "  %-*s  %-22s %s\n", width, st.Spec.Env, where, st.Spec.What)
	}
}

// awsCredentialNote is printed for AWS when no credential is visible.
func awsCredentialNote(c *ctx) string {
	if c.cloud() != cloudAWS || c.str("aws_profile") != "" || os.Getenv("AWS_PROFILE") != "" || os.Getenv("AWS_ACCESS_KEY_ID") != "" {
		return ""
	}
	return "  note: no aws_profile, AWS_PROFILE or AWS_ACCESS_KEY_ID: Terraform uses your default AWS configuration (~/.aws, SSO).\n"
}

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// secretsHeader opens secrets.env. It says what the file is.
const secretsHeader = `# secrets.env of the statefs cluster folder %s.
#
# SECRETS. This file holds cloud credentials and tokens in plain text.
# Never commit it, copy it or share it. Delete it when the cluster is gone.
# statefs-clusters wrote it (setup --save-secrets) with mode 0600.
# plan, apply and destroy put these values into the environment of the
# Terraform action only. A value here wins over the same name in your shell.
# Format: NAME=value, one per line. It is not a shell script: do not source it.
`

// writeSecretsEnv writes the folder's secrets.env (mode 0600).
func writeSecretsEnv(dir, name string, vals map[string]string) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, secretsHeader, name)
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := vals[k]
		if !envNameRE.MatchString(k) || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("secret %s: not one line", k)
		}
		fmt.Fprintf(&b, "%s=%s\n", k, v)
	}
	p := filepath.Join(dir, secretsFile)
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b.Bytes()); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// readSecretsEnv reads the folder's secrets.env. A missing file is an
// empty map. A file that others can read is refused.
func readSecretsEnv(dir string) (map[string]string, error) {
	p := filepath.Join(dir, secretsFile)
	fi, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s has mode %v: others can read it. Run: chmod 600 %s", p, fi.Mode().Perm(), shellQuote(p))
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !envNameRE.MatchString(k) {
			// The line may hold a secret: name the line, never print it.
			return nil, fmt.Errorf("%s line %d: not NAME=value", p, n)
		}
		out[k] = v
	}
	return out, sc.Err()
}

// secretEnvPairs returns NAME=value pairs of the file for a child
// process, sorted by name.
func secretEnvPairs(vals map[string]string) []string {
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+vals[k])
	}
	return out
}

// knownSecretValues returns the values of every secret name in the
// environment and in vals: what a rendered file must never contain.
func knownSecretValues(vals map[string]string) []string {
	var out []string
	add := func(v string) {
		if len(v) >= 4 {
			out = append(out, v)
		}
	}
	for _, s := range secretSpecs {
		add(os.Getenv(s.Env))
	}
	for _, v := range vals {
		add(v)
	}
	return out
}

// assertNoSecret refuses rendered content that holds a secret value (a
// token typed as a client id, for one). The error names the file only.
func assertNoSecret(name string, body []byte, secrets []string) error {
	for _, s := range secrets {
		// The raw value, and the value as the templates escape it.
		for _, form := range []string{s, strings.Trim(hclString(s), `"`), strings.Trim(jsonString(s), `"`)} {
			if bytes.Contains(body, []byte(form)) {
				return fmt.Errorf("%s would hold the value of a secret: an answer contains a token or password. Check the answers", name)
			}
		}
	}
	return nil
}

// stamp is a history folder name: UTC time to the second.
func stamp(t time.Time) string { return t.UTC().Format("20060102T150405Z") }
