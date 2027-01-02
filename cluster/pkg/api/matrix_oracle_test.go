package api_test

// The oracle of the generated permission matrix: what each actor may do
// to each namespace, written from the rules in docs/cluster/PERMISSIONS.md
// (§1a, §2, §5, §5.1-§5.8) and RFC-0039 §6.3. It reads only the world's
// facts (matrix_world_test.go). It calls NO production decision
// function: not ResolveGrant, not ForWriter, not a handler helper.
//
// Where PERMISSIONS.md is silent the rule is written as the code
// behaves, and the line says so: "rule from code: <file:line>". Those
// expectations are not independent; a reviewer should read them as a
// record of today's behaviour, not as a check of it.

import (
	"net/http"
	"sort"
)

// mxWant is one expected answer.
type mxWant struct {
	status int
	// wall: the route passes the wall when allowed, and what follows is
	// the member's or a body check's business. Allowed means any status
	// but 401, 403 and 404; denied means exactly status.
	wall bool
	// class2xx: allowed means any 2xx.
	class2xx bool
	verbs    []string
	kinds    []string
	kindsSet bool // the ticket must carry a kinds field (kinds may be empty)
	listed   int  // -1: not a listing; 0: absent; 1: listed exactly once
	// body, when set, is text the answer must carry (a refusal's reason).
	body string
	// access, on a seat view that lists the namespace, is the effective
	// access its item must show. seats, when not nil, is the whole
	// answer of a namespace view: username -> effective access.
	access string
	seats  map[string]string
	rule   string
}

func want(status int, rule string) mxWant { return mxWant{status: status, listed: -1, rule: rule} }

func wantBody(status int, body, rule string) mxWant {
	return mxWant{status: status, listed: -1, body: body, rule: rule}
}

func wantOK(rule string) mxWant {
	return mxWant{status: http.StatusOK, class2xx: true, listed: -1, rule: rule}
}

func wantWall(denied int, allowed bool, rule string) mxWant {
	if allowed {
		return mxWant{wall: true, listed: -1, rule: rule}
	}

	return want(denied, rule)
}

func wantList(listed bool, rule string) mxWant {
	l := 0
	if listed {
		l = 1
	}

	return mxWant{status: http.StatusOK, listed: l, rule: rule}
}

// allowed answers whether this expectation is an allow.
func (m mxWant) allowed() bool {
	if m.wall {
		return true
	}

	if m.listed >= 0 {
		return m.listed == 1
	}

	return m.status/100 == 2 || (m.class2xx && m.status == 0)
}

// ── facts the rules read ──

func (w *mxWorld) oSameTenant(a *mxActor, n *mxNS) bool { return a.tenant == n.tenant }

func (w *mxWorld) oOwner(a *mxActor, n *mxNS) bool { return n.owner != "" && n.owner == a.seat }

// oOpMade: an operator-made pin, no owner and no creator, is tenant-wide
// (§1a, §5.3.3).
func (w *mxWorld) oOpMade(n *mxNS) bool { return n.owner == "" && n.creator == "" }

// oSponsor: the seat that sponsors the OWNER reads it, and with `own`
// acts as its owner. One level; never backwards (§5.2).
func (w *mxWorld) oSponsor(a *mxActor, n *mxNS) string {
	if n.owner == "" {
		return ""
	}

	sp, ok := w.sponsors[n.owner]
	if !ok || sp.sponsor != a.seat {
		return ""
	}

	return sp.access
}

// oEffective is the effective grant (§5.8, RFC-0039 §6.3 rules 3-5).
// A direct row wins whole; `none` is no access. With no direct row the
// live team grants of the seat's teams combine: write if one team gives
// write, else read; kinds from the write teams only, in team-name order,
// then the order inside the team, each kind once. A team grant is live
// when its team and the pin share a tenant (I-1), its incarnation is
// the pin's (rule 4), and the pin is not in the trash (§5.8: "A grant on
// a trashed pin is no row").
func (w *mxWorld) oEffective(seat string, n *mxNS) (string, []string) {
	if d, ok := w.direct[seat+"|"+n.id]; ok {
		switch d.access {
		case "write":
			return "write", d.kinds
		case "read":
			return "read", nil // a read grant has no kinds (§5.7)
		default:
			return "", nil
		}
	}

	teams := append([]*mxTeam{}, w.teams...)
	sort.Slice(teams, func(i, j int) bool { return teams[i].name < teams[j].name })
	access := ""
	var kinds []string
	seen := map[string]bool{}
	for _, tm := range teams {
		g, ok := tm.grants[n.id]
		if !ok || !tm.seats[seat] || tm.tenant != n.tenant || n.staleTeams || n.trashed {
			continue
		}

		if g.access == "read" && access == "" {
			access = "read"
		}

		if g.access != "write" {
			continue
		}

		access = "write"
		for _, k := range g.kinds {
			if k != "" && !seen[k] {
				seen[k] = true
				kinds = append(kinds, k)
			}
		}
	}

	return access, kinds
}

// oReach: what a seat of the namespace's tenant may do with a LIVE
// namespace: read with any path, write with owner, admin, operator-made
// pin, own sponsor, or a write grant (§1a step 3, §5.2, §5.8, RFC-0039
// §6.3 rules 1 and 7). An application-made namespace is never
// tenant-wide (§5.3.3).
func (w *mxWorld) oReach(a *mxActor, n *mxNS) (read, write bool) {
	eff, _ := w.oEffective(a.seat, n)
	sp := w.oSponsor(a, n)
	base := w.oOwner(a, n) || a.admin || w.oOpMade(n)
	return base || sp != "" || eff != "", base || sp == "own" || eff == "write"
}

// oTrashSees: who sees a namespace in the trash. The record rule is
// §5.3.3 ("In the trash a read sponsor gets 404. A sponsor with own
// still sees it"); the owner and the admin are not named there.
// rule from code: cluster/pkg/api/trash.go:178 trashVisibleTo (owner, admin,
// own sponsor).
func (w *mxWorld) oTrashSees(a *mxActor, n *mxNS) bool {
	return w.oSameTenant(a, n) && (w.oOwner(a, n) || a.admin || w.oSponsor(a, n) == "own")
}

// oNoPath is the isolation property's premise: the actor is not the
// owner, not an admin of the tenant, not the sponsor of the owner, holds
// no live direct or team grant, and the pin is not tenant-wide — or the
// namespace is in another tenant. An application manages the tenants it
// created (§5.3.1, tenantAdminPower), so it has a path to their
// namespaces' management, never to their data.
func (w *mxWorld) oNoPath(a *mxActor, n *mxNS) bool {
	if a.op {
		return false
	}

	if a.app {
		return n.tenant != "acme"
	}

	if !w.oSameTenant(a, n) {
		return true
	}

	if n.trashed && w.oHeldGrant(a.seat, n) {
		// The trash hides the data, not the grant the seat was given:
		// its own grant row on a trashed pin is not a disclosure.
		return false
	}

	read, _ := w.oReach(a, n)
	return !read
}

// oHeldGrant: the seat holds a direct or live team grant of read or
// write on the namespace, whether or not the pin is in the trash.
func (w *mxWorld) oHeldGrant(seat string, n *mxNS) bool {
	live := *n
	live.trashed = false
	acc, _ := w.oEffective(seat, &live)
	return acc != ""
}

// oLifecycle is the lifecycle rule (§2 table, §5 rules, §5.1): inside the
// tenant wall, (owner ∧ own) ∨ (admin ∧ manage) ∨ (own sponsor ∧ own);
// a namespace with no owner is admin-managed.
func (w *mxWorld) oLifecycle(a *mxActor, n *mxNS) bool {
	if !w.oSameTenant(a, n) {
		return false
	}

	if a.admin && a.can("manage") {
		return true
	}

	if !a.can("own") {
		return false
	}

	return w.oOwner(a, n) || w.oSponsor(a, n) == "own"
}

// mxExpect is the oracle.
func (w *mxWorld) mxExpect(a *mxActor, n *mxNS, op string) mxWant {
	if m, ok := w.oDemotedOutOfDate(a, op); ok {
		return m
	}

	if m, ok := w.oRetiredHoldsNothing(a, op); ok {
		return m
	}

	switch mxOpGroup(op) {
	case "ticket":
		return w.oTicket(a, n, op)
	case "meta":
		return w.oMeta(a, n, op)
	case "listing":
		return w.oListing(a, n, op)
	case "lifecycle", "indexes":
		return w.oLifecycleOp(a, n, op)
	case "kinds":
		return w.oKinds(a, n)
	case "grants":
		return w.oGrants(a, n, op)
	case "appns":
		return w.oAppNS(a, n, op)
	case "console":
		// §5.4: the console credential alone; the cluster token alone is
		// 403 console_only. No actor of the matrix holds the console
		// credential. A bearer is refused the same way.
		// rule from code: cluster/pkg/api/server.go:1447-1470 authorizeConsole (a bearer is 403 too).
		return want(http.StatusForbidden, "§5.4 console credential only")
	case "routing":
		return w.oRouting(a, n, op)
	case "teamgrant":
		return w.oTeamGrantOp(a, n, op)
	case "access":
		return w.oAccessView(a, n, op)
	}

	w.t.Fatalf("no oracle for %s", op)
	return mxWant{}
}

// oDemotedOutOfDate is the answer for a token made before a demotion.
// The seat is live and is not an administrator. The doors answer 401
// token_out_of_date. The console routes do not read that seat.
func (w *mxWorld) oDemotedOutOfDate(a *mxActor, op string) (mxWant, bool) {
	if a == nil || !a.demoted || mxOpGroup(op) == "console" {
		return mxWant{}, false
	}

	return want(http.StatusUnauthorized, "a token made before a demotion is out of date"), true
}

// oRetiredHoldsNothing is the answer for a seat that was removed after
// its token was made. The namespace wall reads the seat before the name,
// so this 403 does not depend on the namespace: a missing name and
// xTenant answer seat_retired too. The route and the record stay the 404
// of a name that is not pinned. resolve and repin keep the cluster door's
// own answer. An application's record is refused by the read cap before
// the seat.
func (w *mxWorld) oRetiredHoldsNothing(a *mxActor, op string) (mxWant, bool) {
	if a == nil || !a.retired {
		return mxWant{}, false
	}

	switch {
	case op == "resolve" || op == "repin" || mxOpGroup(op) == "console":
		// A tenant bearer is refused by the cluster door before the seat.
		// A removed application is a cluster seat, so the seat is read
		// and the answer is the removed seat.
		if a.app && (op == "resolve" || op == "repin") {
			return want(http.StatusForbidden, "a removed seat holds nothing"), true
		}

		return mxWant{}, false
	case op == "route" || (mxOpGroup(op) == "meta" && !a.app):
		return want(http.StatusNotFound, "a removed seat holds nothing"), true
	default:
		return want(http.StatusForbidden, "a removed seat holds nothing"), true
	}
}

func (w *mxWorld) oTicket(a *mxActor, n *mxNS, op string) mxWant {
	verb := "read"
	if op == "ticket.write" {
		verb = "write"
	}

	if a.op {
		// The cluster token is no identity: a ticket names a seat.
		// rule from code: cluster/pkg/api/identity.go:4011 handleTicket (401 acting token required).
		return want(http.StatusUnauthorized, "operator holds no identity")
	}

	if a.app {
		return want(http.StatusForbidden, "§5.3 a cluster seat on the namespace plane is 403")
	}

	if !a.can(verb) {
		return want(http.StatusForbidden, "§1a caps ⊇ verbs")
	}

	if !w.oSameTenant(a, n) {
		// rule from code: cluster/pkg/api/identity.go handleTicket (another
		// organization: 404 "namespace not pinned", the missing-name answer).
		return want(http.StatusNotFound, "§1a another organization answers as a name that is not pinned")
	}

	if n.trashed {
		// rule from code: cluster/pkg/api/identity.go:4138-4149 (owner, admin, own sponsor read; write 423; others 404).
		if !w.oTrashSees(a, n) {
			return want(http.StatusNotFound, "trash: not visible")
		}

		if verb == "write" {
			return want(http.StatusLocked, "trash: a deleted namespace takes no write")
		}

		return mxWant{status: http.StatusOK, verbs: []string{"read"}, listed: -1, rule: "trash: read"}
	}

	read, write := w.oReach(a, n)
	if (verb == "read" && !read) || (verb == "write" && !write) {
		return want(http.StatusForbidden, "§1a step 3 / §5.8 no path covers "+verb)
	}

	m := mxWant{status: http.StatusOK, verbs: []string{verb}, listed: -1, rule: "§1a step 3 / §5.8"}
	if verb == "write" && n.rules {
		// §5.7: everyone's kinds, plus a by_grant kind the seat's OWN
		// effective grant names (RFC-0039 rule 2: owners and admins too).
		m.kindsSet = true
		m.kinds = append([]string{}, mxRules.Everyone...)
		eff, ek := w.oEffective(a.seat, n)
		if eff == "write" {
			for _, k := range mxRules.ByGrant {
				if contains(ek, k) {
					m.kinds = append(m.kinds, k)
				}
			}
		}
	}

	return m
}

// oMeta: the record, the columns and the index detail share one wall
// (§5.3.3 "The columns route and the index detail route use the same
// check"). §5.5 still calls the index detail operator-only; §5.3.3 is
// the later rule and the one this oracle uses.
func (w *mxWorld) oMeta(a *mxActor, n *mxNS, op string) mxWant {
	wall := op != "record"
	if a.op {
		if wall {
			return mxWant{wall: true, listed: -1, rule: "operator plane"}
		}

		return wantOK("operator plane")
	}

	if a.app {
		// §5.3.1: closed to a cluster seat. The application key holds no
		// read and no manage, so the record, the columns and the index
		// detail refuse it 403 before the wall (#45).
		// rule from code: cluster/pkg/api/indexmanage.go bearerMayRead, indexes.go requireOperatorRead.
		return want(http.StatusForbidden, "§5.3.1 closed to a cluster seat; bearerMayRead")
	}

	if !a.can("read") {
		// fix/create-existing-record-wall: the record, the columns and the
		// index detail take cap read, as a ticket for read does (§1a).
		return want(http.StatusForbidden, "§1a caps: a key without read reads no record")
	}

	visible := false
	switch {
	case !w.oSameTenant(a, n):
		visible = false // §5.1 the scope wall: 404 outside it
	case n.trashed:
		visible = w.oTrashSees(a, n)
	default:
		visible, _ = w.oReach(a, n)
	}

	if wall {
		return wantWall(http.StatusNotFound, visible, "§5.3.3 metaVisibleTo")
	}

	if visible {
		return wantOK("§5.3.3 metaVisibleTo")
	}

	return want(http.StatusNotFound, "§5.3.3 metaVisibleTo")
}

func (w *mxWorld) oListing(a *mxActor, n *mxNS, op string) mxWant {
	// §2 table: find by name runs on cap read. The trash list does too.
	// rule from code: cluster/pkg/api/trash.go listTrash (tenantActorCap(read)). The scope search
	// (op list.scope) checks no cap: it answers a key without read the
	// seat's own view; PERMISSIONS.md names no cap for it.
	if !a.op && !a.app && op != "list.scope" && !a.can("read") {
		return want(http.StatusForbidden, "§2 find by name: cap read")
	}

	if op == "list.trash" {
		if a.app {
			return want(http.StatusForbidden, "§5.3.1 closed to a cluster seat")
		}

		// rule from code: cluster/pkg/api/trash.go:449 listTrash (the trash list of the caller's tenant).
		if a.op {
			return wantList(n.trashed, "trash list, operator")
		}

		// The trash list agrees with the trashed record and ticket
		// (§5.3.3; RFC-0039 I-6): owner, admin, own sponsor.
		return wantList(n.trashed && w.oTrashSees(a, n), "trash list = the trashed record's wall")
	}

	if a.app {
		return want(http.StatusForbidden, "§5.3 a cluster seat is never a namespace tenant")
	}

	if a.op {
		if op == "list.counts" {
			// rule from code: cluster/pkg/api/namespaces.go:937 (counts ride the tenant name search only).
			return want(http.StatusBadRequest, "counts are not on the operator listing")
		}

		return wantList(!n.trashed, "§5.4 operator listing: the whole tenant, never the trash")
	}

	if !w.oSameTenant(a, n) || n.trashed {
		return wantList(false, "§3 tenant wall; the trash is not listed")
	}

	read, _ := w.oReach(a, n)
	return wantList(read, "§5.3.2 D-A10: what a ticket would give")
}

func (w *mxWorld) oLifecycleOp(a *mxActor, n *mxNS, op string) mxWant {
	if a.app {
		return want(http.StatusForbidden, "§5.3.1 closed to a cluster seat")
	}

	switch op {
	case "restore":
		// "whoever may delete may undo it" (namespaces.go mayDeleteNamespace);
		// only a trashed namespace is restored.
		// rule from code: cluster/pkg/api/trash.go:314-330 handleNamespaceRestore, trashedForCaller:292 (not in the trash: 404).
		if a.op {
			return wantByBool(n.trashed, http.StatusNotFound, "restore: operator")
		}

		if !n.trashed || !w.oTrashSees(a, n) {
			return want(http.StatusNotFound, "restore: not in the trash for this caller")
		}

		return wantByBool(w.oLifecycle(a, n), http.StatusNotFound, "restore: the delete rule, the same 404 as a name that is not in the trash")
	case "purge":
		// rule from code: cluster/pkg/api/trash.go:368 mayPurgeNamespace (operator, or admin ∧ manage; the
		// probe body has no confirm, so an allowed caller gets 400 confirm_required).
		if a.op {
			return wantByStatus(n.trashed, http.StatusBadRequest, http.StatusNotFound, "purge: operator")
		}

		if !n.trashed || !w.oTrashSees(a, n) {
			return want(http.StatusNotFound, "purge: not in the trash for this caller")
		}

		return wantByStatus(a.admin && a.can("manage"), http.StatusBadRequest, http.StatusForbidden, "purge: admin ∧ manage")
	}

	if a.op {
		if op == "delete" {
			return wantOK("§2 operator; idempotent in the trash")
		}

		return w.oNotTrashed(n, "§2 cluster token bypasses every rule")
	}

	if !w.oSameTenant(a, n) {
		// rule from code: cluster/pkg/api/namespaces.go bearerOwnsNamespace (another
		// organization, before the scope check: 404 "namespace not pinned").
		return want(http.StatusNotFound, "§3 another organization answers as a name that is not pinned")
	}

	if !w.oLifecycle(a, n) {
		return want(http.StatusForbidden, "§2 (owner ∧ own) ∨ (admin ∧ manage) ∨ own sponsor")
	}

	if op == "delete" {
		// rule from code: cluster/pkg/api/trash.go:136-140 (a second delete is 200 "already").
		return wantOK("§2 delete; idempotent in the trash")
	}

	return w.oNotTrashed(n, "§2 lifecycle")
}

// oNotTrashed: a namespace in the trash takes no change but a restore or
// a purge, for any caller that passed the gate.
// rule from code: cluster/pkg/api/trash.go:239 refuseIfTrashed (409 namespace_deleted).
func (w *mxWorld) oNotTrashed(n *mxNS, rule string) mxWant {
	if n.trashed {
		return want(http.StatusConflict, "trash: restore it first")
	}

	return wantOK(rule)
}

func wantByBool(ok bool, denied int, rule string) mxWant {
	if ok {
		return wantOK(rule)
	}

	return want(denied, rule)
}

func wantByStatus(ok bool, yes, no int, rule string) mxWant {
	if ok {
		return want(yes, rule)
	}

	return want(no, rule)
}

// oKinds: the allowed kinds routes (§5.7, §2 table): operator ∨
// (admin ∧ manage ∧ in the tenant). Never the owner, never an
// application.
func (w *mxWorld) oKinds(a *mxActor, n *mxNS) mxWant {
	if a.op {
		return w.oNotTrashed(n, "§5.7 operator")
	}

	if a.app {
		return want(http.StatusForbidden, "§5.7 never an application")
	}

	if !(a.admin && a.can("manage")) {
		return want(http.StatusForbidden, "§5.7 admin ∧ manage only")
	}

	if !w.oSameTenant(a, n) {
		// rule from code: cluster/pkg/api/allowedkinds.go:97 kindRulesPlane (the admin check first; another
		// tenant: 404).
		return want(http.StatusNotFound, "§3 tenant wall")
	}

	return w.oNotTrashed(n, "§5.7 admin ∧ manage")
}

func (w *mxWorld) oGrants(a *mxActor, n *mxNS, op string) mxWant {
	if op == "grants.list" {
		return w.oGrantList(a, n)
	}

	// grant.none uses the same callers as a read or write grant. none
	// grants nothing, so the owner does not also need read or write.
	// A grant of read still needs read. That check is below, after the
	// tenant wall, because ownsNamespace writes its status first.
	write := op != "grant.delete"
	withKinds := op == "grant.kinds"
	// rule from code: cluster/pkg/api/identity.go:2833-2869 (a trashed namespace takes no new grant: 409;
	// removing a grant is not refused).
	// Rule 8 (RFC-0039 §6.3): when a team grants the namespace to the
	// grantee, live pin or trashed, only the operator or an admin with
	// manage changes the direct row. An application is not that admin.
	rule8 := w.oTeamGrantsSeat(w.probe, n) && !(a.op || (!a.app && a.admin && a.can("manage")))
	trashGate := func(rule string) mxWant {
		if write && n.trashed {
			return want(http.StatusConflict, "a deleted namespace takes no new grant")
		}

		if rule8 {
			return want(http.StatusForbidden, "RFC-0039 rule 8: a team grants this namespace")
		}

		return wantOK(rule)
	}

	if a.op {
		if n.tenant != "acme" {
			return want(http.StatusNotFound, "§5.3.1 the namespace must be in the named tenant")
		}

		return trashGate("§2 operator")
	}

	if a.app {
		if withKinds {
			return want(http.StatusForbidden, "§5.3.1 an application cannot set kinds")
		}

		if n.tenant != "acme" {
			return want(http.StatusNotFound, "§5.3.1 the namespace must be owned by <t> (404 otherwise)")
		}

		return trashGate("§5.3.1 member.create in a tenant it created")
	}

	// The route takes cap own from every caller (§2 table: owner ∧ own,
	// or admin ∧ manage, and manage implies own).
	// rule from code: cluster/pkg/api/identity.go:2771 tenantActorCap(own) runs first, for every method.
	if !a.can("own") {
		return want(http.StatusForbidden, "§2 cap own")
	}

	admin := a.admin && a.can("manage")
	if withKinds && !admin {
		return want(http.StatusForbidden, "§5.7 only an admin with manage sets kinds")
	}

	if !admin {
		if !w.oSameTenant(a, n) {
			return want(http.StatusNotFound, "§3 tenant wall (ownsNamespace: not in this tenant)")
		}

		if !(w.oOwner(a, n) || w.oSponsor(a, n) == "own") {
			return want(http.StatusForbidden, "§2 (owner ∧ own) ∨ (admin ∧ manage) ∨ own sponsor")
		}

		// grant.create is a grant of read. none does not enter here.
		// rule from code: cluster/pkg/api/identity.go:2878 !a.Can(req.Access) after ownsNamespace.
		if op == "grant.create" && !a.can("read") {
			return want(http.StatusForbidden, "§5.8 a read grant needs read; a grant of none does not")
		}
	}

	// The grantee must be seated in the same tenant (§5 rule 3): the
	// probe seat is in acme.
	if a.tenant != "acme" || n.tenant != a.tenant {
		return want(http.StatusNotFound, "§5 rule 3 grantee and namespace in the caller's tenant")
	}

	return trashGate("§2 grant/revoke")
}

// oTeamGrantsSeat: one of the seat's teams grants the namespace, for
// rule 8: the team and the pin share a tenant and the incarnation is
// the pin's. A trashed pin still counts (the restore brings it back).
func (w *mxWorld) oTeamGrantsSeat(seat string, n *mxNS) bool {
	for _, tm := range w.teams {
		if _, ok := tm.grants[n.id]; ok && tm.seats[seat] && tm.tenant == n.tenant && !n.staleTeams {
			return true
		}
	}

	return false
}

// mxHasGrantRows: the namespaces with grant rows in the world: every
// namespace of acme, and xTenant (a grant inside tenant other).
func (w *mxWorld) mxHasGrantRows(n *mxNS) bool {
	return n.tenant == "acme" || n.label == "xTenant"
}

// oGrantList: admin ∧ manage sees all; else the grants on namespaces I
// own (§2 table "grantsOnMine"; the filters narrow after the wall). A
// direct row on a trashed pin is still listed to those who manage it.
// rule from code: cluster/pkg/api/identity.go:2727-2745 (ListGrants keeps direct rows of a trashed pin).
func (w *mxWorld) oGrantList(a *mxActor, n *mxNS) mxWant {
	rows := w.mxHasGrantRows(n)
	if a.op {
		return wantList(rows, "operator: the tenant's grants")
	}

	if a.app {
		return wantList(rows && n.tenant == "acme", "§5.3.1 the tenant's grants")
	}

	if !a.can("own") {
		// rule from code: cluster/pkg/api/identity.go:2771 tenantActorCap(own).
		return want(http.StatusForbidden, "§2 cap own")
	}

	if !w.oSameTenant(a, n) {
		return wantList(false, "§3 wall")
	}

	return wantList(rows && ((a.admin && a.can("manage")) || w.oOwner(a, n)), "§2 admin ∧ manage: all; else mine")
}

// oAppNS: the application's own namespace routes (§5.3.3): only the
// application that created the namespace, in a tenant it created. The
// operator is 403 on all four.
func (w *mxWorld) oAppNS(a *mxActor, n *mxNS, op string) mxWant {
	if !a.app {
		// rule from code: cluster/pkg/api/identity.go:1285 clusterSeatRoutes (a tenant seat on an application route: 403).
		return want(http.StatusForbidden, "§5.3.3 application routes")
	}

	mine := n.creator != "" && n.creator == a.seat && n.tenant == "acme"
	if op == "appns.list" {
		return wantList(mine && !n.trashed, "§5.3.3 only what it created")
	}

	// rule from code: cluster/pkg/api/appnamespaces.go:82-103 applicationOwnsNamespace (a namespace outside the named tenant: 404; one
	// it did not create: 403; restore of a live one: 404).
	if n.tenant != "acme" {
		return want(http.StatusNotFound, "not in this tenant")
	}

	if !mine {
		return want(http.StatusForbidden, "§5.3.3 creator key confines lifecycle")
	}

	if op == "appns.restore" {
		if n.trashed {
			return wantOK("restore its own")
		}

		return want(http.StatusNotFound, "restore: not in the trash")
	}

	return wantOK("§5.3.3 its own namespace")
}

func (w *mxWorld) oRouting(a *mxActor, n *mxNS, op string) mxWant {
	switch op {
	case "route":
		// §3: the route answers only where the caller could mint a ticket,
		// for read or for write, with the caps of its key and the access of
		// its seat (§1a step 3). Every other caller gets the 404 of an
		// unpinned name, so the route never tells where a namespace lives to
		// a caller who may do nothing with it. The operator and an
		// application mint no ticket; their answers are their own rules.
		if a.op {
			return wantOK("operator")
		}

		if a.app {
			// An application routes only the tenants it created (D-A3),
			// as its tenant routes do (confinedTenantSlug).
			if n.tenant != "acme" {
				return want(http.StatusNotFound, "an application routes only the tenants it created")
			}

			if n.trashed {
				return want(http.StatusNotFound, "trash wall")
			}

			return wantOK("an application routes the tenants it created")
		}

		if !w.oSameTenant(a, n) {
			return want(http.StatusNotFound, "§3 tenant wall")
		}

		if !a.can("read") && !a.can("write") {
			return want(http.StatusNotFound, "§3 a key with neither read nor write mints no ticket, so it gets no route")
		}

		read, write := w.oReach(a, n)
		if n.trashed {
			// The trash gives read tickets only, and only to those who
			// still see it.
			read, write = w.oTrashSees(a, n), false
		}

		if a.can("read") && read {
			return wantOK("§3 a seat routes where it may mint a read ticket")
		}

		if a.can("write") && write {
			return wantOK("§3 a key with write and no read routes where it may mint a write ticket")
		}

		if n.trashed {
			return want(http.StatusNotFound, "trash wall")
		}

		return want(http.StatusNotFound, "§3 a seat routes only where it may mint a ticket")
	case "create.existing":
		// §5.1 (fix/create-existing-record-wall): naming an existing
		// namespace in a create is never a takeover. A bearer that may not
		// read its record gets 403 with no record; then a name in the
		// trash is 409; an application-made namespace is 403 to every
		// bearer; else 200 with the record unchanged. The operator's
		// create is idempotent; a cluster seat is never a namespace
		// tenant (§5.3).
		if a.op {
			if n.trashed {
				// rule from code: cluster/pkg/api/namespaces.go:641, trash.go:266 refuseDeletedName.
				return want(http.StatusConflict, "the name of a namespace in the trash stays taken")
			}

			return wantOK("§5.1 operator create is idempotent")
		}

		if a.app {
			return want(http.StatusForbidden, "§5.3 a cluster seat is never a namespace tenant")
		}

		if !a.can("write") {
			return want(http.StatusForbidden, "§2 create takes cap write")
		}

		// The record wall is the seat's (namespaceReadableByBearer reads
		// no cap); the read cap decides only the shape of the 200 (#45).
		seat := *a
		seat.caps = append([]string{"read"}, a.caps...)
		if !w.oMeta(&seat, n, "record").allowed() {
			return want(http.StatusForbidden, "§5.1 the record is hidden from this caller")
		}

		if n.trashed {
			return want(http.StatusConflict, "§5.1 the name of a namespace in the trash stays taken")
		}

		if n.creator != "" {
			return want(http.StatusForbidden, "§5.1 an application-made namespace is never handed back")
		}

		if !a.can("read") {
			// rule from code: cluster/pkg/api/namespaces.go reuseExistingNamespace bearerLacksRead.
			return wantBody(http.StatusOK, `"existing":true`, "§5.1 a key with write and no read: the name only, no record")
		}

		return wantOK("§5.1 the record, unchanged")
	}

	// resolve and repin: the operator plane (authorizeCluster, §5.3 "every
	// other /api/v1/cluster/* route"). repin's probe body lacks
	// without_data, so the operator gets 400 after the gate.
	if a.op {
		if op == "repin" {
			return want(http.StatusBadRequest, "repin probe body")
		}

		if n.trashed {
			// rule from code: cluster/pkg/api/server.go:1069-1073 handleResolve (a trashed namespace is cordoned: 423).
			return want(http.StatusLocked, "resolve: a cordoned namespace refuses new writers")
		}

		return wantOK("operator")
	}

	if a.app {
		return want(http.StatusForbidden, "§5.3 a cluster seat without write or manage")
	}

	// §5.3 "the three cluster doors": a credential that is not a cluster
	// credential is 401.
	return want(http.StatusUnauthorized, "§5.3 not a cluster credential")
}

// oSeatAccess is what a SEAT reaches on a namespace, as the access views
// show it (RFC-0039 §6.3 "Access views"; PERMISSIONS.md §2): write for the
// owner, an administrator seat, an operator-made pin, the sponsor of the
// owner with own, or a write grant; read for the sponsor with read or a
// read grant; "" otherwise. The views describe the seat, not a token, so
// the caps of a key do not narrow it. A namespace in the trash, or of
// another tenant, is in no view.
func (w *mxWorld) oSeatAccess(seat string, n *mxNS) string {
	if n.trashed || w.seatTen[seat] != n.tenant || w.seatRetired[seat] {
		return ""
	}

	sp := ""
	if s, ok := w.sponsors[n.owner]; ok && n.owner != "" && s.sponsor == seat {
		sp = s.access
	}

	eff, _ := w.oEffective(seat, n)
	if n.owner == seat || w.seatAdmin[seat] || w.oOpMade(n) || sp == "own" || eff == "write" {
		return "write"
	}

	if sp == "read" || eff == "read" {
		return "read"
	}

	return ""
}

// oNamespaceSeats is the whole namespace view of n: every live seat of
// its tenant that reaches it, with its access.
func (w *mxWorld) oNamespaceSeats(n *mxNS) map[string]string {
	out := map[string]string{}
	for seat, user := range w.seatUser {
		if acc := w.oSeatAccess(seat, n); acc != "" {
			out[user] = acc
		}
	}

	return out
}

// oAccessView: the access views (RFC-0039 §6.3; PERMISSIONS.md §2 and
// §5 table, ruled 2026-12-18). Both take cap read. The seat view: an
// administrator with manage reads any live seat of its tenant, a seat
// reads itself; anything else, a seat of another tenant and a retired
// seat are 404 "no such seat". The namespace view: an administrator with
// manage, or the owner of the namespace; another tenant's namespace and
// the trash are 404.
func (w *mxWorld) oAccessView(a *mxActor, n *mxNS, op string) mxWant {
	if a.app {
		// rule from code: cluster/pkg/api/identity.go clusterSeatRoutes (the access views are not in an application's closed list: 403).
		return want(http.StatusForbidden, "§5.3 an application may not call this route")
	}

	seatView := func(seat string) mxWant {
		acc := w.oSeatAccess(seat, n)
		m := wantList(acc != "", "§2 access view: what the seat reaches (RFC-0039 §6.3)")
		m.access = acc
		return m
	}

	switch op {
	case "access.seat":
		if a.op {
			// rule from code: cluster/pkg/api/access.go handleSeatAccess (the operator names username: 400 without).
			return want(http.StatusBadRequest, "§2 the operator names username")
		}

		if !a.can("read") {
			return want(http.StatusForbidden, "§2 access view: cap read")
		}

		if a.retired {
			return want(http.StatusForbidden, "a removed seat holds nothing")
		}

		return seatView(a.seat)
	case "access.seat.probe":
		if a.op {
			return seatView(w.probe)
		}

		if !a.can("read") {
			return want(http.StatusForbidden, "§2 access view: cap read")
		}

		if !(a.admin && a.can("manage")) || a.tenant != w.seatTen[w.probe] {
			return want(http.StatusNotFound, "§2 another seat's view: admin ∧ manage of its tenant, else 404 no such seat")
		}

		return seatView(w.probe)
	}

	// access.ns
	if !a.op {
		if !a.can("read") {
			return want(http.StatusForbidden, "§2 access view: cap read")
		}

		if !w.oSameTenant(a, n) || !((a.admin && a.can("manage")) || w.oOwner(a, n)) {
			return want(http.StatusNotFound, "§2 namespace view: admin ∧ manage, or the owner; another tenant 404")
		}
	}

	if n.trashed {
		return want(http.StatusNotFound, "§2 namespace view: the trash is 404")
	}

	m := wantOK("§2 namespace view: every seat that reaches it (RFC-0039 §6.3)")
	m.status = http.StatusOK
	m.class2xx = false
	m.seats = w.oNamespaceSeats(n)
	return m
}
