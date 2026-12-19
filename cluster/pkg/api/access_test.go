package api_test

// The access views (RFC-0039 §6.3): what each view answers for the
// worked examples, who may read it, paging, and the oracle that both views
// agree with the ticket for every (seat, namespace) pair.

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
)

type viewRoute struct {
	Type     string   `json:"type"`
	Team     string   `json:"team"`
	Via      string   `json:"via"`
	Access   string   `json:"access"`
	Kinds    []string `json:"kinds"`
	Replaced bool     `json:"replaced"`
}

type viewItem struct {
	Namespace string `json:"namespace"`
	Owner     string `json:"owner"`
	Username  string `json:"username"`
	IsAdmin   bool   `json:"is_admin"`
	Effective struct {
		Access string   `json:"access"`
		Kinds  []string `json:"kinds"`
	} `json:"effective"`
	Routes []viewRoute `json:"routes"`
}

type viewPage struct {
	Items []viewItem `json:"items"`
	Next  string     `json:"next"`
}

// accessRig is the RFC-0039 §6.3 worked examples in tenant acme, plus a
// sponsor, a pin open to the organization, a namespace in the trash and a
// foreign tenant.
type accessRig struct {
	ts   *httptest.Server
	ids  *fakeIdentity
	tok  map[string]string
	ns   []string
	seat []string
}

func newAccessRig(t *testing.T) accessRig {
	t.Helper()
	ts, ids, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"m"}}`), "other")
	admin, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	tok := map[string]string{"alice": admin}
	tok["mallory"], _ = exchange(t, ts, `{"username":"mallory","password":"m"}`, http.StatusOK)

	people := []string{"ana", "ben", "cy", "dee", "eve", "fay", "gil", "own", "adm", "nix"}
	for _, u := range people {
		must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"`+u+`","password":"`+u+`"}`), "seat "+u)
		tok[u], _ = exchange(t, ts, `{"username":"`+u+`","password":"`+u+`"}`, http.StatusOK)
	}

	must(call(t, ts, http.MethodPatch, "/api/v1/tenant/members/adm", admin, `{"is_admin":true}`), "adm admin")
	tok["adm"], _ = exchange(t, ts, `{"username":"adm","password":"adm"}`, http.StatusOK)

	key := func(username string, caps ...string) string {
		t.Helper()
		body := fmt.Sprintf(`{"username":%q,"kind":"api_key","label":"k","caps":[%s]}`, username, quoteAll(caps))
		resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", admin, body)
		must(resp, "key "+username)
		var out struct {
			Key string `json:"key"`
		}
		decode(t, resp, &out)
		tok, _ := exchange(t, ts, `{"api_key":"`+out.Key+`"}`, http.StatusOK)
		return tok
	}

	for _, u := range []string{"ana-bot", "ben-bot", "cy-bot"} {
		must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"`+u+`","kind":"agent"}`), u)
		tok[u] = key(u, "read", "write")
	}

	tok["adminRO"] = key("alice", "read")

	pin := func(who, ns string) {
		t.Helper()
		must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", tok[who], `{"namespace":"`+ns+`","display_name":"`+ns+`"}`), ns)
	}

	pin("own", "orders")
	pin("ana", "support")
	pin("ana-bot", "botns")
	pin("own", "gone")
	pin("cy-bot", "cybotns")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"appns","display_name":"appns","scope":{"tenant":"acme"}}`), "appns")
	pin("mallory", "theirs")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"ops-log","display_name":"ops-log","scope":{"tenant":"acme"}}`), "ops-log")

	rules := `{"everyone":["post.comment"],"by_grant":["post.decision"]}`
	for _, ns := range []string{"orders", "ops-log"} {
		must(call(t, ts, http.MethodPut, "/api/v1/cluster/namespaces/"+ns+"/allowed-kinds", admin, rules), "rules "+ns)
	}

	for _, body := range []string{
		`{"username":"cy","namespace":"orders","access":"read"}`,
		`{"username":"dee","namespace":"orders","access":"write","kinds":[]}`,
		`{"username":"eve","namespace":"orders","access":"write","kinds":["post.decision"]}`,
		`{"username":"fay","namespace":"gone","access":"read"}`,
	} {
		must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", admin, body), body)
	}

	acme := ids.tenants["acme"].ID
	idOf := func(user string) string {
		t.Helper()
		m, ok := ids.seatByUsername(user)
		if !ok {
			t.Fatalf("no seat %s", user)
		}

		return m.ID
	}

	reviewers := ids.addTeam(acme, "reviewers", idOf("ana"), idOf("cy"), idOf("dee"), idOf("adm"), idOf("gil"), idOf("nix"))
	ids.grantTeam(reviewers, "orders", cluster.GrantWrite, []string{"post.decision"}, 0)
	ids.grantTeam(reviewers, "ops-log", cluster.GrantWrite, []string{"post.decision"}, 0)
	writers := ids.addTeam(acme, "writers", idOf("ben"), idOf("ben-bot"))
	ids.grantTeam(writers, "orders", cluster.GrantWrite, nil, 0)
	readers := ids.addTeam(acme, "readers", idOf("ana"), idOf("own"))
	ids.grantTeam(readers, "orders", cluster.GrantRead, []string{"post.decision"}, 0)
	ids.sponsorSeat(idOf("ana-bot"), idOf("ana"), "own")
	ids.sponsorSeat(idOf("cy-bot"), idOf("cy"), "read")
	ids.grants[idOf("nix")+"|orders"] = cluster.GrantNone  // a direct none over the reviewers' grant
	ids.createdBy["appns"] = idOf("adm")                   // an application's pin: no owner, still gated
	ids.grants[idOf("adm")+"|ops-log"] = cluster.GrantNone // an administrator's direct none over its team

	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/gone", ""), "trash gone")

	seats := append([]string{"alice"}, people...)
	seats = append(seats, "ana-bot", "ben-bot", "cy-bot")
	// The trash is left out: the views list no namespace in the trash, by
	// design, while the ticket still lets its owner read it. The worked
	// examples test assert that it is absent.
	return accessRig{ts: ts, ids: ids, tok: tok, ns: []string{"appns", "botns", "cybotns", "ops-log", "orders", "support"}, seat: seats}
}

func (r accessRig) get(t *testing.T, who, path string) (int, viewPage) {
	t.Helper()
	var resp *http.Response
	if who == "OP" {
		resp = opCall(t, r.ts, http.MethodGet, path, "")
	} else {
		resp = call(t, r.ts, http.MethodGet, path, r.tok[who], "")
	}

	var page viewPage
	if resp.StatusCode == http.StatusOK {
		decode(t, resp, &page)
	}

	return resp.StatusCode, page
}

func itemOf(items []viewItem, key func(viewItem) string, want string) (viewItem, bool) {
	for _, it := range items {
		if key(it) == want {
			return it, true
		}
	}

	return viewItem{}, false
}

func byNS(it viewItem) string   { return it.Namespace }
func byUser(it viewItem) string { return it.Username }

func TestAccessViewsWorkedExamples(t *testing.T) {
	r := newAccessRig(t)
	both := []string{"post.comment", "post.decision"}
	everyone := []string{"post.comment"}

	seatView := func(user string) []viewItem {
		t.Helper()
		status, page := r.get(t, "alice", "/api/v1/tenant/access/seat?username="+user)
		if status != http.StatusOK {
			t.Fatalf("seat view %s: %d", user, status)
		}

		return page.Items
	}

	cases := []struct {
		user, ns, access string
		kinds            []string
		routes           []viewRoute
	}{
		// 1: two teams, the write team gives the kinds.
		{"ana", "orders", "write", both, []viewRoute{
			{Type: "team", Team: "readers", Access: "read"},
			{Type: "team", Team: "reviewers", Access: "write", Kinds: []string{"post.decision"}},
		}},
		// 2: a write team with no kinds.
		{"ben", "orders", "write", everyone, []viewRoute{{Type: "team", Team: "writers", Access: "write"}}},
		// 3: a direct read replaces the team: the team route is listed, replaced.
		{"cy", "orders", "read", nil, []viewRoute{
			{Type: "direct", Access: "read"},
			{Type: "team", Team: "reviewers", Access: "write", Kinds: []string{"post.decision"}, Replaced: true},
		}},
		// 4: a direct write with no kinds replaces the team: decision is lost.
		{"dee", "orders", "write", everyone, []viewRoute{
			{Type: "direct", Access: "write"},
			{Type: "team", Team: "reviewers", Access: "write", Kinds: []string{"post.decision"}, Replaced: true},
		}},
		// 5: a direct grant with kinds.
		{"eve", "orders", "write", both, []viewRoute{{Type: "direct", Access: "write", Kinds: []string{"post.decision"}}}},
		// 8: an agent in a team.
		{"ben-bot", "orders", "write", everyone, []viewRoute{{Type: "team", Team: "writers", Access: "write"}}},
		// 9: an administrator gets the kinds of its team (rule 2).
		{"adm", "orders", "write", both, []viewRoute{
			{Type: "admin", Access: "write"},
			{Type: "team", Team: "reviewers", Access: "write", Kinds: []string{"post.decision"}},
		}},
		// 10: the owner; a read team gives no kinds.
		{"own", "orders", "write", everyone, []viewRoute{
			{Type: "owner", Access: "write"},
			{Type: "team", Team: "readers", Access: "read"},
		}},
		// 11: a pin with no owner, and a team on it.
		{"gil", "ops-log", "write", both, []viewRoute{
			{Type: "operator_pin", Access: "write"},
			{Type: "team", Team: "reviewers", Access: "write", Kinds: []string{"post.decision"}},
		}},
		// The sponsor of the owner, with own: write, no rules, no kinds list.
		{"ana", "botns", "write", nil, []viewRoute{{Type: "sponsor", Via: "ana-bot", Access: "write"}}},
		// An administrator with a direct none over its team: it still
		// reaches the pin as an administrator, and the team route that the
		// none replaces is listed, replaced; the none gives no kinds.
		{"adm", "ops-log", "write", everyone, []viewRoute{
			{Type: "admin", Access: "write"},
			{Type: "operator_pin", Access: "write"},
			{Type: "direct", Access: "none"},
			{Type: "team", Team: "reviewers", Access: "write", Kinds: []string{"post.decision"}, Replaced: true},
		}},
		// The sponsor of the owner, with read.
		{"cy", "cybotns", "read", nil, []viewRoute{{Type: "sponsor", Via: "cy-bot", Access: "read"}}},
		// An application's pin: the administrator reaches it as an
		// administrator, never as a pin open to the organization.
		{"adm", "appns", "write", nil, []viewRoute{{Type: "admin", Access: "write"}}},
	}
	for _, c := range cases {
		t.Run(c.user+" on "+c.ns, func(t *testing.T) {
			it, ok := itemOf(seatView(c.user), byNS, c.ns)
			if !ok {
				t.Fatalf("%s does not list %s", c.user, c.ns)
			}

			if it.Effective.Access != c.access || !reflect.DeepEqual(it.Effective.Kinds, c.kinds) {
				t.Fatalf("effective %+v, want %s %v", it.Effective, c.access, c.kinds)
			}

			if !reflect.DeepEqual(it.Routes, c.routes) {
				t.Fatalf("routes %+v\nwant   %+v", it.Routes, c.routes)
			}
		})
	}

	// A direct none over a team grant: the seat does not reach orders.
	if _, ok := itemOf(seatView("nix"), byNS, "orders"); ok {
		t.Fatal("a direct none over a team grant is listed")
	}

	// An application's pin is not open to the organization.
	if _, ok := itemOf(seatView("gil"), byNS, "appns"); ok {
		t.Fatal("a plain seat reaches an application's pin")
	}

	// 6 and 7: no route, no item. fay reaches only the pin open to all.
	if items := seatView("fay"); len(items) != 1 || items[0].Namespace != "ops-log" {
		t.Fatalf("fay lists %+v, want only ops-log", items)
	}

	if _, ok := itemOf(seatView("ana-bot"), byNS, "orders"); ok {
		t.Fatal("ana-bot reaches orders through ana's teams (Q3)")
	}

	// The trash is in no view, also for the owner and a grantee.
	for _, u := range []string{"own", "fay", "adm"} {
		if _, ok := itemOf(seatView(u), byNS, "gone"); ok {
			t.Fatalf("%s lists the trashed namespace", u)
		}
	}

	// View C names the seats of orders, with the owner's username.
	status, page := r.get(t, "alice", "/api/v1/tenant/access/namespace?namespace=orders")
	if status != http.StatusOK {
		t.Fatalf("namespace view: %d", status)
	}

	var users []string
	for _, it := range page.Items {
		users = append(users, it.Username)
	}

	want := []string{"adm", "alice", "ana", "ben", "ben-bot", "cy", "dee", "eve", "gil", "own"}
	if !reflect.DeepEqual(users, want) {
		t.Fatalf("seats of orders %v, want %v", users, want)
	}

	if it, _ := itemOf(page.Items, byUser, "adm"); !it.IsAdmin {
		t.Fatal("adm is not marked an administrator")
	}

	if it, _ := itemOf(seatView("own"), byNS, "orders"); it.Owner != "own" {
		t.Fatalf("owner %q, want own", it.Owner)
	}
}

func TestAccessViewsReaders(t *testing.T) {
	r := newAccessRig(t)
	seat := "/api/v1/tenant/access/seat"
	nsv := "/api/v1/tenant/access/namespace?namespace="
	cases := []struct {
		name, who, path string
		status          int
	}{
		{"a seat reads itself", "ana", seat, http.StatusOK},
		{"a seat names itself", "ana", seat + "?username=ana", http.StatusOK},
		{"a seat reads another", "ana", seat + "?username=ben", http.StatusNotFound},
		{"an administrator with manage reads another", "alice", seat + "?username=ben", http.StatusOK},
		{"an administrator without manage reads another", "adminRO", seat + "?username=ben", http.StatusNotFound},
		{"an administrator without manage reads itself", "adminRO", seat, http.StatusOK},
		{"the operator reads a seat", "OP", seat + "?tenant=acme&username=ana", http.StatusOK},
		{"an unknown seat", "alice", seat + "?username=nobody", http.StatusNotFound},
		{"the operator names no seat", "OP", seat + "?tenant=acme", http.StatusBadRequest},
		{"a NUL in the cursor", "ana", seat + "?cursor=%00", http.StatusBadRequest},
		{"a cursor that is not UTF-8", "alice", nsv + "orders&cursor=%ff", http.StatusBadRequest},
		{"a NUL in the username", "alice", seat + "?username=%00", http.StatusBadRequest},
		{"a namespace that is not UTF-8", "alice", nsv + "%ff%fe", http.StatusBadRequest},
		{"a NUL in the username filter", "own", nsv + "orders&username=%00", http.StatusBadRequest},
		{"a malformed escape in the username filter", "own", nsv + "orders&username=%zz", http.StatusBadRequest},
		{"a malformed escape in the username", "alice", seat + "?username=%zz", http.StatusBadRequest},
		{"a malformed escape in the cursor", "ana", seat + "?cursor=%zz", http.StatusBadRequest},
		{"a bad cursor from a caller with no right to the namespace is 400, as a bad username is", "ana", nsv + "orders&cursor=%00", http.StatusBadRequest},
		{"a caller with no right to the namespace, good cursor: 404", "ana", nsv + "orders&cursor=x", http.StatusNotFound},
		{"a seat of another tenant", "alice", seat + "?username=mallory", http.StatusNotFound},
		{"another tenant reads a seat of acme", "mallory", seat + "?username=ana", http.StatusNotFound},
		{"no credential", "none", seat, http.StatusUnauthorized},

		{"the owner reads its namespace", "own", nsv + "orders", http.StatusOK},
		{"an owner reads another's namespace", "ana", nsv + "orders", http.StatusNotFound},
		{"a grantee reads the namespace", "eve", nsv + "orders", http.StatusNotFound},
		{"a team member reads the namespace", "gil", nsv + "orders", http.StatusNotFound},
		{"an administrator with manage", "alice", nsv + "orders", http.StatusOK},
		{"an administrator without manage", "adminRO", nsv + "orders", http.StatusNotFound},
		{"the operator", "OP", nsv + "orders&tenant=acme", http.StatusOK},
		{"a pin open to all, a plain seat", "fay", nsv + "ops-log", http.StatusNotFound},
		{"the owner of a namespace in the trash", "own", nsv + "gone", http.StatusNotFound},
		{"an administrator on the trash", "alice", nsv + "gone", http.StatusNotFound},
		{"another tenant's namespace", "alice", nsv + "theirs", http.StatusNotFound},
		{"another tenant reads ours", "mallory", nsv + "orders", http.StatusNotFound},
		{"an unknown namespace", "alice", nsv + "nothing", http.StatusNotFound},
		{"no credential", "none", nsv + "orders", http.StatusUnauthorized},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if status, _ := r.get(t, c.who, c.path); status != c.status {
				t.Fatalf("%s %s: %d, want %d", c.who, c.path, status, c.status)
			}
		})
	}
}

func TestAccessViewsPaging(t *testing.T) {
	r := newAccessRig(t)
	_, full := r.get(t, "alice", "/api/v1/tenant/access/seat?username=adm")
	_, fullC := r.get(t, "alice", "/api/v1/tenant/access/namespace?namespace=orders")
	if full.Next != "" || fullC.Next != "" {
		t.Fatalf("a whole answer has a cursor: %q %q", full.Next, fullC.Next)
	}

	walk := func(path string, key func(viewItem) string) []string {
		t.Helper()
		var got []string
		cursor := ""
		for range 20 {
			_, page := r.get(t, "alice", path+"&limit=2&cursor="+cursor)
			if len(page.Items) > 2 {
				t.Fatalf("a page of %d, want at most 2", len(page.Items))
			}

			for _, it := range page.Items {
				got = append(got, key(it))
			}

			if page.Next == "" {
				return got
			}

			cursor = page.Next
		}

		t.Fatal("the cursor does not end")
		return nil
	}

	keys := func(items []viewItem, key func(viewItem) string) []string {
		var out []string
		for _, it := range items {
			out = append(out, key(it))
		}

		return out
	}

	if got, want := walk("/api/v1/tenant/access/seat?username=adm", byNS), keys(full.Items, byNS); !reflect.DeepEqual(got, want) {
		t.Fatalf("pages %v, whole %v", got, want)
	}

	if got, want := walk("/api/v1/tenant/access/namespace?namespace=orders", byUser), keys(fullC.Items, byUser); !reflect.DeepEqual(got, want) {
		t.Fatalf("pages %v, whole %v", got, want)
	}
}

func TestAccessViewsStoreError(t *testing.T) {
	r := newAccessRig(t)
	fails := func(path string) {
		t.Helper()
		resp := call(t, r.ts, http.MethodGet, path, r.tok["alice"], "")
		if body := bodyOf(t, resp); resp.StatusCode != http.StatusInternalServerError || strings.Contains(body, "boom") {
			t.Fatalf("%s: %d %s, want 500 with no store text", path, resp.StatusCode, body)
		}
	}

	r.ids.accessErr = errors.New("boom")
	fails("/api/v1/tenant/access/seat?username=ana")
	fails("/api/v1/tenant/access/namespace?namespace=orders")
	r.ids.accessErr = nil

	// The seat lookup of the seat view fails closed.
	r.ids.identityErr = map[string]error{"ana": errors.New("boom")}
	fails("/api/v1/tenant/access/seat?username=ana")
	r.ids.identityErr = nil
	ana, _ := r.ids.seatByUsername("ana")
	r.ids.membershipErr = map[string]error{ana.IdentityID: errors.New("boom")}
	fails("/api/v1/tenant/access/seat?username=ana")
	r.ids.membershipErr = nil

	// The pin read and the trash read of the namespace view fail closed.
	r.ids.ownerErr = errors.New("boom")
	fails("/api/v1/tenant/access/namespace?namespace=orders")
	r.ids.ownerErr = nil
	r.ids.trash.trashErr = errors.New("boom")
	fails("/api/v1/tenant/access/namespace?namespace=orders")
}

// TestAccessViewsMatchTicket is the oracle of RFC-0039 §6.3: for each
// seat and each namespace of the tenant, the seat view, the namespace view
// and the ticket give the same answer: no access, read, or write with the
// same kinds.
func TestAccessViewsMatchTicket(t *testing.T) {
	r := newAccessRig(t)
	assertViewsMatchTicket(t, r.ts, r.tok, r.seat, r.ns)
}

// assertViewsMatchTicket compares both views with the ticket for each
// pair. tok must hold a token for each seat and for "alice" (an
// administrator with manage), who reads the views.
func assertViewsMatchTicket(t *testing.T, ts *httptest.Server, tok map[string]string, seats, namespaces []string) {
	t.Helper()
	seatViews := map[string][]viewItem{}
	for _, u := range seats {
		var page viewPage
		resp := call(t, ts, http.MethodGet, "/api/v1/tenant/access/seat?username="+u, tok["alice"], "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("seat view %s: %d", u, resp.StatusCode)
		}

		decode(t, resp, &page)
		seatViews[u] = page.Items
	}

	nsViews := map[string][]viewItem{}
	for _, ns := range namespaces {
		var page viewPage
		resp := call(t, ts, http.MethodGet, "/api/v1/tenant/access/namespace?namespace="+ns, tok["alice"], "")
		if resp.StatusCode == http.StatusOK {
			decode(t, resp, &page)
		}

		nsViews[ns] = page.Items
	}

	sort.Strings(seats)
	for _, u := range seats {
		for _, ns := range namespaces {
			access, kinds := ticketAnswer(t, ts, tok[u], ns)
			a, inA := itemOf(seatViews[u], byNS, ns)
			c, inC := itemOf(nsViews[ns], byUser, u)
			if access == "" {
				if inA || inC {
					t.Errorf("%s on %s: the ticket refuses, the views list it (A %v, C %v)", u, ns, inA, inC)
				}

				continue
			}

			if !inA || !inC {
				t.Errorf("%s on %s: the ticket gives %s, the views miss it (A %v, C %v)", u, ns, access, inA, inC)
				continue
			}

			for name, it := range map[string]viewItem{"A": a, "C": c} {
				if it.Effective.Access != access || !reflect.DeepEqual(it.Effective.Kinds, kinds) {
					t.Errorf("%s on %s: view %s %s %v, ticket %s %v", u, ns, name, it.Effective.Access, it.Effective.Kinds, access, kinds)
				}
			}
		}
	}
}

// ticketAnswer asks the ticket for read and write, then for read only:
// write and its kinds, read, or "" when both are refused.
func ticketAnswer(t *testing.T, ts *httptest.Server, bearer, ns string) (string, []string) {
	t.Helper()
	var out struct {
		Kinds []string `json:"kinds"`
	}
	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=read,write", bearer, ""); resp.StatusCode == http.StatusOK {
		decode(t, resp, &out)
		return "write", out.Kinds
	}

	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns="+ns+"&verbs=read", bearer, ""); resp.StatusCode == http.StatusOK {
		return "read", nil
	}

	return "", nil
}

// With no identity store there are no seats: both views answer 503, as
// every identity route does.
func TestAccessViewsWithoutIdentity(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	srv := api.New(cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard()), reg, dir, "op-token", discard())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	for _, path := range []string{"/api/v1/tenant/access/seat", "/api/v1/tenant/access/namespace?namespace=x"} {
		if resp := call(t, ts, http.MethodGet, path, "x", ""); resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s: %d, want 503", path, resp.StatusCode)
		}
	}
}

// Each seat the caller may not read answers the same text, so the answer
// tells nothing about another tenant.
func TestAccessViewsOneNotFoundText(t *testing.T) {
	r := newAccessRig(t)
	for _, u := range []string{"nobody", "mallory"} {
		resp := call(t, r.ts, http.MethodGet, "/api/v1/tenant/access/seat?username="+u, r.tok["alice"], "")
		if body := bodyOf(t, resp); resp.StatusCode != http.StatusNotFound || !strings.Contains(body, `"no such seat"`) {
			t.Fatalf("%s: %d %s", u, resp.StatusCode, body)
		}
	}
}

// The namespace view's username filter keeps one seat; the readers stay
// the route's.
func TestAccessNamespaceViewUsernameFilter(t *testing.T) {
	r := newAccessRig(t)
	status, page := r.get(t, "alice", "/api/v1/tenant/access/namespace?namespace=orders&username=dee")
	if status != http.StatusOK || len(page.Items) != 1 || page.Items[0].Username != "dee" {
		t.Fatalf("filter dee: %d %+v", status, page.Items)
	}

	if status, page := r.get(t, "alice", "/api/v1/tenant/access/namespace?namespace=orders&username=fay"); status != http.StatusOK || len(page.Items) != 0 {
		t.Fatalf("filter fay (no route): %d %+v", status, page.Items)
	}

	if status, _ := r.get(t, "ana", "/api/v1/tenant/access/namespace?namespace=orders&username=ana"); status != http.StatusNotFound {
		t.Fatalf("a non-owner filtering on itself: %d, want 404", status)
	}
}
