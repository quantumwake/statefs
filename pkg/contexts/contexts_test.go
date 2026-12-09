package contexts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestRoundTripAndResolve(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvContext, "")

	if _, _, err := Resolve("", KindTenant); err == nil {
		t.Fatal("empty config resolved a context")
	}

	cfg, _ := Load()
	cfg.Set("example.com/alice", Context{Kind: KindTenant, Directory: "https://directory.example.com", Identity: IdentityPath("directory.example.com", "alice")})
	cfg.Set("example.com/ops", Context{Kind: KindCluster, Directory: "https://console.example.com", BasicAuth: &BasicAuth{User: "ops", Password: "x"}})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	st, _ := os.Stat(Path())
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("config mode %v, want 0600", st.Mode().Perm())
	}

	name, x, err := Resolve("", KindTenant)
	if err != nil || name != "example.com/alice" || x.Directory != "https://directory.example.com" {
		t.Fatalf("resolve current: %s %+v %v", name, x, err)
	}

	if x.IdentityFile() != filepath.Join(Home(), "identities", "directory.example.com", "alice") {
		t.Fatalf("identity path %q", x.IdentityFile())
	}

	// The wrong kind is refused by name.
	if _, _, err := Resolve("example.com/ops", KindTenant); err == nil {
		t.Fatal("cluster context accepted by a tenant tool")
	}

	t.Setenv(EnvContext, "example.com/ops")
	if name, _, err := Resolve("", KindCluster); err != nil || name != "example.com/ops" {
		t.Fatalf("env selection: %s %v", name, err)
	}

	// Explicit beats env.
	if name, _, err := Resolve("example.com/alice", KindTenant); err != nil || name != "example.com/alice" {
		t.Fatalf("explicit selection: %s %v", name, err)
	}
}

func TestLegacyIdentityIsTheDefaultContext(t *testing.T) {
	home := t.TempDir()
	t.Setenv(EnvHome, home)
	t.Setenv(EnvContext, "")
	os.WriteFile(filepath.Join(home, "identity"), []byte(`{}`), 0o600)

	name, x, err := Resolve("", KindTenant)
	if err != nil || name != "default" || x.Identity != filepath.Join(home, "identity") {
		t.Fatalf("legacy: %s %+v %v", name, x, err)
	}

	if _, _, err := Resolve("", KindCluster); err == nil {
		t.Fatal("legacy identity accepted as a cluster context")
	}
}

func TestInstallationAndNames(t *testing.T) {
	if Installation("https://directory.example.com/") != "directory.example.com" {
		t.Fatal(Installation("https://directory.example.com/"))
	}

	if IdentityPath("a/b", "../c") != filepath.Join("identities", "a_b", "__c") {
		t.Fatal(IdentityPath("a/b", "../c"))
	}
}

// A config written before id_token_command existed loads unchanged, and
// saving it adds no field: the new field is optional and omitted when
// empty, so an older statefs reads the file this one writes.
func TestAnOldConfigLoadsAndSavesUnchanged(t *testing.T) {
	home := t.TempDir()
	t.Setenv(EnvHome, home)
	t.Setenv(EnvContext, "")
	old := `{
  "current": "example.com/alice",
  "contexts": {
    "example.com/alice": {"kind": "tenant", "directory": "https://directory.example.com", "tenant": "acme", "identity": "identities/directory.example.com/alice"},
    "example.com/bot": {"kind": "tenant", "directory": "https://directory.example.com", "api_key": "sk_test"},
    "example.com/ops": {"kind": "cluster", "directory": "https://console.example.com", "basic_auth": {"user": "ops", "password": "x"}},
    "kind": {"kind": "surface", "surface": {"kind": "kube", "kube_context": "kind-statefs", "namespace": "statefs"}, "ingress": "127.0.0.1:80", "domain": "statefs.localhost"}
  }
}`
	if err := os.WriteFile(Path(), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	alice := cfg.Contexts["example.com/alice"]
	if alice.Kind != KindTenant || alice.Tenant != "acme" || alice.IDTokenCommand != "" || cfg.Contexts["example.com/bot"].APIKey != "sk_test" {
		t.Fatalf("old config loaded as %+v", cfg)
	}

	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	saved, err := os.ReadFile(Path())
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(saved), "id_token_command") || strings.Contains(string(saved), "kubeconfig") {
		t.Fatalf("saving an old config added the new field:\n%s", saved)
	}

	var before, after any
	if err := json.Unmarshal([]byte(old), &before); err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal(saved, &after); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(before, after) {
		t.Fatalf("an old config changed on save:\nbefore %v\nafter  %v", before, after)
	}
}

// A surface context may name its own kubeconfig file; the path survives
// a save and a load.
func TestASurfaceKubeconfigRoundTrips(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvContext, "")
	cfg, _ := Load()
	cfg.Set("abc.inst.example.com/kube", Context{Kind: KindSurface, Directory: "https://directory.abc.inst.example.com",
		Surface: &Surface{Kind: "kube", KubeContext: "do-abc", Namespace: "statefs", Kubeconfig: "/home/ops/abc/kubeconfig"}})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	_, x, err := Resolve("", KindSurface)
	if err != nil || x.Surface == nil || x.Surface.Kubeconfig != "/home/ops/abc/kubeconfig" || x.Surface.KubeContext != "do-abc" {
		t.Fatalf("resolve: %+v %v", x, err)
	}
}

func TestAnIDTokenCommandContextRoundTrips(t *testing.T) {
	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvContext, "")
	cfg, _ := Load()
	cfg.Set("statefs-io", Context{Kind: KindTenant, Directory: "https://directory.example.com", IDTokenCommand: "parley --profile p auth id-token"})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	name, x, err := Resolve("", KindTenant)
	if err != nil || name != "statefs-io" || x.IDTokenCommand != "parley --profile p auth id-token" || x.IdentityFile() != "" {
		t.Fatalf("resolve: %s %+v %v", name, x, err)
	}
}

// A config file that other users may write chooses the command this tool
// runs, so one holding an id token command is refused until it is 0600.
func TestALooseConfigWithACommandIsRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix mode bits")
	}

	t.Setenv(EnvHome, t.TempDir())
	t.Setenv(EnvContext, "")
	cfg, _ := Load()
	cfg.Set("signed-in", Context{Kind: KindTenant, Directory: "https://directory.example.com", IDTokenCommand: "echo token"})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(Path(), 0o666); err != nil {
		t.Fatal(err)
	}

	if _, _, err := Resolve("", KindTenant); err == nil || !strings.Contains(err.Error(), "chmod 600") {
		t.Fatalf("err = %v, want the loose-file refusal", err)
	}

	// Without a command the old rule holds: the mode is not checked.
	if err := os.WriteFile(Path(), []byte(`{"contexts":{"k":{"kind":"tenant","api_key":"sk"}}}`), 0o666); err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(Path(), 0o666); err != nil {
		t.Fatal(err)
	}

	if _, err := Load(); err != nil {
		t.Fatalf("a config without a command was refused: %v", err)
	}
}

// Fields a newer tool wrote survive a load and a save unchanged, at the
// file's level and inside each context (design rule 3), and the known
// fields keep their order.
func TestUnknownFieldsSurviveASave(t *testing.T) {
	home := t.TempDir()
	t.Setenv(EnvHome, home)
	t.Setenv(EnvContext, "")
	newer := `{
  "version": 2,
  "current": "example",
  "contexts": {
    "example": {
      "kind": "tenant",
      "directory": "https://directory.example.com",
      "auth": {"kind": "oidc", "issuer": "https://idp.example.com", "client_id": "client_123", "scopes": ["openid", "offline_access"]},
      "id_token_command": "statefs auth id-token --context example",
      "network": {"scope": "any"},
      "allow_env_override": false
    },
    "kind": {"kind": "tenant", "directory": "http://directory.statefs.localhost", "identities": {"default": "contexts/kind/identities/default/identity"}, "default_identity": "default", "identity": "contexts/kind/identities/default/identity"}
  },
  "zz_future": {"a": [1, 2, 3]}
}`
	if err := os.WriteFile(Path(), []byte(newer), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	if cfg.Contexts["example"].IDTokenCommand == "" || cfg.Contexts["kind"].Identity == "" {
		t.Fatalf("known fields lost on load: %+v", cfg)
	}

	// Change a known field, then save: the unknown ones stay as they were.
	cfg.Current = "kind"
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	saved, err := os.ReadFile(Path())
	if err != nil {
		t.Fatal(err)
	}

	var want, got map[string]any
	if err := json.Unmarshal([]byte(newer), &want); err != nil {
		t.Fatal(err)
	}

	if err := json.Unmarshal(saved, &got); err != nil {
		t.Fatal(err)
	}

	want["current"] = "kind"
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("saved:\n%s\nwant the same fields as:\n%s", saved, newer)
	}

	// Known fields first, in the struct's order; unknown ones after.
	s := string(saved)
	if strings.Index(s, `"kind": "tenant"`) > strings.Index(s, `"auth"`) || strings.Index(s, `"contexts"`) > strings.Index(s, `"version"`) {
		t.Fatalf("field order:\n%s", s)
	}

	// A context written fresh carries nothing it did not set.
	cfg.Set("fresh", Context{Kind: KindTenant, Directory: "https://d.example"})
	raw, err := json.Marshal(cfg.Contexts["fresh"])
	if err != nil || string(raw) != `{"kind":"tenant","directory":"https://d.example"}` {
		t.Fatalf("fresh context: %s %v", raw, err)
	}

	// An empty object with unknown fields only.
	var x Context
	if err := json.Unmarshal([]byte(`{"future":1}`), &x); err != nil {
		t.Fatal(err)
	}

	if raw, err := json.Marshal(x); err != nil || string(raw) != `{"kind":"","future":1}` {
		t.Fatalf("unknown only: %s %v", raw, err)
	}
}

// An oidc context round-trips its auth block and keeps its id token
// command beside it (design rule 2); its state directory is one path
// segment under contexts/, whatever the name holds.
func TestAnOIDCContextAndItsDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv(EnvHome, home)
	t.Setenv(EnvContext, "")
	cfg, _ := Load()
	cfg.Set("directory.example.com/alice", Context{
		Kind: KindTenant, Directory: "https://directory.example.com", Tenant: "acme",
		Auth:           &Auth{Kind: AuthOIDC, Issuer: "https://idp.example.com", ClientID: "cli", Scopes: []string{"openid"}, Flow: "device"},
		IDTokenCommand: "statefs auth id-token --context directory.example.com/alice",
	})
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}

	name, x, err := Resolve("", KindTenant)
	if err != nil || !x.OIDC() || x.Auth.ClientID != "cli" || x.IDTokenCommand == "" || name != "directory.example.com/alice" {
		t.Fatalf("%s %+v %v", name, x, err)
	}

	for n, want := range map[string]string{
		"directory.example.com/alice": "directory.example.com%2Falice",
		"..":                          "%2E%2E%00",
		".":                           "%2E%00",
		"":                            "%00",
	} {
		got := ContextDir(n)
		if filepath.Dir(got) != filepath.Join(home, "contexts") || filepath.Base(got) != want {
			t.Errorf("ContextDir(%q) = %s", n, got)
		}
	}
}
