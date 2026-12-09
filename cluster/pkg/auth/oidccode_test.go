package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// codeIssuer is a minimal valid issuer for the code-exchange checks.
func codeIssuer(issuer string) OIDCIssuer {
	return OIDCIssuer{Issuer: issuer, Audience: "statefs", AllowInsecureHTTP: true, Seat: &OIDCRule{Claim: "sub"}, Signup: SignupOpen}
}

// The trust file's code-exchange fields fail closed.
func TestOIDCCodeExchangeConfig(t *testing.T) {
	for _, c := range []struct {
		name  string
		tweak func(*OIDCIssuer)
		ok    bool
	}{
		{"neither set", func(*OIDCIssuer) {}, true},
		{"https token_endpoint", func(c *OIDCIssuer) { c.TokenEndpoint = "https://idp.example.test/oauth2/token" }, true},
		{"relative token_endpoint", func(c *OIDCIssuer) { c.TokenEndpoint = "/oauth2/token" }, false},
		{"http token_endpoint without allow_insecure_http", func(c *OIDCIssuer) {
			c.Issuer, c.AllowInsecureHTTP, c.TokenEndpoint = "https://idp.example.test", false, "http://idp.example.test/token"
		}, false},
		{"redirect_uris", func(c *OIDCIssuer) { c.RedirectURIs = []string{"https://home.example.test/sso/callback"} }, true},
		{"empty redirect_uris", func(c *OIDCIssuer) { c.RedirectURIs = []string{} }, false},
		{"redirect with fragment", func(c *OIDCIssuer) { c.RedirectURIs = []string{"https://home.example.test/cb#x"} }, false},
		{"redirect not http", func(c *OIDCIssuer) { c.RedirectURIs = []string{"javascript:alert(1)"} }, false},
		{"redirect twice", func(c *OIDCIssuer) {
			c.RedirectURIs = []string{"https://home.example.test/cb", "https://home.example.test/cb"}
		}, false},
	} {
		cfg := codeIssuer("http://idp.example.test")
		c.tweak(&cfg)
		_, err := NewOIDC([]OIDCIssuer{cfg})
		if (err == nil) != c.ok {
			t.Fatalf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

// The token endpoint is discovered once and cached; a discovery document
// naming another issuer is never used.
func TestOIDCCodeDiscoversTheTokenEndpointOnce(t *testing.T) {
	var discoveries, redemptions atomic.Int32
	var srv *httptest.Server
	issuerInDoc := ""
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			discoveries.Add(1)
			name := issuerInDoc
			if name == "" {
				name = srv.URL
			}

			_, _ = w.Write([]byte(`{"issuer":"` + name + `","jwks_uri":"` + srv.URL + `/jwks","token_endpoint":"` + srv.URL + `/oauth2/token"}`))
		case "/oauth2/token":
			redemptions.Add(1)
			_, _ = w.Write([]byte(`{"id_token":"a.b.c","access_token":"x"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	o, err := NewOIDC([]OIDCIssuer{codeIssuer(srv.URL)})
	if err != nil {
		t.Fatal(err)
	}

	req := CodeRedemption{Issuer: srv.URL, ClientID: "statefs", Code: "c", CodeVerifier: strings.Repeat("v", 43), RedirectURI: "https://home.example.test/sso/callback"}
	for range 3 {
		tok, err := o.RedeemCode(context.Background(), req)
		if err != nil || tok != "a.b.c" {
			t.Fatalf("redeem: %q %v", tok, err)
		}
	}

	if discoveries.Load() != 1 || redemptions.Load() != 3 {
		t.Fatalf("discoveries %d, redemptions %d", discoveries.Load(), redemptions.Load())
	}

	// A discovery document that names another issuer is refused.
	issuerInDoc = "https://impostor.example.test"
	o2, _ := NewOIDC([]OIDCIssuer{codeIssuer(srv.URL)})
	if _, err := o2.RedeemCode(context.Background(), req); !errors.Is(err, ErrProviderUnavailable) {
		t.Fatalf("impostor discovery: %v", err)
	}
}

// Only a plain OAuth error code passes through.
func TestOIDCCodePlainOAuthCode(t *testing.T) {
	for in, want := range map[string]string{
		"invalid_grant": "invalid_grant", "": "", "Invalid Grant": "", "<b>x</b>": "",
		strings.Repeat("a", 65): "", "invalid_client": "invalid_client",
	} {
		if got := plainOAuthCode(in); got != want {
			t.Fatalf("plainOAuthCode(%q) = %q, want %q", in, got, want)
		}
	}
}
