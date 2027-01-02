package api_test

// The world of the generated permission matrix (matrix_full_test.go):
// the actors, the namespaces, and the facts that relate them. The world is
// built ONCE per backend, through the real routes wherever a route
// exists, and through the backend's own hooks only where no route exists
// yet (teams, a direct `none`, sponsorship, a stale team incarnation).
// The same builder runs on the in-memory fake (identity_test.go) and on
// Postgres, so the two answer the same questions about the same world.

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	_ "github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/assertion"
)

// mxConsoleToken turns the console-only routes ON, so the matrix sees
// their real refusal (403) and not the "not configured" answer (503).
// No actor of the matrix holds it.
const mxConsoleToken = "mx-console-token-0123456789abcdef0123456789"

// mxRules are the allowed kinds of every namespace that has rules.
var mxRules = cluster.AllowedKinds{Everyone: []string{"post.comment"}, ByGrant: []string{"post.decision"}}

const mxRulesJSON = `{"everyone":["post.comment"],"by_grant":["post.decision"]}`

// mxBackend is what differs between the fake and Postgres: the store
// hooks for the facts that no route writes yet.
type mxBackend interface {
	name() string
	store() api.IdentityStore
	addTeam(t *testing.T, tenantID, name string, seats ...string) string
	// teamGrant writes a team grant. stale writes an incarnation that is
	// not the pin's, as a grant left over from an earlier life of the name.
	teamGrant(t *testing.T, teamID, ns, access string, kinds []string, stale bool)
	directNone(t *testing.T, seat, ns string)
	sponsor(t *testing.T, child, sponsor, access string)
	// failGrantReads makes the grant read fail (true) or work (false).
	// Only the fake can do this; ok=false means "not on this backend".
	failGrantReads(on bool) (ok bool)
	// The two below stage rows that no route of this build writes
	// (credentialhome_matrix_test.go). markSelfService makes the tenant an
	// account's own. forgetHome takes the tenant stamp off username's
	// password and keys, as on a row from before the stamp.
	markSelfService(t *testing.T, slug string)
	forgetHome(t *testing.T, username string)
}

// mxActor is one caller of the matrix.
type mxActor struct {
	name      string
	op        bool // the cluster token; no identity
	app       bool // an application key (a _cluster seat)
	token     string
	user      string
	seat      string // membership id
	tenant    string // slug
	tenantID  string
	admin     bool
	caps      []string
	retired   bool
	demoted   bool // the token says administrator; the seat is live and is not
	actAs     bool
	situation map[string]string // situation -> namespace id
}

func (a *mxActor) can(c string) bool {
	if c == auth.CapOwn && contains(a.caps, auth.CapManage) {
		return true // manage implies own (PERMISSIONS.md §5 rule 1)
	}

	return contains(a.caps, c)
}

// mxNS is one namespace and the facts the oracle reads about it.
type mxNS struct {
	id, display string
	label       string // the situation label, for names
	tenant      string // slug
	owner       string // membership id, "" = no owner
	creator     string // application membership id, "" = none
	rules       bool
	trashed     bool
	staleTeams  bool // its team grants carry an old incarnation
}

type mxDirect struct {
	access string
	kinds  []string
}

type mxTeam struct {
	id, name, tenant string
	seats            map[string]bool
	grants           map[string]mxDirect // ns -> access and kinds
}

type mxSponsor struct{ sponsor, access string }

// mxWorld is the whole fixture. Its facts are written by the builder at
// the same time as the backend's rows, so the oracle never reads the
// backend.
type mxWorld struct {
	t        *testing.T
	backend  mxBackend
	h        http.Handler
	ts       *httptest.Server
	mint     *auth.JWT
	tenants  map[string]postgres.Tenant // slug -> tenant
	actors   []*mxActor
	byName   map[string]*mxActor
	ns       map[string]*mxNS // id -> namespace
	nsOrder  []string
	direct   map[string]mxDirect // seat|ns -> direct grant
	teams    []*mxTeam
	sponsors map[string]mxSponsor // child seat -> sponsor
	seatUser map[string]string    // seat -> username
	seatTen  map[string]string    // seat -> tenant slug
	// seatAdmin and seatRetired are facts of the SEAT, not of a token:
	// the access views describe the seat (RFC-0039 §6.3).
	seatAdmin   map[string]bool
	seatRetired map[string]bool
	probe       string // the probe seat: grant routes write ITS grant
	appSeat     string
	n           int
}

// do runs one request in process and answers the status and the body.
func (w *mxWorld) do(method, path, bearer, body string, operator bool) (int, []byte) {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if operator {
		req.Header.Set("X-Cluster-Token", "op-token")
	}

	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	raw, _ := io.ReadAll(rec.Result().Body)
	return rec.Code, raw
}

func (w *mxWorld) must(what string, status int, raw []byte) {
	w.t.Helper()
	if status/100 != 2 {
		w.t.Fatalf("setup %s: %d %s", what, status, raw)
	}
}

func (w *mxWorld) asOp(what, method, path, body string) []byte {
	w.t.Helper()
	st, raw := w.do(method, path, "", body, true)
	w.must(what, st, raw)
	return raw
}

func (w *mxWorld) as(what, tok, method, path, body string) []byte {
	w.t.Helper()
	st, raw := w.do(method, path, tok, body, false)
	w.must(what, st, raw)
	return raw
}

// mintFor mints an acting token for a seat, as the exchange would for a
// password (persons) or a key (agents and services): the matrix tests
// what a token may do, not how it was obtained. act_as tokens go
// through the real exchange (buildMatrixWorld).
func (w *mxWorld) mintFor(a *mxActor, kind string) {
	w.t.Helper()
	id := auth.Identity{
		Username: a.user, Kind: kind, TenantSlug: a.tenant, TenantID: a.tenantID,
		MembershipID: a.seat, IsAdmin: a.admin, Caps: a.caps,
	}
	ident, ok, err := w.backend.store().IdentityByUsername(context.Background(), a.user)
	if err != nil || !ok {
		w.t.Fatalf("identity %s: %v %v", a.user, ok, err)
	}

	id.IdentityID = ident.ID
	tok, err := w.mint.Mint(id.Claims(), time.Hour)
	if err != nil {
		w.t.Fatal(err)
	}

	a.token = tok
}

// seatOf answers the membership id of username in tenant.
func (w *mxWorld) seatOf(username, slug string) string {
	w.t.Helper()
	ctx := context.Background()
	ident, ok, err := w.backend.store().IdentityByUsername(ctx, username)
	if err != nil || !ok {
		w.t.Fatalf("identity %s: %v %v", username, ok, err)
	}

	m, ok, err := w.backend.store().MembershipOf(ctx, ident.ID, w.tenants[slug].ID)
	if err != nil || !ok {
		w.t.Fatalf("seat %s in %s: %v %v", username, slug, ok, err)
	}

	w.seatUser[m.ID] = username
	w.seatTen[m.ID] = slug
	return m.ID
}

func (w *mxWorld) tenantRefresh(slug string) {
	w.t.Helper()
	tn, ok, err := w.backend.store().TenantBySlug(context.Background(), slug)
	if err != nil || !ok {
		w.t.Fatalf("tenant %s: %v %v", slug, ok, err)
	}

	w.tenants[slug] = tn
}

// newNS pins one namespace through the route its creator would use.
// how: "seat" (the token's own create), "op" (operator-made, no owner),
// "app" (the application's route, no owner, a creator).
func (w *mxWorld) newNS(label, how, tok, tenant string, owner string, rules bool) *mxNS {
	w.t.Helper()
	w.n++
	n := &mxNS{
		id: fmt.Sprintf("mx%02d-%s", w.n, strings.ToLower(label)), display: fmt.Sprintf("Disp%02d-%s", w.n, strings.ToLower(label)),
		label: label, tenant: tenant, owner: owner, rules: rules,
	}
	body := fmt.Sprintf(`{"namespace":%q,"display_name":%q,"scope":{"mxid":%q}}`, n.id, n.display, n.id)
	switch how {
	case "seat":
		w.as("pin "+n.id, tok, http.MethodPost, "/api/v1/cluster/namespaces", body)
	case "op":
		w.asOp("pin "+n.id, http.MethodPost, "/api/v1/cluster/namespaces?tenant="+tenant,
			fmt.Sprintf(`{"namespace":%q,"display_name":%q,"scope":{"tenant":%q,"mxid":%q}}`, n.id, n.display, tenant, n.id))
	case "app":
		w.as("pin "+n.id, tok, http.MethodPost, "/api/v1/tenant/namespaces?tenant="+tenant, body)
		n.creator = w.appSeat
	}

	w.asOp("index "+n.id, http.MethodPatch, "/api/v1/cluster/namespaces/"+n.id+"/indexes",
		`{"indexes":[{"name":"by_seq","type":"btree","column":"seq"}]}`)
	if rules {
		w.asOp("rules "+n.id, http.MethodPut, "/api/v1/cluster/namespaces/"+n.id+"/allowed-kinds?tenant="+tenant, mxRulesJSON)
	}

	w.ns[n.id] = n
	w.nsOrder = append(w.nsOrder, n.id)
	return n
}

// mxSituations are the namespace situations of the matrix, as the old
// audit (audit32/matrix.md) defined them, seen from the actor.
var mxSituations = []string{"other", "otherK", "mine", "opMade", "appMade", "trash", "stale", "xTenant"}

// mxActorNames are the 24 actors of the audit, in its order.
var mxActorNames = []string{
	"op", "adm", "admNoMg", "owner", "spOwn", "spRead", "peer", "dRead", "dWrite", "dWriteK", "dNone",
	"tRead", "tWriteK", "t2", "dLessRead", "dLessNone", "dMore", "agent", "service", "app", "actAdm", "actMem",
	"foreign", "retired", "removedAdm", "demoted", "oldApp",
	// Four narrowed keys (beyond the audit's 24). wOnly holds only write.
	// mgOnly is an admin seat that holds only manage. mgMember is a member
	// seat that holds only manage, so the matrix pins the team door's
	// is_admin term. ownOnly is the owner seat with a key that holds only
	// own, so a grant of none and a grant of read differ.
	"wOnly", "mgOnly", "mgMember", "ownOnly",
}

// buildMatrixWorld builds the fixture on one backend. Tenant acme is
// created by the application, so act_as and application-made
// namespaces are real; tenant other is operator-made.
func buildMatrixWorld(t *testing.T, b mxBackend, h http.Handler, mint *auth.JWT) *mxWorld {
	t.Helper()
	w := &mxWorld{t: t, backend: b, h: h, mint: mint, tenants: map[string]postgres.Tenant{}, byName: map[string]*mxActor{},
		ns: map[string]*mxNS{}, direct: map[string]mxDirect{}, sponsors: map[string]mxSponsor{},
		seatUser: map[string]string{}, seatTen: map[string]string{}, seatAdmin: map[string]bool{}, seatRetired: map[string]bool{}}

	// The application: tenant.read, member.create, enroll.mint,
	// tenant.create, and the act_as grant on its seat.
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	raw := w.asOp("seat app", http.MethodPost, "/api/v1/tenant/members?tenant=_cluster", `{"username":"mx-app","kind":"application"}`)
	var seated struct {
		Member struct {
			ID string `json:"id"`
		} `json:"member"`
	}
	_ = json.Unmarshal(raw, &seated)
	w.appSeat = seated.Member.ID
	w.asOp("app key", http.MethodPost, "/api/v1/tenant/authenticators?tenant=_cluster",
		fmt.Sprintf(`{"username":"mx-app","kind":"public_key","public_key":%q,"caps":["tenant.create","tenant.read","member.create","enroll.mint"]}`,
			b64std(pub)))
	w.asOp("app act_as", http.MethodPatch, "/api/v1/tenant/members/mx-app?tenant=_cluster", `{"act_as":true}`)
	appTok := w.appExchange(priv, "mx-app", `"tenant":"_cluster"`)
	w.as("acme", appTok, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"mx-adm","password":""}}`)
	w.asOp("other", http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mx-mallory","password":"m"}}`)
	w.tenantRefresh("acme")
	w.tenantRefresh("other")
	acme, other := w.tenants["acme"], w.tenants["other"]

	seat := func(name, user, tenant string, admin bool, caps []string, kind string) *mxActor {
		a := &mxActor{name: name, user: user, tenant: tenant, tenantID: w.tenants[tenant].ID, admin: admin, caps: caps, situation: map[string]string{}}
		a.seat = w.seatOf(user, tenant)
		w.seatAdmin[a.seat] = w.seatAdmin[a.seat] || admin
		w.mintFor(a, kind)
		w.actors = append(w.actors, a)
		w.byName[name] = a
		return a
	}

	full := []string{auth.CapRead, auth.CapWrite, auth.CapOwn, auth.CapManage}
	rwo := []string{auth.CapRead, auth.CapWrite, auth.CapOwn}
	rw := []string{auth.CapRead, auth.CapWrite}

	w.actors = append(w.actors, &mxActor{name: "op", op: true, situation: map[string]string{}})
	w.byName["op"] = w.actors[0]
	adm := seat("adm", "mx-adm", "acme", true, full, "person")

	// The other seats of acme, made by the admin through the route.
	members := []struct {
		user, kind string
		admin      bool
	}{
		{"mx-admb", "person", true}, {"mx-oscar", "person", false}, {"mx-olga", "person", false},
		{"mx-spown", "person", false}, {"mx-spread", "person", false}, {"mx-peer", "person", false},
		{"mx-dread", "person", false}, {"mx-dwrite", "person", false}, {"mx-dwritek", "person", false},
		{"mx-dnone", "person", false}, {"mx-tread", "person", false}, {"mx-twritek", "person", false},
		{"mx-t2", "person", false}, {"mx-dlessread", "person", false}, {"mx-dlessnone", "person", false},
		{"mx-dmore", "person", false}, {"mx-agent", "agent", false}, {"mx-service", "service", false},
		{"mx-retired", "person", false}, {"mx-demoted", "person", true}, {"mx-radm", "person", true},
	}
	for _, m := range members {
		body := fmt.Sprintf(`{"username":%q,"kind":%q,"is_admin":%v}`, m.user, m.kind, m.admin)
		if m.kind == "person" {
			body = fmt.Sprintf(`{"username":%q,"kind":"person","is_admin":%v,"password":"pw-%s"}`, m.user, m.admin, m.user)
		}

		w.as("seat "+m.user, adm.token, http.MethodPost, "/api/v1/tenant/members", body)
	}

	// act_as targets: made by the application, so it may act as them.
	w.as("seat ada", appTok, http.MethodPost, "/api/v1/tenant/members?tenant=acme", `{"username":"mx-ada","kind":"person","is_admin":true,"password":""}`)
	// The probe seat takes and loses the grants the grant routes write.
	// The application made it, so the application may name it (D-A6).
	w.as("seat probe", appTok, http.MethodPost, "/api/v1/tenant/members?tenant=acme", `{"username":"mx-probe","kind":"person","password":""}`)
	w.as("seat amy", appTok, http.MethodPost, "/api/v1/tenant/members?tenant=acme", `{"username":"mx-amy","kind":"person","password":""}`)
	// The foreign seat: a plain member of tenant other.
	mallory := &mxActor{name: "mallory", user: "mx-mallory", tenant: "other", tenantID: other.ID, admin: true, caps: full}
	mallory.seat = w.seatOf("mx-mallory", "other")
	w.seatAdmin[mallory.seat] = true
	w.mintFor(mallory, "person")
	w.as("seat fred", mallory.token, http.MethodPost, "/api/v1/tenant/members", `{"username":"mx-fred","kind":"person","password":"f"}`)
	w.as("seat fay", mallory.token, http.MethodPost, "/api/v1/tenant/members", `{"username":"mx-fay","kind":"person","password":"f"}`)

	seat("admNoMg", "mx-admb", "acme", true, rwo, "person")
	owner := seat("owner", "mx-oscar", "acme", false, rwo, "person")
	olgaSeat := w.seatOf("mx-olga", "acme")
	olga := &mxActor{name: "olga", user: "mx-olga", tenant: "acme", tenantID: acme.ID, seat: olgaSeat, caps: rwo}
	w.mintFor(olga, "person")
	spOwn := seat("spOwn", "mx-spown", "acme", false, rwo, "person")
	spRead := seat("spRead", "mx-spread", "acme", false, rwo, "person")
	for _, n := range []struct{ name, user string }{
		{"peer", "mx-peer"}, {"dRead", "mx-dread"}, {"dWrite", "mx-dwrite"}, {"dWriteK", "mx-dwritek"}, {"dNone", "mx-dnone"},
		{"tRead", "mx-tread"}, {"tWriteK", "mx-twritek"}, {"t2", "mx-t2"}, {"dLessRead", "mx-dlessread"},
		{"dLessNone", "mx-dlessnone"}, {"dMore", "mx-dmore"},
	} {
		seat(n.name, n.user, "acme", false, rwo, "person")
	}

	seat("wOnly", "mx-dwrite", "acme", false, []string{auth.CapWrite}, "person")
	seat("mgOnly", "mx-admb", "acme", true, []string{auth.CapManage}, "person")
	seat("mgMember", "mx-dwrite", "acme", false, []string{auth.CapManage}, "person")
	// Same seat as owner. The key holds own and not read, so grant.none
	// and grant.create differ on a namespace this seat owns.
	seat("ownOnly", "mx-oscar", "acme", false, []string{auth.CapOwn}, "person")
	agent := seat("agent", "mx-agent", "acme", false, rw, "agent")
	seat("service", "mx-service", "acme", false, rw, "service")

	appActor := &mxActor{name: "app", app: true, token: appTok, user: "mx-app", tenant: postgres.ClusterTenantSlug, seat: w.appSeat, situation: map[string]string{}}
	w.actors = append(w.actors, appActor)
	w.byName["app"] = appActor

	// A second application, removed after its token is made.
	pub2, priv2, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	rawOld := w.asOp("seat old app", http.MethodPost, "/api/v1/tenant/members?tenant=_cluster", `{"username":"mx-oldapp","kind":"application"}`)
	var oldSeated struct {
		Member struct {
			ID string `json:"id"`
		} `json:"member"`
	}
	_ = json.Unmarshal(rawOld, &oldSeated)
	w.asOp("old app key", http.MethodPost, "/api/v1/tenant/authenticators?tenant=_cluster",
		fmt.Sprintf(`{"username":"mx-oldapp","kind":"public_key","public_key":%q,"caps":["tenant.read","member.create"]}`, b64std(pub2)))
	oldTok := w.appExchange(priv2, "mx-oldapp", `"tenant":"_cluster"`)
	oldApp := &mxActor{name: "oldApp", app: true, token: oldTok, user: "mx-oldapp", tenant: postgres.ClusterTenantSlug, seat: oldSeated.Member.ID, situation: map[string]string{}}
	w.actors = append(w.actors, oldApp)
	w.byName["oldApp"] = oldApp

	// act_as: the real exchange, so the token is what an application gets.
	actAdm := &mxActor{name: "actAdm", user: "mx-ada", tenant: "acme", tenantID: acme.ID, admin: true, caps: full, actAs: true, situation: map[string]string{}}
	actAdm.seat = w.seatOf("mx-ada", "acme")
	w.seatAdmin[actAdm.seat] = true // seated by the application with is_admin true
	actAdm.token, actAdm.caps, actAdm.admin = w.appExchangeClaims(priv, "mx-app", `"tenant":"acme","act_as":"mx-ada","admin":true`)
	actMem := &mxActor{name: "actMem", user: "mx-amy", tenant: "acme", tenantID: acme.ID, caps: rwo, actAs: true, situation: map[string]string{}}
	actMem.seat = w.seatOf("mx-amy", "acme")
	actMem.token, actMem.caps, actMem.admin = w.appExchangeClaims(priv, "mx-app", `"tenant":"acme","act_as":"mx-amy"`)
	w.actors = append(w.actors, actAdm, actMem)
	w.byName["actAdm"], w.byName["actMem"] = actAdm, actMem

	seat("foreign", "mx-fred", "other", false, rwo, "person")
	retired := seat("retired", "mx-retired", "acme", false, rwo, "person")
	demoted := seat("demoted", "mx-demoted", "acme", true, full, "person")
	removedAdm := seat("removedAdm", "mx-radm", "acme", true, full, "person")
	w.probe = w.seatOf("mx-probe", "acme")
	faySeat := w.seatOf("mx-fay", "other")

	// ── namespaces ──
	shared := map[string]*mxNS{}
	shared["other"] = w.newNS("other", "seat", owner.token, "acme", owner.seat, false)
	shared["otherK"] = w.newNS("otherK", "seat", owner.token, "acme", owner.seat, true)
	shared["trash"] = w.newNS("trash", "seat", owner.token, "acme", owner.seat, false)
	shared["stale"] = w.newNS("stale", "seat", owner.token, "acme", owner.seat, false)
	shared["stale"].staleTeams = true
	readSet := map[string]*mxNS{}
	readSet["other"] = w.newNS("otherR", "seat", olga.token, "acme", olga.seat, false)
	readSet["otherK"] = w.newNS("otherKR", "seat", olga.token, "acme", olga.seat, true)
	readSet["trash"] = w.newNS("trashR", "seat", olga.token, "acme", olga.seat, false)
	readSet["stale"] = w.newNS("staleR", "seat", olga.token, "acme", olga.seat, false)
	readSet["stale"].staleTeams = true
	shared["opMade"] = w.newNS("opMade", "op", "", "acme", "", true)
	shared["appMade"] = w.newNS("appMade", "app", appTok, "acme", "", true)
	shared["xTenant"] = w.newNS("xTenant", "seat", mallory.token, "other", mallory.seat, false)

	for _, a := range w.actors {
		if a.op || a.app {
			continue
		}

		// A key with no write cannot create: its seat's other key does.
		tok := a.token
		for _, o := range w.actors {
			if !a.can(auth.CapWrite) && o.seat == a.seat && o.can(auth.CapWrite) {
				tok = o.token
			}
		}

		a.situation["mine"] = w.newNS("mine-"+a.name, "seat", tok, a.tenant, a.seat, true).id
	}

	for _, a := range w.actors {
		for _, s := range []string{"other", "otherK", "trash", "stale", "opMade", "appMade", "xTenant"} {
			n := shared[s]
			if a.name == "spRead" && readSet[s] != nil {
				n = readSet[s]
			}

			if n != nil {
				a.situation[s] = n.id
			}
		}
	}

	// ── sponsorship: spOwn stands behind oscar (own), spRead behind olga
	// (read), and the team member tWriteK behind the agent (own). ──
	w.setSponsor(owner.seat, spOwn.seat, "own")
	w.setSponsor(olga.seat, spRead.seat, "read")
	w.setSponsor(agent.seat, w.byName["tWriteK"].seat, "own")

	// ── grants, on every namespace of acme (before the trash, which
	// takes no grant) ──
	var acmeNS []string
	for _, id := range w.nsOrder {
		if w.ns[id].tenant == "acme" {
			acmeNS = append(acmeNS, id)
		}
	}

	direct := []struct {
		actor, access string
		kinds         []string
	}{
		{"dRead", "read", nil}, {"dWrite", "write", nil}, {"dWriteK", "write", []string{"post.decision"}},
		{"dLessRead", "read", nil}, {"dMore", "write", nil},
	}
	for _, ns := range acmeNS {
		for _, d := range direct {
			w.grant(adm.token, w.byName[d.actor].seat, ns, d.access, d.kinds)
		}

		w.grant(adm.token, w.probe, ns, "read", nil)
	}

	for _, ns := range acmeNS {
		for _, who := range []string{"dNone", "dLessNone"} {
			b.directNone(t, w.byName[who].seat, ns)
			w.direct[w.byName[who].seat+"|"+ns] = mxDirect{access: "none"}
		}
	}

	// Tenant other has a grant too, so a count that forgets the tenant
	// shows up in acme's graph.
	w.grant(mallory.token, faySeat, shared["xTenant"].id, "read", nil)

	// ── teams ──
	writersK := w.team("acme", "reviewers", "tWriteK", "t2", "service", "actMem", "retired", "dLessRead", "dLessNone")
	readers := w.team("acme", "readers", "tRead", "t2", "dMore")
	for _, id := range append(acmeNS, shared["xTenant"].id) {
		w.teamGrant(writersK, id, "write", []string{"post.decision"})
		w.teamGrant(readers, id, "read", nil)
	}

	// The team-route fixtures (matrix_teams_test.go). probes: the probe
	// seat in a team that reads every namespace of acme, so rule 8
	// guards each direct grant the grant routes write. mxt: no seats, a
	// write grant with kinds on every namespace, for the team-grant
	// routes. mxm: no grants, every seat of acme, for the seat routes.
	// mxr and mxd: empty, renamed and deleted by the team routes.
	probes := w.teamOfSeats("acme", "probes", w.probe)
	mxt := w.teamOfSeats("acme", "mxt")
	// Rule 8 would hide grant.none on a namespace the probes team reads.
	// The own-only key's namespace stays out of that team, so the matrix
	// can show none allowed and a read grant refused.
	ownMine := w.byName["ownOnly"].situation["mine"]
	for _, id := range acmeNS {
		if id != ownMine {
			w.teamGrant(probes, id, "read", nil)
		}

		w.teamGrant(mxt, id, "write", []string{"post.decision"})
	}

	var acmeSeats []string
	for _, a := range w.actors {
		if a.tenant == "acme" && a.seat != "" && !contains(acmeSeats, a.seat) {
			acmeSeats = append(acmeSeats, a.seat)
		}
	}

	w.teamOfSeats("acme", "mxm", acmeSeats...)
	w.teamOfSeats("acme", "mxr")
	w.teamOfSeats("acme", "mxd")

	// ── the trash, and the retired seat (its token holds nothing) ──
	for _, n := range []*mxNS{shared["trash"], readSet["trash"]} {
		w.asOp("trash "+n.id, http.MethodDelete, "/api/v1/cluster/namespaces/"+n.id, "")
		n.trashed = true
	}

	if ok, err := b.store().RetireMembership(context.Background(), acme.ID, retired.user); err != nil || !ok {
		t.Fatalf("retire: %v %v", ok, err)
	}

	retired.retired = true
	w.seatRetired[retired.seat] = true

	if _, err := b.store().SetMembershipAdmin(context.Background(), acme.ID, demoted.user, false); err != nil {
		t.Fatal(err)
	}

	w.seatAdmin[demoted.seat] = false
	demoted.demoted = true

	if ok, err := b.store().RetireMembership(context.Background(), acme.ID, removedAdm.user); err != nil || !ok {
		t.Fatalf("retire admin: %v %v", ok, err)
	}

	removedAdm.retired = true
	w.seatRetired[removedAdm.seat] = true
	w.seatAdmin[removedAdm.seat] = false

	appRow, err := b.store().MembershipByID(context.Background(), oldApp.seat)
	if err != nil {
		t.Fatal(err)
	}

	if ok, err := b.store().RetireMembership(context.Background(), appRow.TenantID, oldApp.user); err != nil || !ok {
		t.Fatalf("retire application: %v %v", ok, err)
	}

	oldApp.retired = true
	w.seatRetired[oldApp.seat] = true
	return w
}

func (w *mxWorld) appExchange(priv ed25519.PrivateKey, user, extra string) string {
	w.t.Helper()
	tok, _, _ := w.appExchangeClaims(priv, user, extra)
	return tok
}

// appExchangeClaims answers the token and the caps and admin flag the
// exchange put in it.
func (w *mxWorld) appExchangeClaims(priv ed25519.PrivateKey, user, extra string) (string, []string, bool) {
	w.t.Helper()
	signed := assertion.Sign(priv, user, time.Now())
	st, raw := w.do(http.MethodPost, "/auth/token", "", fmt.Sprintf(`{"assertion":%q,%s}`, signed, extra), false)
	w.must("exchange "+extra, st, raw)
	var out struct {
		Token  string `json:"token"`
		Claims struct {
			Caps    []string `json:"caps"`
			IsAdmin bool     `json:"is_admin"`
		} `json:"claims"`
	}
	_ = json.Unmarshal(raw, &out)
	return out.Token, out.Claims.Caps, out.Claims.IsAdmin
}

func (w *mxWorld) grant(tok, seat, ns, access string, kinds []string) {
	w.t.Helper()
	body := fmt.Sprintf(`{"username":%q,"namespace":%q,"access":%q}`, w.seatUser[seat], ns, access)
	if kinds != nil {
		k, _ := json.Marshal(kinds)
		body = fmt.Sprintf(`{"username":%q,"namespace":%q,"access":%q,"kinds":%s}`, w.seatUser[seat], ns, access, k)
	}

	w.as("grant "+w.seatUser[seat]+" "+ns, tok, http.MethodPost, "/api/v1/tenant/grants", body)
	w.direct[seat+"|"+ns] = mxDirect{access: access, kinds: kinds}
}

func (w *mxWorld) team(tenant, name string, actors ...string) *mxTeam {
	w.t.Helper()
	tm := &mxTeam{name: name, tenant: tenant, seats: map[string]bool{}, grants: map[string]mxDirect{}}
	var seats []string
	for _, a := range actors {
		seats = append(seats, w.byName[a].seat)
		tm.seats[w.byName[a].seat] = true
	}

	tm.id = w.backend.addTeam(w.t, w.tenants[tenant].ID, name, seats...)
	w.teams = append(w.teams, tm)
	return tm
}

// teamOfSeats is team with seats named by membership id.
func (w *mxWorld) teamOfSeats(tenant, name string, seats ...string) *mxTeam {
	w.t.Helper()
	tm := &mxTeam{name: name, tenant: tenant, seats: map[string]bool{}, grants: map[string]mxDirect{}}
	for _, s := range seats {
		tm.seats[s] = true
	}

	tm.id = w.backend.addTeam(w.t, w.tenants[tenant].ID, name, seats...)
	w.teams = append(w.teams, tm)
	return tm
}

func (w *mxWorld) teamGrant(tm *mxTeam, ns, access string, kinds []string) {
	w.t.Helper()
	w.backend.teamGrant(w.t, tm.id, ns, access, kinds, w.ns[ns].staleTeams)
	tm.grants[ns] = mxDirect{access: access, kinds: kinds}
}

func (w *mxWorld) setSponsor(child, sponsor, access string) {
	w.t.Helper()
	w.backend.sponsor(w.t, child, sponsor, access)
	w.sponsors[child] = mxSponsor{sponsor: sponsor, access: access}
}

func b64std(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// ── the fake backend ──

type mxFake struct{ ids *fakeIdentity }

func (f mxFake) name() string             { return "fake" }
func (f mxFake) store() api.IdentityStore { return f.ids }

func (f mxFake) markSelfService(_ *testing.T, slug string) {
	tn := f.ids.tenants[slug]
	tn.SelfService = true
	f.ids.tenants[slug] = tn
}

func (f mxFake) forgetHome(_ *testing.T, username string) {
	for id, a := range f.ids.auths {
		if a.Username == username {
			a.MintedInTenantID = nil
			f.ids.auths[id] = a
		}
	}
}

func (f mxFake) addTeam(_ *testing.T, tenantID, name string, seats ...string) string {
	return f.ids.addTeam(tenantID, name, seats...)
}

func (f mxFake) teamGrant(_ *testing.T, teamID, ns, access string, kinds []string, stale bool) {
	inc := f.ids.pinIncarnation[ns]
	if stale {
		inc++
	}

	f.ids.grantTeam(teamID, ns, access, kinds, inc)
}

func (f mxFake) directNone(_ *testing.T, seat, ns string) {
	f.ids.grants[seat+"|"+ns] = cluster.GrantNone
}
func (f mxFake) sponsor(_ *testing.T, child, sponsor, access string) {
	f.ids.sponsorSeat(child, sponsor, access)
}

func (f mxFake) failGrantReads(on bool) bool {
	f.ids.grantErr = nil
	if on {
		f.ids.grantErr = fmt.Errorf("mx: grant read failed")
	}

	return true
}

// newMatrixFake is identityHarnessWithConsole with its own minter, the
// console credential on, and a member address that refuses at once.
func newMatrixFake(t *testing.T) (*mxWorld, *fakeIdentity) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true
	srv.Read = clustercredStatic("op-token")
	srv.ConsoleToken = mxConsoleToken
	scopes := newFakeScopes()
	srv.WithScopes(scopes)
	ids := newFakeIdentity()
	scopes.ids = ids
	ids.scopes = scopes
	ids.pinIncarnation = map[string]int64{}
	trash := newFakeTrash(scopes, ids, dir)
	scopes.trash, ids.trash = trash, trash
	srv.WithTrash(trash)
	minter := auth.NewJWT([]byte("mx-secret"), nil)
	srv.WithAuth(auth.Chain{minter}, minter, 0)
	srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	srv.WithIdentity(ids, signer, 0)
	_ = reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://127.0.0.1:1", Status: cluster.NodeActive})
	srv.ChosenIDs = api.ChosenIDsAny
	w := buildMatrixWorld(t, mxFake{ids: ids}, srv.Handler(), minter)
	return w, ids
}

// ── the Postgres backend ──

type mxPG struct {
	st *postgres.Store
	db *sql.DB
}

func (p mxPG) name() string             { return "postgres" }
func (p mxPG) store() api.IdentityStore { return p.st }

func (p mxPG) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := p.db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func (p mxPG) markSelfService(t *testing.T, slug string) {
	t.Helper()
	p.exec(t, `UPDATE statefs_tenant SET self_service = true WHERE slug = $1`, slug)
}

func (p mxPG) forgetHome(t *testing.T, username string) {
	t.Helper()
	p.exec(t, `UPDATE statefs_authenticator SET minted_in_tenant_id = NULL, password_stamp = ''
	            WHERE identity_id = (SELECT id FROM statefs_identity WHERE username = $1)`, username)
}

func (p mxPG) addTeam(t *testing.T, tenantID, name string, seats ...string) string {
	t.Helper()
	var id string
	if err := p.db.QueryRow(`INSERT INTO statefs_team (tenant_id, name) VALUES ($1, $2) RETURNING id::text`, tenantID, name).Scan(&id); err != nil {
		t.Fatalf("team %s: %v", name, err)
	}

	for _, s := range seats {
		if _, err := p.db.Exec(`INSERT INTO statefs_team_member (team_id, membership_id, tenant_id) VALUES ($1, $2, $3)`, id, s, tenantID); err != nil {
			t.Fatalf("seat %s in %s: %v", s, name, err)
		}
	}

	return id
}

func (p mxPG) teamGrant(t *testing.T, teamID, ns, access string, kinds []string, stale bool) {
	t.Helper()
	if kinds == nil {
		kinds = []string{}
	}

	raw, _ := json.Marshal(kinds)
	inc := "p.incarnation"
	if stale {
		inc = "gen_random_uuid()"
	}

	res, err := p.db.Exec(`INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		 SELECT $1, $2, $3, $4::jsonb, `+inc+` FROM statefs_cluster_namespace_pin p WHERE p.namespace = $2`,
		teamID, ns, access, string(raw))
	if err != nil {
		t.Fatalf("team grant %s: %v", ns, err)
	}

	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("team grant %s wrote %d rows", ns, n)
	}
}

func (p mxPG) directNone(t *testing.T, seat, ns string) {
	t.Helper()
	if _, err := p.db.Exec(`INSERT INTO statefs_grant (membership_id, namespace, access, incarnation)
		SELECT $1, $2, 'none', p.incarnation FROM statefs_cluster_namespace_pin p WHERE p.namespace = $2
		ON CONFLICT (membership_id, namespace) DO UPDATE SET access = 'none', kinds = '[]'::jsonb`, seat, ns); err != nil {
		t.Fatalf("direct none: %v", err)
	}
}

// sponsor writes what a redeemed invitation leaves: the invitation with
// its sponsor_access, the identity's invited_by, the seat's sponsor_id.
func (p mxPG) sponsor(t *testing.T, child, sponsor, access string) {
	t.Helper()
	var inv string
	err := p.db.QueryRow(`INSERT INTO statefs_invitation (tenant_id, token_hash, sponsor_id, sponsor_access, expires_at)
		SELECT m.tenant_id, 'mx-'||gen_random_uuid()::text, $2, $3, now() + interval '1 day'
		  FROM statefs_membership m WHERE m.id = $1 RETURNING id::text`, child, sponsor, access).Scan(&inv)
	if err != nil {
		t.Fatalf("invitation: %v", err)
	}

	if _, err := p.db.Exec(`UPDATE statefs_identity SET invited_by = $2 WHERE id = (SELECT identity_id FROM statefs_membership WHERE id = $1)`, child, inv); err != nil {
		t.Fatalf("invited_by: %v", err)
	}

	if _, err := p.db.Exec(`UPDATE statefs_membership SET sponsor_id = $2 WHERE id = $1`, child, sponsor); err != nil {
		t.Fatalf("sponsor_id: %v", err)
	}
}

func (p mxPG) failGrantReads(bool) bool { return false }

// newMatrixPG builds the same world on Postgres, in a database of its own
// that the test creates and drops: nothing is shared with another run.
// Skips without TEST_PG_DSN.
func newMatrixPG(t *testing.T) *mxWorld {
	t.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}

	admin, err := sql.Open("postgres", dsn)
	if err != nil || admin.Ping() != nil {
		t.Fatal("TEST_PG_DSN is set, but the database does not answer") // a skip here let the package pass untested
	}

	dbName := fmt.Sprintf("statefs_matrix_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + dbName); err != nil {
		t.Fatalf("create database: %v", err)
	}

	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}

	u.Path = "/" + dbName
	ctx := context.Background()
	st, err := postgres.New(ctx, u.String(), postgres.Options{})
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = db.Close()
		_ = st.Close()
		_, _ = admin.Exec("DROP DATABASE IF EXISTS " + dbName + " WITH (FORCE)")
		_ = admin.Close()
	})
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	if err := st.Register(ctx, cluster.Node{ID: "g", BaseURL: "http://127.0.0.1:1", Status: cluster.NodeActive}); err != nil {
		t.Fatal(err)
	}

	router := cluster.NewRouter(st, st, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, st, st, "op-token", discard())
	srv.AllowPrivateNodes = true
	srv.Read = clustercredStatic("op-token")
	srv.ConsoleToken = mxConsoleToken
	srv.ChosenIDs = api.ChosenIDsAny
	srv.WithInstances(st).WithScopes(st).WithTrash(st)
	minter := auth.NewJWT([]byte("mx-secret"), nil)
	srv.WithAuth(auth.Chain{minter}, minter, 0)
	srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	srv.WithIdentity(st, signer, 0)
	return buildMatrixWorld(t, mxPG{st: st, db: db}, srv.Handler(), minter)
}

// sortedKeys is a small helper for stable output.
func mxKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	sort.Strings(out)
	return out
}
