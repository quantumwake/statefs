// cors.go — the query service's browser-facing CORS allowlist (SR-20).
// Modeled on node/cors.go, the member's own allowlist: a wildcard here
// answered every response with "Access-Control-Allow-Origin: *", which a
// bearer-only, cookie-less service does not need — but an explicit
// allowlist is the cheap, consistent fix, read once at startup from
// QUERY_CORS_ORIGINS.

package main

import (
	"net/http"
	"strings"
)

// The query service is bearer-only (Authorization header, no cookie), so
// there is no Access-Control-Allow-Credentials to set and GET is not on
// the data plane — every query is a POST. Max-Age matches the member's
// (node/cors.go): a query POST carries Authorization and a JSON body, so
// it is ALWAYS preflighted, and without a cache lifetime the browser's
// own default (5s in Chrome) costs the console a second round trip on
// nearly every Run.
const (
	corsAllowedMethods = "POST, OPTIONS"
	corsAllowedHeaders = "Authorization, Content-Type"
	corsMaxAge         = "600"
)

// withCORS wraps next in the origin allowlist. An empty allowlist (the
// default: QUERY_CORS_ORIGINS unset) leaves every response exactly as it
// is with no Access-Control header of any kind — today's same-origin and
// non-browser callers see no change. With a non-empty allowlist: a listed
// Origin gets the full set of headers and its OPTIONS preflight answers
// 204; an unlisted Origin gets no Access-Control-* header at all, and its
// preflight is refused outright (403) rather than appearing to succeed.
// A request with NO Origin header at all is not a browser's cross-origin
// request and is left alone on every method, exactly as the member does
// (node/cors.go): only an origin the browser NAMED and the allowlist does
// not carry earns the 403 preflight.
//
// `Vary: Origin` rides every response once the allowlist is non-empty, so
// no shared cache can hand one origin's answer to another.
func withCORS(allowlist []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(allowlist) == 0 {
			next.ServeHTTP(w, r)
			return
		}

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
		h.Set("Access-Control-Allow-Headers", corsAllowedHeaders)
		h.Set("Access-Control-Allow-Methods", corsAllowedMethods)
		h.Set("Access-Control-Max-Age", corsMaxAge)

		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// originAllowed is an exact match against the allowlist, same as the
// member's own version (node/cors.go): no wildcard is ever reflected.
func originAllowed(allowlist []string, origin string) bool {
	for _, o := range allowlist {
		if o == origin {
			return true
		}
	}

	return false
}

// parseCORSOrigins splits QUERY_CORS_ORIGINS (comma-separated
// scheme://host[:port] origins) into an allowlist, dropping blanks left
// by stray commas or surrounding whitespace. "" yields nil: no CORS
// headers at all, today's default.
func parseCORSOrigins(raw string) []string {
	if raw == "" {
		return nil
	}

	var origins []string
	for _, part := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			origins = append(origins, trimmed)
		}
	}

	return origins
}
