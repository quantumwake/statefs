// access.go — the access views (RFC-0039 §6.3, "Access views"), and the
// one rule that both they and the ticket use.
//
//	GET /api/v1/tenant/access/seat?username=&cursor=&limit=
//	    every namespace the seat reaches (view A of the home console)
//	GET /api/v1/tenant/access/namespace?namespace=&cursor=&limit=
//	    every seat that reaches the namespace (view C)
//
// Each item names the effective access, the ticket's kinds, and every
// route: owner, administrator, sponsor, a pin open to the organization, a
// direct grant, a team grant. A route that does not count is listed with
// replaced: true (a team grant under a direct row, rule 3).
//
// There is no second rule set. seatAccess, needsGrant and sponsorFor are
// the ticket's own rule (handleTicket calls them too), the effective grant
// comes from the view statefs_effective_grant, and the kinds come from the
// namespace rules through ForWriter, as in ticketKinds.
//
// Readers (ruled 2026-12-18), as for the grants list: an administrator
// with manage reads both for all; a seat reads the seat view for itself;
// an owner reads the namespace view of the namespaces it owns. Anything
// else is 404, the same answer as a name that does not exist. A namespace
// in the trash is not in either view.
package api

import (
	"net/http"
	"strconv"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// ── the one rule ────────────────────────────────────────────────────────

// needsGrant answers whether a seat must hold a grant (or a sponsorship)
// to reach a namespace: owned by another seat, or made by an application.
// A pin with no owner and no creator is open to the organization.
func needsGrant(owner *string, createdByApp bool, membershipID string) bool {
	if owner != nil {
		return *owner != membershipID
	}

	return createdByApp
}

// sponsorFor answers the sponsorship a seat holds on a namespace's owner:
// "read", "own", or "" when it sponsors nothing there.
func sponsorFor(owner *string, membershipID, ownerSponsor, sponsorAccess string) string {
	if owner == nil || membershipID == "" || *owner == membershipID || ownerSponsor != membershipID {
		return ""
	}

	if sponsorAccess != "read" && sponsorAccess != "own" {
		return ""
	}

	return sponsorAccess
}

// seatAccess is what a seat may do on a namespace of its own tenant:
// write, read, or "". An administrator and a seat on a pin that needs no
// grant write. Else a sponsorship gives what it gives, and the effective
// grant can give more, never less. sponsor and grant are reads; each runs
// only when the answer needs it, so the ticket's hot path stays as it was.
func seatAccess(gated, admin bool, sponsor func() string, grant func() (string, error)) (string, error) {
	if !gated || admin {
		return ticket.VerbWrite, nil
	}

	access := sponsor()
	if access == ticket.VerbWrite {
		return access, nil
	}

	granted, err := grant()
	if err != nil {
		return "", err
	}

	if access == "" || granted == ticket.VerbWrite {
		return granted, nil
	}

	return access, nil
}

// ── the answer ──────────────────────────────────────────────────────────

type accessRoute struct {
	Type     string   `json:"type"`
	Team     string   `json:"team,omitempty"`
	Via      string   `json:"via,omitempty"`
	Access   string   `json:"access"`
	Kinds    []string `json:"kinds,omitempty"`
	Replaced bool     `json:"replaced"`
}

type accessEffective struct {
	Access string   `json:"access"`
	Kinds  []string `json:"kinds"` // the ticket's; null = no rules, no limit
}

type accessItem struct {
	Namespace   string `json:"namespace,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Kind        string `json:"kind,omitempty"`
	Owner       string `json:"owner,omitempty"`

	Username   string `json:"username,omitempty"`
	MemberKind string `json:"member_kind,omitempty"`
	IsAdmin    bool   `json:"is_admin,omitempty"`

	Effective accessEffective `json:"effective"`
	Routes    []accessRoute   `json:"routes"`
}

// writeKinds keeps the kinds of a write grant. A read grant has none.
func writeKinds(access string, kinds []string) []string {
	if access != ticket.VerbWrite || len(kinds) == 0 {
		return nil
	}

	return kinds
}

// factRoutes lists every route of one fact, in the ticket's order.
func factRoutes(f postgres.AccessFact) []accessRoute {
	var out []accessRoute
	if f.Owner != nil && *f.Owner == f.MembershipID {
		out = append(out, accessRoute{Type: "owner", Access: ticket.VerbWrite})
	}

	if f.IsAdmin {
		out = append(out, accessRoute{Type: "admin", Access: ticket.VerbWrite})
	}

	if f.Owner == nil && !f.CreatedByApp {
		out = append(out, accessRoute{Type: "operator_pin", Access: ticket.VerbWrite})
	}

	if sp := sponsorFor(f.Owner, f.MembershipID, f.OwnerSponsor, f.OwnerSponsorAccess); sp != "" {
		out = append(out, accessRoute{Type: "sponsor", Via: f.OwnerUsername, Access: sponsorGrant(sp)})
	}

	if f.Direct != nil {
		out = append(out, accessRoute{Type: "direct", Access: f.Direct.Access, Kinds: writeKinds(f.Direct.Access, f.Direct.Kinds)})
	}

	for _, t := range f.Teams {
		out = append(out, accessRoute{Type: "team", Team: t.Team, Access: t.Access, Kinds: writeKinds(t.Access, t.Kinds), Replaced: f.Direct != nil})
	}

	return out
}

// factItem applies the ticket's rule to one fact. ok is false when the
// seat does not reach the namespace.
func factItem(f postgres.AccessFact) (accessItem, bool) {
	gated := needsGrant(f.Owner, f.CreatedByApp, f.MembershipID)
	access, _ := seatAccess(gated, f.IsAdmin,
		func() string {
			return sponsorGrant(sponsorFor(f.Owner, f.MembershipID, f.OwnerSponsor, f.OwnerSponsorAccess))
		},
		func() (string, error) { return grantAccess(f.Effective.Access, f.Effective.HasAccess()), nil })
	if access == "" {
		return accessItem{}, false
	}

	eff := accessEffective{Access: access}
	if access == ticket.VerbWrite && f.Rules != nil {
		eff.Kinds = f.Rules.ForWriter(writeKinds(f.Effective.Access, f.Effective.Kinds))
	}

	return accessItem{Effective: eff, Routes: factRoutes(f)}, true
}

// grantAccess is GrantFor's answer from a view row: its access, or "".
func grantAccess(access string, has bool) string {
	if !has {
		return ""
	}

	return access
}

// ── the routes ──────────────────────────────────────────────────────────

// accessPaging reads ?cursor= and ?limit=. A bad limit is the default.
func accessPaging(r *http.Request) (string, int) {
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil {
		limit = 0
	}

	return r.URL.Query().Get("cursor"), limit
}

// pageItems applies the rule to each fact of a page and keeps what the
// seat reaches. The store's reach is the same rule, so a fact the rule
// drops is a defect there; it is dropped here so the answer stays true.
// name fills the fields of one view. An empty page is [], never null.
func pageItems(facts []postgres.AccessFact, name func(*accessItem, postgres.AccessFact)) []accessItem {
	items := []accessItem{}
	for _, f := range facts {
		item, reached := factItem(f)
		if !reached {
			continue
		}

		name(&item, f)
		items = append(items, item)
	}

	return items
}

func writeAccessPage(w http.ResponseWriter, items []accessItem, next string) {
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "next": next})
}

// handleSeatAccess: GET /api/v1/tenant/access/seat (view A).
func (s *Server) handleSeatAccess(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActorCap(w, r, auth.CapRead, false)
	if !ok {
		return
	}

	username := r.URL.Query().Get("username")
	if username == "" {
		username = a.Username
	}

	if username != a.Username && !tenantAdminPower(a) {
		writeError(w, http.StatusNotFound, "no such seat")
		return
	}

	m, ok := s.memberOf(w, r, a, username, liveSeatOnly)
	if !ok {
		return
	}

	cursor, limit := accessPaging(r)
	page, err := s.identity.SeatAccess(r.Context(), a.tenant.ID, m.ID, cursor, limit)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	writeAccessPage(w, pageItems(page.Facts, func(it *accessItem, f postgres.AccessFact) {
		it.Namespace, it.DisplayName, it.Kind, it.Owner = f.Namespace, f.DisplayName, f.NamespaceKind, f.OwnerUsername
	}), page.Next)
}

// handleNamespaceAccess: GET /api/v1/tenant/access/namespace (view C).
func (s *Server) handleNamespaceAccess(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActorCap(w, r, auth.CapRead, false)
	if !ok {
		return
	}

	ns := r.URL.Query().Get("namespace")
	pin, found, err := s.identity.NamespacePin(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	mine := pin.OwnerMembershipID != nil && *pin.OwnerMembershipID == a.MembershipID
	if !found || pin.TenantID != a.tenant.ID || (!mine && !tenantAdminPower(a)) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	trashed, err := s.namespaceTrashed(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if trashed {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	cursor, limit := accessPaging(r)
	page, err := s.identity.NamespaceAccess(r.Context(), a.tenant.ID, ns, cursor, limit)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	writeAccessPage(w, pageItems(page.Facts, func(it *accessItem, f postgres.AccessFact) {
		it.Username, it.MemberKind, it.IsAdmin = f.Username, f.MemberKind, f.IsAdmin
	}), page.Next)
}
