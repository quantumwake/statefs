// applicationorigins.go — RFC-0019 §15.5 (D-A9), amended 2026-09-13: a
// registered application manages its own list of browser origins. The
// CORS origin allowlist a browser needs to reach a member
// directly is no longer a single operator-wide knob (CLUSTER_CORS_ORIGINS)
// — each application owns its OWN list, on its own identity row, managed
// through its own cluster seat, and the directory hands members the
// UNION of every live application's list plus the operator's own,
// together with a per-tenant narrowing (Store.ApplicationOrigins) the
// member's data-plane check applies once a ticket names a tenant an
// application created.
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// maxApplicationOrigins bounds one application's own list (§15.5).
const maxApplicationOrigins = 8

// authorizeApplicationSeat gates a cluster-plane route any LIVE
// application seat may call about ITSELF, no scope spent (§15.2's own
// wording: re-minting a key to add a scope is a cost the integration
// declined). The cluster credential is always allowed (isOperator=true,
// unbounded — it names the application by ?username= instead); a bearer
// is allowed only when its OWN seat is _cluster, exactly the shape
// clusterSeatActor already requires before it ever reads clusterScopeFor
// — this route needs no scope check beyond "you are a cluster seat at
// all", so it does not go through that table. Refusals are already
// written to w.
func (s *Server) authorizeApplicationSeat(w http.ResponseWriter, r *http.Request) (id auth.Identity, isOperator, ok bool) {
	if s.cluster.Verify(r) {
		return auth.Identity{}, true, true
	}

	id, ok = auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok || id.TenantSlug != postgres.ClusterTenantSlug {
		writeError(w, http.StatusUnauthorized, "invalid cluster token")
		return auth.Identity{}, false, false
	}

	// The seat is read now. A removed application holds nothing here too.
	if s.writeDenial(w, r, s.seatNow(r.Context(), id)) {
		return auth.Identity{}, false, false
	}

	return id, false, true
}

// handleApplicationOrigins: GET/PUT /api/v1/cluster/applications/origins
// [?username=<application>] — an application's own CORS origin
// allowlist. A bearer application names no username (self) or its own;
// naming any other is 403. The operator MUST name ?username= (there is
// no "self" for the cluster credential) and may name any application.
func (s *Server) handleApplicationOrigins(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	id, isOperator, ok := s.authorizeApplicationSeat(w, r)
	if !ok {
		return
	}

	username := r.URL.Query().Get("username")
	if isOperator && username == "" {
		writeError(w, http.StatusBadRequest, "the operator must name ?username=<application>")
		return
	}

	if !isOperator && username != "" && username != id.Username {
		writeError(w, http.StatusForbidden, "an application manages only its own origin list")
		return
	}

	if username == "" {
		username = id.Username
	}

	target, ok, err := s.identity.IdentityByUsername(r.Context(), username)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !ok || target.Kind != kindApplication {
		writeError(w, http.StatusNotFound, "unknown application")
		return
	}

	if r.Method == http.MethodGet {
		s.getApplicationOrigins(w, r, target)
		return
	}

	s.putApplicationOrigins(w, r, id, isOperator, target)
}

// getApplicationOrigins answers the target's own list, never empty vs
// null ambiguity.
func (s *Server) getApplicationOrigins(w http.ResponseWriter, r *http.Request, target postgres.Identity) {
	origins, isApplication, found, err := s.identity.ApplicationCORSOriginsOf(r.Context(), target.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !found || !isApplication {
		writeError(w, http.StatusNotFound, "unknown application")
		return
	}

	if origins == nil {
		origins = []string{}
	}

	writeJSON(w, http.StatusOK, map[string]any{"origins": origins})
}

// putApplicationOrigins replaces the target's list wholesale, validated
// (§15.5: https only except localhost, no wildcards, at most 8, each a
// plain scheme+host[:port] origin with no path), and bumps the
// cluster-wide settings epoch so every member's next heartbeat pulls the
// change — the SAME convergence path a revoke or purge uses.
func (s *Server) putApplicationOrigins(w http.ResponseWriter, r *http.Request, id auth.Identity, operator bool, target postgres.Identity) {
	var req struct {
		Origins []string `json:"origins"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {origins: [...]}")
		return
	}

	origins, err := validateApplicationOrigins(req.Origins)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if ok, err := s.identity.SetApplicationCORSOrigins(r.Context(), target.ID, origins); err != nil {
		s.writeInternal(w, r, err)
		return
	} else if !ok {
		writeError(w, http.StatusNotFound, "unknown application")
		return
	}

	if _, err := s.identity.BumpSettingsEpoch(r.Context()); err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.logChange(r, "application cors origins set", clusterChanger(id, operator, id.TenantSlug), "application", target.Username, "count", len(origins))
	writeJSON(w, http.StatusOK, map[string]any{"origins": origins})
}

// validateApplicationOrigins is §15.5's whole rule — at most
// maxApplicationOrigins entries, each a plain scheme+host[:port] origin
// with no path/query/fragment/credentials, https unless the host is
// localhost or 127.0.0.1 (http allowed there only), and never a wildcard
// — and it answers the NORMALISED list that gets stored.
//
// Normalising rather than refusing is deliberate for the one difference
// that is pure spelling: a browser's own Origin header is always
// lower-cased scheme and host, and every match downstream (the member's
// middleware, the tighter check) is an exact string compare, so an
// application that registered "https://App.Example" would otherwise
// store a value that could never match anything and be given no reason
// why. Everything else a caller could get wrong — a path, a trailing
// slash, a query, credentials, a wildcard — stays a refusal, because
// each of those means the caller believes something about the entry that
// is not true.
//
// Duplicates are collapsed AFTER normalising (so the count cap bounds
// distinct origins, not typing) and the answer is never nil.
func validateApplicationOrigins(origins []string) ([]string, error) {
	if len(origins) > maxApplicationOrigins {
		return nil, originsRefusal("at most " + strconv.Itoa(maxApplicationOrigins) + " origins")
	}

	out := make([]string, 0, len(origins))
	seen := map[string]bool{}
	for _, o := range origins {
		normalised, err := validateOneOrigin(o)
		if err != nil {
			return nil, err
		}

		if seen[normalised] {
			continue
		}

		seen[normalised] = true
		out = append(out, normalised)
	}

	return out, nil
}

func originsRefusal(why string) error {
	return errors.New("origins: " + why)
}

// validateOneOrigin checks one origin string against §15.5's shape and
// answers its normalised (lower-cased scheme and host) form.
func validateOneOrigin(o string) (string, error) {
	if strings.Contains(o, "*") {
		return "", originsRefusal("wildcards are not allowed: " + o)
	}

	// The column is a comma list (statefs_identity.cors_origins, the same
	// convention statefs_authenticator.caps uses), and url.Parse is happy
	// to accept a comma inside a host, so an entry carrying one would be
	// split back out as two origins that are each nonsense. No real
	// origin has one.
	if strings.Contains(o, ",") {
		return "", originsRefusal("an origin may not contain a comma: " + o)
	}

	u, err := url.Parse(o)
	if err != nil || u.Host == "" {
		return "", originsRefusal("not a valid origin (scheme://host[:port]): " + o)
	}

	if u.Scheme != "http" && u.Scheme != "https" {
		return "", originsRefusal("scheme must be http or https: " + o)
	}

	if u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", originsRefusal("an origin has no path, query, fragment, or credentials: " + o)
	}

	// url.Parse lower-cases the scheme but leaves the host as typed, so
	// this comparison is case-insensitive on purpose: it rejects anything
	// the parse dropped or rearranged (a trailing slash, a stray "?"),
	// while letting a differently-cased host through to be normalised.
	normalised := u.Scheme + "://" + strings.ToLower(u.Host)
	if !strings.EqualFold(o, normalised) {
		return "", originsRefusal("not a plain scheme://host[:port] origin: " + o)
	}

	if u.Scheme == "http" && !isLocalHost(u.Hostname()) {
		return "", originsRefusal("http is allowed only for localhost or 127.0.0.1: " + o)
	}

	return normalised, nil
}

// isLocalHost answers whether host (already stripped of any port) is
// the one exemption to https-only.
func isLocalHost(host string) bool {
	h := strings.ToLower(host)
	return h == "localhost" || h == "127.0.0.1"
}
