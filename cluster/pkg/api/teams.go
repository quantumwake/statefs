// teams.go — team routes (RFC-0039 step 2).
//
// Each route asks TeamManagePolicy.May. It does not read is_admin or
// manage for a team action. The bearer is of the organization. The
// tenant comes from the token. An application never reaches these
// handlers: the team routes are absent from clusterSeatRoutes.
//
// Rule 8 sits on the direct-grant routes. When a team grants the
// namespace, only an administrator with manage, or the operator, may
// change the direct row. The refusal names the team.
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// teamView is one team in the list. Counts are the lengths of the arrays.
type teamView struct {
	Name       string                     `json:"name"`
	CreatedAt  time.Time                  `json:"created_at"`
	SeatCount  int                        `json:"seat_count"`
	GrantCount int                        `json:"grant_count"`
	Seats      []string                   `json:"seats"`
	Grants     []postgres.TeamGrantRecord `json:"grants"`
}

func (s *Server) teamPolicy() cluster.TeamManagePolicy {
	return cluster.AdminOnly{}
}

func teamCaller(a actor) cluster.TeamCaller {
	return cluster.TeamCaller{
		Operator:     a.operator,
		Admin:        a.IsAdmin,
		Manage:       a.Can(auth.CapManage),
		Application:  a.clusterSeated(),
		MembershipID: a.MembershipID,
		Username:     a.Username,
		Read:         a.Can(auth.CapRead),
		Write:        a.Can(auth.CapWrite),
		Own:          a.Can(auth.CapOwn),
	}
}

// allowTeam writes 403 when May refuses. true means the action may run.
func (s *Server) allowTeam(w http.ResponseWriter, a actor, subject cluster.TeamSubject, action string) bool {
	if err := s.teamPolicy().May(teamCaller(a), subject, action); err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return false
	}

	return true
}

// teamDoor admits a seat that holds read, and an administrator with
// manage. teamDoorCap is that rule, shared with the member list. May
// decides the action. An application is refused before this returns,
// because the route is not in clusterSeatRoutes.
func (s *Server) teamDoor(w http.ResponseWriter, r *http.Request) (actor, bool) {
	if !s.identityEnabled(w) {
		return actor{}, false
	}

	return s.actorForCap(w, r, teamDoorCap, false)
}

// handleTeams: GET lists teams. POST {name} makes one.
func (s *Server) handleTeams(w http.ResponseWriter, r *http.Request) {
	a, ok := s.teamDoor(w, r)
	if !ok {
		return
	}

	if r.Method == http.MethodGet {
		s.listTeams(w, r, a)
		return
	}

	s.createTeam(w, r, a)
}

// listTeams answers every team for an operator or an administrator with
// manage. Any other seat sees the teams it is in. No teams is 200 and
// an empty list. 404 is a missing route, from an older directory.
func (s *Server) listTeams(w http.ResponseWriter, r *http.Request, a actor) {
	err := s.teamPolicy().May(teamCaller(a), cluster.TeamSubject{}, cluster.TeamRead)
	member := ""
	if err != nil {
		if !errors.Is(err, cluster.ErrTeamRead) {
			writeError(w, http.StatusForbidden, err.Error())
			return
		}

		member = a.MembershipID
	}

	recs, err := s.identity.ListTeams(r.Context(), a.tenant.ID, member)
	if s.writeTeamStore(w, r, err) {
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"teams": teamViews(recs)})
}

func (s *Server) createTeam(w http.ResponseWriter, r *http.Request, a actor) {
	if !s.allowTeam(w, a, cluster.TeamSubject{}, cluster.TeamCreate) {
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {name}")
		return
	}

	rec, err := s.identity.CreateTeam(r.Context(), a.tenant.ID, req.Name, a.createdBy())
	if s.writeTeamStore(w, r, err) {
		return
	}

	s.noteTeam(r, a, "team "+rec.Name+" created", "team created", "team", rec.Name)
	writeJSON(w, http.StatusOK, map[string]any{"team": teamViewOf(rec)})
}

// handleTeam: PATCH {name} renames. DELETE removes the team, its seats
// and its grants.
func (s *Server) handleTeam(w http.ResponseWriter, r *http.Request) {
	a, ok := s.teamDoor(w, r)
	if !ok {
		return
	}

	name := r.PathValue("name")
	if r.Method == http.MethodDelete {
		s.deleteTeam(w, r, a, name)
		return
	}

	s.renameTeam(w, r, a, name)
}

func (s *Server) renameTeam(w http.ResponseWriter, r *http.Request, a actor, name string) {
	if !s.allowTeam(w, a, cluster.TeamSubject{}, cluster.TeamRename) {
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {name}")
		return
	}

	if s.writeTeamStore(w, r, s.identity.RenameTeam(r.Context(), a.tenant.ID, name, req.Name)) {
		return
	}

	// The store kept the trimmed NFC form. The answer is that name.
	stored, _ := cluster.CanonicalTeamName(req.Name)
	s.noteTeam(r, a, "team "+name+" renamed to "+stored, "team renamed", "team", name, "name", stored)
	writeJSON(w, http.StatusOK, map[string]any{"name": stored})
}

func (s *Server) deleteTeam(w http.ResponseWriter, r *http.Request, a actor, name string) {
	if !s.allowTeam(w, a, cluster.TeamSubject{}, cluster.TeamDelete) {
		return
	}

	removed, err := s.identity.DeleteTeam(r.Context(), a.tenant.ID, name)
	if s.writeTeamStore(w, r, err) {
		return
	}

	if !removed {
		writeError(w, http.StatusNotFound, "team not found")
		return
	}

	s.noteTeam(r, a, "team "+name+" deleted", "team deleted", "team", name)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": name})
}

// handleTeamMember adds or removes a seat. The seat itself is refused,
// also when {username} is the caller. PUT is safe to repeat.
func (s *Server) handleTeamMember(w http.ResponseWriter, r *http.Request) {
	a, ok := s.teamDoor(w, r)
	if !ok {
		return
	}

	name := r.PathValue("name")
	username := r.PathValue("username")
	live := anySeat
	action := cluster.TeamRemoveSeat
	if r.Method == http.MethodPut {
		live = liveSeatOnly
		action = cluster.TeamAddSeat
	}

	// The policy is asked before the seat lookup. A refused seat gets
	// that refusal. It does not learn whether the named seat exists.
	// An allowed caller then gets the store's 404.
	if !s.allowTeam(w, a, cluster.TeamSubject{Username: username}, action) {
		return
	}

	m, ok := s.memberOf(w, r, a, username, live)
	if !ok {
		return
	}

	if !s.allowTeam(w, a, cluster.TeamSubject{Seat: m.ID, Username: username}, action) {
		return
	}

	if r.Method == http.MethodPut {
		if s.writeTeamStore(w, r, s.identity.AddTeamSeat(r.Context(), a.tenant.ID, name, m.ID, a.createdBy())) {
			return
		}

		s.noteTeam(r, a, "seat "+m.Username+" added to team "+name, "team seat added", "team", name, "username", m.Username)
		writeJSON(w, http.StatusOK, map[string]any{"team": name, "username": m.Username})
		return
	}

	removed, err := s.identity.RemoveTeamSeat(r.Context(), a.tenant.ID, name, m.ID)
	if s.writeTeamStore(w, r, err) {
		return
	}

	if !removed {
		writeError(w, http.StatusNotFound, "seat is not on this team")
		return
	}

	s.noteTeam(r, a, "seat "+m.Username+" removed from team "+name, "team seat removed", "team", name, "username", m.Username)
	writeJSON(w, http.StatusOK, map[string]any{"team": name, "username": m.Username})
}

// handleTeamGrant sets or removes one team grant. Kinds, when the body
// has the field, need set_grant_kinds. With no kinds field, the route
// asks set_grant. The owner of the namespace may set access up to the
// caps the caller holds. A sponsor is not that owner. The policy decides.
func (s *Server) handleTeamGrant(w http.ResponseWriter, r *http.Request) {
	a, ok := s.teamDoor(w, r)
	if !ok {
		return
	}

	name := r.PathValue("name")
	if r.Method == http.MethodDelete {
		s.deleteTeamGrant(w, r, a, name)
		return
	}

	s.putTeamGrant(w, r, a, name)
}

func (s *Server) putTeamGrant(w http.ResponseWriter, r *http.Request, a actor, name string) {
	var req struct {
		Namespace string    `json:"namespace"`
		Access    string    `json:"access"`
		Kinds     *[]string `json:"kinds"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || req.Namespace == "" {
		writeError(w, http.StatusBadRequest, "body must be {namespace, access, kinds?}")
		return
	}

	if req.Access != cluster.GrantRead && req.Access != cluster.GrantWrite {
		writeError(w, http.StatusBadRequest, "access must be read or write")
		return
	}

	setKinds := req.Kinds != nil
	var kinds []string
	if setKinds {
		if !s.allowTeam(w, a, cluster.TeamSubject{}, cluster.TeamSetGrantKinds) {
			return
		}

		if req.Access != cluster.GrantWrite && len(*req.Kinds) > 0 {
			writeError(w, http.StatusBadRequest, "kinds need access write: a read grant has no kinds")
			return
		}

		if err := cluster.ValidateKinds(*req.Kinds); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		kinds = *req.Kinds
	} else if !s.allowOwnerGrant(w, r, a, req.Namespace, req.Access) {
		return
	}

	if s.writeTeamStore(w, r, s.identity.UpsertTeamGrant(r.Context(), a.tenant.ID, name, req.Namespace, req.Access, kinds, setKinds, a.createdBy())) {
		return
	}

	s.noteTeam(r, a, "team "+name+" grant on "+req.Namespace+" set to "+req.Access, "team grant set", "team", name, "namespace", req.Namespace, "access", req.Access)
	writeJSON(w, http.StatusOK, map[string]any{"team": name, "namespace": req.Namespace, "access": req.Access})
}

// allowOwnerGrant asks the policy for set_grant. access is empty on a
// delete. When the policy refuses with ErrTeamManage, the route fills
// the owner facts and asks again. The policy decides. A seat that is
// still refused gets that refusal. A missing namespace does not turn
// it into a 404. An administrator with manage, and the operator, are
// allowed on the first ask, so a missing namespace stays the store's
// answer. true means the write may run.
func (s *Server) allowOwnerGrant(w http.ResponseWriter, r *http.Request, a actor, namespace, access string) bool {
	caller := teamCaller(a)
	subject := cluster.TeamSubject{GrantAccess: access}
	err := s.teamPolicy().May(caller, subject, cluster.TeamSetGrant)
	if errors.Is(err, cluster.ErrTeamManage) {
		owns, ok := s.callerOwnsNamespace(w, r, a, namespace)
		if !ok {
			return false
		}

		subject.NamespaceOwner = owns
		err = s.teamPolicy().May(caller, subject, cluster.TeamSetGrant)
	}

	if err != nil {
		writeError(w, http.StatusForbidden, err.Error())
		return false
	}

	return true
}

func (s *Server) deleteTeamGrant(w http.ResponseWriter, r *http.Request, a actor, name string) {
	ns := r.URL.Query().Get("namespace")
	if ns == "" {
		writeError(w, http.StatusBadRequest, "namespace is required")
		return
	}

	if !s.allowOwnerGrant(w, r, a, ns, "") {
		return
	}

	removed, err := s.identity.DeleteTeamGrant(r.Context(), a.tenant.ID, name, ns)
	if s.writeTeamStore(w, r, err) {
		return
	}

	if !removed {
		writeError(w, http.StatusNotFound, "team grant not found")
		return
	}

	s.noteTeam(r, a, "team "+name+" grant on "+ns+" removed", "team grant removed", "team", name, "namespace", ns)
	writeJSON(w, http.StatusOK, map[string]any{"team": name, "namespace": ns})
}

// callerOwnsNamespace reports whether this seat owns the namespace.
// A sponsor does not. A missing pin, or a pin in another organization,
// is false. The caller writes no 404: the policy's refusal is the
// answer. ok false means a store error is already written.
func (s *Server) callerOwnsNamespace(w http.ResponseWriter, r *http.Request, a actor, ns string) (owns bool, ok bool) {
	tenantID, owner, found, err := s.identity.NamespaceOwner(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return false, false
	}

	if !found || tenantID != a.tenant.ID || owner == nil {
		return false, true
	}

	return *owner == a.MembershipID, true
}

// writeTeamStore maps a store error onto the route answer. true means
// the response is written.
func (s *Server) writeTeamStore(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return false
	}

	switch {
	case errors.Is(err, postgres.ErrTeamName):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, postgres.ErrConflict):
		writeError(w, http.StatusConflict, "team name already exists")
	case errors.Is(err, postgres.ErrTeamNotFound):
		writeError(w, http.StatusNotFound, "team not found")
	case errors.Is(err, postgres.ErrSeatNotInTenant):
		writeError(w, http.StatusNotFound, "seat is not in this organization")
	case errors.Is(err, postgres.ErrNamespaceNotPinned):
		writeError(w, http.StatusNotFound, "namespace not in this tenant")
	default:
		s.writeInternal(w, r, err)
	}

	return true
}

// noteTeam records the team event in the words the event log already
// uses, and writes the change line that names the caller. event is the
// sentence. what is the stable message of the change line.
func (s *Server) noteTeam(r *http.Request, a actor, event, what string, target ...any) {
	line := event + " by " + callerName(a.Identity)
	s.RecordEvent("info", "", "team", line)
	s.logChange(r, what, seatChanger(a), target...)
}

func teamViews(recs []postgres.TeamRecord) []teamView {
	out := make([]teamView, 0, len(recs))
	for _, rec := range recs {
		out = append(out, teamViewOf(rec))
	}

	return out
}

func teamViewOf(rec postgres.TeamRecord) teamView {
	seats := rec.Seats
	if seats == nil {
		seats = []string{}
	}

	grants := rec.Grants
	if grants == nil {
		grants = []postgres.TeamGrantRecord{}
	}

	for i := range grants {
		if grants[i].Kinds == nil {
			grants[i].Kinds = []string{}
		}
	}

	return teamView{
		Name: rec.Name, CreatedAt: rec.CreatedAt,
		SeatCount: len(seats), GrantCount: len(grants),
		Seats: seats, Grants: grants,
	}
}

// mayChangeDirectOverTeam is rule 8's allowance. A confined application
// is not an administrator here, even when tenantAdminPower would say so.
func mayChangeDirectOverTeam(a actor) bool {
	return a.operator || (a.IsAdmin && a.Can(auth.CapManage) && !a.clusterSeated())
}

func directOverTeamText(names []string) string {
	lead := "only an administrator with manage can change this grant. "
	if len(names) == 1 {
		return lead + "The team " + names[0] + " grants this namespace."
	}

	return lead + "The teams " + strings.Join(names, ", ") + " grant this namespace."
}

// refuseDirectOverTeam writes 403 when a team grants this namespace and
// the caller may not change the direct row. true means the response is
// written. An empty name list does not refuse. A failed read is 500.
func (s *Server) refuseDirectOverTeam(w http.ResponseWriter, r *http.Request, a actor, membershipID, namespace string) bool {
	if mayChangeDirectOverTeam(a) || membershipID == "" || namespace == "" {
		return false
	}

	names, err := s.identity.TeamGrantNames(r.Context(), membershipID, namespace)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if len(names) == 0 {
		return false
	}

	writeError(w, http.StatusForbidden, directOverTeamText(names))
	return true
}
