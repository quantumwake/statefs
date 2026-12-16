// allowedkinds.go — the rules for row kinds (RFC-0035).
//
// A namespace can have two lists: the kinds that everyone with write may
// write, and the kinds that need a grant. The directory joins them with
// the kinds of one account and puts the result in the ticket. The member
// compares each row with the ticket. statefs defines no kind itself: it
// only compares the names.
package cluster

import (
	"fmt"
	"slices"
)

// The limits of RFC-0035 §4.4. The ticket travels in a header on each
// request, so its list must stay small.
const (
	MaxAllowedKinds = 32
	MaxKindBytes    = 64
)

// AllowedKinds is the rule set of one namespace. No rule set (a nil
// pointer) means that all rows are accepted. A rule set with two empty
// lists means that no row is accepted.
type AllowedKinds struct {
	Everyone []string `json:"everyone"`
	ByGrant  []string `json:"by_grant"`
}

// Validate checks the two lists together: the limit is for both, and a
// kind is in one list only.
func (a AllowedKinds) Validate() error {
	return ValidateKinds(slices.Concat(a.Everyone, a.ByGrant))
}

// ForWriter answers the kinds that one account with write may write: the
// kinds for everyone, and the by_grant kinds that its grant names. A kind
// in the grant that is not in by_grant now gives nothing. The answer is
// never nil, because nil in a ticket means no limit.
func (a AllowedKinds) ForWriter(granted []string) []string {
	out := append([]string{}, a.Everyone...)
	for _, kind := range a.ByGrant {
		if slices.Contains(granted, kind) {
			out = append(out, kind)
		}
	}

	return out
}

// ValidateKinds checks one list of kinds: at most MaxAllowedKinds, each a
// valid name, and no name two times.
func ValidateKinds(kinds []string) error {
	if len(kinds) > MaxAllowedKinds {
		return fmt.Errorf("%d kinds is too many: the limit is %d", len(kinds), MaxAllowedKinds)
	}

	seen := map[string]bool{}
	for _, kind := range kinds {
		if err := validateKind(kind); err != nil {
			return err
		}

		if seen[kind] {
			return fmt.Errorf("the kind %q is there two times", kind)
		}

		seen[kind] = true
	}

	return nil
}

func validateKind(kind string) error {
	if kind == "" {
		return fmt.Errorf("a kind cannot be empty")
	}

	// The length comes first, so a message never repeats a very long kind.
	if len(kind) > MaxKindBytes {
		return fmt.Errorf("a kind has %d bytes: the limit is %d", len(kind), MaxKindBytes)
	}

	for _, r := range kind {
		if !isKindChar(r) {
			return fmt.Errorf("the kind %q has a character that is not allowed: use letters, digits and . _ - : /", kind)
		}
	}

	return nil
}

// isKindChar permits ASCII only. Two kinds that look the same on a screen
// are then the same kind, and no kind grows when JSON escapes it.
func isKindChar(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	case r == '.', r == '_', r == '-', r == ':', r == '/':
		return true
	}

	return false
}
