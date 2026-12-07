package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// countingSource is an IDTokenSource that answers a new token per call.
type countingSource struct {
	n   atomic.Int64
	err error
	key string
}

func (s *countingSource) IDToken(context.Context) (string, error) {
	if s.err != nil {
		return "", s.err
	}

	return "src-token-" + string(rune('0'+s.n.Add(1))), nil
}

type keyedSource struct{ countingSource }

func (s *keyedSource) CacheKey() string { return s.key }

// An in-process source is asked on every exchange, its answer passes the
// same checks as a command's, and its error never carries a token.
func TestAnIDTokenSourceIsAskedOnEveryExchange(t *testing.T) {
	f := &fakeExchange{}
	srv := f.server(t)
	src := &countingSource{}
	c := &Client{Directory: srv.URL, HTTP: srv.Client(), Credentials: Credentials{IDTokenSource: src, IDTokenCommand: "exit 1"}}
	if !c.Credentials.Configured() {
		t.Fatal("a source alone is not a credential")
	}

	for i := range 2 {
		c.dropBearer()
		if _, err := c.bearer(context.Background()); err != nil {
			t.Fatal(err)
		}

		if got := f.last()["id_token"]; got != "src-token-"+string(rune('1'+i)) {
			t.Fatalf("exchange %d presented %q", i, got)
		}
	}

	src.err = errors.New("sign in again")
	c.dropBearer()
	if _, err := c.bearer(context.Background()); err == nil || !strings.Contains(err.Error(), "id token source: sign in again") {
		t.Fatalf("source error: %v", err)
	}
}

// Two sources never share a ticket cache scope; a source's CacheKey makes
// the scope stable across processes.
func TestIDTokenSourceCacheScope(t *testing.T) {
	a, b := &countingSource{}, &countingSource{}
	ca := &Client{Credentials: Credentials{IDTokenSource: a}}
	cb := &Client{Credentials: Credentials{IDTokenSource: b}}
	if ca.credentialScope() == cb.credentialScope() {
		t.Fatal("two unkeyed sources share a cache scope")
	}

	k1, k2 := &keyedSource{}, &keyedSource{}
	k1.key, k2.key = "oidc/one", "oidc/one"
	if (&Client{Credentials: Credentials{IDTokenSource: k1}}).credentialScope() != (&Client{Credentials: Credentials{IDTokenSource: k2}}).credentialScope() {
		t.Fatal("one CacheKey, two scopes")
	}

	k2.key = "oidc/two"
	if (&Client{Credentials: Credentials{IDTokenSource: k1}}).credentialScope() == (&Client{Credentials: Credentials{IDTokenSource: k2}}).credentialScope() {
		t.Fatal("two CacheKeys, one scope")
	}
}

func TestProviders(t *testing.T) {
	body := `{"providers":[{"issuer":"https://idp.example/","client_id":"cli","label":"Sign in","scope":"openid offline_access"}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/providers" || r.Header.Get("Authorization") != "" {
			http.NotFound(w, r)
			return
		}

		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	list, err := New(srv.URL, "", srv.Client()).Providers(context.Background())
	if err != nil || len(list) != 1 {
		t.Fatalf("%v %v", list, err)
	}

	p, err := PickProvider(list, "https://idp.example")
	if err != nil || p.ClientID != "cli" || strings.Join(p.Scopes(), ",") != "openid,offline_access" {
		t.Fatalf("pick by issuer: %+v %v", p, err)
	}

	if _, err := PickProvider(list, "https://other.example"); err == nil {
		t.Fatal("an unlisted issuer was picked")
	}

	if _, err := PickProvider(nil, ""); !errors.Is(err, ErrNoProvider) {
		t.Fatalf("empty list: %v", err)
	}

	two := append(list, Provider{Issuer: "https://b.example", ClientID: "b"})
	if _, err := PickProvider(two, ""); err == nil || !strings.Contains(err.Error(), "several") {
		t.Fatalf("several: %v", err)
	}

	if _, err := PickProvider([]Provider{{Issuer: "https://a.example"}}, ""); err == nil {
		t.Fatal("a provider with no client_id was picked")
	}

	old := httptest.NewServer(http.NotFoundHandler())
	defer old.Close()
	if _, err := New(old.URL, "", old.Client()).Providers(context.Background()); !errors.Is(err, ErrNoProvidersRoute) {
		t.Fatalf("404: %v", err)
	}
}

// The account routes take the id_token as the bearer, and their refusals
// keep the directory's code.
func TestAccountRoutes(t *testing.T) {
	var bearer atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer.Store(r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/api/v1/account":
			_, _ = w.Write([]byte(`{"exists":true,"username":"alice","tenants":[{"slug":"b"},{"slug":"a","is_admin":true}],"mapped_tenants":["a","c"]}`))
		case "/api/v1/account/tenants":
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"slug taken","code":"slug_taken"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := New(srv.URL, "", srv.Client())
	if _, err := c.ReadAccount(context.Background()); err == nil {
		t.Fatal("an account call with no id_token credential")
	}

	c.Credentials = Credentials{IDToken: "idp-token"}
	a, err := c.EnsureAccount(context.Background())
	if err != nil || bearer.Load() != "Bearer idp-token" {
		t.Fatalf("%v, bearer %v", err, bearer.Load())
	}

	if got := strings.Join(Slugs(a.Orgs()), ","); got != "a,b,c" || !a.Orgs()[2].Mapped {
		t.Fatalf("orgs %s", got)
	}

	if _, err := c.CreateOrg(context.Background(), "A", "a"); DirectoryCode(err) != "slug_taken" {
		t.Fatalf("refusal: %v", err)
	}

	if _, err := c.RedeemInvitation(context.Background(), "x"); !errors.Is(err, ErrNoAccounts) {
		t.Fatalf("no route: %v", err)
	}
}

func TestPickOrgChooseTenantsAndInvitations(t *testing.T) {
	for _, tc := range []struct {
		slugs          []string
		asked, current string
		want           string
		pick           Pick
		err            bool
	}{
		{nil, "", "", "", PickNone, false},
		{[]string{"a"}, "", "", "a", PickOne, false},
		{[]string{"a", "b"}, "", "", "", PickAsk, false},
		{[]string{"a", "b"}, "", "b", "b", PickOne, false},
		{[]string{"a", "b"}, "a", "b", "a", PickOne, false},
		{[]string{"a", "b"}, "z", "", "", PickNone, true},
	} {
		got, pick, err := PickOrg(tc.slugs, tc.asked, tc.current)
		if got != tc.want || pick != tc.pick || (err != nil) != tc.err {
			t.Errorf("PickOrg(%v, %q, %q) = %q %v %v", tc.slugs, tc.asked, tc.current, got, pick, err)
		}
	}

	err := errors.New(`token exchange: HTTP 400: {"error":"choose a tenant","memberships":["acme","other"]}`)
	if got := strings.Join(ChooseTenants(err), ","); got != "acme,other" {
		t.Fatalf("ChooseTenants: %q", got)
	}

	if ChooseTenants(errors.New("token exchange: HTTP 401: {}")) != nil {
		t.Fatal("ChooseTenants of another error")
	}

	for in, want := range map[string]string{"inv_abc": "inv_abc", "https://home.example/join#inv_abc": "inv_abc"} {
		if got, err := ParseInvitation(in); err != nil || got != want {
			t.Errorf("ParseInvitation(%q) = %q %v", in, got, err)
		}
	}

	for _, bad := range []string{"", "https://home.example/join", "a b"} {
		if _, err := ParseInvitation(bad); err == nil {
			t.Errorf("ParseInvitation(%q) passed", bad)
		}
	}
}
