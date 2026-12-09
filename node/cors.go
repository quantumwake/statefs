// cors.go — the member's own data-plane CORS allowlist (RFC-0019 §15.5,
// D-A9). A browser at a portal origin (app.example.com) cannot read a
// member directly today: apiHandler mounts the data plane bare, and the
// directory's own allowlist (cluster/pkg/api's `cors`) never reaches
// past it — every portal read had to be proxied through something that
// is not statefs. CORS itself grants nothing: the preflight below is
// answered before any ticket check runs, and the ticket verifier
// downstream is untouched — a browser still presents X-Statefs-Ticket
// and its MAC, and everything else is refused exactly as it is with no
// Origin header at all.
package node

import "net/http"

// The exact header values RFC-0019 §15.5/§15.10 specify. DELETE is not
// offered: nothing on the member's data plane a browser reaches uses it,
// and /admin/* is not a browser surface. No
// Access-Control-Allow-Credentials is ever set — the member authenticates
// by ticket, never by cookie (§15.12 Q11), so a browser may not attach
// one here regardless.
const (
	corsAllowedMethods = "GET, POST, OPTIONS"
	corsAllowedHeaders = "Authorization, Content-Type, X-Statefs-Ticket, X-Statefs-TS, X-Statefs-Nonce, X-Statefs-MAC, X-Durability"
	corsExposedHeaders = "X-Statefs-Term, Content-Type"
	corsMaxAge         = "600"
)

// CORS wraps next in the member's data-plane CORS allowlist, read from n
// on every request (SetCORSOrigins/CORSOrigins, settings.go) — the
// directory's settings pull is its one writer, so there is no member env
// knob and no rolling restart to add a portal origin.
//
// `Vary: Origin` rides every response, allowed or not, so no shared
// cache can hand one origin's answer to another. Beyond that: an empty
// allowlist (no directory, or no pull has landed yet) leaves every
// response exactly as it is today: no Access-Control header at
// all, on any method. With a non-empty allowlist, an Origin not on it
// still gets no Access-Control header on an ordinary request — CORS is
// enforced by the BROWSER refusing to let the caller read a response
// with no matching header, so the request itself still reaches the
// handler — but its OPTIONS preflight is answered 403 outright, so a
// browser's preflight fails as a preflight rather than appearing to
// succeed. This is deliberately stricter than the directory's own CORS
// (cluster/pkg/api, which answers every OPTIONS 204 regardless of
// origin): the member is on the data path, a request here may carry a
// ticket or an Authorization header, and there is strictly more to lose
// from a browser mistakenly believing a disallowed preflight succeeded.
func CORS(n *Node) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Vary: Origin on EVERY response, allowed or not, before any
			// branch below can return. The answer to this request depends
			// on the Origin header whichever way it goes — a shared cache
			// that did not know that would hand an allowed origin's
			// Access-Control-Allow-Origin to a disallowed one, or hand a
			// header-less answer to an allowed one and break the portal.
			w.Header().Set("Vary", "Origin")

			allowlist := n.CORSOrigins()
			origin := r.Header.Get("Origin")
			if len(allowlist) == 0 || origin == "" {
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
			h.Set("Access-Control-Expose-Headers", corsExposedHeaders)
			h.Set("Access-Control-Max-Age", corsMaxAge)

			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// originAllowed is an EXACT match against the allowlist and nothing
// else. Unlike the directory's own version (cluster/pkg/api/server.go,
// which honours a literal "*" as a dev opt-in for the consoles), the
// member refuses to reflect an origin it was not told about, whatever
// the list says: I-10 and §15.10 both require it, the member is the one
// on the data path, and a "*" that slipped through would also disagree
// with CORSOriginAllowedForTenant — which exact-matches, so a wildcard
// rig would answer a preflight 204 and then 403 the very request it just
// admitted. The operator's own "*" is filtered out of the union before
// it is ever handed down (Server.applicationCORSSettings).
func originAllowed(allowlist []string, origin string) bool {
	for _, o := range allowlist {
		if o == origin {
			return true
		}
	}

	return false
}
