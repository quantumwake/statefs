// Static credentials: a fixed user -> secret -> claims table (config or
// file). The DEMO provider — and the break-glass one: an operator
// credential that works when every external dependency is down.
package auth

import (
	"context"
	"crypto/subtle"
	"strings"
)

// StaticUser is one configured principal.
type StaticUser struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Claims   Claims `json:"claims"`
}

// Static validates "username:password" credentials against a fixed table.
type Static struct {
	users map[string]StaticUser
}

// NewStatic builds the provider from configured users.
func NewStatic(users []StaticUser) *Static {
	m := make(map[string]StaticUser, len(users))
	for _, u := range users {
		m[u.Username] = u
	}

	return &Static{users: m}
}

// Validate implements CredentialValidator for "user:password" strings.
func (s *Static) Validate(_ context.Context, credential string) (Claims, error) {
	user, pass, ok := strings.Cut(credential, ":")
	if !ok {
		return nil, ErrInvalidCredential
	}

	u, exists := s.users[user]
	if !exists || subtle.ConstantTimeCompare([]byte(u.Password), []byte(pass)) != 1 {
		return nil, ErrInvalidCredential
	}

	// Copy: callers must not mutate the table's claims.
	claims := Claims{"sub": u.Username}
	for k, v := range u.Claims {
		claims[k] = v
	}

	return claims, nil
}
