package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeExchange is a directory that answers /auth/token and records each
// body it was sent.
type fakeExchange struct {
	mu     sync.Mutex
	bodies []map[string]string
}

func (f *fakeExchange) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/token" {
			http.NotFound(w, r)
			return
		}

		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "bad body", http.StatusBadRequest)
			return
		}

		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "acting-" + body["id_token"], "expires_in": 60})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeExchange) last() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[len(f.bodies)-1]
}

func TestAStaticIDTokenIsPresentedAtTheExchange(t *testing.T) {
	f := &fakeExchange{}
	srv := f.server(t)
	c := &Client{Directory: srv.URL, HTTP: srv.Client(), Credentials: Credentials{IDToken: "  idp-token-1\n", Tenant: "demo"}}

	got, err := c.bearer(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if got != "acting-idp-token-1" {
		t.Fatalf("bearer = %q, want the acting token for idp-token-1", got)
	}

	body := f.last()
	if body["id_token"] != "idp-token-1" || body["tenant"] != "demo" {
		t.Fatalf("exchange body = %v, want id_token idp-token-1 and tenant demo", body)
	}
}

// The command runs on every exchange, so a refresh always presents a
// current token: the directory caps the acting token at the identity
// provider token's own expiry.
func TestTheIDTokenCommandRunsOnEveryExchange(t *testing.T) {
	f := &fakeExchange{}
	srv := f.server(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("first\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c := &Client{Directory: srv.URL, HTTP: srv.Client(), Credentials: Credentials{IDTokenCommand: "cat " + tokenFile}}
	if _, err := c.bearer(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := f.last()["id_token"]; got != "first" {
		t.Fatalf("first exchange sent %q, want first", got)
	}

	if err := os.WriteFile(tokenFile, []byte("second\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	c.dropBearer() // what a 401 mid-TTL does; expiry takes the same path
	if _, err := c.bearer(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := f.last()["id_token"]; got != "second" {
		t.Fatalf("second exchange sent %q, want the command's new output", got)
	}
}

func TestAnIDTokenOutranksTheOtherCredentials(t *testing.T) {
	f := &fakeExchange{}
	srv := f.server(t)
	c := &Client{Directory: srv.URL, HTTP: srv.Client(), Credentials: Credentials{IDToken: "idp", APIKey: "sk_key", Username: "u", Password: "p"}}
	if _, err := c.bearer(context.Background()); err != nil {
		t.Fatal(err)
	}

	body := f.last()
	if body["id_token"] != "idp" || body["api_key"] != "" || body["password"] != "" {
		t.Fatalf("exchange body = %v, want only the id token", body)
	}
}

func TestABadIDTokenCommandIsAnErrorThatNeverSpellsTheToken(t *testing.T) {
	cases := map[string]string{
		"fails":            "echo secret-token-xyz; echo boom >&2; exit 3",
		"prints nothing":   "true",
		"prints two":       "echo secret-token-xyz other-token",
		"prints two lines": "printf 'secret-token-xyz\\nother\\n'",
	}
	for name, cmd := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Credentials{IDTokenCommand: cmd}.idToken(context.Background())
			if err == nil {
				t.Fatal("want an error")
			}

			if strings.Contains(err.Error(), "secret-token-xyz") {
				t.Fatalf("the error spells the token: %v", err)
			}
		})
	}
}

func TestIDTokenCredentialsComeFromTheEnvironment(t *testing.T) {
	t.Setenv("STATEFS_API_KEY", "")
	t.Setenv("STATEFS_KEY_FILE", "")
	t.Setenv("STATEFS_PRIVATE_KEY", "")
	t.Setenv("STATEFS_ID_TOKEN", "")
	t.Setenv("STATEFS_ID_TOKEN_COMMAND", "statefs-localdev-idp -mint -user alice")

	c := CredentialsFromEnv()
	if !c.Configured() || c.IDTokenCommand != "statefs-localdev-idp -mint -user alice" {
		t.Fatalf("CredentialsFromEnv() = %+v, want the id token command", c)
	}
}

// Two people signing in through the same identity provider, in the same
// tenant, must never share cached tickets or routes.
func TestTwoIDTokenCredentialsDoNotShareACacheKey(t *testing.T) {
	a := &Client{Directory: "https://directory.example.com", Credentials: Credentials{IDTokenCommand: "idp -mint -user alice", Tenant: "acme"}}
	b := &Client{Directory: "https://directory.example.com", Credentials: Credentials{IDTokenCommand: "idp -mint -user bob", Tenant: "acme"}}
	if a.ticketKey("ns1", "read") == b.ticketKey("ns1", "read") || a.routeKey("ns1") == b.routeKey("ns1") {
		t.Fatal("two id token commands share a cache key")
	}

	x := &Client{Directory: "https://directory.example.com", Credentials: Credentials{IDToken: "token-for-alice-secret", Tenant: "acme"}}
	y := &Client{Directory: "https://directory.example.com", Credentials: Credentials{IDToken: "token-for-bob", Tenant: "acme"}}
	if x.ticketKey("ns1", "read") == y.ticketKey("ns1", "read") {
		t.Fatal("two static id tokens share a cache key")
	}

	if strings.Contains(x.ticketKey("ns1", "read"), "token-for-alice-secret") {
		t.Fatal("the id token is spelled in a cache key")
	}
}

// The timeout is a real bound: a command whose children keep its output
// open can't hold the client (and its token lock) for as long as they live.
func TestTheIDTokenCommandIsBoundedEvenWhenItsChildrenLinger(t *testing.T) {
	old := idTokenWaitDelay
	idTokenWaitDelay = 200 * time.Millisecond
	t.Cleanup(func() { idTokenWaitDelay = old })

	cases := map[string]string{
		"a stalled pipeline":            "sleep 5 | cat",
		"a stalled command then output": "sleep 5; echo token",
		"a background holder":           "echo token; sleep 5 &",
	}
	for name, cmd := range cases {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()

			start := time.Now()
			_, err := Credentials{IDTokenCommand: cmd}.idToken(ctx)
			if err == nil {
				t.Fatal("want an error")
			}

			if took := time.Since(start); took > 2*time.Second {
				t.Fatalf("took %s; the bound is the timeout plus WaitDelay", took)
			}
		})
	}
}

func TestOversizeIDTokenOutputIsAnErrorNotACutToken(t *testing.T) {
	_, err := Credentials{IDTokenCommand: "head -c 70000 /dev/zero | tr '\\0' a"}.idToken(context.Background())
	if err == nil || !strings.Contains(err.Error(), "more than a token") {
		t.Fatalf("err = %v, want the oversize refusal", err)
	}
}

func TestABlankStaticIDTokenIsRefusedNotSent(t *testing.T) {
	for _, tok := range []string{"   \n", "two tokens"} {
		if _, err := (Credentials{IDToken: tok}).idToken(context.Background()); err == nil {
			t.Fatalf("IDToken %q was accepted", tok)
		}
	}
}

func TestTheFailingCommandsStderrReachesTheError(t *testing.T) {
	_, err := Credentials{IDTokenCommand: "echo boom-from-stderr >&2; exit 3"}.idToken(context.Background())
	if err == nil || !strings.Contains(err.Error(), "boom-from-stderr") {
		t.Fatalf("err = %v, want stderr in it", err)
	}
}

func TestAnIDTokenFromTheEnvironmentOutranksAnAPIKey(t *testing.T) {
	t.Setenv("STATEFS_ID_TOKEN", "idp-from-env")
	t.Setenv("STATEFS_API_KEY", "sk_from_env")
	t.Setenv("STATEFS_ID_TOKEN_COMMAND", "")

	f := &fakeExchange{}
	srv := f.server(t)
	c := &Client{Directory: srv.URL, HTTP: srv.Client(), Credentials: CredentialsFromEnv()}
	if _, err := c.bearer(context.Background()); err != nil {
		t.Fatal(err)
	}

	if body := f.last(); body["id_token"] != "idp-from-env" || body["api_key"] != "" {
		t.Fatalf("exchange body = %v, want the id token only", body)
	}
}

// A directory without /auth/token makes an api-key client send its key as
// the bearer. With an identity provider token configured that would act as
// the key's owner instead of the person, so it must not happen.
func TestTheAPIKeyFallbackNeverReplacesAnIDToken(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	c := &Client{Directory: srv.URL, HTTP: srv.Client(), Credentials: Credentials{IDToken: "idp", APIKey: "sk_key"}}

	got, err := c.bearer(context.Background())
	if err == nil {
		t.Fatalf("bearer = %q, want the exchange's 404 as an error", got)
	}

	if got == "sk_key" || c.acting.token != "" {
		t.Fatal("fell back to the api key")
	}
}
