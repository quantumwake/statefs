// access.go — the access views (RFC-0039 §6.3, "Access views"), and the
// one rule that both they and the ticket use.
//
//	GET /api/v1/tenant/access/seat?username=&cursor=&limit=
//	    every namespace the seat reaches (view A of the home console)
//	GET /api/v1/tenant/access/namespace?namespace=&username=&cursor=&limit=
//	    every seat that reaches the namespace (view C); username keeps one
//
// Each item names the effective access, the ticket's kinds, and every
// route: owner, administrator, sponsor, a pin open to the organization, a
// direct grant, a team grant. A route that does not count is listed with
// replaced: true (a team grant under a direct row, rule 3).
//
// One rule. The access decision is cluster.SeatAccess (with NeedsGrant
// and SponsorFor), which handleTicket calls too; the effective grant comes
// from the view statefs_effective_grant; the kinds come from the namespace
// rules through ForWriter, as in ticketKinds. The store chooses a page's
// pairs with SQL that restates the ticket's reach for speed (seatReach,
// namespaceReach); TestAccessViewsMatchStoreReads and
// TestAccessViewsRandomWorlds prove it equal to the rule on the one-pair
// reads.
//
// The views describe the SEAT, not a token: an act_as token or a
// sponsored agent whose sponsor is away can be refused at the ticket while
// the view lists what the seat itself reaches.
//
// Readers (ruled 2026-12-18), as for the grants list: an administrator
// with manage reads both for all; a seat reads the seat view for itself;
// an owner reads the namespace view of the namespaces it owns. Anything
// else is 404, the same answer as a name that does not exist. A namespace
// in the trash is not in either view.
package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/ticket"
)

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

	if sp := cluster.SponsorFor(f.Owner, f.MembershipID, f.OwnerSponsor, f.OwnerSponsorAccess); sp != "" {
		out = append(out, accessRoute{Type: "sponsor", Via: f.OwnerUsername, Access: cluster.SponsorGrant(sp)})
	}

	if f.Direct != nil {
		out = append(out, accessRoute{Type: "direct", Access: f.Direct.Access, Kinds: writeKinds(f.Direct.Access, f.Direct.Kinds)})
	}

	for _, t := range f.Teams {
		out = append(out, accessRoute{Type: "team", Team: t.Team, Access: t.Access, Kinds: writeKinds(t.Access, t.Kinds), Replaced: f.Direct != nil})
	}

	return out
}

// factItem applies the rule to one fact. ok is false when the seat does
// not reach the namespace. effective.kinds is the ticket's list for a write
// item on a namespace with rules; it is null for a read item (a read
// ticket has no kinds) and when the namespace has no rules (no limit).
func factItem(f postgres.AccessFact) (accessItem, bool) {
	access := f.Access()
	if access == "" {
		return accessItem{}, false
	}

	eff := accessEffective{Access: access}
	if access == ticket.VerbWrite && f.Rules != nil {
		eff.Kinds = f.Rules.ForWriter(writeKinds(f.Effective.Access, f.Effective.Kinds))
	}

	return accessItem{Effective: eff, Routes: factRoutes(f)}, true
}

// ── the routes ──────────────────────────────────────────────────────────

// accessPaging reads ?cursor= and ?limit=. A bad limit is the default
// (the store bounds it). A cursor that is not valid UTF-8, or that holds a
// NUL, is refused with 400: no name can hold it, and the database would
// answer it with an error.
func accessPaging(w http.ResponseWriter, r *http.Request) (string, int, bool) {
	cursor, ok := nameParam(w, r, "cursor")
	if !ok {
		return "", 0, false
	}

	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil {
		limit = 0
	}

	return cursor, limit, true
}

// nameParam reads a query value that names something (a username, a
// namespace, a cursor). One that is not valid UTF-8, or that holds a NUL,
// is refused with 400: no name can hold it, and the database would answer
// it with an error. A query with a malformed escape (%zz) is refused too:
// URL.Query drops such a pair, so the value would read as empty and the
// view would answer as if no filter were given.
func nameParam(w http.ResponseWriter, r *http.Request, key string) (string, bool) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "the query is not valid: "+err.Error())
		return "", false
	}

	v := values.Get(key)
	if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
		writeError(w, http.StatusBadRequest, key+" is not a name")
		return "", false
	}

	return v, true
}

// noSuchSeat is the one answer for each seat the caller may not read or
// that is not there, so the text tells nothing about other tenants.
const noSuchSeat = "no such seat"

// liveSeatNamed is memberOf with one 404 text: an unknown name, a seat of
// another tenant, a name an application may not use, and a retired seat
// all answer "no such seat" (the ruling: the same answer as a name that
// does not exist). A store error is 500.
func (s *Server) liveSeatNamed(w http.ResponseWriter, r *http.Request, a actor, username string) (postgres.Membership, bool) {
	id, ok, err := s.identity.IdentityByUsername(r.Context(), username)
	if err != nil {
		s.writeInternal(w, r, err)
		return postgres.Membership{}, false
	}

	if !ok || s.applicationMayNameIdentity(r.Context(), a, id) != nil {
		writeError(w, http.StatusNotFound, noSuchSeat)
		return postgres.Membership{}, false
	}

	m, ok, err := s.identity.MembershipOf(r.Context(), id.ID, a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return postgres.Membership{}, false
	}

	if !ok || m.RetiredAt != nil {
		writeError(w, http.StatusNotFound, noSuchSeat)
		return postgres.Membership{}, false
	}

	return m, true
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

	username, ok := nameParam(w, r, "username")
	if !ok {
		return
	}

	// The cursor is checked after the names and before the right to read,
	// in the same place as on the namespace view.
	cursor, limit, ok := accessPaging(w, r)
	if !ok {
		return
	}

	if username == "" && a.operator {
		writeError(w, http.StatusBadRequest, "operator calls must name username")
		return
	}

	if username == "" {
		username = a.Username
	}

	if username != a.Username && !tenantAdminPower(a) {
		writeError(w, http.StatusNotFound, noSuchSeat)
		return
	}

	m, ok := s.liveSeatNamed(w, r, a, username)
	if !ok {
		return
	}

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

	ns, ok := nameParam(w, r, "namespace")
	if !ok {
		return
	}

	only, ok := nameParam(w, r, "username")
	if !ok {
		return
	}

	// The cursor is checked with the other names, before the right to read,
	// so a bad one answers 400 to every caller, as a bad username does.
	cursor, limit, ok := accessPaging(w, r)
	if !ok {
		return
	}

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

	page, err := s.identity.NamespaceAccess(r.Context(), a.tenant.ID, ns, only, cursor, limit)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	writeAccessPage(w, pageItems(page.Facts, func(it *accessItem, f postgres.AccessFact) {
		it.Username, it.MemberKind, it.IsAdmin = f.Username, f.MemberKind, f.IsAdmin
	}), page.Next)
}
