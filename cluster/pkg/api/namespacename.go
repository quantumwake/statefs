// namespacename.go is the directory's wall on what a namespace may be
// called (security review 2026-09-25, SR-39). A name is born here — at
// create, at the application's create, and at resolve's first-writer-wins
// pin — and then travels three ways nothing else re-checks: into the
// member admin URLs the directory builds with the cluster token attached
// (delete, cordon, durability, index declaration), into the engine's
// filesystem paths on every member, and into the glob the engine runs on
// a fork truncation. Length was the only check before this file. A name
// such as "victim#x" was accepted, owned by its creator, and on delete
// became `DELETE <member>/admin/namespace/victim` once Go dropped the
// fragment — another tenant's namespace, removed with the fleet
// credential by a bearer that owned only its own.
//
// The rule is an allowlist, not a denylist, so the next transport does
// not need its own. Letters, digits and . _ - : @ cover every name the
// clients mint (UUIDs, "tenant.ns", labels); "." and ".." are refused as
// whole names. The member URLs are escaped as well (memberAdminURL), so a
// name that predates this wall still cannot rewrite a path.
package api

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
)

// maxNamespaceNameBytes matches the engine's MaxNamespaceNameBytes: one
// path component.
const maxNamespaceNameBytes = 255

// validateNamespaceName answers nil for a name the directory will pin, or
// the reason it will not. Cheap and allocation-free on the good path.
func validateNamespaceName(name string) error {
	switch {
	case name == "":
		return fmt.Errorf("namespace is empty")
	case len(name) > maxNamespaceNameBytes:
		return fmt.Errorf("namespace is %d bytes, over %d", len(name), maxNamespaceNameBytes)
	case name == "." || name == "..":
		return fmt.Errorf("namespace %q is not a name", name)
	}

	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '-', c == ':', c == '@':
		default:
			return fmt.Errorf("namespace may hold only letters, digits and . _ - : @ (byte %d is %q)", i, rune(c))
		}
	}

	return nil
}

// refuseBadNamespaceName writes the 400 and answers true when the name is
// refused, so a handler reads `if s.refuseBadNamespaceName(w, ns) { return }`.
func (s *Server) refuseBadNamespaceName(w http.ResponseWriter, name string) bool {
	if err := validateNamespaceName(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return true
	}

	return false
}

// refuseChosenID is the entropy rule for a CLIENT-chosen id.
// It runs after the allowlist, for tenant bearers
// and applications: the operator (the cluster token, or dev mode's open
// plane) may still name a namespace, since the operator names its own
// rigs and drills, and the rule guards against a tenant guessing another
// tenant's handle, not against the operator.
func (s *Server) refuseChosenID(w http.ResponseWriter, name string) bool {
	if s.ChosenIDs == ChosenIDsAny {
		return false
	}

	if err := validateNamespaceIDEntropy(name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return true
	}

	return false
}

// memberAdminURL is the ONE way a namespace enters a member's admin path:
// `<control>/admin/<verb>/<escaped namespace>`. The escape is the second
// wall behind validateNamespaceName — a pin that predates the wall, or a
// future rule that admits more, still cannot carry a "/", "?" or "#" into
// the member's route.
func memberAdminURL(controlURL, verb, namespace string) string {
	return strings.TrimRight(controlURL, "/") + "/admin/" + verb + "/" + url.PathEscape(namespace)
}

// The rule: a namespace id
// is minted by the server, and a client may supply one only if it passes an
// entropy check. An id is a capability handle as much as a
// name — it is what a grant, a ticket and the admin fan-out all key on —
// so a guessable one ("tenant.ns", "alice-1") invites the exact class of
// mistake SR-39 was. The rule, in order:
//
//   - a UUID (8-4-4-4-12 hex, any version) passes as it is: that is what
//     the server mints and what every client mints today;
//   - otherwise the id must be at least minRandomIDLen characters and
//     its Shannon estimate must reach minRandomIDBits: 22 characters of
//     base62 come to about 130 bits, a 22-character word to far less.
//
// The reason is written into the refusal so a caller learns to omit the
// field rather than pad it.
const (
	minRandomIDLen  = 22
	minRandomIDBits = 96.0
)

// ChosenIDPolicy is Server.ChosenIDs.
type ChosenIDPolicy int

const (
	// ChosenIDsMinted: the default rule — a client's id
	// must be a UUID or as random, else the server mints one.
	ChosenIDsMinted ChosenIDPolicy = iota
	// ChosenIDsAny: any allowlisted id, for test rigs that predate the rule.
	ChosenIDsAny
)

// validateNamespaceIDEntropy answers nil for an id the server would have
// been happy to mint, or the reason it looks chosen rather than random.
func validateNamespaceIDEntropy(id string) error {
	if isUUID(id) {
		return nil
	}

	if len(id) < minRandomIDLen {
		return fmt.Errorf("a namespace id is minted by the server; omit it, or supply a UUID or at least %d random characters", minRandomIDLen)
	}

	if bits := shannonBits(id); bits < minRandomIDBits {
		return fmt.Errorf("a namespace id is minted by the server; omit it, or supply a UUID or at least %d random characters (this one looks chosen, not random)", minRandomIDLen)
	}

	return nil
}

// isUUID answers whether id is 8-4-4-4-12 hex digits, any version.
func isUUID(id string) bool {
	if len(id) != 36 {
		return false
	}

	for i := 0; i < len(id); i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
				return false
			}
		}
	}

	return true
}

// shannonBits is the Shannon entropy of the byte distribution times the
// length: an estimate of how many bits of randomness the id carries. It
// flatters short repetitive strings a little and never the other way, so
// it is used only as a floor.
func shannonBits(s string) float64 {
	if s == "" {
		return 0
	}

	var counts [256]int
	for i := 0; i < len(s); i++ {
		counts[s[i]]++
	}

	n := float64(len(s))
	var h float64
	for _, c := range counts {
		if c == 0 {
			continue
		}

		p := float64(c) / n
		h -= p * math.Log2(p)
	}

	return h * n
}
