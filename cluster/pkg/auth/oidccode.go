// oidccode.go is the directory's half of the OpenID Connect
// authorization-code flow (POST /auth/oidc/code, api/oidccode.go): a
// browser console signs a person in at the provider with PKCE as a
// public client, and hands the code and its verifier to the DIRECTORY,
// which redeems them at the provider's token endpoint server to server.
// The browser never calls the token endpoint, so the flow does not depend
// on the provider answering CORS there (some hosted providers do not), and the
// provider's access and refresh tokens never reach the browser.
//
// What RedeemCode checks before it calls the provider:
//
//   - the issuer is one the trust file names (exact match);
//   - client_id is one of that issuer's registered audiences (audience or
//     audiences): the id_token the provider answers is issued to the
//     client_id, so any other client's code could not exchange anyway;
//   - redirect_uri is one of the issuer's redirect_uris when the trust
//     file lists any (exact match). With none listed any redirect_uri is
//     passed on and the PROVIDER enforces its own registered list, which
//     every provider does for a public client;
//   - code and code_verifier are present and of sane length.
//
// The token endpoint is the trust file's token_endpoint when set, else
// the token_endpoint of the issuer's discovery document (the same
// document, fetched the same way, that names the JWKS), cached for the
// process once read. It is never guessed from the issuer's path.
//
// The redemption is a form POST (grant_type=authorization_code, code,
// code_verifier, redirect_uri, client_id) with the verifier's own client:
// the fetch timeout (5 s), no redirects followed, TLS verified, and a
// 1 MiB cap on the answer. No client secret is sent: the console is a
// public PKCE client. clientAuthentication is the one place a confidential
// client's secret would be added later.
//
// How the provider's answer maps:
//
//   - 200 with an id_token: the id_token (the caller verifies it exactly
//     as it verifies a presented one). access_token and refresh_token are
//     read past and dropped here; they are never returned or logged.
//   - 4xx: ErrCodeRejected carrying the provider's OAuth "error" code
//     (invalid_grant, say) when it is a plain token, never its body.
//   - 5xx, a network failure, an unreadable answer, or a 200 without an
//     id_token: ErrProviderUnavailable.
package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Code-exchange refusals, before or from the provider.
var (
	// ErrIssuerNotTrusted: the trust file names no such issuer.
	ErrIssuerNotTrusted = errors.New("auth: oidc issuer not trusted")
	// ErrClientNotRegistered: client_id is not one of the issuer's audiences.
	ErrClientNotRegistered = errors.New("auth: oidc client_id is not a registered audience")
	// ErrRedirectNotAllowed: redirect_uri is not one of the issuer's redirect_uris.
	ErrRedirectNotAllowed = errors.New("auth: oidc redirect_uri not allowed")
	// ErrCodeRequestInvalid: a field is missing or malformed.
	ErrCodeRequestInvalid = errors.New("auth: oidc code request invalid")
	// ErrProviderUnavailable: the token endpoint could not be found or
	// reached, failed (5xx), or answered something unusable.
	ErrProviderUnavailable = errors.New("auth: oidc provider unavailable")
)

// ErrCodeRejected is the provider refusing the code (a 4xx): Code is its
// OAuth error code ("invalid_grant") when it sent a plain one, else "".
type ErrCodeRejected struct{ Code string }

func (e ErrCodeRejected) Error() string { return "auth: oidc provider rejected the code: " + e.Code }

// CodeRedemption is one authorization code to redeem.
type CodeRedemption struct {
	Issuer       string
	ClientID     string
	Code         string
	CodeVerifier string
	RedirectURI  string
}

// The sizes a redemption's fields may have: RFC 7636's verifier is 43 to
// 128 characters; a code and a client id are opaque but never large.
const (
	codeMaxLen     = 4096
	clientIDMaxLen = 256
	redirectMaxLen = 2048
	verifierMinLen = 43
	verifierMaxLen = 128
)

// oauthErrorCodeRe is what an OAuth error code passed through to the
// caller may look like (RFC 6749 §5.2 codes are lower case with '_').
var oauthErrorCodeRe = regexp.MustCompile(`^[a-z0-9_.-]{1,64}$`)

// checkCodeExchange validates the trust file's code-exchange fields:
// token_endpoint is an https URL (http with allow_insecure_http), and
// each redirect_uri an absolute http(s) URL with no fragment, listed once.
func checkCodeExchange(cfg OIDCIssuer) error {
	if cfg.TokenEndpoint != "" {
		if err := checkOIDCURL(cfg.TokenEndpoint, cfg.AllowInsecureHTTP); err != nil {
			return fmt.Errorf("token_endpoint: %w", err)
		}
	}

	if cfg.RedirectURIs != nil && len(cfg.RedirectURIs) == 0 {
		return errors.New("redirect_uris, when set, must list at least one URI")
	}

	seen := map[string]bool{}
	for _, raw := range cfg.RedirectURIs {
		if err := checkRedirectURI(raw); err != nil {
			return fmt.Errorf("redirect_uris: %q: %w", raw, err)
		}

		if seen[raw] {
			return fmt.Errorf("redirect_uris: %q is listed twice", raw)
		}

		seen[raw] = true
	}

	return nil
}

// checkRedirectURI: absolute http(s), a host, no fragment.
func checkRedirectURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return errors.New("must be an absolute http(s) URL")
	}

	if u.Fragment != "" || strings.Contains(raw, "#") {
		return errors.New("must not carry a fragment")
	}

	return nil
}

// RedeemCode redeems an authorization code at the issuer's token endpoint
// and answers the provider's id_token, UNVERIFIED: the caller verifies it
// (VerifyAccount) exactly as it verifies a presented one. Errors are the
// Err* values above, ErrCodeRejected, or ErrProviderUnavailable wrapping
// the reason (for the log, never the caller).
func (o *OIDC) RedeemCode(ctx context.Context, c CodeRedemption) (string, error) {
	iss, ok := o.issuers[c.Issuer]
	if !ok {
		return "", ErrIssuerNotTrusted
	}

	if err := checkRedemption(c); err != nil {
		return "", err
	}

	if !iss.audiences[c.ClientID] {
		return "", ErrClientNotRegistered
	}

	if !iss.redirectAllowed(c.RedirectURI) {
		return "", ErrRedirectNotAllowed
	}

	endpoint, err := o.tokenEndpoint(ctx, iss)
	if err != nil {
		return "", fmt.Errorf("%w: token endpoint: %v", ErrProviderUnavailable, err)
	}

	return o.postCode(ctx, iss, endpoint, c)
}

// checkRedemption: every field present, none oversized.
func checkRedemption(c CodeRedemption) error {
	if c.Code == "" || len(c.Code) > codeMaxLen {
		return fmt.Errorf("%w: code", ErrCodeRequestInvalid)
	}

	if len(c.CodeVerifier) < verifierMinLen || len(c.CodeVerifier) > verifierMaxLen {
		return fmt.Errorf("%w: code_verifier must be 43 to 128 characters", ErrCodeRequestInvalid)
	}

	if c.ClientID == "" || len(c.ClientID) > clientIDMaxLen {
		return fmt.Errorf("%w: client_id", ErrCodeRequestInvalid)
	}

	if len(c.RedirectURI) > redirectMaxLen || checkRedirectURI(c.RedirectURI) != nil {
		return fmt.Errorf("%w: redirect_uri", ErrCodeRequestInvalid)
	}

	return nil
}

// redirectAllowed: no redirect_uris configured (the provider enforces its
// own), or an exact match.
func (iss *oidcIssuer) redirectAllowed(uri string) bool {
	if len(iss.cfg.RedirectURIs) == 0 {
		return true
	}

	for _, allowed := range iss.cfg.RedirectURIs {
		if allowed == uri {
			return true
		}
	}

	return false
}

// tokenEndpoint answers the configured token_endpoint, or the one the
// discovery document names (read once, then cached; a failed read is not
// cached, so the next sign-in tries again).
func (o *OIDC) tokenEndpoint(ctx context.Context, iss *oidcIssuer) (string, error) {
	if iss.cfg.TokenEndpoint != "" {
		return iss.cfg.TokenEndpoint, nil
	}

	iss.endpointMu.Lock()
	defer iss.endpointMu.Unlock()
	if iss.tokenURL != "" {
		return iss.tokenURL, nil
	}

	doc, err := o.discoveryDocument(ctx, iss)
	if err != nil {
		return "", err
	}

	if doc.TokenEndpoint == "" {
		return "", errors.New("the discovery document names no token_endpoint")
	}

	if err := checkOIDCURL(doc.TokenEndpoint, iss.cfg.AllowInsecureHTTP); err != nil {
		return "", fmt.Errorf("discovered token_endpoint: %w", err)
	}

	iss.tokenURL = doc.TokenEndpoint
	return iss.tokenURL, nil
}

// tokenResponse is the part of a token endpoint's answer read here: the
// id_token on success, the OAuth error code on a refusal. Everything else
// (access_token, refresh_token, error_description) is never decoded.
type tokenResponse struct {
	IDToken string `json:"id_token"`
	Error   string `json:"error"`
}

// postCode is the server-to-server redemption.
func (o *OIDC) postCode(ctx context.Context, iss *oidcIssuer, endpoint string, c CodeRedemption) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {c.Code},
		"code_verifier": {c.CodeVerifier},
		"redirect_uri":  {c.RedirectURI},
		"client_id":     {c.ClientID},
	}

	ctx, cancel := context.WithTimeout(ctx, o.fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	iss.clientAuthentication(req)
	resp, err := o.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrProviderUnavailable, err)
	}

	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, oidcFetchCap+1))
	if err != nil || len(body) > oidcFetchCap {
		return "", fmt.Errorf("%w: unreadable or oversized answer (HTTP %d)", ErrProviderUnavailable, resp.StatusCode)
	}

	var out tokenResponse
	_ = json.Unmarshal(body, &out) // a refusal may carry no JSON; the status decides below
	if resp.StatusCode >= 400 && resp.StatusCode < 500 {
		return "", ErrCodeRejected{Code: plainOAuthCode(out.Error)}
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: HTTP %d", ErrProviderUnavailable, resp.StatusCode)
	}

	if out.IDToken == "" {
		return "", fmt.Errorf("%w: the answer carried no id_token (is openid in the scope?)", ErrProviderUnavailable)
	}

	return out.IDToken, nil
}

// clientAuthentication is where a confidential client would authenticate
// to the token endpoint (client_secret_basic, say, from a secret the
// directory reads from its environment or a file — never the trust file
// and never the chart's values). The console is a public PKCE client, so
// today it adds nothing.
func (iss *oidcIssuer) clientAuthentication(*http.Request) {}

// plainOAuthCode passes the provider's error code through only when it
// looks like one; anything else (a sentence, markup, a token) is dropped.
func plainOAuthCode(code string) string {
	if !oauthErrorCodeRe.MatchString(code) {
		return ""
	}

	return code
}
