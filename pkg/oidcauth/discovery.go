package oidcauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

// Provider is what discovery says about the issuer: the endpoints this
// package calls.
type Provider struct {
	Issuer                      string   `json:"issuer"`
	AuthorizationEndpoint       string   `json:"authorization_endpoint"`
	TokenEndpoint               string   `json:"token_endpoint"`
	DeviceAuthorizationEndpoint string   `json:"device_authorization_endpoint,omitempty"`
	RevocationEndpoint          string   `json:"revocation_endpoint,omitempty"`
	JWKSURI                     string   `json:"jwks_uri"`
	CodeChallengeMethods        []string `json:"code_challenge_methods_supported,omitempty"`
}

// ErrIssuerMismatch is a discovery document (or an id_token) that names an
// issuer other than the configured one: a misconfigured context, or a
// document served by somebody else.
var ErrIssuerMismatch = errors.New("oidcauth: issuer mismatch")

// maxResponseBytes caps every identity provider response read here.
const maxResponseBytes = 1 << 20

// Discover reads issuer/.well-known/openid-configuration and checks that
// the document names the same issuer (OpenID Connect Discovery §4.3) and
// that its endpoints are https, or loopback http for a dev provider.
func Discover(ctx context.Context, hc *http.Client, issuer string) (*Provider, error) {
	if err := checkEndpointURL("issuer", issuer); err != nil {
		return nil, err
	}

	wellKnown := strings.TrimRight(issuer, "/") + "/.well-known/openid-configuration"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, wellKnown, nil)
	if err != nil {
		return nil, fmt.Errorf("oidcauth: discovery: %v", err)
	}

	req.Header.Set("Accept", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidcauth: discovery: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("oidcauth: discovery: %s answered %s", wellKnown, resp.Status)
	}

	var p Provider
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&p); err != nil {
		return nil, fmt.Errorf("oidcauth: discovery: %v", err)
	}

	if strings.TrimRight(p.Issuer, "/") != strings.TrimRight(issuer, "/") {
		return nil, fmt.Errorf("%w: configured %q, discovery says %q", ErrIssuerMismatch, issuer, p.Issuer)
	}

	return &p, p.check(issuer)
}

// endpoints are the document's endpoints that are set, by name.
func (p *Provider) endpoints() map[string]string {
	out := map[string]string{}
	for name, u := range map[string]string{
		"authorization_endpoint":        p.AuthorizationEndpoint,
		"token_endpoint":                p.TokenEndpoint,
		"device_authorization_endpoint": p.DeviceAuthorizationEndpoint,
		"revocation_endpoint":           p.RevocationEndpoint,
	} {
		if u != "" {
			out[name] = u
		}
	}

	return out
}

// check refuses a document missing the endpoints every flow needs, one
// that sends this client to a plain-http endpoint off loopback, or an
// https issuer's document naming any plain-http endpoint: a provider
// reached over TLS must not move its codes and tokens into clear text.
func (p *Provider) check(issuer string) error {
	if p.TokenEndpoint == "" {
		return errors.New("oidcauth: discovery: no token_endpoint")
	}

	secure := strings.HasPrefix(strings.ToLower(issuer), "https://")
	for name, u := range p.endpoints() {
		if err := checkEndpointURL("discovery "+name, u); err != nil {
			return err
		}

		if secure && !strings.HasPrefix(strings.ToLower(u), "https://") {
			return fmt.Errorf("oidcauth: discovery %s %q is plain http, but the issuer is https", name, u)
		}
	}

	return nil
}

// supportsS256 answers whether the provider accepts PKCE S256. A provider
// that does not list its methods is given the benefit of the doubt; the
// authorize step fails plainly if it is wrong.
func (p *Provider) supportsS256() bool {
	return len(p.CodeChallengeMethods) == 0 || slices.Contains(p.CodeChallengeMethods, "S256")
}
