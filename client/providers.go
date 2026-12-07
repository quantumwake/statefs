// providers.go is GET /auth/providers: the sign-in providers a directory
// advertises, so a tool that knows only the directory's URL can sign a
// person in (statefs login --directory, parley profile create --auth oidc).
//
// Each provider is an OpenID Connect issuer and its PUBLIC client: the
// issuer URL, the client_id a command-line tool signs in as, a label and
// the scope to ask for. Nothing in it is a secret, and reading it adds no
// trust: the directory still checks issuer and audience on every
// exchange. The directory reads the list from its trust file, so it is
// the operator's configuration, never a value built into a tool.
//
//	200 {"providers": [{"issuer": "https://idp.example",
//	                    "client_id": "cli",
//	                    "label": "Sign in",
//	                    "scope": "openid profile email offline_access"}]}
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Provider is one entry of GET /auth/providers.
type Provider struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	Label    string `json:"label"`
	Scope    string `json:"scope"`
}

// ErrNoProvidersRoute is a directory older than GET /auth/providers: it
// answered 404. The caller names the issuer and client id itself.
var ErrNoProvidersRoute = errors.New("the directory does not list sign-in providers (an older statefs)")

// providersBodyCap bounds the providers answer.
const providersBodyCap = 64 << 10

// Providers reads the directory's GET /auth/providers. The route is open:
// no credential is sent.
func (c *Client) Providers(ctx context.Context) ([]Provider, error) {
	if c.Directory == "" {
		return nil, errors.New("client: no directory URL configured")
	}

	u := c.Directory + "/auth/providers"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("sign-in providers: %w", err)
	}

	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNoProvidersRoute
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sign-in providers: %s answered %s", u, resp.Status)
	}

	var body struct {
		Providers []Provider `json:"providers"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, providersBodyCap)).Decode(&body); err != nil {
		return nil, fmt.Errorf("sign-in providers: %s: %w", u, err)
	}

	return body.Providers, nil
}

// ErrNoProvider is a directory that lists no sign-in provider. Its
// operator has not given any issuer a public client (the trust file's
// "public" block).
var ErrNoProvider = errors.New("the directory lists no sign-in provider")

// PickProvider chooses from list: the one whose issuer is issuer when it
// is given, else the only one. Several with none named is an error that
// lists them. The chosen provider must carry an issuer and a client id.
func PickProvider(list []Provider, issuer string) (Provider, error) {
	if len(list) == 0 {
		return Provider{}, ErrNoProvider
	}

	p, err := pick(list, issuer)
	if err != nil {
		return Provider{}, err
	}

	if p.Issuer == "" || p.ClientID == "" {
		return Provider{}, errors.New("the directory listed a sign-in provider with no issuer or client_id")
	}

	return p, nil
}

func pick(list []Provider, issuer string) (Provider, error) {
	if issuer != "" {
		for _, p := range list {
			if SameIssuer(p.Issuer, issuer) {
				return p, nil
			}
		}

		return Provider{}, fmt.Errorf("the directory does not list issuer %s (it lists %s)", issuer, issuersOf(list))
	}

	if len(list) > 1 {
		return Provider{}, fmt.Errorf("the directory lists several sign-in providers (%s): choose one by its issuer", issuersOf(list))
	}

	return list[0], nil
}

// SameIssuer compares two issuer URLs, ignoring a trailing slash, as
// OpenID discovery does.
func SameIssuer(a, b string) bool { return strings.TrimRight(a, "/") == strings.TrimRight(b, "/") }

func issuersOf(list []Provider) string {
	out := make([]string, 0, len(list))
	for _, p := range list {
		out = append(out, p.Issuer)
	}

	return strings.Join(out, ", ")
}

// Scopes splits a provider's space-separated scope into its words.
func (p Provider) Scopes() []string { return strings.Fields(p.Scope) }
