package auth

import (
	"reflect"
	"strings"
	"testing"
)

// The public block fails closed: a client the directory would not accept
// tokens for is never advertised.
func TestOIDCPublicClientConfig(t *testing.T) {
	base := func(p *OIDCPublicClient) OIDCIssuer {
		c := codeIssuer("https://i.example")
		c.Audience, c.Audiences = "", []string{"console", "cli"}
		c.Public = p
		return c
	}

	refused := map[string]struct {
		p      *OIDCPublicClient
		reason string
	}{
		"no client_id":           {&OIDCPublicClient{}, "client_id is required"},
		"unregistered client_id": {&OIDCPublicClient{ClientID: "other"}, "not a registered audience"},
		"scope without openid":   {&OIDCPublicClient{ClientID: "cli", Scope: "profile email"}, "must include openid"},
		"openid only as a prefix": {&OIDCPublicClient{ClientID: "cli", Scope: "openidx profile"},
			"must include openid"},
		"label too long": {&OIDCPublicClient{ClientID: "cli", Label: strings.Repeat("x", 65)}, "label is longer"},
	}
	for name, c := range refused {
		t.Run("refuse/"+name, func(t *testing.T) {
			if _, err := NewOIDC([]OIDCIssuer{base(c.p)}); err == nil || !strings.Contains(err.Error(), c.reason) {
				t.Fatalf("err = %v, want %q", err, c.reason)
			}
		})
	}

	for name, p := range map[string]*OIDCPublicClient{
		"no public block":     nil,
		"client_id only":      {ClientID: "cli"},
		"the second audience": {ClientID: "console", Label: "Sign in with SSO", Scope: "openid offline_access"},
		"a 64-byte label":     {ClientID: "cli", Label: strings.Repeat("x", 64)},
	} {
		t.Run("accept/"+name, func(t *testing.T) {
			if _, err := NewOIDC([]OIDCIssuer{base(p)}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// PublicProviders lists only issuers with a public block, sorted, with
// defaults filled in; a nil verifier and an unlisted file answer [].
func TestOIDCPublicProviders(t *testing.T) {
	var none *OIDC
	if got := none.PublicProviders(); got == nil || len(got) != 0 {
		t.Fatalf("nil verifier: %#v, want an empty non-nil list", got)
	}

	listedB := codeIssuer("https://b.example")
	listedB.Public = &OIDCPublicClient{ClientID: "statefs", Label: "Continue", Scope: "openid profile email offline_access"}
	listedA := codeIssuer("https://a.example")
	listedA.Public = &OIDCPublicClient{ClientID: "statefs"}
	hidden := codeIssuer("https://c.example")

	o, err := NewOIDC([]OIDCIssuer{listedB, hidden, listedA})
	if err != nil {
		t.Fatal(err)
	}

	want := []PublicProvider{
		{Issuer: "https://a.example", ClientID: "statefs", Label: DefaultPublicLabel, Scope: DefaultPublicScope},
		{Issuer: "https://b.example", ClientID: "statefs", Label: "Continue", Scope: "openid profile email offline_access"},
	}
	if got := o.PublicProviders(); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v", got, want)
	}

	o, err = NewOIDC([]OIDCIssuer{hidden})
	if err != nil {
		t.Fatal(err)
	}

	if got := o.PublicProviders(); got == nil || len(got) != 0 {
		t.Fatalf("no public block: %#v, want an empty non-nil list", got)
	}
}
