package localdevidp

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A -key-file key survives a restart: the second start reads the same key
// back, so its kid and JWKS match the first and tokens minted with -mint
// verify against the running server.
func TestKeyFilePersistsTheSigningKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "idp.pem")
	first, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}

	second, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}

	a, _ := New("http://127.0.0.1:5556", "statefs", first)
	b, _ := New("http://127.0.0.1:5556", "statefs", second)
	if a.KeyID() != b.KeyID() || !first.Equal(second) {
		t.Fatal("the persisted key changed across loads")
	}
}

func TestSeedAndReservedClaims(t *testing.T) {
	p, _ := New("http://127.0.0.1:5556/", "statefs", nil)
	if p.Issuer != "http://127.0.0.1:5556" {
		t.Fatalf("issuer = %q, trailing slash kept", p.Issuer)
	}

	for _, name := range []string{"iss", "aud", "exp", "nbf", "iat", "jti", "sub", "firm", "scope", "groups", LocalDevelopmentClaim} {
		if !p.ReservedClaim(name) {
			t.Fatalf("%s should be reserved", name)
		}
	}

	if p.ReservedClaim("agentid") {
		t.Fatal("agentid is an ordinary extra claim")
	}
}

// Finding 9: the key file is created exclusively and owner-only, and an
// existing one its group or others may read is refused.
func TestKeyFileIsTheOwnersAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "idp.pem")
	if _, err := LoadOrCreateKey(path); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("created mode %v, %v", info.Mode().Perm(), err)
	}

	for _, mode := range []os.FileMode{0o640, 0o604, 0o660} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}

		if _, err := LoadOrCreateKey(path); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Fatalf("mode %04o accepted: %v", mode, err)
		}
	}

	// createKeyFile never overwrites: a file appearing first is an error.
	taken := filepath.Join(dir, "taken.pem")
	if err := os.WriteFile(taken, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := createKeyFile(taken); err == nil {
		t.Fatal("an existing file was overwritten")
	}
}

func TestCheckTTLMatchesTheTokenEndpoint(t *testing.T) {
	for _, ttl := range []time.Duration{time.Second, time.Hour, MaxTTL} {
		if err := CheckTTL(ttl); err != nil {
			t.Fatalf("%v refused: %v", ttl, err)
		}
	}

	for _, ttl := range []time.Duration{0, -time.Second, MaxTTL + time.Second, 365 * 24 * time.Hour} {
		if err := CheckTTL(ttl); err == nil {
			t.Fatalf("%v accepted", ttl)
		}
	}
}

func payloadOf(t *testing.T, tok string) map[string]any {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(strings.Split(tok, ".")[1])
	if err != nil {
		t.Fatal(err)
	}

	var p map[string]any
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatal(err)
	}

	return p
}

// Every token is stamped local_development_only; scope and groups come
// from the seed or the form.
func TestTokensCarryTheMarkScopeAndGroups(t *testing.T) {
	p, _ := New("http://127.0.0.1:5556", "statefs", nil)
	tok, err := p.MintUser("alice", "demo", nil, 0)
	if err != nil || payloadOf(t, tok)[LocalDevelopmentClaim] != true {
		t.Fatalf("mark missing: %v %v", payloadOf(t, tok), err)
	}

	p.Seed = map[string]SeedUser{"alice": {User: "alice", Scope: "openid statefs:tenant:demo", Groups: []string{"statefs-read"}}}
	p.AllowMint = true
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()
	post := func(form url.Values) map[string]any {
		resp, err := http.PostForm(srv.URL+"/token", form)
		if err != nil {
			t.Fatal(err)
		}

		defer resp.Body.Close()
		var out struct {
			IDToken string `json:"id_token"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("token: %d %v", resp.StatusCode, err)
		}

		return payloadOf(t, out.IDToken)
	}

	seeded := post(url.Values{"name": {"alice"}})
	if seeded["scope"] != "openid statefs:tenant:demo" || seeded["sub"] != "alice" || seeded["firm"] != nil {
		t.Fatalf("seeded: %v", seeded)
	}

	if g, _ := seeded["groups"].([]any); len(g) != 1 || g[0] != "statefs-read" {
		t.Fatalf("seeded groups: %v", seeded["groups"])
	}

	explicit := post(url.Values{"name": {"alice"}, "scope": {"statefs:demo:alice:active"}, "group": {"a", "b"}})
	if explicit["scope"] != "statefs:demo:alice:active" || len(explicit["groups"].([]any)) != 2 {
		t.Fatalf("explicit: %v", explicit)
	}
}

func TestLoadSeedRefusesUnknownFields(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seed.json")
	if err := os.WriteFile(path, []byte(`{"alice":{"user":"alice","scopes":"typo"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := LoadSeed(path); err == nil {
		t.Fatal("an unknown seed field was accepted")
	}
}
