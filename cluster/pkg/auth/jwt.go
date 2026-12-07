// JWT validation (HS256, stdlib-only). Claims
// ARE the token's payload (minus registered timing claims); expiry and
// not-before are enforced. RS256/JWKS is the recorded
// follow-up; the port doesn't change.
package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// JWT validates HS256-signed tokens with a shared secret.
type JWT struct {
	secret []byte
	now    func() time.Time
}

// NewJWT builds the validator. now nil = time.Now (tests inject).
func NewJWT(
	secret []byte,
	// --
	now func() time.Time) *JWT {
	if now == nil {
		now = time.Now
	}

	return &JWT{secret: secret, now: now}
}

// Validate implements CredentialValidator for compact JWTs.
func (j *JWT) Validate(_ context.Context, credential string) (Claims, error) {
	parts := strings.Split(credential, ".")
	if len(parts) != 3 {
		return nil, ErrInvalidCredential
	}

	// Header must declare HS256 — alg confusion refused.
	var hdr struct {
		Alg string `json:"alg"`
	}
	if b, err := base64.RawURLEncoding.DecodeString(parts[0]); err != nil || json.Unmarshal(b, &hdr) != nil || hdr.Alg != "HS256" {
		return nil, ErrInvalidCredential
	}

	mac := hmac.New(sha256.New, j.secret)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if !hmac.Equal([]byte(want), []byte(parts[2])) {
		return nil, ErrInvalidCredential
	}

	var payload map[string]any
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(b, &payload) != nil {
		return nil, ErrInvalidCredential
	}

	now := j.now().Unix()
	if exp, ok := payload["exp"].(float64); ok && int64(exp) < now {
		return nil, ErrInvalidCredential
	}

	if nbf, ok := payload["nbf"].(float64); ok && int64(nbf) > now {
		return nil, ErrInvalidCredential
	}

	claims := Claims{}
	for k, v := range payload {
		if k == "exp" || k == "nbf" || k == "iat" {
			continue
		}

		claims[k] = v
	}

	return claims, nil
}

// Mint signs claims into a compact HS256 JWT (the login endpoint's and
// tests' issuer half).
func (j *JWT) Mint(claims Claims, ttl time.Duration) (string, error) {
	payload := map[string]any{"iat": j.now().Unix(), "exp": j.now().Add(ttl).Unix()}
	for k, v := range claims {
		payload[k] = v
	}

	hb, _ := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	pb, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	head := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(pb)
	mac := hmac.New(sha256.New, j.secret)
	mac.Write([]byte(head))
	return head + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}
