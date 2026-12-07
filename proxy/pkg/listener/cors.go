// cors.go — the proxy's browser-facing CORS allowlist (RFC-0027 stage 4:
// an exact allowlist, no credentials, never "*"). A browser will dial this tier (a portal's live
// view), so it needs the same answer a member gives (node/cors.go): a
// listed Origin gets the full header set and its preflight a 204; an
// unlisted Origin gets no Access-Control header and its preflight a 403,
// so a browser's preflight fails as a preflight rather than appearing to
// succeed; a request with no Origin is not a browser's cross-origin call
// and is left alone. No Access-Control-Allow-Credentials is ever set: the
// proxy authenticates by ticket, never by cookie.
package listener

import (
	"net/http"
	"strings"
)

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
