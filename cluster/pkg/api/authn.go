// authn.go — the login endpoint and the Bearer middleware: credentials
// become CLAIMS (pkg/auth providers), claims become the caller's scope
// constraint (the P12 ScopeAuthorizer seam, now live). The cluster token
// remains the operator/back-plane credential; Bearer claims are the
// APPLICATION plane.
package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/queryroute"
	"github.com/quantumwake/statefs/pkg/clustercred"
)

// claimsKey carries validated claims through the request context.
type claimsKey struct{}

// WithAuth installs the credential validator chain + the token minter
// (login). Enables /auth/login and Bearer claim extraction.
func (s *Server) WithAuth(validators auth.CredentialValidator, minter *auth.JWT, ttl time.Duration) *Server {
	s.authn = validators
	s.minter = minter
	if ttl <= 0 {
		ttl = ActingTokenTTL
	}

	s.tokenTTL = ttl
	return s
}

// handleLogin: POST /auth/login {"username","password"} — the console's
// form of the credential exchange. With an identity store it IS
// /auth/token (person password → a short-lived acting token, ActingTokenTTL
// like every other exchange); without one (open dev rigs) the env
// break-glass chain answers, minted with the same default TTL (SR-22).
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if s.identity != nil {
		s.handleToken(w, r)
		return
	}

	if s.authn == nil || s.minter == nil {
		writeError(w, http.StatusServiceUnavailable, "auth not enabled")
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {username, password}")
		return
	}

	claims, err := s.authn.Validate(r.Context(), req.Username+":"+req.Password)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	token, err := s.minter.Mint(claims, s.tokenTTL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "mint failed")
		return
	}

	s.log.Info("login", "sub", claims["sub"])
	writeJSON(w, http.StatusOK, map[string]any{"token": token, "claims": claims, "expires_in": int(s.tokenTTL.Seconds())})
}

// WithQueryResolver mounts GET /api/v1/query/endpoint — the control-plane
// resolve of a caller's tenant query service URL (provisioning on demand
// via the Deployer). The client then queries that URL DIRECTLY; the
// directory never proxies the data. tenantClaim names the tenant key.
func (s *Server) WithQueryResolver(rt *queryroute.Resolver, tenantClaim string) *Server {
	rt.TenantOf = func(r *http.Request) string {
		claims := s.bearerClaims(r)
		if claims == nil {
			return ""
		}

		tenant := fmt.Sprint(claims[tenantClaim])
		// F8 (RFC-0019 review): a cluster seat is never a tenant — resolving
		// (and so provisioning) a query service for _cluster would treat the
		// reserved seat as if it held namespace data.
		if tenant == auth.ClusterTenantSlug {
			return ""
		}

		return tenant
	}

	s.queryResolve = http.HandlerFunc(rt.Handle)
	return s
}

// handleIntrospect: POST /auth/introspect {"token"} -> {"active","claims"}.
// The secret-less query service (and any sidecar) validates bearers here
// instead of holding the JWT secret / PG — so a compromised query pod
// finds no credentials to steal. Operator-gated OR self (a caller may
// always introspect its own bearer): here we gate on the cluster token
// (service-to-service).
func (s *Server) handleIntrospect(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeService(w, r) {
		return
	}

	if s.authn == nil {
		writeError(w, http.StatusServiceUnavailable, "auth not enabled")
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13)).Decode(&req); err != nil || req.Token == "" {
		writeError(w, http.StatusBadRequest, "body must be {token}")
		return
	}

	claims, err := s.authn.Validate(r.Context(), req.Token)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"active": false})
		return
	}

	// A token the directory refuses is not active. A failed lookup is 500,
	// the same as every other route, so a store outage is not "inactive".
	if id, ok := auth.IdentityFromClaims(claims); ok {
		if d := s.seatNow(r.Context(), id); d != nil {
			if d.err != nil {
				s.writeInternal(w, r, d.err)
				return
			}

			writeJSON(w, http.StatusOK, map[string]any{"active": false})
			return
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"active": true, "claims": claims})
}

// bearerClaims extracts+validates a Bearer credential; nil = none/invalid.
func (s *Server) bearerClaims(r *http.Request) auth.Claims {
	if s.authn == nil {
		return nil
	}

	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return nil
	}

	claims, err := s.authn.Validate(r.Context(), strings.TrimPrefix(h, "Bearer "))
	if err != nil {
		return nil
	}

	return claims
}

// bearerExpiry answers the exp of the request's bearer token, which
// bearerClaims has already validated (Validate itself strips exp from the
// claims). ok=false: no bearer, not a JWT, or no exp.
func (s *Server) bearerExpiry(r *http.Request) (time.Time, bool) {
	if s.bearerClaims(r) == nil {
		return time.Time{}, false
	}

	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}

	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}

	var payload struct {
		Exp *float64 `json:"exp"`
	}
	if json.Unmarshal(raw, &payload) != nil || payload.Exp == nil {
		return time.Time{}, false
	}

	return time.Unix(int64(*payload.Exp), 0), true
}

// bearerJTI answers the acting token's session id ("" for the operator,
// a legacy token, or no bearer at all). It is the audit join: the
// statefs_token_issue row with this jti names the identity, the seat and
// the AUTHENTICATOR the token came from, so a log line that carries it
// says which key acted without the claims having to carry a key id.
func (s *Server) bearerJTI(r *http.Request) string {
	claims := s.bearerClaims(r)
	if claims == nil {
		return ""
	}

	jti, _ := claims["jti"].(string)
	return jti
}

// ClaimsAuthorizer is the LIVE ScopeAuthorizer (P12): the caller's
// permitted scope = its SCOPING claims (claim keys that namespaces use —
// everything except identity bookkeeping like "sub"). No Bearer with
// auth enabled = not permitted (the cluster token path is separately
// gated and bypasses scoping for operators).
type ClaimsAuthorizer struct {
	Srv *Server
}

// PermittedScope implements ScopeAuthorizer.
func (a ClaimsAuthorizer) PermittedScope(r *http.Request) (map[string]any, bool) {
	// Operators with the cluster credential keep the unscoped view.
	if a.Srv.Read.Enabled() && clustercred.Presented(r) && a.Srv.Read.Verify(r) {
		return nil, true
	}

	claims := a.Srv.bearerClaims(r)
	if claims == nil {
		return nil, false
	}

	// Identity-backed claims carry their scoping claims under "scope"
	// (the tenant wall); legacy/break-glass claims scope by every
	// non-bookkeeping key, as before.
	return auth.ScopeOf(claims), true
}

// claimsFrom exposes claims to handlers that want them (audit, future).
func claimsFrom(ctx context.Context) auth.Claims {
	c, _ := ctx.Value(claimsKey{}).(auth.Claims)
	return c
}
