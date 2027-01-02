package api_test

// The team routes of RFC-0039 step 2 (PR #47) in the generated matrix:
// the team-grant routes run for every actor × namespace situation (they
// name a namespace), the team, seat and name routes for every actor, and
// two lifecycle sequences (a cross-group repin, and a direct grant
// changed while the namespace is in the trash), and the N2 sequence (an
// owner without manage lifts the team grant, changes the direct grant,
// and puts the team grant back). The oracle is RFC-0039
// §6.3 rules 8 and 9 and Q3/Q4:
//
//   - only the operator and an admin with manage create, rename and
//     delete a team, add and remove its seats, set its grants and kinds;
//   - a seat reads the teams it is in; a seat never adds or removes
//     itself; an application never acts on a team;
//   - the owner of a namespace may set or remove read or write team
//     access on its OWN namespace when the credential holds own (N1, as
//     a direct grant does), up to its own caps, with no kinds, and must
//     not clear the kinds an admin stored;
//   - a retired seat, a seat of another tenant and an application are
//     never added;
//   - rule 8: when a team grants a namespace (live pin or trashed), only
//     the operator or an admin with manage changes a direct grant on it.
//
// Refusals are uniform (RFC-0039 §6.3 "Refusals are uniform, as D-S2"):
// a caller that may not act gets 403 whatever it names.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"testing"
)

const teamsBase = "/api/v1/tenant/teams"

func init() {
	put := func(access, kinds string) func(a *mxActor, n *mxNS) (string, string, string) {
		return func(a *mxActor, n *mxNS) (string, string, string) {
			body := fmt.Sprintf(`{"namespace":%q,"access":%q%s}`, n.id, access, kinds)
			return http.MethodPut, tenantQ(a, teamsBase+"/mxt/grants", "acme"), body
		}
	}

	mxOps = append(mxOps,
		mxOp{"teamgrant.put-read", "PUT /api/v1/tenant/teams/{name}/grants", true, true, put("read", "")},
		mxOp{"teamgrant.put-write", "PUT /api/v1/tenant/teams/{name}/grants", true, true, put("write", "")},
		mxOp{"teamgrant.put-kinds", "PUT /api/v1/tenant/teams/{name}/grants", true, true, put("write", `,"kinds":["post.decision"]`)},
		mxOp{"teamgrant.delete", "DELETE /api/v1/tenant/teams/{name}/grants", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
			return http.MethodDelete, tenantQ(a, teamsBase+"/mxt/grants?namespace="+url.QueryEscape(n.id), "acme"), ""
		}},
	)
}

// oTeamManage: the operator, or an admin seat whose key holds manage.
// The team door also admits that key when it has no read (teams.go teamDoor).
func (w *mxWorld) oTeamManage(a *mxActor) bool {
	return a.op || (!a.app && a.admin && a.can("manage"))
}

// oTeamDoor answers the refusal before any team rule, or 0.
// rule from code: cluster/pkg/api/identity.go:392-398 teamDoorCap (read, or an
// administrator with manage; an application is not in clusterSeatRoutes).
func (w *mxWorld) oTeamDoor(a *mxActor) int {
	if a.demoted {
		return http.StatusUnauthorized
	}

	if a.retired {
		return http.StatusForbidden
	}

	if a.app {
		return http.StatusForbidden
	}

	if a.op || a.can("read") || (a.admin && a.can("manage")) {
		return 0
	}

	return http.StatusForbidden
}

// oTeamGrantOp is the oracle of PUT and DELETE /teams/mxt/grants. mxt is
// a team of acme with no seats and a write grant with kinds on every
// namespace of acme.
func (w *mxWorld) oTeamGrantOp(a *mxActor, n *mxNS, op string) mxWant {
	if st := w.oTeamDoor(a); st != 0 {
		return want(st, "team door")
	}

	manage := w.oTeamManage(a)
	if op == "teamgrant.put-kinds" && !manage {
		return want(http.StatusForbidden, "RFC-0039: only the operator or an admin with manage sets kinds")
	}

	if !manage {
		// The owner path: its own namespace (a sponsor is not the owner),
		// up to its own caps. Anyone else: 403, uniform.
		if !w.oSameTenant(a, n) || !w.oOwner(a, n) {
			return want(http.StatusForbidden, "RFC-0039 §6.3 routes: the owner of the namespace, or an admin with manage")
		}

		// N1 (#47): the owner path needs own, as a direct grant does
		// (PERMISSIONS.md §5.8; teampolicy.go AdminOnly.May ErrTeamOwn).
		// A key with read and write and no own is refused.
		if !a.can("own") {
			return wantBody(http.StatusForbidden, "this credential lacks the own capability", "N1: the owner path on a team grant needs own")
		}

		access := "write"
		if op == "teamgrant.put-read" {
			access = "read"
		}

		if op != "teamgrant.delete" && !a.can(access) {
			return want(http.StatusForbidden, "the owner grants at most its own caps")
		}
	}

	// The team mxt is in acme.
	if (!a.op && a.tenant != "acme") || n.tenant != "acme" {
		return want(http.StatusNotFound, "the team or the namespace is not in this tenant")
	}

	if n.trashed && op != "teamgrant.delete" {
		// rule from code: cluster/pkg/api/teams.go:404 writeTeamStore (a trashed pin takes no team
		// grant: ErrNamespaceNotPinned, 404).
		return want(http.StatusNotFound, "a trashed pin takes no team grant")
	}

	return wantOK("RFC-0039 §6.3 team grant")
}

// mxPostCheck runs after a cell. An owner's PUT with no kinds keeps the
// kinds an admin stored on that team grant (the direct route keeps them
// too, §5.7).
func (w *mxWorld) mxPostCheck(a *mxActor, n *mxNS, op string, status int) string {
	if op != "teamgrant.put-write" || status/100 != 2 || w.oTeamManage(a) {
		return ""
	}

	if kinds := w.mxtKinds(n.id); !reflect.DeepEqual(kinds, []string{"post.decision"}) {
		return fmt.Sprintf("the owner's PUT left kinds %v, want the stored [post.decision]", kinds)
	}

	return ""
}

// mxtKinds reads the kinds of team mxt's grant on ns, as the operator.
func (w *mxWorld) mxtKinds(ns string) []string {
	_, raw := w.do(http.MethodGet, teamsBase+"?tenant=acme", "", "", true)
	var out struct {
		Teams []struct {
			Name   string `json:"name"`
			Grants []struct {
				Namespace string   `json:"namespace"`
				Kinds     []string `json:"kinds"`
			} `json:"grants"`
		} `json:"teams"`
	}
	_ = json.Unmarshal(raw, &out)
	for _, tm := range out.Teams {
		for _, g := range tm.Grants {
			if tm.Name == "mxt" && g.Namespace == ns {
				return g.Kinds
			}
		}
	}

	return nil
}

// reconcileTeamGrant puts mxt's grant on n back, as the operator.
func (w *mxWorld) reconcileTeamGrant(t *testing.T, n *mxNS) {
	t.Helper()
	if n.tenant != "acme" {
		return
	}

	opdo := func(method, path, body string) {
		if st, raw := w.do(method, path, "", body, true); st/100 != 2 {
			t.Fatalf("reconcile mxt on %s: %s %s → %d %s", n.id, method, path, st, raw)
		}
	}

	if n.trashed {
		opdo(http.MethodPost, nsBase+n.id+"/restore", "")
	}

	opdo(http.MethodPut, teamsBase+"/mxt/grants?tenant=acme", `{"namespace":"`+n.id+`","access":"write","kinds":["post.decision"]}`)
	if n.trashed {
		opdo(http.MethodDelete, nsBase+n.id, "")
	}
}

// ── the team, seat and name routes, for every actor ──

type mxTeamOp struct {
	name, pattern string
	req           func(a *mxActor) (method, path, body string, ok bool)
	expect        func(w *mxWorld, a *mxActor) mxWant
	reconcile     func(w *mxWorld, t *testing.T)
}

func teamPath(a *mxActor, p string) string { return tenantQ(a, teamsBase+p, "acme") }

// seatOp is a seat route: manage → okStatus; the caller itself → 403
// (Q3); anyone else → 403 (uniform).
func seatOp(okStatus int) func(w *mxWorld, a *mxActor) mxWant {
	return func(w *mxWorld, a *mxActor) mxWant {
		if st := w.oTeamDoor(a); st != 0 {
			return want(st, "team door")
		}

		if !w.oTeamManage(a) || (!a.op && a.tenant != "acme") {
			return want(http.StatusForbidden, "Q4: only an admin with manage changes a team's seats")
		}

		return want(okStatus, "Q4 admin with manage")
	}
}

func opDo(w *mxWorld, t *testing.T, method, path, body string) {
	t.Helper()
	if st, raw := w.do(method, path, "", body, true); st/100 != 2 {
		t.Fatalf("team reconcile %s %s → %d %s", method, path, st, raw)
	}
}

var mxTeamOps = []mxTeamOp{
	{"teams.list", "GET /api/v1/tenant/teams",
		func(a *mxActor) (string, string, string, bool) { return http.MethodGet, teamPath(a, ""), "", true },
		func(w *mxWorld, a *mxActor) mxWant {
			if st := w.oTeamDoor(a); st != 0 {
				return want(st, "team door")
			}

			return wantOK("RFC-0039: an admin with manage sees all teams; a seat sees its own")
		}, nil},
	{"team.create", "POST /api/v1/tenant/teams",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodPost, teamPath(a, ""), `{"name":"mxc-` + strings.ToLower(a.name) + `"}`, true
		},
		seatOp(http.StatusOK),
		nil},
	{"team.rename", "PATCH /api/v1/tenant/teams/{name}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodPatch, teamPath(a, "/mxr"), `{"name":"mxr2"}`, true
		},
		seatOp(http.StatusOK),
		func(w *mxWorld, t *testing.T) {
			opDo(w, t, http.MethodPatch, teamsBase+"/mxr2?tenant=acme", `{"name":"mxr"}`)
		}},
	{"team.delete", "DELETE /api/v1/tenant/teams/{name}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodDelete, teamPath(a, "/mxd"), "", true
		},
		seatOp(http.StatusOK),
		func(w *mxWorld, t *testing.T) {
			opDo(w, t, http.MethodPost, teamsBase+"?tenant=acme", `{"name":"mxd"}`)
		}},
	{"member.add", "PUT /api/v1/tenant/teams/{name}/members/{username}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodPut, teamPath(a, "/mxr/members/mx-dread"), "", a.user != "mx-dread"
		},
		seatOp(http.StatusOK),
		func(w *mxWorld, t *testing.T) {
			opDo(w, t, http.MethodDelete, teamsBase+"/mxr/members/mx-dread?tenant=acme", "")
		}},
	{"member.remove", "DELETE /api/v1/tenant/teams/{name}/members/{username}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodDelete, teamPath(a, "/mxm/members/mx-peer"), "", a.user != "mx-peer"
		},
		seatOp(http.StatusOK),
		func(w *mxWorld, t *testing.T) {
			opDo(w, t, http.MethodPut, teamsBase+"/mxm/members/mx-peer?tenant=acme", "")
		}},
	{"member.add-self", "PUT /api/v1/tenant/teams/{name}/members/{username}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodPut, teamPath(a, "/mxr/members/"+a.user), "", a.user != "" && !a.app
		},
		func(w *mxWorld, a *mxActor) mxWant {
			if st := w.oTeamDoor(a); st != 0 {
				return want(st, "team door")
			}

			return want(http.StatusForbidden, "Q3: a seat never adds itself")
		}, nil},
	{"member.remove-self", "DELETE /api/v1/tenant/teams/{name}/members/{username}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodDelete, teamPath(a, "/mxm/members/"+a.user), "", a.user != "" && !a.app
		},
		func(w *mxWorld, a *mxActor) mxWant {
			if st := w.oTeamDoor(a); st != 0 {
				return want(st, "team door")
			}

			return want(http.StatusForbidden, "Q3: a seat never removes itself")
		}, nil},
	{"member.add-retired", "PUT /api/v1/tenant/teams/{name}/members/{username}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodPut, teamPath(a, "/mxr/members/mx-retired"), "", a.user != "mx-retired"
		},
		seatOp(http.StatusNotFound), nil},
	{"member.add-foreign", "PUT /api/v1/tenant/teams/{name}/members/{username}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodPut, teamPath(a, "/mxr/members/mx-fred"), "", a.user != "mx-fred"
		},
		seatOp(http.StatusNotFound), nil},
	{"member.add-app", "PUT /api/v1/tenant/teams/{name}/members/{username}",
		func(a *mxActor) (string, string, string, bool) {
			return http.MethodPut, teamPath(a, "/mxr/members/mx-app"), "", true
		},
		seatOp(http.StatusNotFound), nil},
}

// mxBadTeamNames must be refused (400): a name that reads as "direct", a
// blank one, or one with an invisible character.
var mxBadTeamNames = []string{" ", "Direct", "direct ", "dir​ect", "\t"}

// mxTeamCells runs the team routes for every actor, the team list's
// content and the isolation scan, and the name rules.
func (w *mxWorld) mxTeamCells(t *testing.T, run *mxRun) {
	for _, a := range w.actors {
		for _, op := range mxTeamOps {
			method, path, body, ok := op.req(a)
			cell := a.name + "/team/" + op.name
			if !ok {
				run.na++
				continue
			}

			t.Run(cell, func(t *testing.T) {
				exp := op.expect(w, a)
				st, raw := w.do(method, path, a.token, body, a.op)
				run.cells++
				run.byGroup["teams"]++
				var problems []string
				if st != exp.status && !(exp.class2xx && st/100 == 2) {
					problems = append(problems, fmt.Sprintf("status %d, want %d", st, exp.status))
				}

				if op.name == "teams.list" && st == http.StatusOK {
					if got, want := mxTeamNames(raw), w.oTeamsSeen(a); !reflect.DeepEqual(got, want) {
						problems = append(problems, fmt.Sprintf("teams %v, want %v", got, want))
					}
				}

				if v := w.mxScan(a, string(raw), nil, st); v != "" {
					problems = append(problems, "ISOLATION: "+v)
				}

				if st/100 == 2 && op.reconcile != nil {
					op.reconcile(w, t)
				}

				if st/100 == 2 && op.name == "team.create" {
					opDo(w, t, http.MethodDelete, teamsBase+"/mxc-"+strings.ToLower(a.name)+"?tenant=acme", "")
				}

				w.mxTeamVerdict(t, run, cell, "", problems, fmt.Sprintf("%s %s → %d %.200s [rule: %s]", method, path, st, strings.Join(strings.Fields(string(raw)), " "), exp.rule))
			})
		}
	}

	// Name rules: the admin with manage creates each bad name.
	adm := w.byName["adm"]
	for i, name := range mxBadTeamNames {
		cell := fmt.Sprintf("adm/team/create-bad-name-%d", i)
		t.Run(cell, func(t *testing.T) {
			body, _ := json.Marshal(map[string]string{"name": name})
			st, raw := w.do(http.MethodPost, teamsBase, adm.token, string(body), false)
			run.cells++
			run.byGroup["teams"]++
			var problems []string
			if st != http.StatusBadRequest {
				problems = append(problems, fmt.Sprintf("status %d, want 400", st))
			}

			if st/100 == 2 {
				opDo(w, t, http.MethodDelete, teamsBase+"/"+url.PathEscape(name)+"?tenant=acme", "")
			}

			w.mxTeamVerdict(t, run, cell, "", problems, fmt.Sprintf("POST %s %q → %d %s [rule: RFC-0039 §6.2 a name is not empty and not direct]", teamsBase, name, st, raw))
		})
	}
}

func (w *mxWorld) mxTeamVerdict(t *testing.T, run *mxRun, cell, known string, problems []string, msg string) {
	t.Helper()
	switch {
	case len(problems) == 0 && known != "":
		t.Errorf("%s: known defect %s no longer reproduces; remove it", cell, known)
	case len(problems) == 0:
	case known != "":
		run.known++
		run.defects = append(run.defects, cell+" ("+known+"): "+msg)
		t.Logf("KNOWN DEFECT %s: CELL %s :: %s :: %s", known, cell, msg, strings.Join(problems, "; "))
	default:
		run.mismatches++
		t.Errorf("CELL %s :: %s :: %s", cell, msg, strings.Join(problems, "; "))
	}
}

func mxTeamNames(raw []byte) []string {
	var out struct {
		Teams []struct {
			Name string `json:"name"`
		} `json:"teams"`
	}
	_ = json.Unmarshal(raw, &out)
	names := []string{}
	for _, tm := range out.Teams {
		names = append(names, tm.Name)
	}

	sort.Strings(names)
	return names
}

// oTeamsSeen: the teams a caller lists. The operator (naming acme) and
// an admin with manage: every team of the tenant. Any other seat: the
// teams it is in.
func (w *mxWorld) oTeamsSeen(a *mxActor) []string {
	tenant := a.tenant
	if a.op {
		tenant = "acme"
	}

	names := []string{}
	for _, tm := range w.teams {
		if tm.tenant != tenant {
			continue
		}

		if w.oTeamManage(a) || tm.seats[a.seat] {
			names = append(names, tm.name)
		}
	}

	sort.Strings(names)
	return names
}

// ── lifecycle sequences ──

// mxLifeCells runs two sequences on namespaces of their own, at the end
// of the run, as matrix cells through mxCell.
//
//	lifeRepin: a direct read and a direct none replace a team write; the
//	operator repins the namespace to another group; the direct grants
//	must still replace the team grant (B1).
//	lifeTrash: the owner (no manage) deletes the namespace, then the
//	direct read that replaces a team write, then restores it; rule 8
//	must refuse the grant delete, and the direct read must stand (M1).
//	lifeN2: the owner (no manage) lifts the team grant, changes the
//	direct grants (a read to write, a none removed), and puts the team
//	grant back. Each step is allowed (N2, below).
func (w *mxWorld) mxLifeCells(t *testing.T, run *mxRun) {
	owner, adm := w.byName["owner"], w.byName["adm"]
	dLessRead, dLessNone := w.byName["dLessRead"], w.byName["dLessNone"]
	var reviewers *mxTeam
	for _, tm := range w.teams {
		if tm.name == "reviewers" {
			reviewers = tm
		}
	}

	setup := func(label string) *mxNS {
		n := w.newNS(label, "seat", owner.token, "acme", owner.seat, true)
		w.grant(adm.token, dLessRead.seat, n.id, "read", nil)
		w.backend.directNone(t, dLessNone.seat, n.id)
		w.direct[dLessNone.seat+"|"+n.id] = mxDirect{access: "none"}
		w.teamGrant(reviewers, n.id, "write", []string{"post.decision"})
		return n
	}

	ticketOps := map[string]mxOp{}
	for _, op := range mxOps {
		if strings.HasPrefix(op.name, "ticket.") || op.name == "grant.delete" || op.name == "restore" || op.name == "delete" {
			ticketOps[op.name] = op
		}
	}

	// lifeRepin
	repin := setup("lifeRepin")
	opDo(w, t, http.MethodPost, "/api/v1/cluster/register", `{"node_id":"g2","base_url":"http://127.0.0.1:2"}`)
	opDo(w, t, http.MethodPost, "/api/v1/cluster/state/"+repin.id+"/repin", `{"node_id":"g2","without_data":true}`)
	for _, c := range []struct {
		a  *mxActor
		op string
	}{{dLessRead, "ticket.read"}, {dLessRead, "ticket.write"}, {dLessNone, "ticket.read"}, {dLessNone, "ticket.write"}, {w.byName["tWriteK"], "ticket.write"}} {
		t.Run(c.a.name+"/lifeRepin/"+c.op, func(t *testing.T) { w.mxCell(t, run, c.a, "lifeRepin", repin, ticketOps[c.op]) })
	}

	// lifeTrash: the owner trashes, changes the direct grant, restores.
	trash := setup("lifeTrash")
	st, raw := w.do(http.MethodDelete, nsBase+trash.id, owner.token, "", false)
	if st != http.StatusOK {
		t.Fatalf("lifeTrash: the owner's delete → %d %s", st, raw)
	}

	trash.trashed = true
	t.Run("owner/lifeTrash/grant.delete", func(t *testing.T) {
		// Rule 8: a team grants this (trashed) namespace to the grantee.
		exp := want(http.StatusForbidden, "RFC-0039 rule 8: live pin or trashed")
		st, raw := w.do(http.MethodDelete, "/api/v1/tenant/grants?username=mx-dlessread&namespace="+url.QueryEscape(trash.id), owner.token, "", false)
		run.cells++
		run.byGroup["life"]++
		var problems []string
		if st != exp.status {
			problems = append(problems, fmt.Sprintf("status %d, want %d", st, exp.status))
		}

		w.mxTeamVerdict(t, run, "owner/lifeTrash/grant.delete", "", problems,
			fmt.Sprintf("owner DELETE the direct read of mx-dlessread on trashed %s → %d %s [rule: %s]", trash.id, st, raw, exp.rule))
	})

	if st, raw := w.do(http.MethodPost, nsBase+trash.id+"/restore", owner.token, "", false); st != http.StatusOK {
		t.Fatalf("lifeTrash: the owner's restore → %d %s", st, raw)
	}

	trash.trashed = false
	t.Run("dLessRead/lifeTrash/ticket.write", func(t *testing.T) {
		w.mxCell(t, run, dLessRead, "lifeTrash", trash, ticketOps["ticket.write"])
	})

	w.mxLifeN2(t, run, setup, ticketOps)
}

// mxLifeN2 is the N2 ruling as expected behaviour. PERMISSIONS.md §5.8,
// rule 8 (RFC-0039 §6.3): "This rule holds only while a team grants the
// namespace. An owner without `manage` can remove that team grant, then
// change the direct grant, including a direct `none`, then add the team
// grant again. That is the same power an owner has when no team grants
// the namespace. An administrator who must stop an owner needs an
// organization policy (RFC-0040). This rule does not."
//
// So: while the team grant stands, the owner's change of the direct
// none is 403 (rule 8). The owner then removes the team grant (200),
// raises the direct read to write (200), removes the direct none (200),
// and puts the team grant back as write with no kinds (200). The
// tickets after it follow the new rows. (The grant route sets read or
// write only; a direct none is written by the store, so the sequence
// removes one.)
func (w *mxWorld) mxLifeN2(t *testing.T, run *mxRun, setup func(string) *mxNS, ticketOps map[string]mxOp) {
	owner := w.byName["owner"]
	dLessRead, dLessNone := w.byName["dLessRead"], w.byName["dLessNone"]
	var reviewers *mxTeam
	for _, tm := range w.teams {
		if tm.name == "reviewers" {
			reviewers = tm
		}
	}

	n := setup("lifeN2")
	q := url.QueryEscape(n.id)
	steps := []struct {
		name, method, path, body string
		status                   int
		rule                     string
		model                    func()
	}{
		{"grant.delete-under-team", http.MethodDelete, "/api/v1/tenant/grants?username=" + dLessNone.user + "&namespace=" + q, "",
			http.StatusForbidden, "rule 8: a team grants the namespace, so the owner changes no direct grant", nil},
		{"teamgrant.delete", http.MethodDelete, teamsBase + "/reviewers/grants?namespace=" + q, "",
			http.StatusOK, "rule 9: the owner with own removes the team grant on its own namespace",
			func() { delete(reviewers.grants, n.id) }},
		{"grant.set-write", http.MethodPost, "/api/v1/tenant/grants", fmt.Sprintf(`{"username":%q,"namespace":%q,"access":"write"}`, dLessRead.user, n.id),
			http.StatusOK, "N2: no team grant, so the owner changes the direct grant",
			func() { w.direct[dLessRead.seat+"|"+n.id] = mxDirect{access: "write"} }},
		{"grant.delete-none", http.MethodDelete, "/api/v1/tenant/grants?username=" + dLessNone.user + "&namespace=" + q, "",
			http.StatusOK, "N2: no team grant, so the owner removes the direct none",
			func() { delete(w.direct, dLessNone.seat+"|"+n.id) }},
		{"teamgrant.put-write", http.MethodPut, teamsBase + "/reviewers/grants", fmt.Sprintf(`{"namespace":%q,"access":"write"}`, n.id),
			http.StatusOK, "N2: the owner adds the team grant again, write and no kinds",
			func() { reviewers.grants[n.id] = mxDirect{access: "write"} }},
	}

	for _, sp := range steps {
		cell := "owner/lifeN2/" + sp.name
		t.Run(cell, func(t *testing.T) {
			st, raw := w.do(sp.method, sp.path, owner.token, sp.body, false)
			run.cells++
			run.byGroup["life"]++
			var problems []string
			if st != sp.status {
				problems = append(problems, fmt.Sprintf("status %d, want %d", st, sp.status))
			}

			if st/100 == 2 && sp.model != nil {
				sp.model()
			}

			w.mxTeamVerdict(t, run, cell, "", problems, fmt.Sprintf("owner %s %s → %d %s [rule: %s]", sp.method, sp.path, st, raw, sp.rule))
		})
	}

	// The tickets follow the rows the owner left: dLessNone has the team
	// write, dLessRead its direct write (which replaces the team grant
	// whole), tWriteK the team write with no kinds.
	for _, c := range []struct {
		a  *mxActor
		op string
	}{{dLessNone, "ticket.read"}, {dLessNone, "ticket.write"}, {dLessRead, "ticket.read"}, {dLessRead, "ticket.write"}, {w.byName["tWriteK"], "ticket.write"}} {
		t.Run(c.a.name+"/lifeN2/"+c.op, func(t *testing.T) { w.mxCell(t, run, c.a, "lifeN2", n, ticketOps[c.op]) })
	}
}
