package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// The client floor. GET /api/v1/version
// publishes min_clients, and a client compares itself with it. A parley that
// is older than its floor does not know to do that, so the directory refuses
// it too: a request with "User-Agent: parley/<v>", with <v> below
// min_clients.parley, gets 426 client_too_old and the commands that upgrade.
//
// What is never refused:
//   - the version route, the liveness and readiness routes, and a CORS
//     preflight: a client must always learn its floor;
//   - a request with no parley user agent: the directory cannot tell its
//     version, and a refusal would stop every other client;
//   - a version, or a floor, that does not parse as x.y.z: a development
//     build or a typo in the floor never locks a client out.
//
// The floor is read once, when Handler is called, from MinClientVersions.
// A change of the floor is a change of the values and a restart, with no new
// image.

// floorClient is the one client that the directory refuses below its floor.
const floorClient = "parley"

// maxClientVersionLen bounds the version text that is parsed from a
// User-Agent, which the network sets. A longer one is not a version.
const maxClientVersionLen = 64

// floorUpgrade is the "upgrade" list of a refusal: the commands that make
// parley current. `parley upgrade` exists from parley 0.10.0; the others
// work for each version.
var floorUpgrade = []string{
	"parley upgrade",
	"curl -fsSL https://raw.githubusercontent.com/quantumwake/parley/main/install.sh | sh",
	"claude plugin update parley@parley",
}

// tooOld is the body of a 426 refusal.
type tooOld struct {
	Error   string   `json:"error"`
	Client  string   `json:"client"`
	Version string   `json:"version"`
	Min     string   `json:"min"`
	Message string   `json:"message"`
	Upgrade []string `json:"upgrade"`
}

// clientFloor wraps next with the refusal of a parley below its floor. With
// no floor for parley, or a floor that does not parse, it answers next as it
// is: nothing is refused.
func (s *Server) clientFloor(next http.Handler) http.Handler {
	raw, ok := s.MinClientVersions[floorClient]
	if !ok {
		return next
	}
	floor, ok := parseVersion(raw)
	if !ok {
		s.log.Warn("MIN_CLIENT_VERSIONS: the floor of parley is not a version x.y.z; no parley is refused",
			"floor", raw)
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isProbe(r) {
			next.ServeHTTP(w, r)
			return
		}
		text, ok := userAgentVersion(r.Header.Get("User-Agent"), floorClient)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		v, ok := parseVersion(text)
		if !ok || !v.less(floor) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusUpgradeRequired, tooOld{
			Error:   "client_too_old",
			Client:  floorClient,
			Version: text,
			Min:     raw,
			Message: tooOldMessage(text, raw),
			Upgrade: floorUpgrade,
		})
	})
}

// tooOldMessage is the refusal in plain text. An older parley prints only
// this, so it names the commands too.
func tooOldMessage(version, floor string) string {
	return fmt.Sprintf("parley %s is older than %s, the oldest version that this directory accepts. "+
		"Upgrade parley, then try again: %s (or, from parley 0.10.0, %s). "+
		"In Claude Code, then run: %s.",
		version, floor, floorUpgrade[1], floorUpgrade[0], floorUpgrade[2])
}

// isProbe reports whether r is a request that no client rule may stop: the
// CORS preflight, liveness, readiness and the version route.
func isProbe(r *http.Request) bool {
	if r.Method == http.MethodOptions {
		return true
	}
	switch r.URL.Path {
	case "/health", "/readyz", "/api/v1/version":
		return true
	}
	return false
}

// userAgentVersion answers the version of client in a User-Agent whose first
// product is "<client>/<version>", as in "parley/0.10.0 (darwin; arm64)".
// Another first product, or none, answers false.
func userAgentVersion(ua, client string) (string, bool) {
	first, _, _ := strings.Cut(strings.TrimSpace(ua), " ")
	name, version, found := strings.Cut(first, "/")
	if !found || name != client || version == "" || len(version) > maxClientVersionLen {
		return "", false
	}
	return version, true
}

// version is a semantic version: major.minor.patch and the identifiers of a
// pre-release. Build metadata is not kept: it has no order.
type version struct {
	core [3]uint64
	pre  []string
}

// parseVersion reads "x.y.z", with an optional "v" before it, an optional
// "-pre.release" and an optional "+build". Anything else answers false.
func parseVersion(text string) (version, bool) {
	var v version
	text = strings.TrimPrefix(text, "v")
	text, _, _ = strings.Cut(text, "+")
	core, pre, hasPre := strings.Cut(text, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		// ParseUint in base 10 takes digits only: no sign, no "_".
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return v, false
		}
		v.core[i] = n
	}
	if !hasPre {
		return v, true
	}
	ids := strings.Split(pre, ".")
	for _, id := range ids {
		if !preIdentifier(id) {
			return v, false
		}
	}
	v.pre = ids
	return v, true
}

// less reports whether v comes before o in the order of semantic versions:
// the core numbers first; then a pre-release before its release; then the
// pre-release identifiers one by one.
func (v version) less(o version) bool {
	for i := range v.core {
		if v.core[i] != o.core[i] {
			return v.core[i] < o.core[i]
		}
	}
	if len(v.pre) == 0 || len(o.pre) == 0 {
		return len(v.pre) > 0 && len(o.pre) == 0
	}
	for i := 0; i < len(v.pre) && i < len(o.pre); i++ {
		if v.pre[i] == o.pre[i] {
			continue
		}
		return preLess(v.pre[i], o.pre[i])
	}
	return len(v.pre) < len(o.pre)
}

// preLess orders two pre-release identifiers that differ: numbers by value
// and before words, words by their bytes.
func preLess(a, b string) bool {
	an, bn := allDigits(a), allDigits(b)
	switch {
	case an && bn:
		if len(a) != len(b) {
			return len(a) < len(b)
		}
		return a < b
	case an:
		return true
	case bn:
		return false
	}
	return a < b
}

// preIdentifier reports whether id is one identifier of a pre-release:
// letters, digits and "-", at least one.
func preIdentifier(id string) bool {
	if id == "" {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '-') {
			return false
		}
	}
	return true
}

// allDigits reports whether p is one or more ASCII digits.
func allDigits(p string) bool {
	if p == "" {
		return false
	}
	for _, c := range p {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
