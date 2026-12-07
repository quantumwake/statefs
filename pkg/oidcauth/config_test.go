package oidcauth

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestParseConfigRefusesAClientSecret(t *testing.T) {
	for _, key := range []string{"client_secret", "secret", "client_assertion"} {
		raw := `{"kind":"oidc","issuer":"https://idp.example","client_id":"parley","` + key + `":"s3cr3t"}`
		if _, err := ParseConfig([]byte(raw)); !errors.Is(err, ErrClientSecret) {
			t.Fatalf("%s: err = %v, want ErrClientSecret", key, err)
		}
	}
}

func TestParseConfig(t *testing.T) {
	cfg, err := ParseConfig([]byte(`{"kind":"oidc","issuer":"https://idp.example","client_id":"parley","scopes":["openid","offline_access"],"flow":"device","redirect_port":8765}`))
	if err != nil {
		t.Fatal(err)
	}

	if cfg.flow() != FlowDevice || cfg.RedirectPort != 8765 || cfg.scope() != "openid offline_access" {
		t.Fatalf("cfg = %+v", cfg)
	}

	bad := map[string]string{
		"unknown field":      `{"issuer":"https://idp.example","client_id":"p","isuer":"x"}`,
		"no client_id":       `{"issuer":"https://idp.example"}`,
		"http off loopback":  `{"issuer":"http://idp.example","client_id":"p"}`,
		"bad flow":           `{"issuer":"https://idp.example","client_id":"p","flow":"implicit"}`,
		"port out of range":  `{"issuer":"https://idp.example","client_id":"p","redirect_port":70000}`,
		"issuer with query":  `{"issuer":"https://idp.example?x=1","client_id":"p"}`,
		"scope with a space": `{"issuer":"https://idp.example","client_id":"p","scopes":["openid email"]}`,
	}
	for name, raw := range bad {
		if _, err := ParseConfig([]byte(raw)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	if _, err := ParseConfig([]byte(`{"issuer":"http://127.0.0.1:8090","client_id":"p"}`)); err != nil {
		t.Fatalf("loopback http dev provider refused: %v", err)
	}
}

func TestScopeAlwaysStartsWithOpenID(t *testing.T) {
	if got := (Config{Scopes: []string{"email", "openid"}}).scope(); got != "openid email" {
		t.Fatalf("scope = %q", got)
	}
}

func TestDiscoveryIssuerMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"issuer": "https://evil.example", "token_endpoint": "https://evil.example/token"})
	}))
	defer srv.Close()

	_, err := Discover(context.Background(), srv.Client(), srv.URL)
	if !errors.Is(err, ErrIssuerMismatch) {
		t.Fatalf("err = %v, want ErrIssuerMismatch", err)
	}
}

func TestDiscoveryRefusesPlainHTTPEndpointOffLoopback(t *testing.T) {
	var issuer string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"issuer": issuer, "token_endpoint": "http://idp.example/token"})
	}))
	defer srv.Close()
	issuer = srv.URL

	_, err := Discover(context.Background(), srv.Client(), srv.URL)
	if err == nil || !strings.Contains(err.Error(), "must be https") {
		t.Fatalf("err = %v", err)
	}
}

func TestClaimsChecks(t *testing.T) {
	f := newFakeIdP(t)
	want := expectation{issuer: f.issuer(), clientID: f.clientID, nonce: "n1", now: f.clock()}
	cases := map[string]struct {
		over map[string]any
		ok   bool
	}{
		"good":            {map[string]any{"nonce": "n1"}, true},
		"aud array":       {map[string]any{"nonce": "n1", "aud": []string{"statefs", f.clientID}}, true},
		"wrong iss":       {map[string]any{"nonce": "n1", "iss": "https://other.example"}, false},
		"wrong aud":       {map[string]any{"nonce": "n1", "aud": "console"}, false},
		"azp not us":      {map[string]any{"nonce": "n1", "aud": []string{"statefs", f.clientID}, "azp": "console"}, false},
		"expired":         {map[string]any{"nonce": "n1", "exp": f.clock().Add(-1).Unix() - 1}, false},
		"no sub":          {map[string]any{"nonce": "n1", "sub": nil}, false},
		"nonce missing":   {map[string]any{}, false},
		"nonce different": {map[string]any{"nonce": "n2"}, false},
	}
	for name, tc := range cases {
		_, err := checkClaims(f.idToken(tc.over), want)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", name, err)
		}
	}

	if _, err := checkClaims("not-a-jwt", want); err == nil {
		t.Error("a non-JWT passed")
	}
}

// Names under .localhost are loopback (RFC 6761): the kind demo's provider
// is http://idp.statefs.localhost:<port>. A look-alike is not.
func TestPlainHTTPOnLocalhostNames(t *testing.T) {
	for host, ok := range map[string]bool{
		"localhost": true, "idp.statefs.localhost": true, "IDP.Statefs.Localhost.": true, "127.0.0.1": true, "[::1]": true,
		"localhost.example.com": false, "notlocalhost": false, "idp.example.com": false,
	} {
		err := Config{Issuer: "http://" + host + ":8494", ClientID: "parley"}.Validate()
		if (err == nil) != ok {
			t.Errorf("http://%s: err = %v, want accepted=%v", host, err, ok)
		}
	}
}

// A plain-http .localhost issuer is only used on a client that dials those
// names at loopback: the default client does (and really does: the test
// provider is reached at 127.0.0.1 under a name no resolver knows), a
// caller's client must say so with WithLoopbackPinned.
func TestPlainHTTPLocalhostNeedsAPinnedClient(t *testing.T) {
	var mu sync.Mutex
	var issuer, token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"issuer": issuer, "token_endpoint": token})
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	mu.Lock()
	issuer = "http://idp.parley-test.localhost:" + port
	token = issuer + "/token"
	mu.Unlock()
	cfg := Config{Issuer: issuer, ClientID: "parley"}
	dir := t.TempDir()

	if _, err := New(cfg, dir, WithHTTPClient(srv.Client())); !errors.Is(err, ErrUnpinnedLocalhost) {
		t.Fatalf("unpinned client: %v", err)
	}

	if _, err := New(cfg, dir, WithHTTPClient(srv.Client()), WithLoopbackPinned()); err != nil {
		t.Fatalf("pinned client: %v", err)
	}

	c, err := New(cfg, dir)
	if err != nil {
		t.Fatalf("default client: %v", err)
	}

	if _, err := c.discover(context.Background()); err != nil {
		t.Fatalf("the default client did not reach the .localhost provider at loopback: %v", err)
	}

	// An unpinned client on a loopback-address issuer is refused a
	// discovery document that moves it to a .localhost name.
	mu.Lock()
	issuer, token = srv.URL, "http://idp.parley-test.localhost:"+port+"/token"
	mu.Unlock()
	c, err = New(Config{Issuer: srv.URL, ClientID: "parley"}, dir, WithHTTPClient(srv.Client()))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := c.discover(context.Background()); !errors.Is(err, ErrUnpinnedLocalhost) {
		t.Fatalf("a .localhost endpoint on an unpinned client: %v", err)
	}
}

// An https issuer's document may not move codes and tokens to plain http.
func TestHTTPSIssuerNamesOnlyHTTPSEndpoints(t *testing.T) {
	p := Provider{Issuer: "https://idp.example", TokenEndpoint: "http://idp.parley-test.localhost:1/token"}
	if err := p.check("https://idp.example"); err == nil || !strings.Contains(err.Error(), "plain http") {
		t.Fatalf("https issuer, http endpoint: %v", err)
	}

	p.TokenEndpoint = "https://idp.example/token"
	if err := p.check("https://idp.example"); err != nil {
		t.Fatal(err)
	}
}
