package oidcauth

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// ErrNonceMismatch is an id_token whose nonce is not the one this login
// sent: a replayed or injected token.
var ErrNonceMismatch = errors.New("oidcauth: id_token nonce mismatch")

// claims is the part of an id_token payload this package checks. The
// signature is NOT verified here: the directory verifies it against the
// issuer's JWKS, and that is the check that counts. These are advisory
// checks so a wrong token fails at sign-in rather than at the directory.
type claims struct {
	Issuer   string   `json:"iss"`
	Subject  string   `json:"sub"`
	Audience audience `json:"aud"`
	AZP      string   `json:"azp,omitempty"`
	Expiry   int64    `json:"exp"`
	Nonce    string   `json:"nonce,omitempty"`
}

// audience is the aud claim: a string or an array of strings.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = audience{one}
		return nil
	}

	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return errors.New("aud is neither a string nor an array of strings")
	}

	*a = many
	return nil
}

// parseClaims decodes the payload of a compact JWS. The error never quotes
// the token.
func parseClaims(token string) (claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return claims{}, errors.New("oidcauth: id_token is not a compact JWT")
	}

	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return claims{}, errors.New("oidcauth: id_token payload is not base64url")
	}

	var c claims
	if err := json.Unmarshal(payload, &c); err != nil {
		return claims{}, fmt.Errorf("oidcauth: id_token payload: %v", err)
	}

	return c, nil
}

// expectation is what an id_token must say to be accepted.
type expectation struct {
	issuer   string
	clientID string
	nonce    string // "" = the token must carry none or any (device grant, refresh)
	subject  string // "" = any (first sign-in)
	now      time.Time
}

// checkClaims applies the advisory id_token checks: iss, aud, azp, exp,
// nonce, and on refresh the same sub (OpenID Connect Core §3.1.3.7, §12.2).
func checkClaims(token string, want expectation) (claims, error) {
	c, err := parseClaims(token)
	if err != nil {
		return claims{}, err
	}

	if c.Issuer != want.issuer {
		return claims{}, fmt.Errorf("%w: id_token iss %q, want %q", ErrIssuerMismatch, c.Issuer, want.issuer)
	}

	if !slices.Contains(c.Audience, want.clientID) {
		return claims{}, fmt.Errorf("oidcauth: id_token aud %v does not contain client_id %q", []string(c.Audience), want.clientID)
	}

	if len(c.Audience) > 1 && c.AZP != "" && c.AZP != want.clientID {
		return claims{}, fmt.Errorf("oidcauth: id_token azp %q is not client_id %q", c.AZP, want.clientID)
	}

	if c.Subject == "" {
		return claims{}, errors.New("oidcauth: id_token has no sub")
	}

	if want.subject != "" && c.Subject != want.subject {
		return claims{}, errors.New("oidcauth: refreshed id_token names a different sub")
	}

	if c.Expiry == 0 || !time.Unix(c.Expiry, 0).After(want.now) {
		return claims{}, errors.New("oidcauth: id_token is already expired")
	}

	if want.nonce != "" && c.Nonce != want.nonce {
		return claims{}, ErrNonceMismatch
	}

	return c, nil
}
