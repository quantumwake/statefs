// teamname.go — the one spelling of a team name (RFC-0039).
//
// A team name is trimmed and stored in NFC. The name direct is refused
// in any case, because that word is the direct-grant source. A control
// character or a format character is refused. The store and the check
// use this same rule.
package cluster

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// CanonicalTeamName returns the stored form of a team name. ok false
// means the name is refused.
func CanonicalTeamName(name string) (string, bool) {
	name = norm.NFC.String(strings.TrimSpace(name))
	if name == "" || strings.EqualFold(name, GrantSourceDirect) {
		return "", false
	}

	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", false
		}
	}

	return name, true
}
