// oidcproviders.go is the public half of the trust file: the issuers a
// directory lists at GET /auth/providers, so a client (parley, the
// console) can sign in knowing only the directory's URL.
//
// An issuer is listed only when its trust-file entry carries a "public"
// block:
//
//	{"issuer": "https://idp.example", "audiences": ["cli-client"],
//	 "public": {"client_id": "cli-client", "label": "Sign in",
//	            "scope": "openid profile email offline_access"}}
//
// client_id must be one of the issuer's registered audiences: the
// directory advertises only a client whose tokens it accepts. Nothing in
// the block is a secret (a public PKCE client has none), and listing
// adds no trust: the exchange still checks issuer, audience and, for the
// code exchange, the redirect URI, whatever a client was told. An issuer
// without the block (an organization's own SSO, a machine issuer) stays
// unlisted and keeps working for clients that are configured with it.
package auth

import (
	"errors"
	"fmt"
	"strings"
)

// OIDCPublicClient is an issuer's "public" block (see the file doc).
type OIDCPublicClient struct {
	ClientID string `json:"client_id"`       // a registered audience; the public (secretless) client
	Label    string `json:"label,omitempty"` // the sign-in button's words; default "Sign in"
	Scope    string `json:"scope,omitempty"` // default "openid profile email"; must include openid
}

// PublicProvider is one entry of GET /auth/providers.
type PublicProvider struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	Label    string `json:"label"`
	Scope    string `json:"scope"`
}

// Defaults for an unset label or scope, and the label's bound.
const (
	DefaultPublicLabel = "Sign in"
	DefaultPublicScope = "openid profile email"
	maxPublicLabel     = 64
)

// checkPublicClient validates the public block against the issuer's
// registered audiences.
func checkPublicClient(p *OIDCPublicClient, audiences map[string]bool) error {
	if p == nil {
		return nil
	}

	if p.ClientID == "" {
		return errors.New("public: client_id is required")
	}

	if !audiences[p.ClientID] {
		return fmt.Errorf("public: client_id %q is not a registered audience", p.ClientID)
	}

	if len(p.Label) > maxPublicLabel {
		return fmt.Errorf("public: label is longer than %d bytes", maxPublicLabel)
	}

	if p.Scope != "" && !hasScope(p.Scope, "openid") {
		return errors.New("public: scope must include openid")
	}

	return nil
}

// hasScope: want is one of the space-separated scope values.
func hasScope(scope, want string) bool {
	for _, s := range strings.Fields(scope) {
		if s == want {
			return true
		}
	}

	return false
}

// PublicProviders answers the issuers carrying a public block, sorted by
// issuer, defaults filled in. Never nil, so the route answers [] rather
// than null.
func (o *OIDC) PublicProviders() []PublicProvider {
	out := []PublicProvider{}
	if o == nil {
		return out
	}

	for _, cfg := range o.Issuers() {
		if cfg.Public == nil {
			continue
		}

		p := PublicProvider{Issuer: cfg.Issuer, ClientID: cfg.Public.ClientID, Label: cfg.Public.Label, Scope: cfg.Public.Scope}
		if p.Label == "" {
			p.Label = DefaultPublicLabel
		}

		if p.Scope == "" {
			p.Scope = DefaultPublicScope
		}

		out = append(out, p)
	}

	return out
}
