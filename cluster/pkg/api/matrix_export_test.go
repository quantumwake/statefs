package api_test

// TestMatrixExport writes the permission matrix for people:
// docs/cluster/permission-matrix.json, the one data file. The one human
// view is the Security page of statefs.io
// (https://statefs.io/developers/security/), which reads this file from
// the pinned release; this repository keeps no second copy of the view.
//
// The file comes from the oracle (matrix_oracle_test.go,
// matrix_teams_test.go), never from a test run: they hold the EXPECTED
// answer of each actor × namespace situation × operation, the rule text,
// and the N/A cells with their reasons. The matrix tests
// (TestPermissionMatrixFull, TestPermissionMatrixPostgres) check that the
// code gives those answers.
//
//	go test ./pkg/api -run TestMatrixExport -update-matrix   writes the file
//	go test ./pkg/api -run TestMatrixExport                  fails if the file differs
//
// The stamp (the statefs version and commit) is written only with
// -update-matrix. Without the flag the test reuses the stamp of the
// committed JSON, so a new commit or tag alone does not fail it.

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode"
)

var updateMatrix = flag.Bool("update-matrix", false, "write docs/cluster/permission-matrix.json from the matrix oracle")

const (
	mxxDocsDir  = "../../../docs/cluster"
	mxxRFCDir   = "../../../docs/rfcs/cluster"
	mxxJSONName = "permission-matrix.json"
	mxxRegen    = "cd cluster && go test ./pkg/api -run TestMatrixExport -update-matrix"
)

// ── the document ──

type mxxDoc struct {
	About         mxxAbout              `json:"about"`
	Stamp         mxxStamp              `json:"stamp"`
	Counts        map[string]int        `json:"counts"`
	Answers       []mxxDef              `json:"answers"`
	Statuses      map[string]string     `json:"statuses"`
	RiskGroups    []mxxDef              `json:"risk_groups"`
	Areas         []mxxDef              `json:"areas"`
	Actors        []mxxDef              `json:"actors"`
	Situations    []mxxDef              `json:"situations"`
	Operations    []mxxOperation        `json:"operations"`
	NotApplicable []mxxNA               `json:"not_applicable"`
	Rules         map[string]mxxRule    `json:"rules"`
	Sections      map[string]mxxSection `json:"sections"`
	Oracles       map[string][]string   `json:"oracles"`
	// Cells is written last, one cell per line (renderMatrixJSON).
	Cells map[string]mxxCell `json:"-"`
}

type mxxAbout struct {
	Title      string   `json:"title"`
	Summary    []string `json:"summary"`
	World      []string `json:"world"`
	Regenerate string   `json:"regenerate"`
	CellKey    string   `json:"cell_key"`
	NotCells   string   `json:"not_cells"`
}

type mxxStamp struct {
	Version string `json:"version"`
	Commit  string `json:"commit"`
	Note    string `json:"note"`
}

type mxxDef struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Definition string `json:"definition"`
}

type mxxOperation struct {
	ID         string   `json:"id"`
	Area       string   `json:"area"`
	RiskGroup  string   `json:"risk_group"`
	Method     string   `json:"method"`
	Route      string   `json:"route"`
	Definition string   `json:"definition"`
	PerActor   bool     `json:"per_actor,omitempty"` // a team route: one answer per actor, the same in each situation
	Oracle     []string `json:"oracle"`
}

type mxxNA struct {
	Cell   string `json:"cell"`
	Reason string `json:"reason"`
}

type mxxRule struct {
	Text  string    `json:"text"`
	Cites []mxxCite `json:"cites,omitempty"`
}

type mxxCite struct {
	Ref   string `json:"ref"`
	Title string `json:"title,omitempty"`
	Link  string `json:"link,omitempty"`
}

type mxxSection struct {
	Title  string `json:"title"`
	Anchor string `json:"anchor"`
}

type mxxCell struct {
	Answer string    `json:"answer"`
	Status string    `json:"status,omitempty"`
	Listed *bool     `json:"listed,omitempty"`
	Verbs  []string  `json:"verbs,omitempty"`
	Kinds  *[]string `json:"kinds,omitempty"`
	Body   string    `json:"body,omitempty"`
	Rule   string    `json:"rule,omitempty"`
	Groups []string  `json:"groups,omitempty"`
	Reason string    `json:"reason,omitempty"`
}

// ── plain words ──

var mxxActorWords = map[string][2]string{
	"op":        {"operator", "Holds the cluster token. It has no seat and no identity. It runs the cluster."},
	"adm":       {"admin (manage)", "Admin seat of acme. Its credential holds read, write, own and manage."},
	"admNoMg":   {"admin (no manage)", "Admin seat of acme. Its key holds read, write and own, not manage."},
	"owner":     {"owner", "Member seat that made the namespaces of the situations other, otherK, trash and stale. It owns them."},
	"spOwn":     {"sponsor (own)", "Member seat that sponsors the owner with sponsor access own. It can act as the owner."},
	"spRead":    {"sponsor (read)", "Member seat that sponsors another seat with sponsor access read. In other, otherK, trash and stale it sees that seat's namespaces."},
	"peer":      {"member, no access", "Member seat of acme with no grant and no team."},
	"dRead":     {"direct read", "Member seat with a direct grant read on each namespace of acme."},
	"dWrite":    {"direct write", "Member seat with a direct grant write, with no kinds."},
	"dWriteK":   {"direct write + kind", "Member seat with a direct grant write that names the kind post.decision."},
	"dNone":     {"direct none", "Member seat with a direct grant none, in no team. None means no access."},
	"tRead":     {"team read", "Member seat in the team readers, which has a team grant read."},
	"tWriteK":   {"team write + kind", "Member seat in the team reviewers, which has a team grant write with the kind post.decision. It also sponsors the agent with access own."},
	"t2":        {"two teams", "Member seat in readers and in reviewers."},
	"dLessRead": {"direct read over team write", "Member seat with a direct grant read, in reviewers. The direct grant wins."},
	"dLessNone": {"direct none over team write", "Member seat with a direct grant none, in reviewers. The direct none wins."},
	"dMore":     {"direct write over team read", "Member seat with a direct grant write (no kinds), in readers. The direct grant wins."},
	"agent":     {"agent of a team member", "Agent seat with no grant and no team. Its key holds read and write. Its sponsor (tWriteK) is in reviewers."},
	"service":   {"service in the team", "Service seat in reviewers. Its key holds read and write."},
	"app":       {"application", "Application with its own key, seated in _cluster. It made the organization acme. It holds scopes, not caps."},
	"actAdm":    {"application as an admin", "The application acting as an admin seat of acme (act_as, admin true)."},
	"actMem":    {"application as a member", "The application acting as a member seat of acme that is in reviewers (act_as)."},
	"foreign":   {"seat of another organization", "Member seat of the organization other."},
	"retired":    {"retired seat", "Member seat of acme, in reviewers. The seat is removed after the token is made. That token holds nothing."},
	"removedAdm": {"removed administrator", "Admin seat of acme. The seat is removed after the token is made. That token holds nothing."},
	"demoted":    {"demoted administrator", "Admin seat of acme. The seat is demoted after the token is made. The token answers 401 token_out_of_date."},
	"oldApp":     {"removed application", "Application seated in _cluster. The seat is removed after the token is made. That token holds nothing."},
	"wOnly":     {"write-only key", "The seat of dWrite, with a key that holds only write."},
	"mgOnly":    {"manage-only key", "The admin seat of admNoMg, with a key that holds only manage."},
	"mgMember":  {"member manage key", "The seat of dWrite, with a key that holds only manage. The seat is not an administrator, so the team door still asks for read."},
	"ownOnly":   {"own-only key", "The owner seat (mx-oscar), with a key that holds only own. On its own namespace, a grant of none is allowed and a grant of read is refused."},
}

var mxxSituationWords = map[string][2]string{
	"other":   {"of another seat, no rules", "Namespace of acme that another seat owns. It has no allowed-kinds rules."},
	"otherK":  {"of another seat, with rules", "Namespace of acme that another seat owns. Rules: everyone may post post.comment; a grant can add post.decision."},
	"mine":    {"my own", "Namespace that the actor owns, with the same rules."},
	"opMade":  {"operator-made", "Namespace that the operator made, with rules. It has no owner and no creator, so each seat of acme reaches it."},
	"appMade": {"application-made", "Namespace that the application made, with rules. It has no owner. It is never open to each seat."},
	"trash":   {"in the trash", "Namespace that another seat owns, deleted. It can still be restored."},
	"stale":   {"stale team grant", "Namespace that another seat owns. Its team grants are from an earlier life of the same name, so they give nothing."},
	"xTenant": {"in another organization", "Namespace of the organization other. A team grant of acme names it."},
}

var mxxAreaOrder = []mxxDef{
	{"ticket", "Tickets", "A ticket is a short signed pass for one namespace. The storage node accepts data requests only with a ticket."},
	{"meta", "Record", "The namespace record, its columns and its indexes. One check covers the three."},
	{"listing", "Lists", "Searches that list namespaces. The cell says if this namespace is in the answer."},
	{"routing", "Placement and create", "Where the namespace lives, and a create that names it."},
	{"lifecycle", "Lifecycle", "Changes to the namespace: scope, durability, cordon, delete, restore, purge."},
	{"indexes", "Indexes", "Changes to the index declarations."},
	{"kinds", "Allowed kinds", "The rules that say which kinds of rows a writer may post."},
	{"grants", "Direct grants", "Grants that name one seat. The grant columns change the grant of the probe seat mx-probe."},
	{"teamgrant", "Team grants", "Grants that name a team. The columns change the grant of team mxt, which has no seats."},
	{"teams", "Teams and seats", "Team routes that name no namespace. One answer per actor, the same in each situation."},
	{"access", "Access views", "Who reaches what: every namespace one seat reaches, and every seat that reaches one namespace (RFC-0039 §6.3)."},
	{"appns", "Application routes", "The routes an application uses for the namespaces it made."},
	{"console", "Console only", "Routes that only the operator console credential opens. No actor here holds it."},
}

var mxxRiskGroups = []mxxDef{
	{"A", "Cross-organization", "A seat of one organization reaches a namespace of another organization. Tag on the cells of the actor foreign and of the situation xTenant (not the operator: it is in no organization)."},
	{"B", "Write or change without the right", "A seat that may not write gets a write ticket, or changes the namespace: its settings, lifecycle, indexes or placement."},
	{"C", "Read without the right", "A seat that may not read gets a read ticket, the record, or where the namespace lives."},
	{"D", "Grant changes", "A seat that may not do it gives access, removes access, or changes a team or its seats."},
	{"E", "Allowed kinds", "A seat sets kinds or rules that it may not set, or a write ticket carries a kind the writer may not post. Tag also on each write ticket that must carry kinds."},
	{"F", "Lists and metadata", "A list shows a namespace or a grant to a seat that may not see it."},
	{"G", "Counts", "A number counts something that the seat cannot open."},
}

var mxxAnswers = []mxxDef{
	{"allow", "Allow", "The caller gets what it asks for: a 2xx answer, a pass through the wall, or the namespace in the list."},
	{"deny", "Deny", "The permission check refuses: 401, 403 or 404, or the namespace is not in the list."},
	{"other", "Stopped by state", "The request stops for a reason other than the caller's rights: the namespace is in the trash or locked (409, 423), a restore or a purge finds nothing in the trash (404), or the test request is not complete (400)."},
	{"n/a", "N/A", "The combination cannot exist. The reason is in the cell."},
}

var mxxStatusWords = map[string]string{
	"2xx":  "Any 2xx answer.",
	"200":  "200 OK.",
	"pass": "The route lets the caller through the wall: any answer but 401, 403 or 404. What follows is a body check or the member's business.",
	"400":  "400: the request is not complete or not valid. Here it comes after the permission check.",
	"401":  "401: the credential is not the kind this route takes.",
	"403":  "403: refused.",
	"404":  "404: not found for this caller. A namespace that the caller may not see is not found.",
	"409":  "409: the namespace is in the trash, or its name is taken by one in the trash.",
	"423":  "423: locked. The namespace takes no write now.",
}

// mxxOpWords: risk group and plain words for each operation.
var mxxOpWords = map[string][2]string{
	"ticket.read":         {"C", "Ask for a ticket to read the namespace."},
	"ticket.write":        {"B", "Ask for a ticket to write the namespace. With rules, the ticket must name the kinds that the caller may post."},
	"record":              {"C", "Read the namespace record: name, scope and settings."},
	"columns":             {"C", "Read the column list of the namespace. Same check as the record."},
	"index.detail":        {"C", "Read the index declarations of the namespace. Same check as the record."},
	"list.name":           {"F", "Find namespaces by display name. Is this namespace in the answer?"},
	"list.scope":          {"F", "Find namespaces by scope. Is this namespace in the answer?"},
	"list.counts":         {"G", "Find by name, with counts. The counts must agree with the list."},
	"list.trash":          {"F", "List the namespaces in the trash. Is this namespace in the answer?"},
	"create.existing":     {"B", "Send a create with the name of a namespace that exists. This must never take it over."},
	"scope.patch":         {"B", "Change the scope of the namespace."},
	"durability":          {"B", "Change the durability mode of the namespace."},
	"cordon":              {"B", "Stop new writers on the namespace."},
	"uncordon":            {"B", "Let writers back on the namespace."},
	"delete":              {"B", "Delete the namespace: it goes to the trash."},
	"restore":             {"B", "Bring the namespace back from the trash."},
	"purge":               {"B", "Remove a namespace in the trash for ever. The test sends no confirm, so an allowed caller gets 400."},
	"indexes.declare":     {"B", "Replace the index declarations."},
	"index.add":           {"B", "Add one index."},
	"index.drop":          {"B", "Remove one index."},
	"index.rebuild":       {"B", "Rebuild one index."},
	"kinds.put":           {"E", "Set the allowed-kinds rules of the namespace."},
	"kinds.delete":        {"E", "Remove the allowed-kinds rules of the namespace."},
	"grant.create":        {"D", "Give the probe seat a direct grant read on the namespace."},
	"grant.none":          {"D", "Give the probe seat a direct grant of none on the namespace. none grants no access."},
	"grant.kinds":         {"E", "Give the probe seat a direct grant write with the kind post.decision."},
	"grant.delete":        {"D", "Remove the direct grant of the probe seat."},
	"grants.list":         {"F", "List the grants on the namespace. Is this namespace in the answer?"},
	"appns.patch":         {"B", "Change the namespace on the application route."},
	"appns.delete":        {"B", "Delete the namespace on the application route."},
	"appns.restore":       {"B", "Restore the namespace on the application route."},
	"appns.list":          {"F", "List namespaces on the application route. Is this namespace in the answer?"},
	"transfer.create":     {"B", "Start a transfer of the namespace to another node group."},
	"transfer.list":       {"C", "List the transfers of the namespace."},
	"move":                {"B", "Move the namespace to another organization."},
	"route":               {"C", "Ask where the namespace lives: its node group and member address."},
	"resolve":             {"B", "Ask for the writer placement of the namespace."},
	"repin":               {"B", "Pin the namespace to another node group. The test body has no without_data, so the operator gets 400."},
	"teamgrant.put-read":  {"D", "Set the access of team mxt on the namespace to read."},
	"teamgrant.put-write": {"D", "Set the access of team mxt on the namespace to write, with no kinds field."},
	"teamgrant.put-kinds": {"E", "Set the access of team mxt to write, with the kind post.decision."},
	"teamgrant.delete":    {"D", "Remove the grant of team mxt on the namespace."},
	"access.seat":         {"F", "Read your own seat's access view. Is this namespace in it, with the right access?"},
	"access.seat.probe":   {"F", "Read the access view of the probe seat mx-probe. Is this namespace in it, with the right access?"},
	"access.ns":           {"F", "Read the access view of the namespace: each seat that reaches it, with its access."},
	"teams.list":          {"F", "List the teams. An admin with manage sees each team; a seat sees the teams it is in."},
	"team.create":         {"D", "Make a team."},
	"team.rename":         {"D", "Rename a team."},
	"team.delete":         {"D", "Delete a team, with its seats and grants."},
	"member.add":          {"D", "Add a seat (mx-dread) to a team."},
	"member.remove":       {"D", "Remove a seat (mx-peer) from a team."},
	"member.add-self":     {"D", "Add your own seat to a team."},
	"member.remove-self":  {"D", "Remove your own seat from a team."},
	"member.add-retired":  {"D", "Add a retired seat to a team."},
	"member.add-foreign":  {"D", "Add a seat of another organization to a team."},
	"member.add-app":      {"D", "Add the application's seat to a team."},
}

// mxxOracleOf names the oracle functions that decide each area, for the
// reader. TestMatrixExport fails if a name is not a function of the oracle.
var mxxOracleOf = map[string][]string{
	"ticket":    {"oTicket", "oReach", "oEffective", "oTrashSees", "oRetiredHoldsNothing"},
	"meta":      {"oMeta", "oReach", "oTrashSees"},
	"listing":   {"oListing", "oReach", "oTrashSees"},
	"lifecycle": {"oLifecycleOp", "oLifecycle", "oNotTrashed"},
	"indexes":   {"oLifecycleOp", "oLifecycle", "oNotTrashed"},
	"kinds":     {"oKinds", "oNotTrashed"},
	"grants":    {"oGrants", "oTeamGrantsSeat"},
	"appns":     {"oAppNS"},
	"console":   {"mxExpect"},
	"routing":   {"oRouting", "oMeta"},
	"teamgrant": {"oTeamGrantOp", "oTeamDoor", "oTeamManage"},
	"teams":     {"mxTeamOps", "seatOp", "oTeamDoor", "oTeamManage", "oTeamsSeen"},
	"access":    {"oAccessView", "oSeatAccess", "oNamespaceSeats", "oEffective"},
}

// ── the build ──

func TestMatrixExport(t *testing.T) {
	w, _ := newMatrixFake(t)
	doc := buildMatrixDoc(t, w)
	jsonPath := filepath.Join(mxxDocsDir, mxxJSONName)
	if *updateMatrix {
		doc.Stamp = mxxGitStamp()
	} else {
		old, err := os.ReadFile(jsonPath)
		if err != nil {
			t.Fatalf("%s: %v. Run: %s", jsonPath, err, mxxRegen)
		}

		var prev struct {
			Stamp mxxStamp `json:"stamp"`
		}
		if err := json.Unmarshal(old, &prev); err != nil {
			t.Fatalf("%s is not JSON: %v. Run: %s", jsonPath, err, mxxRegen)
		}

		doc.Stamp = prev.Stamp
	}

	js := renderMatrixJSON(t, doc)
	if *updateMatrix {
		if err := os.WriteFile(jsonPath, js, 0o644); err != nil {
			t.Fatal(err)
		}

		t.Logf("wrote %s (%d bytes): %d cells", jsonPath, len(js), len(doc.Cells))
		return
	}

	got, err := os.ReadFile(jsonPath)
	if err != nil {
		t.Fatalf("%s: %v. Run: %s", jsonPath, err, mxxRegen)
	}

	if !bytes.Equal(got, js) {
		t.Errorf("%s does not match the oracle (%s). Run: %s, and commit the file", jsonPath, mxxFirstDiff(got, js), mxxRegen)
	}
}

func buildMatrixDoc(t *testing.T, w *mxWorld) *mxxDoc {
	t.Helper()
	facts := mxxOracleFacts(t)
	sections := mxxPermissionSections(t)
	doc := &mxxDoc{
		About:         mxxAboutText(),
		Counts:        map[string]int{},
		Answers:       mxxAnswers,
		Statuses:      mxxStatusWords,
		RiskGroups:    mxxRiskGroups,
		Areas:         mxxAreaOrder,
		Rules:         map[string]mxxRule{},
		Sections:      map[string]mxxSection{},
		Oracles:       map[string][]string{},
		Cells:         map[string]mxxCell{},
		NotApplicable: []mxxNA{},
	}

	for _, name := range mxActorNames {
		words, ok := mxxActorWords[name]
		if !ok {
			t.Fatalf("actor %s has no words in mxxActorWords", name)
		}

		doc.Actors = append(doc.Actors, mxxDef{ID: name, Name: words[0], Definition: words[1]})
	}

	for _, s := range mxSituations {
		words, ok := mxxSituationWords[s]
		if !ok {
			t.Fatalf("situation %s has no words in mxxSituationWords", s)
		}

		doc.Situations = append(doc.Situations, mxxDef{ID: s, Name: words[0], Definition: words[1]})
	}

	// The operations, in area order, then in the order of the matrix.
	areaOf := map[string]string{}
	for _, op := range mxOps {
		areaOf[op.name] = mxOpGroup(op.name)
	}

	for _, op := range mxTeamOps {
		areaOf[op.name] = "teams"
	}

	addOp := func(name, pattern string, perActor bool) {
		words, ok := mxxOpWords[name]
		if !ok {
			t.Fatalf("operation %s has no words in mxxOpWords", name)
		}

		area := areaOf[name]
		oracle, ok := mxxOracleOf[area]
		if !ok {
			t.Fatalf("area %s has no oracle in mxxOracleOf", area)
		}

		if name == "grants.list" {
			oracle = []string{"oGrantList"}
		}

		for _, fn := range oracle {
			f, ok := facts[fn]
			if !ok {
				t.Fatalf("mxxOracleOf names %s, which is not a function of the oracle", fn)
			}

			if len(f) > 0 {
				doc.Oracles[fn] = f
			}
		}

		method, route, _ := strings.Cut(pattern, " ")
		doc.Operations = append(doc.Operations, mxxOperation{
			ID: name, Area: area, RiskGroup: words[0], Method: method, Route: route,
			Definition: words[1], PerActor: perActor, Oracle: oracle,
		})
	}

	for _, area := range mxxAreaOrder {
		for _, op := range mxOps {
			if areaOf[op.name] == area.ID {
				addOp(op.name, op.pattern, false)
			}
		}

		if area.ID != "teams" {
			continue
		}

		for _, op := range mxTeamOps {
			addOp(op.name, op.pattern, true)
		}
	}

	if len(doc.Operations) != len(mxOps)+len(mxTeamOps) {
		t.Fatalf("%d operations placed, want %d: an area is missing from mxxAreaOrder", len(doc.Operations), len(mxOps)+len(mxTeamOps))
	}

	addRule := func(text string) string {
		sum := sha1.Sum([]byte(text))
		id := "r-" + hex.EncodeToString(sum[:])[:8]
		if _, ok := doc.Rules[id]; ok {
			return id
		}

		doc.Rules[id] = mxxRule{Text: text, Cites: mxxCites(text, sections, doc.Sections)}
		return id
	}

	// The namespace operations: actor × situation × operation.
	for _, a := range w.actors {
		for _, s := range mxSituations {
			key := a.name + "/" + s
			if reason, na := mxNotApplicable[key]; na {
				for _, op := range mxOps {
					doc.Cells[key+"/"+op.name] = mxxCell{Answer: "n/a", Reason: reason}
				}

				doc.NotApplicable = append(doc.NotApplicable, mxxNA{Cell: key + "/*", Reason: reason})
				continue
			}

			n := w.ns[a.situation[s]]
			if n == nil {
				t.Fatalf("%s: no namespace and not N/A", key)
			}

			for _, op := range mxOps {
				exp := w.mxExpect(a, n, op.name)
				c := mxxCellOf(exp)
				if mxxNothingToRestore(a, n, op.name, exp) {
					c.Answer = "other"
				}

				c.Rule = addRule(exp.rule)
				c.Groups = mxxGroups(a, n, mxxOpWords[op.name][0], c)
				doc.Cells[key+"/"+op.name] = c
			}
		}
	}

	// The team routes: one answer per actor.
	for _, a := range w.actors {
		for _, op := range mxTeamOps {
			key := a.name + "/team/" + op.name
			if _, _, _, ok := op.req(a); !ok {
				reason := mxxTeamNA(a, op.name)
				doc.Cells[key] = mxxCell{Answer: "n/a", Reason: reason}
				doc.NotApplicable = append(doc.NotApplicable, mxxNA{Cell: key, Reason: reason})
				continue
			}

			exp := op.expect(w, a)
			c := mxxCellOf(exp)
			c.Rule = addRule(exp.rule)
			groups := []string{mxxOpWords[op.name][0]}
			if !a.op && !a.app && a.tenant != "acme" {
				groups = append([]string{"A"}, groups...)
			}

			c.Groups = groups
			doc.Cells[key] = c
		}
	}

	sort.Slice(doc.NotApplicable, func(i, j int) bool { return doc.NotApplicable[i].Cell < doc.NotApplicable[j].Cell })
	for _, c := range doc.Cells {
		doc.Counts["cells"]++
		doc.Counts[c.Answer]++
	}

	doc.Counts["actors"] = len(doc.Actors)
	doc.Counts["situations"] = len(doc.Situations)
	doc.Counts["operations"] = len(doc.Operations)
	doc.Counts["rules"] = len(doc.Rules)
	return doc
}

// mxxCellOf turns one expectation into a cell.
func mxxCellOf(exp mxWant) mxxCell {
	c := mxxCell{Answer: "deny", Status: strconv.Itoa(exp.status), Verbs: exp.verbs, Body: exp.body}
	if exp.kindsSet {
		k := append([]string{}, exp.kinds...)
		c.Kinds = &k
	}

	switch {
	case exp.wall:
		c.Answer, c.Status = "allow", "pass"
	case exp.listed >= 0:
		l := exp.listed == 1
		c.Listed = &l
		if l {
			c.Answer = "allow"
		}
	case exp.class2xx:
		c.Answer, c.Status = "allow", "2xx"
	case exp.status/100 == 2:
		c.Answer = "allow"
	case exp.status == 401 || exp.status == 403 || exp.status == 404:
		c.Answer = "deny"
	default:
		c.Answer = "other"
	}

	return c
}

// mxxNothingToRestore: a restore or a purge of a live namespace is 404,
// because nothing is in the trash. That is the state of the namespace,
// not a refusal of the caller. A 404 of the tenant wall stays a deny.
func mxxNothingToRestore(a *mxActor, n *mxNS, op string, exp mxWant) bool {
	switch op {
	case "restore", "purge", "appns.restore":
		return !n.trashed && exp.status == 404 && (a.op || strings.Contains(exp.rule, "not in the trash"))
	}

	return false
}

// mxxGroups: the operation's risk group, A when the actor and the
// namespace are in different organizations, E when a write ticket must
// carry kinds.
func mxxGroups(a *mxActor, n *mxNS, opGroup string, c mxxCell) []string {
	var g []string
	home := a.tenant
	if a.app {
		home = "acme" // the organization the application made
	}

	if !a.op && n.tenant != home {
		g = append(g, "A")
	}

	g = append(g, opGroup)
	if c.Kinds != nil && opGroup != "E" {
		g = append(g, "E")
	}

	sort.Strings(g)
	return g
}

func mxxTeamNA(a *mxActor, op string) string {
	switch {
	case a.op:
		return "The operator holds no identity, so it has no seat to add or remove."
	case a.app:
		return "An application holds no seat in the organization."
	}

	switch op {
	case "member.add", "member.remove":
		return "The actor is the seat that this request names. The self columns cover that case."
	case "member.add-retired":
		return "The actor is the retired seat itself."
	case "member.add-foreign":
		return "The actor is the seat of another organization itself."
	}

	return "The actor is the seat that this request names."
}

func mxxAboutText() mxxAbout {
	return mxxAbout{
		Title: "statefs permission matrix: the expected answers",
		Summary: []string{
			"This page shows the answer that statefs must give when an actor does an operation on a namespace.",
			"The answers come from the oracle of the permission matrix test (cluster/pkg/api/matrix_oracle_test.go and matrix_teams_test.go). The oracle is written from docs/cluster/PERMISSIONS.md and RFC-0039 §6.3. It calls no production decision function.",
			"These are expected answers only. They are not test results. The tests TestPermissionMatrixFull (in-memory store) and TestPermissionMatrixPostgres (Postgres) send each request and check that the code gives this answer.",
			"Where PERMISSIONS.md says nothing, the oracle records what the code does today. Those lines say \"rule from code\" in the oracle. They are a record of today's behaviour, not an independent check.",
		},
		World: []string{
			"Two organizations: acme, which the application made, and other, which the operator made.",
			"Each namespace of acme has the direct grants and the team grants that the actor names describe.",
			"Teams of acme: reviewers (write, kind post.decision: tWriteK, t2, service, actMem, retired, dLessRead, dLessNone), readers (read: tRead, t2, dMore), probes (the probe seat), mxt (no seats; write with post.decision on each namespace; the team-grant columns change it), mxm (each seat of acme), mxr and mxd (empty; renamed and deleted by the team columns).",
			"The probe seat mx-probe is a member of acme. The direct-grant columns change its grant. It is in the team probes. That team reads each namespace of acme except the one that the own-only key owns. Rule 8 (RFC-0039) applies where that team grant stands.",
			"Rules on a namespace with rules: everyone may post post.comment; a grant can add post.decision.",
		},
		Regenerate: mxxRegen,
		CellKey:    "A cell key is actor/situation/operation, or actor/team/operation for a team route. It is also the name of the subtest in TestPermissionMatrixFull.",
		NotCells:   "The matrix test also runs checks that are not cells here: the isolation scan of each answer, the reads of the tenant and operator routes, the graph counts, a failed grant read, the agreement of the route with the tickets (route is 200 exactly when a read or a write ticket is, with two listed exceptions: the operator and the application), the store refusing a grant on a trashed pin, the team-name rules, and three sequences (a repin, a grant change in the trash, and the N2 ruling).",
	}
}

// ── citations ──

var (
	mxxRFCRe = regexp.MustCompile(`RFC-(\d{4})(?: (§[\d.]+|rule \d+))?`)
	mxxSecRe = regexp.MustCompile(`§(\d+[a-z]?(?:\.\d+)*)`)
	// mxxTeamRe: the RFC-0039 rulings Q3, Q4 (team seats) and N1, N2
	// (the owner path), which PERMISSIONS.md §5.8 states.
	mxxTeamRe = regexp.MustCompile(`^(Q\d|N\d)\b`)
	mxxHead   = regexp.MustCompile(`^#{2,4} (\d+[a-z]?(?:\.\d+)*)\.? (.+)$`)
)

// mxxCites reads the references in a rule: RFC-NNNN (with a § or a rule
// number) and the § of PERMISSIONS.md.
func mxxCites(text string, all, used map[string]mxxSection) []mxxCite {
	var out []mxxCite
	seen := map[string]bool{}
	for _, m := range mxxRFCRe.FindAllStringSubmatch(text, -1) {
		ref := strings.TrimSpace(m[0])
		if seen[ref] {
			continue
		}

		seen[ref] = true
		out = append(out, mxxCite{Ref: ref, Link: mxxRFCLink(m[1])})
	}

	rest := mxxRFCRe.ReplaceAllString(text, "")
	if mxxTeamRe.MatchString(text) {
		rest += " §5.8"
	}

	for _, m := range mxxSecRe.FindAllStringSubmatch(rest, -1) {
		ref := "PERMISSIONS.md §" + m[1]
		if seen[ref] {
			continue
		}

		seen[ref] = true
		c := mxxCite{Ref: ref, Link: "PERMISSIONS.md"}
		if s, ok := all[m[1]]; ok {
			c.Title, c.Link = s.Title, "PERMISSIONS.md#"+s.Anchor
			used["§"+m[1]] = s
		}

		out = append(out, c)
	}

	return out
}

// mxxRFCLink answers the path of an RFC beside this page, or "" when the
// RFC is not in this repository.
func mxxRFCLink(num string) string {
	matches, _ := filepath.Glob(filepath.Join(mxxRFCDir, "RFC-"+num+"-*.md"))
	if len(matches) == 0 {
		return ""
	}

	return "../rfcs/cluster/" + filepath.Base(matches[0])
}

// mxxPermissionSections reads the numbered headings of PERMISSIONS.md.
func mxxPermissionSections(t *testing.T) map[string]mxxSection {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(mxxDocsDir, "PERMISSIONS.md"))
	if err != nil {
		t.Fatal(err)
	}

	out := map[string]mxxSection{}
	for _, line := range strings.Split(string(raw), "\n") {
		m := mxxHead.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}

		heading := strings.TrimLeft(line, "# ")
		out[m[1]] = mxxSection{Title: m[2], Anchor: mxxAnchor(heading)}
	}

	return out
}

// mxxAnchor is the anchor GitHub gives a heading: lower case, letters,
// digits, marks, '-' and '_' kept, a space made '-', the rest dropped.
func mxxAnchor(heading string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(heading)) {
		switch {
		case r == ' ':
			b.WriteRune('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r):
			b.WriteRune(r)
		}
	}

	return b.String()
}

// mxxOracleFacts reads the "rule from code:" notes of each oracle
// function: the lines where PERMISSIONS.md is silent and the oracle
// records the code.
func mxxOracleFacts(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	fset := token.NewFileSet()
	for _, name := range []string{"matrix_oracle_test.go", "matrix_teams_test.go"} {
		file, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}

		inside := func(from, to token.Pos) []string {
			facts := []string{}
			for _, cg := range file.Comments {
				if cg.Pos() < from || cg.End() > to {
					continue
				}

				text := cg.Text()
				i := strings.Index(text, "rule from code:")
				if i < 0 {
					continue
				}

				facts = append(facts, strings.Join(strings.Fields(text[i+len("rule from code:"):]), " "))
			}

			return facts
		}

		for _, d := range file.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				from := d.Pos()
				if d.Doc != nil {
					from = d.Doc.Pos()
				}

				out[d.Name.Name] = inside(from, d.End())
			case *ast.GenDecl:
				for _, s := range d.Specs {
					vs, ok := s.(*ast.ValueSpec)
					if !ok {
						continue
					}

					for _, id := range vs.Names {
						out[id.Name] = inside(vs.Pos(), vs.End())
					}
				}
			}
		}
	}

	return out
}

// ── the stamp ──

func mxxGitStamp() mxxStamp {
	run := func(args ...string) string {
		out, err := exec.Command("git", args...).Output()
		if err != nil {
			return "unknown"
		}

		return strings.TrimSpace(string(out))
	}

	return mxxStamp{
		Version: run("describe", "--tags", "--always"),
		Commit:  run("rev-parse", "--short=12", "HEAD"),
		Note:    "The statefs commit that was checked out when this file was made. The file itself lands in a later commit.",
	}
}

// ── the files ──

// renderMatrixJSON writes the document with sorted map keys, and the
// cells last, one cell per line, so a change reads as a small diff.
func renderMatrixJSON(t *testing.T, doc *mxxDoc) []byte {
	t.Helper()
	var head bytes.Buffer
	enc := json.NewEncoder(&head)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		t.Fatal(err)
	}

	out := bytes.TrimSuffix(bytes.TrimRight(head.Bytes(), "\n"), []byte("}"))
	out = bytes.TrimRight(out, "\n")
	var b bytes.Buffer
	b.Write(out)
	b.WriteString(",\n  \"cells\": {\n")
	keys := mxKeys(doc.Cells)
	for i, k := range keys {
		var line bytes.Buffer
		e := json.NewEncoder(&line)
		e.SetEscapeHTML(false)
		if err := e.Encode(doc.Cells[k]); err != nil {
			t.Fatal(err)
		}

		kq, _ := json.Marshal(k)
		b.WriteString("    ")
		b.Write(kq)
		b.WriteString(": ")
		b.Write(bytes.TrimRight(line.Bytes(), "\n"))
		if i < len(keys)-1 {
			b.WriteString(",")
		}

		b.WriteString("\n")
	}

	b.WriteString("  }\n}\n")
	if !json.Valid(b.Bytes()) {
		t.Fatal("the matrix JSON is not valid")
	}

	return b.Bytes()
}

func mxxFirstDiff(got, want []byte) string {
	g, w := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := 0; i < len(g) && i < len(w); i++ {
		if g[i] != w[i] {
			return fmt.Sprintf("first difference at line %d: have %.120q, want %.120q", i+1, g[i], w[i])
		}
	}

	return fmt.Sprintf("have %d lines, want %d", len(g), len(w))
}
