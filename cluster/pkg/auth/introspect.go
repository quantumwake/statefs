// Token introspection: an OPAQUE credential (session id, API key) is
// validated by an EXTERNAL service that answers the claims — the
// "backed by another service" provider. Results are TTL-cached
// (positive and negative) so the external hop is off the hot path.
package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Introspector calls POST <url> {"token": ...} and expects
// {"active": bool, "claims": {...}}.
type Introspector struct {
	url   string
	hc    *http.Client
	ttl   time.Duration
	mu    sync.Mutex
	cache map[string]introspection
}

type introspection struct {
	claims Claims // nil = negative entry
	until  time.Time
}

// NewIntrospector builds the provider.
//
//	url the validation service endpoint.
//	ttl cache lifetime for BOTH positive and negative answers (default 30s).
//	hc  transport; nil takes a 5s-timeout default.
func NewIntrospector(
	url string,
	ttl time.Duration,
	// --
	hc *http.Client) *Introspector {
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second}
	}

	if ttl <= 0 {
		ttl = 30 * time.Second
	}

	return &Introspector{url: url, hc: hc, ttl: ttl, cache: map[string]introspection{}}
}

// Validate implements CredentialValidator via the external service.
func (i *Introspector) Validate(ctx context.Context, credential string) (Claims, error) {
	i.mu.Lock()
	if e, ok := i.cache[credential]; ok && time.Now().Before(e.until) {
		i.mu.Unlock()
		if e.claims == nil {
			return nil, ErrInvalidCredential
		}

		return e.claims, nil
	}

	i.mu.Unlock()

	body, _ := json.Marshal(map[string]string{"token": credential})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, i.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}

	req.Header.Set("Content-Type", "application/json")
	resp, err := i.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth: introspection unreachable: %w", err)
	}

	defer resp.Body.Close()
	var out struct {
		Active bool   `json:"active"`
		Claims Claims `json:"claims"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil {
		return nil, ErrInvalidCredential
	}

	i.mu.Lock()
	if out.Active {
		i.cache[credential] = introspection{claims: out.Claims, until: time.Now().Add(i.ttl)}
	} else {
		i.cache[credential] = introspection{until: time.Now().Add(i.ttl)} // negative
	}

	i.mu.Unlock()

	if !out.Active {
		return nil, ErrInvalidCredential
	}

	return out.Claims, nil
}
