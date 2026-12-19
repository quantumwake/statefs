// teams.go — the effective grant of one seat on one namespace (RFC-0039).
//
// ResolveGrant has no I/O. The request path does not call it. The view
// statefs_effective_grant is the resolver, and this function is the
// oracle the view tests compare against. A direct row wins whole, so a
// direct "none" removes the team grants for that seat only. With no
// direct row, the teams combine. Rows sort by name, then access, then
// kinds, and a repeated name is folded, so the caller's order does not
// change the answer. The store's unique name makes a repeated name
// impossible there. Team names sort by byte order, the same order as
// COLLATE "C" in the view.
package cluster

import (
	"slices"
	"strings"
)

// Grant access values. A team grant is read or write. A direct grant may
// also be none, which is no access.
const (
	GrantRead  = "read"
	GrantWrite = "write"
	GrantNone  = "none"
)

// GrantSourceDirect is the source of a direct row, including access none.
const GrantSourceDirect = "direct"

// DirectGrant is one statefs_grant row. Exists is false when the seat has
// no direct row. Access none is a row: it wins, and it gives no access.
type DirectGrant struct {
	Exists bool
	Access string
	Kinds  []string
}

// TeamGrant is one team's grant on the namespace. The oracle is given
// only rows whose incarnation matches the pin and whose team is in the
// seat's tenant.
type TeamGrant struct {
	Name   string
	Access string
	Kinds  []string
}

// EffectiveGrant is what the seat holds from grants. Access is read, write,
// or empty. Empty means no grant access. Source is "direct", or the team
// names in alphabetical order. Source is nil when nothing applied.
type EffectiveGrant struct {
	Access string
	Kinds  []string
	Source []string
}

// HasAccess reports whether the grant lets the seat read the namespace.
// A direct none does not.
func (g EffectiveGrant) HasAccess() bool {
	return g.Access == GrantRead || g.Access == GrantWrite
}

// ResolveGrant applies RFC-0039 §6.3 rules 3 to 5. Rules 1, 2, 6 and 7
// stay with the caller: owner, administrator, sponsor and operator-made
// pins are not grants, and ForWriter still filters kinds.
func ResolveGrant(direct DirectGrant, teams []TeamGrant) EffectiveGrant {
	if direct.Exists {
		out := EffectiveGrant{Source: []string{GrantSourceDirect}}
		if direct.Access == GrantWrite {
			out.Access = GrantWrite
			out.Kinds = append([]string{}, direct.Kinds...)
		}

		if direct.Access == GrantRead {
			out.Access = GrantRead
		}

		return out
	}

	ordered := append([]TeamGrant(nil), teams...)
	slices.SortFunc(ordered, func(a, b TeamGrant) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}

		if c := strings.Compare(a.Access, b.Access); c != 0 {
			return c
		}

		return slices.Compare(a.Kinds, b.Kinds)
	})

	var names, kinds []string
	seenName := map[string]bool{}
	seenKind := map[string]bool{}
	write := false
	for _, team := range ordered {
		if team.Name == "" {
			continue
		}

		if team.Access != GrantRead && team.Access != GrantWrite {
			continue
		}

		if !seenName[team.Name] {
			seenName[team.Name] = true
			names = append(names, team.Name)
		}

		if team.Access != GrantWrite {
			continue
		}

		write = true
		for _, kind := range team.Kinds {
			if kind == "" || seenKind[kind] {
				continue
			}

			seenKind[kind] = true
			kinds = append(kinds, kind)
		}
	}

	if len(names) == 0 {
		return EffectiveGrant{}
	}

	out := EffectiveGrant{Source: names, Access: GrantRead}
	if write {
		out.Access = GrantWrite
		out.Kinds = kinds
	}

	return out
}
