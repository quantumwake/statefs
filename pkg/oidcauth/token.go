package oidcauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"unicode"
)

// TokenError is an OAuth error response (RFC 6749 §5.2, RFC 8628 §3.5):
// the provider's code and description. It never carries a token.
type TokenError struct {
	Code        string `json:"error"`
	Description string `json:"error_description,omitempty"`
	Status      int    `json:"-"`
}

func (e *TokenError) Error() string {
	if e.Description == "" {
		return fmt.Sprintf("oidcauth: identity provider answered %s", e.Code)
	}

	return fmt.Sprintf("oidcauth: identity provider answered %s: %s", e.Code, e.Description)
}

// tokenResponse is a successful token endpoint answer (RFC 6749 §5.1).
type tokenResponse struct {
	IDToken      string `json:"id_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	AccessToken  string `json:"access_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	ExpiresIn    int64  `json:"expires_in,omitempty"`
}

// postForm sends a form to an identity provider endpoint and decodes a
// JSON answer into out (nil = ignore the body), or returns a *TokenError for an OAuth error.
// Public client: client_id is in the form and there is no Authorization
// header.
func (c *Client) postForm(ctx context.Context, endpoint string, form url.Values, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("oidcauth: %v", err)
	}

	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.post.Do(req)
	if err != nil {
		return fmt.Errorf("oidcauth: %v", redactURLError(err))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("oidcauth: reading %s: %v", endpoint, err)
	}

	if resp.StatusCode != http.StatusOK {
		return decodeTokenError(resp.StatusCode, body)
	}

	if out == nil {
		return nil
	}

	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("oidcauth: %s answered something other than JSON", endpoint)
	}

	return nil
}

// decodeTokenError turns an error status into a *TokenError; a body that
// is not an OAuth error still yields one, coded by the status. The
// provider's words are cleaned before they can reach a terminal.
func decodeTokenError(status int, body []byte) error {
	te := &TokenError{Status: status}
	if json.Unmarshal(body, te) != nil || te.Code == "" {
		te.Code = fmt.Sprintf("http_%d", status)
		te.Description = ""
	}

	te.Code = cleanProviderText(te.Code, maxErrorCode)
	te.Description = cleanProviderText(te.Description, maxErrorDescription)
	return te
}

// Caps on the provider's error text: stderr reaches the statefs client
// only up to 1 KiB, and a terminal should not get a page of it.
const (
	maxErrorCode        = 64
	maxErrorDescription = 200
)

// cleanProviderText drops control characters (no escape sequences or line
// breaks from a provider reach a terminal) and caps s at max runes.
func cleanProviderText(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) {
			continue
		}

		if n == max {
			b.WriteString("...")
			break
		}

		b.WriteRune(r)
		n++
	}

	return b.String()
}

// serverTrouble answers whether err is the provider (or the path to it)
// failing rather than answering: a transport error or a 5xx.
func serverTrouble(err error) bool {
	var te *TokenError
	if errors.As(err, &te) {
		return te.Status >= 500
	}

	return err != nil
}

// redactURLError drops the request URL from a transport error: endpoints
// are public, but keeping the message short and uniform keeps it inside
// the 1 KiB of stderr the statefs client reports.
func redactURLError(err error) error {
	if ue, ok := err.(*url.Error); ok {
		return fmt.Errorf("%s %s: %v", ue.Op, hostOf(ue.URL), ue.Err)
	}

	return err
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "endpoint"
	}

	return u.Scheme + "://" + u.Host + u.Path
}
