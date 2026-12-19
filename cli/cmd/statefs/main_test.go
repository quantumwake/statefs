package main

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/contexts"
)

// The tenant tool keeps every sfsctl verb, adds local and the trash verbs
// (a namespace's owner or a tenant admin may delete and restore it), and
// takes no operator verbs.
func TestTree(t *testing.T) {
	root := newRoot()
	for _, v := range []string{"login", "logout", "whoami", "context", "keygen", "enroll", "create", "find", "scope",
		"durability", "delete", "restore", "trash", "route", "clone", "load", "export", "grant", "grants", "revoke", "teams", "local"} {
		if cmd, _, err := root.Find([]string{v}); err != nil || cmd.Name() != v {
			t.Errorf("verb %s missing (%v)", v, err)
		}
	}

	for _, v := range []string{"tenants", "cordon", "uncordon", "groups", "secrets"} {
		if cmd, _, _ := root.Find([]string{v}); cmd != root {
			t.Errorf("operator verb %s present on statefs", v)
		}
	}
}

// local runs without any context or directory, end to end.
func TestLocalNeedsNoContext(t *testing.T) {
	t.Setenv(contexts.EnvHome, t.TempDir())
	t.Setenv(contexts.EnvContext, "")
	dir := filepath.Join(t.TempDir(), "data")

	root := newRoot()
	root.SetArgs([]string{"local", "append", "--data-dir", dir, "trades"})
	root.SetIn(strings.NewReader(`[{"sym":"AAPL","px":191.2},{"sym":"MSFT","px":415.0}]`))
	root.SetErr(&bytes.Buffer{})
	root.SetOut(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("append: %v", err)
	}

	root = newRoot()
	var out bytes.Buffer
	root.SetArgs([]string{"local", "read", "-d", dir, "trades", "0", "10"})
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err != nil {
		t.Fatalf("read: %v", err)
	}

	var got struct {
		Records   []map[string]any `json:"records"`
		TotalRows int              `json:"total_rows"`
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.TotalRows != 2 || got.Records[1]["sym"] != "MSFT" {
		t.Fatalf("read: %s (%v)", out.String(), err)
	}
}

// A tenant verb still refuses an operator context by kind.
func TestTenantVerbRefusesOperatorContext(t *testing.T) {
	t.Setenv(contexts.EnvHome, t.TempDir())
	t.Setenv(contexts.EnvContext, "")
	cfg, _ := contexts.Load()
	cfg.Set("console", contexts.Context{Kind: contexts.KindCluster, Directory: "http://127.0.0.1:1", BasicAuth: &contexts.BasicAuth{User: "ops"}})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	root := newRoot()
	root.SetArgs([]string{"--context", "console", "find", "--name", "x"})
	root.SetErr(&bytes.Buffer{})
	if err := root.Execute(); err == nil || !strings.Contains(err.Error(), "needs a tenant context") {
		t.Fatalf("got %v", err)
	}
}
