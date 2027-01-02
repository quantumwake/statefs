package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
)

// The two bounds MIN_CLIENT_VERSIONS is parsed under. The value is set by
// an operator, not by the network, so these are not a defence against an
// attacker — they are a defence against a fat-fingered Helm value, which
// matters here because the parsed map becomes the body of an
// UNAUTHENTICATED route (security framework SC-34: an open route's work
// and allocation must be bounded by something other than typing).
const (
	maxMinClientEntries = 64  // distinct client names honoured
	maxMinClientLen     = 256 // bytes in one "name=version" entry
)

// versionResponse is the exact wire shape of GET /api/v1/version. It is a
// struct rather than a map so the field ORDER is the contract's
// ({"version": …, "statefs": …, "min_clients": …}) rather than whatever
// alphabetical order a map marshals in. The route discloses these three
// and nothing else: no build host, no commit, no config. version stays
// the composition, because clients compare it with min_clients. statefs
// is the STATEFS_VERSION stamp, then the module in the build information.
// A build with no stamp answers an empty statefs. An empty statefs means
// the version is not known.
type versionResponse struct {
	Version    string            `json:"version"`
	Statefs    string            `json:"statefs"`
	MinClients map[string]string `json:"min_clients"`
}

// buildVersionBody marshals the one answer GET /api/v1/version will ever
// give into ready-to-write bytes. Handler calls it ONCE at startup and
// the route serves the same slice to every caller, so a fleet of clients
// checking in allocates nothing per request and re-marshals nothing
// (SC-34). The consequence to know: the body is frozen when Handler is
// called — mutating Server.MinClientVersions or buildinfo.Version
// afterwards does not change what is served, which is also why the
// handler never touches a package-level variable on a request goroutine.
func buildVersionBody(version, statefs string, minClients map[string]string) []byte {
	// Never nil: a nil map marshals as JSON null, and the contract says a
	// directory with no floors configured answers {} so a client
	// decoding into map[string]string never has to special-case it.
	if minClients == nil {
		minClients = map[string]string{}
	}

	// json.Marshal cannot fail for a string and a map[string]string:
	// there is no channel, func, cycle or unsupported type in reach.
	body, _ := json.Marshal(versionResponse{Version: version, Statefs: statefs, MinClients: minClients})
	return body
}

// serveVersion writes the pre-marshalled body. Content-Length is set
// explicitly so a HEAD request — which Go's mux routes to this same
// handler, because a "GET" pattern matches HEAD too — answers the size
// the matching GET would carry rather than depending on the server's
// buffering to work it out.
func serveVersion(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	// Cheap and identical for five minutes, so a proxy or a fleet of
	// clients can answer their own check without reaching the directory.
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// ParseMinClientVersions turns the MIN_CLIENT_VERSIONS environment value
// into the map GET /api/v1/version serves under "min_clients": client
// name -> the lowest version that client should treat as current. The
// service main calls it once at startup and stores the result on
// Server.MinClientVersions, which Handler then marshals once. It is never
// re-parsed and never read on a request.
//
// Format: comma-separated name=version pairs, e.g.
// "parley=0.3.17,acme-app=1.2.0". Whitespace around a pair, its name or
// its version is trimmed, so "parley = 0.3.17" is the same entry.
//
// The rules a future reader will ask about:
//
//   - A client ABSENT from the result has NO floor. The map never means
//     "floor zero" for a client it does not name.
//   - Names are CASE-SENSITIVE and pass through exactly as configured:
//     "Parley" and "parley" are two different clients here, because the
//     client sends its own name and only it knows the spelling it uses.
//   - Versions pass through exactly as configured too — a leading "v" is
//     kept as given. The client does the comparison, never the directory.
//   - Only the FIRST "=" splits a pair, so a version may itself contain
//     "=" ("parley=1.0=rc1" floors parley at "1.0=rc1"); a name may not.
//   - A repeated name: the LAST occurrence wins, the way a later flag
//     overrides an earlier one on a command line.
//   - An empty raw value answers an empty, NON-NIL map, so the route can
//     never marshal "min_clients" as JSON null.
//
// Malformed input never fails startup: the floor is advisory, and a
// directory that refuses to boot over a typo in it would be a far worse
// outage than a missing floor. An entry with no "=", with an empty name
// or version after trimming, or longer than maxMinClientLen is skipped
// with a Warn; every other entry in the same value still applies. A blank
// segment from a stray comma (",," or a trailing comma) is skipped
// silently — there is no entry there to warn about. Past
// maxMinClientEntries distinct names the rest are dropped with one Warn.
func ParseMinClientVersions(raw string, log *slog.Logger) map[string]string {
	out := map[string]string{}
	if raw == "" {
		return out
	}
	if log == nil {
		// One nil check here rather than one at each Warn below.
		log = slog.New(slog.DiscardHandler)
	}

	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if len(out) >= maxMinClientEntries {
			log.Warn("MIN_CLIENT_VERSIONS: too many client names, ignoring the rest",
				"limit", maxMinClientEntries)
			return out
		}
		if len(entry) > maxMinClientLen {
			// Log the LENGTH, never the value: this is the one place a
			// pasted-wrong env could otherwise put megabytes in the log.
			log.Warn("MIN_CLIENT_VERSIONS: skipping over-long entry",
				"limit", maxMinClientLen, "length", len(entry))
			continue
		}

		name, version, found := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		version = strings.TrimSpace(version)
		if !found || name == "" || version == "" {
			log.Warn("MIN_CLIENT_VERSIONS: skipping malformed entry", "entry", entry)
			continue
		}

		out[name] = version
	}

	return out
}
