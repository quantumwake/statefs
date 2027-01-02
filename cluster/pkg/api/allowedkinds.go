// allowedkinds.go — the rules for row kinds (RFC-0035): an administrator
// sets which kinds a namespace accepts, and which accounts may write the
// by_grant kinds. The ticket route joins the two lists (ticketKinds), and
// the member enforces the result.
//
// These routes do NOT follow the lifecycle rule of durability, cordon and
// indexes. An owner is refused here, with each capability. An agent owns
// the namespaces that it makes, so an owner who could set the rules could
// give itself each kind.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// kindsAdminOnly is the one refusal for everyone who is not an
// administrator: an owner, a sponsor, a grantee or an application.
const kindsAdminOnly = "only a tenant administrator or the operator may set allowed kinds"

// handleAllowedKindsPut: PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds
// {"everyone": [...], "by_grant": [...]} — replaces the rules. The two
// lists are required, because a missing list is more likely a mistake than
// a wish to refuse all rows. A list can be empty.
func (s *Server) handleAllowedKindsPut(w http.ResponseWriter, r *http.Request) {
	by, ok := s.kindRulesPlane(w, r)
	if !ok {
		return
	}

	var req cluster.AllowedKinds
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil || req.Everyone == nil || req.ByGrant == nil {
		writeError(w, http.StatusBadRequest, "body must be {everyone: [kinds], by_grant: [kinds]}")
		return
	}

	if err := req.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	s.setAllowedKinds(w, r, by, &req)
}

// handleAllowedKindsDelete: DELETE .../allowed-kinds — removes the rules,
// so all rows are accepted again. It is not an error when there are none.
func (s *Server) handleAllowedKindsDelete(w http.ResponseWriter, r *http.Request) {
	by, ok := s.kindRulesPlane(w, r)
	if !ok {
		return
	}

	s.setAllowedKinds(w, r, by, nil)
}

// kindRulesChange is one permitted change of the rules: on which namespace,
// in which tenant ("" = the operator, in each tenant), and who does it.
type kindRulesChange struct {
	ns, tenantID, who string
}

// setAllowedKinds stores the rules (nil = none), records who did it, and
// answers the rules as they are now.
func (s *Server) setAllowedKinds(w http.ResponseWriter, r *http.Request, by kindRulesChange, rules *cluster.AllowedKinds) {
	err := s.scopes.SetAllowedKinds(r.Context(), by.ns, by.tenantID, rules)
	if errors.Is(err, postgres.ErrNamespaceNotPinned) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	what := "set"
	if rules == nil {
		what = "removed"
	}

	s.RecordEvent("warn", "", "namespace-allowed-kinds", "namespace "+by.ns+" allowed kinds "+what+" by "+by.who)
	s.logChange(r, "namespace allowed kinds "+what, s.namespaceChanger(r), "namespace", by.ns, "rules", rules)
	writeJSON(w, http.StatusOK, map[string]any{"namespace": by.ns, "allowed_kinds": rules})
}

// kindRulesPlane admits the two callers who may set the rules: the operator
// and a tenant administrator with manage, in the tenant of the namespace.
// Refusals are already written to w.
func (s *Server) kindRulesPlane(w http.ResponseWriter, r *http.Request) (by kindRulesChange, ok bool) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) {
		return by, false
	}

	by = kindRulesChange{ns: r.PathValue("ns"), who: callerName(auth.Identity{})}
	if claims != nil {
		by, ok = s.kindRulesAdmin(w, r, by.ns)
	}

	return by, ok && !s.refuseIfTrashed(w, r, by.ns)
}

// kindRulesAdmin checks a bearer: an admin seat with manage first, so a
// member learns nothing about the namespace, then the tenant wall on the
// pin itself (never on the scope, which the owner can edit).
func (s *Server) kindRulesAdmin(w http.ResponseWriter, r *http.Request, ns string) (by kindRulesChange, ok bool) {
	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if ok && s.answerSeat(w, r) {
		return by, false
	}

	if !ok || s.identity == nil || !id.IsAdmin || !id.Can(auth.CapManage) {
		writeError(w, http.StatusForbidden, kindsAdminOnly)
		return by, false
	}

	tenantID, _, found, err := s.identity.NamespaceOwner(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return by, false
	}

	// An empty tenant means the operator in the store, so it never passes
	// here.
	if !found || tenantID == "" || tenantID != id.TenantID {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return by, false
	}

	return kindRulesChange{ns: ns, tenantID: tenantID, who: callerName(id)}, true
}

// callerName is how the log names who changed a kind rule: the operator has
// no identity, and an act_as token names the application too.
func callerName(id auth.Identity) string {
	if id.Username == "" {
		return "operator"
	}

	if id.Actor == "" {
		return id.Username
	}

	return id.Username + " (application " + id.Actor + ")"
}

// mayGrantKinds checks the kinds field of a grant request. The caller runs
// it only when the request has the field. An application is refused too:
// it is the administrator of its tenant on this route, but RFC-0035 leaves
// open whether an application may set kinds.
func (s *Server) mayGrantKinds(w http.ResponseWriter, a actor, access string, kinds []string) bool {
	tenantAdmin := a.IsAdmin && a.Can(auth.CapManage) && !a.clusterSeated()
	if !a.operator && !tenantAdmin {
		writeError(w, http.StatusForbidden, kindsAdminOnly)
		return false
	}

	if access != ticket.VerbWrite && len(kinds) > 0 {
		writeError(w, http.StatusBadRequest, "kinds need access write: a read grant has no kinds")
		return false
	}

	if err := cluster.ValidateKinds(kinds); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}

	return true
}

// putGrant stores a grant. No kinds field in the request (nil) keeps the
// kinds that a write grant has; an empty list removes them. A read grant
// has no kinds, so access read always removes them.
func (s *Server) putGrant(ctx context.Context, membershipID, ns, access string, kinds *[]string, createdBy *string) error {
	if kinds == nil {
		return s.identity.UpsertGrant(ctx, membershipID, ns, access, createdBy)
	}

	return s.identity.UpsertGrantKinds(ctx, membershipID, ns, access, *kinds, createdBy)
}

// ticketKinds answers the kinds for a ticket: nil = no limit, because the
// ticket does not write or the namespace has no rules. Owners and
// administrators need no grant for access. A by_grant kind still comes
// from the seat's effective write grant, including a team grant, so this
// does not look at who they are.
//
// An error must stop the mint: a ticket with no list allows everything.
func (s *Server) ticketKinds(ctx context.Context, membershipID, ns string, verbs []string) ([]string, error) {
	if !slices.Contains(verbs, ticket.VerbWrite) {
		return nil, nil
	}

	rules, granted, err := s.identity.KindsFor(ctx, membershipID, ns)
	if err != nil || rules == nil {
		return nil, err
	}

	return rules.ForWriter(granted), nil
}
