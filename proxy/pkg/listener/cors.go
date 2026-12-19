// cors.go — the proxy's browser-facing CORS allowlist (RFC-0027 stage 4:
// an exact allowlist, no credentials, never "*"). A browser will dial this tier (a portal's live
// view), so it needs the same answer a member gives (node/cors.go): a
// listed Origin gets the full header set and its preflight a 204; an
// unlisted Origin gets no Access-Control header and its preflight a 403,
// so a browser's preflight fails as a preflight rather than appearing to
// succeed; a request with no Origin is not a browser's cross-origin call
// and is left alone. No Access-Control-Allow-Credentials is ever set: the
// proxy authenticates by ticket, never by cookie.
//
// The allowlist is the first of two checks, as at the member. A preflight
// carries no ticket, so the middleware can only ask "is this origin on the
// list at all". The second check runs in the handler once the ticket has
// verified: the origin must be allowed for the ticket's own tenant
// (Origins.AllowedForTenant, the member's D-A9 narrowing in
// node/cmd/statefs-member/ticketgate.go). Without it, a page on
// application B could stream tenant A's namespace with a leaked ticket of
// A, which a member refuses (RFC-0027 I-1).
package listener

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Origins is the proxy's browser-origin policy. The member learns it from
// the directory's settings pull, which needs the cluster token; the proxy
// holds no credential of its own (I-6), so an operator sets it:
//   - every (PROXY_CORS_ORIGINS): origins that may present a ticket of any
//     tenant, as the operator's own origins are at the member;
//   - byTenant (PROXY_CORS_ORIGINS_BY_TENANT): origins that may present a
//     ticket of that tenant only, as an application's origins are.
//
// The zero value has no origins: no CORS header is sent and no origin is
// refused, which is what a non-browser caller sees.
type Origins struct {
	every    []string
	byTenant map[string][]string
}

// ParseOrigins builds the policy from PROXY_CORS_ORIGINS (comma-separated
// origins) and PROXY_CORS_ORIGINS_BY_TENANT
// ("tenant=origin|origin;tenant=origin", tenant slugs as tickets carry
// them). A "*" is dropped, as ParseCORSOrigins drops it. An entry without
// a tenant, or an origin that is not scheme://host[:port], is an error: a
// policy that cannot be read is refused at startup, never guessed at.
func ParseOrigins(every, byTenant string) (Origins, error) {
	o := Origins{every: ParseCORSOrigins(every)}
	for _, entry := range strings.Split(byTenant, ";") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		tenant, list, ok := strings.Cut(entry, "=")
		tenant = strings.TrimSpace(tenant)
		if !ok || tenant == "" {
			return Origins{}, fmt.Errorf("PROXY_CORS_ORIGINS_BY_TENANT: %q is not tenant=origin|origin", entry)
		}
		for _, origin := range strings.Split(list, "|") {
			origin = strings.TrimSpace(origin)
			if origin == "" || origin == "*" {
				continue
			}
			if !strings.Contains(origin, "://") || strings.Count(origin, "/") != 2 {
				return Origins{}, fmt.Errorf("PROXY_CORS_ORIGINS_BY_TENANT: %q is not an origin (scheme://host[:port])", origin)
			}
			if o.byTenant == nil {
				o.byTenant = map[string][]string{}
			}
			o.byTenant[tenant] = append(o.byTenant[tenant], origin)
		}
	}
	return o, nil
}

// Allowlist answers every origin the policy names, for the CORS
// middleware: a preflight has no ticket, so it is checked against the
// union, and the handler narrows it after the ticket verifies.
func (o Origins) Allowlist() []string {
	out := slices.Clone(o.every)
	for _, list := range o.byTenant {
		for _, origin := range list {
			if !slices.Contains(out, origin) {
				out = append(out, origin)
			}
		}
	}
	return out
}

// Shared answers how many origins may present a ticket of any tenant.
func (o Origins) Shared() int { return len(o.every) }

// AllowedForTenant answers whether origin may present a ticket of tenant.
// No Origin header is not a browser call and passes; a policy with no
// origins at all passes everything (no CORS header is sent, so a browser
// cannot read the answer anyway). Otherwise the origin must be one of the
// shared origins or one of the tenant's own. Unlike the member, a tenant
// the policy does not name gets only the shared origins, never the union:
// the proxy cannot know which application created a tenant, so it does not
// assume.
func (o Origins) AllowedForTenant(tenant, origin string) bool {
	if origin == "" {
		return true
	}
	if len(o.every) == 0 && len(o.byTenant) == 0 {
		return true
	}
	if originAllowed(o.every, origin) {
		return true
	}
	return originAllowed(o.byTenant[tenant], origin)
}

// The route is a GET (plus its preflight). The allowed request headers are
// exactly what a viewer sends: the four ticket headers, the resume position
// and the stream hints.
const (
	corsAllowedMethods = "GET, OPTIONS"
	corsAllowedHeaders = "X-Statefs-Ticket, X-Statefs-TS, X-Statefs-Nonce, X-Statefs-MAC, Last-Event-ID, Cache-Control, Accept"
	corsMaxAge         = "600"
)

// CORS wraps next in the allowlist. An empty allowlist leaves every
// response without any Access-Control header, which is what a non-browser
// caller sees today. `Vary: Origin` rides every response once the
// allowlist is set, so no shared cache can hand one origin's answer to
// another.
func CORS(allowlist []string, next http.Handler) http.Handler {
	if len(allowlist) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Origin")
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		if !originAllowed(allowlist, origin) {
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Allow-Methods", corsAllowedMethods)
		h.Set("Access-Control-Allow-Headers", corsAllowedHeaders)
		h.Set("Access-Control-Max-Age", corsMaxAge)
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// originAllowed is an exact match and nothing else: a "*" in the list is
// never reflected (ParseCORSOrigins drops it, and this refuses it too).
func originAllowed(allowlist []string, origin string) bool {
	if origin == "*" {
		return false
	}
	for _, o := range allowlist {
		if o == origin {
			return true
		}
	}
	return false
}

// ParseCORSOrigins splits PROXY_CORS_ORIGINS (comma-separated
// scheme://host[:port] origins) into an allowlist, dropping blanks and any
// "*": there is no wildcard mode. "" yields nil.
func ParseCORSOrigins(raw string) []string {
	var origins []string
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" || trimmed == "*" {
			continue
		}
		origins = append(origins, trimmed)
	}
	return origins
}
