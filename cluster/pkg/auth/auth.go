// Package auth is the cluster's AUTHNZ seam (P12): pluggable providers
// turn a presented credential into CLAIMS; claims feed the directory's
// ScopeAuthorizer, which intersects them into every scoped read. The
// port is deliberately tiny so providers can be anything — local JWT
// validation, an external token-introspection service, static demo
// credentials, mTLS identities later.
package auth

import (
	"context"
	"errors"
)

// Claims are the validated facts about a caller — the same key/value
// vocabulary namespaces carry in their scopes ({"firm":"acme", ...}).
// A claim set INTERSECTS into scope searches: a caller with
// {"firm":"acme"} can never see outside firm=acme.
type Claims map[string]any

// ErrInvalidCredential is every provider's uniform refusal — callers
// never learn WHY validation failed.
var ErrInvalidCredential = errors.New("auth: invalid credential")

// CredentialValidator is the provider port.
type CredentialValidator interface {
	// Validate answers the claims a credential proves, or
	// ErrInvalidCredential. Implementations must be safe for concurrent
	// use and FAST (cache introspection results; per-request budget).
	Validate(ctx context.Context, credential string) (Claims, error)
}

// Chain tries providers in order; first success wins, all-fail refuses.
type Chain []CredentialValidator

// Validate implements CredentialValidator over the chain.
func (c Chain) Validate(ctx context.Context, credential string) (Claims, error) {
	for _, v := range c {
		claims, err := v.Validate(ctx, credential)
		if err == nil {
			return claims, nil
		}
	}

	return nil, ErrInvalidCredential
}
