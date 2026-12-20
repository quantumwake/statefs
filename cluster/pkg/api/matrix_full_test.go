package api_test

// The generated permission matrix (docs/cluster/PERMISSIONS.md "How the
// rules are tested"). Four parts:
//
//  1. TestMatrixRouteInventory reads every route registered in
//     Server.Handler (server.go) and fails on a route with no class, so
//     a new route must join the matrix.
//  2. TestPermissionMatrixFull builds the world once on the in-memory
//     fake (matrix_world_test.go) and runs every actor × namespace
//     situation × namespace-scoped operation as a subtest named
//     actor/situation/op, against an independent oracle
//     (matrix_oracle_test.go). A combination is either run or in the
//     N/A table with a reason.
//  3. On top of the oracle, for EVERY case: an actor with no path to a
//     namespace never gets a 2xx on it, and never sees its id or its
//     display name in any answer — the namespace routes, the listings,
//     and every tenant and operator route that returns data.
//  4. TestPermissionMatrixPostgres builds the same world on Postgres
//     (TEST_PG_DSN, a database of its own) and asserts the fake and
//     Postgres give the same answer for every case.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// ── 1. the route inventory ──

// mxRouteClass classifies every pattern registered in Handler().
//
//	namespace  acts on one named namespace, or lists namespaces
//	tenant     the tenant plane: seats, keys, grants, graph, settings
//	operator   the operator and node plane (cluster credential)
//	console    the operator console's own credential (§5.4)
//	credential mints or checks a credential from the body (§2a)
//	public     no credential at all (§2a)
//	account    an id_token account (RFC-0031)
var mxRouteClass = map[string]string{
	"GET /health":                                                           "public",
	"GET /readyz":                                                           "public",
	"GET /api/v1/version":                                                   "public",
	"GET /auth/ticket/pubkey":                                               "public",
	"GET /auth/providers":                                                   "public",
	"POST /auth/login":                                                      "credential",
	"POST /auth/token":                                                      "credential",
	"POST /auth/enroll":                                                     "credential",
	"POST /auth/introspect":                                                 "credential",
	"POST /auth/oidc/code":                                                  "credential",
	"POST /api/v1/cluster/register":                                         "operator",
	"POST /api/v1/cluster/heartbeat":                                        "operator",
	"POST /api/v1/cluster/telemetry":                                        "operator",
	"GET /api/v1/cluster/info":                                              "operator",
	"GET /api/v1/cluster/nodes":                                             "operator",
	"GET /api/v1/cluster/stats":                                             "operator",
	"GET /api/v1/cluster/metrics":                                           "operator",
	"GET /api/v1/cluster/telemetry/history":                                 "operator",
	"GET /api/v1/cluster/events":                                            "operator",
	"GET /api/v1/cluster/route/{id}":                                        "namespace",
	"GET /api/v1/query/endpoint":                                            "operator",
	"GET /api/v1/cluster/tenants":                                           "operator",
	"POST /api/v1/cluster/tenants":                                          "operator",
	"DELETE /api/v1/cluster/tenants/{slug}":                                 "operator",
	"PUT /api/v1/cluster/tenants/{slug}/settings":                           "operator",
	"GET /api/v1/tenant/settings":                                           "tenant",
	"PATCH /api/v1/cluster/tenants/{slug}":                                  "operator",
	"GET /api/v1/cluster/applications/origins":                              "operator",
	"PUT /api/v1/cluster/applications/origins":                              "operator",
	"GET /api/v1/tenant/members":                                            "tenant",
	"POST /api/v1/tenant/members":                                           "tenant",
	"PATCH /api/v1/tenant/members/{name}":                                   "tenant",
	"DELETE /api/v1/tenant/members/{name}":                                  "tenant",
	"POST /api/v1/tenant/members/{name}/password":                           "tenant",
	"GET /api/v1/tenant/authenticators":                                     "tenant",
	"POST /api/v1/tenant/authenticators":                                    "tenant",
	"DELETE /api/v1/tenant/authenticators/{id}":                             "tenant",
	"POST /api/v1/tenant/authenticators/verify":                             "tenant",
	"POST /api/v1/tenant/enroll-tokens":                                     "tenant",
	"POST /api/v1/tenant/enroll-tokens/revoke":                              "tenant",
	"GET /api/v1/tenant/invitations":                                        "tenant",
	"POST /api/v1/tenant/invitations":                                       "tenant",
	"DELETE /api/v1/tenant/invitations/{id}":                                "tenant",
	"GET /api/v1/account":                                                   "account",
	"POST /api/v1/account":                                                  "account",
	"POST /api/v1/account/tenants":                                          "account",
	"DELETE /api/v1/account/tenants/{slug}":                                 "account",
	"POST /api/v1/account/invitations/redeem":                               "account",
	"GET /api/v1/tenant/person-invitations":                                 "tenant",
	"POST /api/v1/tenant/person-invitations":                                "tenant",
	"DELETE /api/v1/tenant/person-invitations/{id}":                         "tenant",
	"GET /api/v1/tenant/graph":                                              "namespace",
	"GET /api/v1/tenant/teams":                                              "tenant",
	"POST /api/v1/tenant/teams":                                             "tenant",
	"PATCH /api/v1/tenant/teams/{name}":                                     "tenant",
	"DELETE /api/v1/tenant/teams/{name}":                                    "tenant",
	"PUT /api/v1/tenant/teams/{name}/members/{username}":                    "tenant",
	"DELETE /api/v1/tenant/teams/{name}/members/{username}":                 "tenant",
	"PUT /api/v1/tenant/teams/{name}/grants":                                "namespace",
	"DELETE /api/v1/tenant/teams/{name}/grants":                             "namespace",
	"GET /api/v1/tenant/sessions":                                           "tenant",
	"GET /api/v1/tenant/access/seat":                                        "namespace",
	"GET /api/v1/tenant/access/namespace":                                   "namespace",
	"GET /api/v1/tenant/grants":                                             "namespace",
	"POST /api/v1/tenant/grants":                                            "namespace",
	"DELETE /api/v1/tenant/grants":                                          "namespace",
	"POST /api/v1/tenant/namespaces":                                        "tenant",
	"GET /api/v1/tenant/namespaces":                                         "namespace",
	"PATCH /api/v1/tenant/namespaces/{ns}":                                  "namespace",
	"DELETE /api/v1/tenant/namespaces/{ns}":                                 "namespace",
	"POST /api/v1/tenant/namespaces/{ns}/restore":                           "namespace",
	"GET /auth/ticket":                                                      "namespace",
	"POST /api/v1/cluster/resolve/{id}":                                     "namespace",
	"POST /api/v1/cluster/namespaces":                                       "namespace",
	"GET /api/v1/cluster/namespaces":                                        "namespace",
	"GET /api/v1/cluster/namespaces/{ns}":                                   "namespace",
	"PATCH /api/v1/cluster/namespaces/{ns}":                                 "namespace",
	"DELETE /api/v1/cluster/namespaces/{ns}":                                "namespace",
	"POST /api/v1/cluster/namespaces/{ns}/cordon":                           "namespace",
	"POST /api/v1/cluster/namespaces/{ns}/uncordon":                         "namespace",
	"POST /api/v1/cluster/namespaces/{ns}/restore":                          "namespace",
	"POST /api/v1/cluster/namespaces/{ns}/purge":                            "namespace",
	"POST /api/v1/cluster/namespaces/{ns}/durability":                       "namespace",
	"PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds":                     "namespace",
	"DELETE /api/v1/cluster/namespaces/{ns}/allowed-kinds":                  "namespace",
	"PATCH /api/v1/cluster/namespaces/{ns}/indexes":                         "namespace",
	"GET /api/v1/cluster/namespaces/{ns}/indexes":                           "namespace",
	"POST /api/v1/cluster/namespaces/{ns}/indexes":                          "namespace",
	"DELETE /api/v1/cluster/namespaces/{ns}/indexes/{name}":                 "namespace",
	"POST /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild":           "namespace",
	"GET /api/v1/cluster/namespaces/{ns}/columns":                           "namespace",
	"POST /api/v1/cluster/namespaces/move":                                  "console",
	"POST /api/v1/cluster/namespaces/move/{id}/reverse":                     "console",
	"GET /api/v1/cluster/namespaces/moves":                                  "console",
	"POST /api/v1/cluster/namespaces/{ns}/transfers":                        "namespace",
	"GET /api/v1/cluster/namespaces/{ns}/transfers":                         "namespace",
	"GET /api/v1/cluster/transfers/{id}":                                    "console",
	"POST /api/v1/cluster/transfers/{id}/cancel":                            "console",
	"GET /api/v1/cluster/groups/{id}/instances":                             "operator",
	"GET /api/v1/cluster/groups/{id}/namespaces":                            "operator",
	"GET /api/v1/cluster/groups/{id}/settings":                              "operator",
	"GET /api/v1/cluster/groups/{id}/terms":                                 "operator",
	"GET /api/v1/cluster/groups/{id}/terms/{term}":                          "operator",
	"POST /api/v1/cluster/groups/{id}/promote":                              "operator",
	"DELETE /api/v1/cluster/groups/{id}/instances/{iid}":                    "operator",
	"DELETE /api/v1/cluster/groups/{id}/members/{instance}/pending-deletes": "operator",
	"POST /api/v1/cluster/instances/register":                               "operator",
	"POST /api/v1/cluster/instances/{id}/heartbeat":                         "operator",
	"GET /api/v1/cluster/nodes/{id}":                                        "operator",
	"POST /api/v1/cluster/nodes/{id}/cordon":                                "operator",
	"POST /api/v1/cluster/nodes/{id}/uncordon":                              "operator",
	"DELETE /api/v1/cluster/nodes/{id}":                                     "operator",
	"POST /api/v1/cluster/state/{id}/repin":                                 "namespace",
}

// registeredRoutes parses server.go and answers every pattern passed to
// mux.HandleFunc or mux.Handle in Handler(). http.ServeMux cannot list
// its patterns, so the source is the list.
func registeredRoutes(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "server.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}

	var out []string
	ast.Inspect(file, func(n ast.Node) bool {
		fn, ok := n.(*ast.FuncDecl)
		if !ok || fn.Name.Name != "Handler" || fn.Body == nil {
			return true
		}

		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}

			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
				return true
			}

			if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "mux" {
				return true
			}

			lit, ok := call.Args[0].(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				t.Errorf("a route pattern that is not a string literal at %s", fset.Position(call.Pos()))
				return true
			}

			p, _ := strconv.Unquote(lit.Value)
			out = append(out, p)
			return true
		})
		return false
	})
	return out
}

func TestMatrixRouteInventory(t *testing.T) {
	routes := registeredRoutes(t)
	if len(routes) < 50 {
		t.Fatalf("found %d routes in server.go Handler(); the parser lost them", len(routes))
	}

	seen := map[string]bool{}
	for _, r := range routes {
		seen[r] = true
		if _, ok := mxRouteClass[r]; !ok {
			t.Errorf("route %q has no class in mxRouteClass: add it, and add it to the matrix if it is namespace-scoped", r)
		}
	}

	for r := range mxRouteClass {
		if !seen[r] {
			t.Errorf("mxRouteClass names %q, which Handler() does not register", r)
		}
	}

	// Every namespace-scoped route is exercised by at least one op of
	// the matrix.
	covered := map[string]bool{
		// The graph names no namespace in its path: every actor reads it
		// in the tenant reads, and the admin's counts are checked whole.
		"GET /api/v1/tenant/graph": true,
	}
	for _, op := range mxOps {
		covered[op.pattern] = true
	}

	for _, op := range mxTeamOps {
		covered[op.pattern] = true
	}

	for _, r := range routes {
		if strings.HasPrefix(r[strings.Index(r, " ")+1:], "/api/v1/tenant/teams") && !covered[r] {
			t.Errorf("team route %q has no op in mxTeamOps", r)
		}
	}

	byClass := map[string]int{}
	for _, r := range routes {
		byClass[mxRouteClass[r]]++
		if mxRouteClass[r] == "namespace" && !covered[r] {
			t.Errorf("namespace-scoped route %q has no op in mxOps", r)
		}
	}

	t.Logf("routes classified: %d %v", len(routes), byClass)
}

// ── 2. the operations ──

type mxOp struct {
	name    string
	pattern string
	mutates bool
	// targeted: the answer is about this one namespace, so a caller with
	// no path must never get a 2xx. A listing answers 200 and must leave
	// the namespace out.
	targeted bool
	req      func(a *mxActor, n *mxNS) (method, path, body string)
}

func mxOpGroup(op string) string {
	switch op {
	case "ticket.read", "ticket.write":
		return "ticket"
	case "record", "columns", "index.detail":
		return "meta"
	case "list.name", "list.scope", "list.counts", "list.trash":
		return "listing"
	case "scope.patch", "durability", "cordon", "uncordon", "delete", "restore", "purge":
		return "lifecycle"
	case "indexes.declare", "index.add", "index.drop", "index.rebuild":
		return "indexes"
	case "kinds.put", "kinds.delete":
		return "kinds"
	case "grant.create", "grant.none", "grant.kinds", "grant.delete", "grants.list":
		return "grants"
	case "appns.patch", "appns.delete", "appns.restore", "appns.list":
		return "appns"
	case "transfer.create", "transfer.list", "move":
		return "console"
	case "route", "resolve", "repin", "create.existing":
		return "routing"
	case "teamgrant.put-read", "teamgrant.put-write", "teamgrant.put-kinds", "teamgrant.delete":
		return "teamgrant"
	case "access.seat", "access.seat.probe", "access.ns":
		return "access"
	}

	return ""
}

// tenantQ adds ?tenant= for the callers that name their tenant: the
// operator and an application.
func tenantQ(a *mxActor, path, tenant string) string {
	if !a.op && !a.app {
		return path
	}

	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}

	return path + sep + "tenant=" + tenant
}

const nsBase = "/api/v1/cluster/namespaces/"

func get(path string) (string, string, string) { return http.MethodGet, path, "" }

var mxOps = []mxOp{
	{"ticket.read", "GET /auth/ticket", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return get("/auth/ticket?ns=" + n.id + "&verbs=read")
	}},
	{"ticket.write", "GET /auth/ticket", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return get("/auth/ticket?ns=" + n.id + "&verbs=write")
	}},
	{"record", "GET /api/v1/cluster/namespaces/{ns}", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return get(nsBase + n.id)
	}},
	{"columns", "GET /api/v1/cluster/namespaces/{ns}/columns", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return get(nsBase + n.id + "/columns")
	}},
	{"index.detail", "GET /api/v1/cluster/namespaces/{ns}/indexes", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return get(nsBase + n.id + "/indexes")
	}},
	{"list.name", "GET /api/v1/cluster/namespaces", false, false, func(a *mxActor, n *mxNS) (string, string, string) {
		p := "/api/v1/cluster/namespaces?q=" + url.QueryEscape(n.display)
		if a.op {
			p += "&tenant=" + n.tenant
		}

		return get(p)
	}},
	{"list.scope", "GET /api/v1/cluster/namespaces", false, false, func(a *mxActor, n *mxNS) (string, string, string) {
		p := "/api/v1/cluster/namespaces?scope=" + url.QueryEscape(`{"mxid":"`+n.id+`"}`)
		if a.op {
			p += "&tenant=" + n.tenant
		}

		return get(p)
	}},
	{"list.counts", "GET /api/v1/cluster/namespaces", false, false, func(a *mxActor, n *mxNS) (string, string, string) {
		p := "/api/v1/cluster/namespaces?q=" + url.QueryEscape(n.display) + "&counts=true"
		if a.op {
			p += "&tenant=" + n.tenant
		}

		return get(p)
	}},
	{"list.trash", "GET /api/v1/cluster/namespaces", false, false, func(a *mxActor, n *mxNS) (string, string, string) {
		p := "/api/v1/cluster/namespaces?deleted=true"
		if a.op {
			p += "&tenant=" + n.tenant
		}

		return get(p)
	}},
	{"create.existing", "POST /api/v1/cluster/namespaces", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		p := "/api/v1/cluster/namespaces"
		if a.op {
			p += "?tenant=" + n.tenant
		}

		return http.MethodPost, p, `{"namespace":"` + n.id + `"}`
	}},
	{"scope.patch", "PATCH /api/v1/cluster/namespaces/{ns}", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPatch, nsBase + n.id, `{"scope":{"mxp":"1"}}`
	}},
	{"durability", "POST /api/v1/cluster/namespaces/{ns}/durability", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, nsBase + n.id + "/durability", `{"mode":"async"}`
	}},
	{"cordon", "POST /api/v1/cluster/namespaces/{ns}/cordon", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, nsBase + n.id + "/cordon", ``
	}},
	{"uncordon", "POST /api/v1/cluster/namespaces/{ns}/uncordon", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, nsBase + n.id + "/uncordon", ``
	}},
	{"delete", "DELETE /api/v1/cluster/namespaces/{ns}", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodDelete, nsBase + n.id, ``
	}},
	{"restore", "POST /api/v1/cluster/namespaces/{ns}/restore", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, nsBase + n.id + "/restore", ``
	}},
	{"purge", "POST /api/v1/cluster/namespaces/{ns}/purge", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, nsBase + n.id + "/purge", `{}`
	}},
	{"indexes.declare", "PATCH /api/v1/cluster/namespaces/{ns}/indexes", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPatch, nsBase + n.id + "/indexes", `{"indexes":[{"name":"by_seq","type":"btree","column":"seq"}]}`
	}},
	{"index.add", "POST /api/v1/cluster/namespaces/{ns}/indexes", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, nsBase + n.id + "/indexes", `{"name":"mx_add","type":"btree","column":"c"}`
	}},
	{"index.drop", "DELETE /api/v1/cluster/namespaces/{ns}/indexes/{name}", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodDelete, nsBase + n.id + "/indexes/by_seq", ``
	}},
	{"index.rebuild", "POST /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, nsBase + n.id + "/indexes/by_seq/rebuild", ``
	}},
	{"kinds.put", "PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPut, nsBase + n.id + "/allowed-kinds", mxRulesJSON
	}},
	{"kinds.delete", "DELETE /api/v1/cluster/namespaces/{ns}/allowed-kinds", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodDelete, nsBase + n.id + "/allowed-kinds", ``
	}},
	{"grant.create", "POST /api/v1/tenant/grants", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, tenantQ(a, "/api/v1/tenant/grants", "acme"), `{"username":"mx-probe","namespace":"` + n.id + `","access":"read"}`
	}},
	{"grant.none", "POST /api/v1/tenant/grants", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, tenantQ(a, "/api/v1/tenant/grants", "acme"), `{"username":"mx-probe","namespace":"` + n.id + `","access":"none"}`
	}},
	{"grant.kinds", "POST /api/v1/tenant/grants", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, tenantQ(a, "/api/v1/tenant/grants", "acme"), `{"username":"mx-probe","namespace":"` + n.id + `","access":"write","kinds":["post.decision"]}`
	}},
	{"grant.delete", "DELETE /api/v1/tenant/grants", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodDelete, tenantQ(a, "/api/v1/tenant/grants?username=mx-probe&namespace="+n.id, "acme"), ``
	}},
	{"grants.list", "GET /api/v1/tenant/grants", false, false, func(a *mxActor, n *mxNS) (string, string, string) {
		t := n.tenant
		if a.app {
			t = "acme"
		}

		return get(tenantQ(a, "/api/v1/tenant/grants?namespace="+n.id, t))
	}},
	{"access.seat", "GET /api/v1/tenant/access/seat", false, false, func(a *mxActor, n *mxNS) (string, string, string) {
		return get(tenantQ(a, "/api/v1/tenant/access/seat", "acme"))
	}},
	{"access.seat.probe", "GET /api/v1/tenant/access/seat", false, false, func(a *mxActor, n *mxNS) (string, string, string) {
		return get(tenantQ(a, "/api/v1/tenant/access/seat?username=mx-probe", "acme"))
	}},
	{"access.ns", "GET /api/v1/tenant/access/namespace", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		t := n.tenant
		if a.app {
			t = "acme"
		}

		return get(tenantQ(a, "/api/v1/tenant/access/namespace?namespace="+n.id, t))
	}},
	{"appns.patch", "PATCH /api/v1/tenant/namespaces/{ns}", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPatch, "/api/v1/tenant/namespaces/" + n.id + "?tenant=acme", `{"scope":{"mxq":"1"}}`
	}},
	{"appns.delete", "DELETE /api/v1/tenant/namespaces/{ns}", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodDelete, "/api/v1/tenant/namespaces/" + n.id + "?tenant=acme", ``
	}},
	{"appns.restore", "POST /api/v1/tenant/namespaces/{ns}/restore", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, "/api/v1/tenant/namespaces/" + n.id + "/restore?tenant=acme", ``
	}},
	{"appns.list", "GET /api/v1/tenant/namespaces", false, false, func(a *mxActor, n *mxNS) (string, string, string) {
		return get("/api/v1/tenant/namespaces?tenant=acme&q=" + n.id)
	}},
	{"transfer.create", "POST /api/v1/cluster/namespaces/{ns}/transfers", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, nsBase + n.id + "/transfers", `{"to_group":"g"}`
	}},
	{"transfer.list", "GET /api/v1/cluster/namespaces/{ns}/transfers", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return get(nsBase + n.id + "/transfers")
	}},
	{"move", "POST /api/v1/cluster/namespaces/move", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, "/api/v1/cluster/namespaces/move", `{"namespaces":["` + n.id + `"],"to_tenant":"other"}`
	}},
	{"route", "GET /api/v1/cluster/route/{id}", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return get("/api/v1/cluster/route/" + n.id)
	}},
	{"resolve", "POST /api/v1/cluster/resolve/{id}", false, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, "/api/v1/cluster/resolve/" + n.id, ``
	}},
	{"repin", "POST /api/v1/cluster/state/{id}/repin", true, true, func(a *mxActor, n *mxNS) (string, string, string) {
		return http.MethodPost, "/api/v1/cluster/state/" + n.id + "/repin", `{"node_id":"g"}`
	}},
}

// mxNotApplicable lists every actor × situation the matrix does not run,
// with the reason. A combination is run or listed here; nothing else.
var mxNotApplicable = map[string]string{
	"op/mine":  "the operator holds no identity, so no namespace is its own",
	"app/mine": "an application holds no tenant seat, so it owns no namespace; what it made is the appMade cell",
}

// mxIsolationExceptions are routes whose documented answer gives a 2xx to
// a caller with no path to the namespace. They are listed, not hidden:
// each is a reported finding for the owner to rule on.
var mxIsolationExceptions = map[string]string{
	// §3: routing applies the tenant wall only. A seat of the tenant with
	// no path, and any application key for any tenant (server.go:742-751,
	// SR-32b), gets 200 with the namespace's group, member address and
	// status. No rows, no display name, no scope.
	"route": "GET /api/v1/cluster/route/{id} answers placement inside the tenant wall (§3); an application routes every tenant (SR-32b)",
}

// mxKnownDefect names the code defect a cell records, and where it is
// being fixed, or "". A known defect is logged, not failed. When the fix
// merges the cell passes the oracle, and the test FAILS until the rule
// here is removed. Any mismatch not named here fails at once. Each is a
// mismatch between PERMISSIONS.md and the code, found by this matrix.
func (w *mxWorld) mxKnownDefect(a *mxActor, n *mxNS, op string) string {
	// None today. #45 (fix/create-existing-record-wall: MX-1, MX-4,
	// MX-6) is on main and #47 (feat/teams-routes: B1, M1, MX-7,
	// MINOR-K, MINOR-N, MINOR-U) is merged into this branch; their cells
	// assert the fixed answers.
	return ""
}

// ── 3. the run ──

type mxAnswer struct {
	status int
	verbs  []string
	kinds  []string
	listed int
}

type mxRun struct {
	cells, na, mismatches, known int
	byGroup                      map[string]int
	answers                      map[string]mxAnswer
	defects                      []string
	isolation                    []string
}

// mxCell runs one case and checks it against the oracle and the
// isolation property.
func (w *mxWorld) mxCell(t *testing.T, run *mxRun, a *mxActor, situation string, n *mxNS, op mxOp) {
	t.Helper()
	cell := a.name + "/" + situation + "/" + op.name
	exp := w.mxExpect(a, n, op.name)
	method, path, body := op.req(a, n)
	status, raw := w.do(method, path, a.token, body, a.op)
	got := mxAnswer{status: status, listed: -1}

	var problems []string
	if exp.listed >= 0 && status == http.StatusOK {
		got.listed = mxListedCount(raw, n.id)
	}

	if strings.HasPrefix(op.name, "ticket.") && status == http.StatusOK {
		var tk struct {
			Verbs []string  `json:"verbs"`
			Kinds *[]string `json:"kinds"`
		}
		_ = json.Unmarshal(raw, &tk)
		got.verbs = tk.Verbs
		if tk.Kinds != nil {
			got.kinds = append([]string{}, (*tk.Kinds)...)
		}

		if !reflect.DeepEqual(tk.Verbs, exp.verbs) {
			problems = append(problems, fmt.Sprintf("verbs %v, want %v", tk.Verbs, exp.verbs))
		}

		switch {
		case exp.kindsSet && tk.Kinds == nil:
			problems = append(problems, fmt.Sprintf("no kinds field, want %v", exp.kinds))
		case exp.kindsSet && !reflect.DeepEqual(append([]string{}, (*tk.Kinds)...), exp.kinds):
			problems = append(problems, fmt.Sprintf("kinds %v, want %v", *tk.Kinds, exp.kinds))
		case !exp.kindsSet && tk.Kinds != nil:
			problems = append(problems, fmt.Sprintf("kinds %v, want no kinds field", *tk.Kinds))
		}
	}

	switch {
	case exp.wall:
		if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusNotFound {
			problems = append(problems, fmt.Sprintf("status %d, want the wall to allow", status))
		}
	case exp.class2xx:
		if status/100 != 2 {
			problems = append(problems, fmt.Sprintf("status %d, want 2xx", status))
		}
	case status != exp.status:
		problems = append(problems, fmt.Sprintf("status %d, want %d", status, exp.status))
	}

	if exp.listed >= 0 && status == http.StatusOK && got.listed != exp.listed {
		problems = append(problems, fmt.Sprintf("listed %d times, want %d", got.listed, exp.listed))
	}

	if exp.body != "" && !strings.Contains(string(raw), exp.body) {
		problems = append(problems, fmt.Sprintf("answer lacks %q", exp.body))
	}

	if msg := w.mxPostCheck(a, n, op.name, status); msg != "" {
		problems = append(problems, msg)
	}

	if op.name == "list.counts" && status == http.StatusOK {
		if msg := mxCountsMatchPage(raw); msg != "" {
			problems = append(problems, msg)
		}
	}

	if mxOpGroup(op.name) == "access" && status == http.StatusOK {
		problems = append(problems, w.mxAccessBody(a, n, raw, exp)...)
	}

	// The isolation property, on top of the oracle.
	if v := w.mxIsolation(a, n, op, status, raw); v != "" {
		if reason, ok := mxIsolationExceptions[op.name]; ok {
			run.isolation = append(run.isolation, cell+": "+v+" (exception: "+reason+")")
		} else {
			problems = append(problems, "ISOLATION: "+v)
		}
	}

	run.cells++
	run.byGroup[mxOpGroup(op.name)]++
	if !strings.HasPrefix(n.label, "life") {
		run.answers[cell] = got
	}
	if op.mutates && (status/100 == 2 || status/100 == 5) {
		w.reconcile(t, n, op.name, status)
	}

	if len(problems) == 0 {
		if d := w.mxKnownDefect(a, n, op.name); d != "" {
			t.Errorf("%s: known defect %s no longer reproduces; remove it from mxKnownDefect", cell, d)
		}

		return
	}

	msg := fmt.Sprintf("CELL %s :: %s %s → %d %.300s :: %s [rule: %s]", cell, method, path, status, strings.Join(strings.Fields(string(raw)), " "), strings.Join(problems, "; "), exp.rule)
	if d := w.mxKnownDefect(a, n, op.name); d != "" {
		run.known++
		run.defects = append(run.defects, cell+" ("+d+"): "+msg)
		t.Logf("KNOWN DEFECT %s: %s", d, msg)
		return
	}

	run.mismatches++
	t.Errorf("%s", msg)
}

// mxIsolation checks the isolation property for one answer: for every
// namespace the actor has no path to, a targeted answer on it is not a
// 2xx, and no answer carries its display name, or its id (except the id
// the caller itself sent, echoed in a refusal).
func (w *mxWorld) mxIsolation(a *mxActor, target *mxNS, op mxOp, status int, raw []byte) string {
	if op.targeted && w.oNoPath(a, target) && status/100 == 2 {
		return fmt.Sprintf("%d for %s, which %s has no path to", status, target.id, a.name)
	}

	return w.mxScan(a, string(raw), target, status)
}

func (w *mxWorld) mxScan(a *mxActor, body string, target *mxNS, status int) string {
	for _, id := range w.nsOrder {
		n := w.ns[id]
		if !w.oNoPath(a, n) {
			continue
		}

		if strings.Contains(body, n.display) {
			return fmt.Sprintf("the answer names %s (display %s), which %s has no path to", n.id, n.display, a.name)
		}

		echo := target != nil && target.id == n.id && status/100 != 2
		if !echo && strings.Contains(body, n.id) {
			return fmt.Sprintf("the answer names %s, which %s has no path to", n.id, a.name)
		}
	}

	return ""
}

// mxAccessBody checks an access view's answer: the namespace's item in a
// seat view shows the oracle's access; a namespace view holds exactly the
// seats the oracle names, each with its access; and no answer names a
// seat of another tenant (the views stay inside the tenant wall).
func (w *mxWorld) mxAccessBody(a *mxActor, n *mxNS, raw []byte, exp mxWant) []string {
	var page struct {
		Items []struct {
			Namespace string `json:"namespace"`
			Username  string `json:"username"`
			Effective struct {
				Access string `json:"access"`
			} `json:"effective"`
		} `json:"items"`
		Next string `json:"next"`
	}
	if err := json.Unmarshal(raw, &page); err != nil {
		return []string{"the access view is not a page: " + err.Error()}
	}

	var out []string
	if page.Next != "" {
		out = append(out, "the access view has a next page; the matrix reads one")
	}

	if exp.access != "" {
		for _, it := range page.Items {
			if it.Namespace == n.id && it.Effective.Access != exp.access {
				out = append(out, fmt.Sprintf("access %s, want %s", it.Effective.Access, exp.access))
			}
		}
	}

	if exp.seats != nil {
		got := map[string]string{}
		for _, it := range page.Items {
			got[it.Username] = it.Effective.Access
		}

		if !reflect.DeepEqual(got, exp.seats) {
			out = append(out, fmt.Sprintf("seats %v, want %v", got, exp.seats))
		}
	}

	home := a.tenant
	switch {
	case a.op && exp.seats != nil:
		home = n.tenant // the operator's namespace view names the namespace's tenant
	case a.op || a.app:
		home = "acme"
	}

	for seat, user := range w.seatUser {
		if w.seatTen[seat] != home && strings.Contains(string(raw), strconv.Quote(user)) {
			out = append(out, fmt.Sprintf("ISOLATION: the access view names %s, a seat of tenant %s", user, w.seatTen[seat]))
		}
	}

	return out
}

// mxListedCount counts the rows naming ns in a listing answer, whatever
// its top-level key.
func mxListedCount(raw []byte, ns string) int {
	var page map[string]json.RawMessage
	if json.Unmarshal(raw, &page) != nil {
		return 0
	}

	n := 0
	for _, key := range []string{"namespaces", "grants", "deleted", "trash", "items"} {
		var rows []map[string]any
		if json.Unmarshal(page[key], &rows) != nil {
			continue
		}

		for _, r := range rows {
			if r["namespace"] == ns {
				n++
			}
		}
	}

	if n > 1 {
		// A grants list has one row per grantee; the matrix asks
		// whether the namespace is in it at all.
		var grants []map[string]any
		if json.Unmarshal(page["grants"], &grants) == nil && len(grants) > 0 {
			return 1
		}
	}

	return n
}

func mxCountsMatchPage(raw []byte) string {
	var page struct {
		Namespaces []json.RawMessage `json:"namespaces"`
		Counts     *struct {
			All int `json:"all"`
		} `json:"counts"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || page.Counts == nil {
		return "counts missing"
	}

	if page.Counts.All != len(page.Namespaces) {
		return fmt.Sprintf("counts.all %d, page %d", page.Counts.All, len(page.Namespaces))
	}

	return ""
}

// reconcile puts a namespace back into its fixture state after a
// mutating op answered 2xx (or failed inside), as the operator.
func (w *mxWorld) reconcile(t *testing.T, n *mxNS, op string, status int) {
	t.Helper()
	if status/100 != 2 {
		return
	}

	opdo := func(method, path, body string) {
		st, raw := w.do(method, path, "", body, true)
		if st/100 != 2 {
			t.Fatalf("reconcile %s after %s: %s %s → %d %s", n.id, op, method, path, st, raw)
		}
	}

	switch op {
	case "delete", "appns.delete":
		if !n.trashed {
			opdo(http.MethodPost, nsBase+n.id+"/restore", "")
		}
	case "restore", "appns.restore":
		if n.trashed {
			opdo(http.MethodDelete, nsBase+n.id, "")
		}
	case "cordon":
		opdo(http.MethodPost, nsBase+n.id+"/uncordon", "")
	case "kinds.put":
		if !n.rules {
			opdo(http.MethodDelete, nsBase+n.id+"/allowed-kinds", "")
		}
	case "kinds.delete":
		if n.rules {
			opdo(http.MethodPut, nsBase+n.id+"/allowed-kinds", mxRulesJSON)
		}
	case "index.drop":
		opdo(http.MethodPatch, nsBase+n.id+"/indexes", `{"indexes":[{"name":"by_seq","type":"btree","column":"seq"}]}`)
	case "index.add":
		opdo(http.MethodPatch, nsBase+n.id+"/indexes", `{"indexes":[{"name":"by_seq","type":"btree","column":"seq"}]}`)
	case "grant.delete", "grant.kinds", "grant.create", "grant.none":
		if n.tenant != "acme" {
			return
		}

		if n.trashed {
			opdo(http.MethodPost, nsBase+n.id+"/restore", "")
		}

		opdo(http.MethodPost, "/api/v1/tenant/grants?tenant=acme", `{"username":"mx-probe","namespace":"`+n.id+`","access":"read"}`)
		if n.trashed {
			opdo(http.MethodDelete, nsBase+n.id, "")
		}
	case "teamgrant.put-read", "teamgrant.put-write", "teamgrant.put-kinds", "teamgrant.delete":
		w.reconcileTeamGrant(t, n)
	case "purge", "move", "transfer.create", "repin":
		t.Fatalf("%s on %s answered %d: the fixture is gone", op, n.id, status)
	}
}

// mxTenantReads are the tenant and operator routes that return data and
// name no namespace in the path: every actor reads each, and the answer
// must name no namespace it has no path to.
var mxTenantReads = []string{
	"/api/v1/tenant/members", "/api/v1/tenant/authenticators", "/api/v1/tenant/invitations",
	"/api/v1/tenant/person-invitations", "/api/v1/tenant/graph", "/api/v1/tenant/sessions",
	"/api/v1/tenant/grants", "/api/v1/tenant/settings", "/api/v1/tenant/namespaces",
	"/api/v1/tenant/access/seat", "/api/v1/tenant/access/seat?username=mx-probe",
	"/api/v1/cluster/namespaces?q=", "/api/v1/cluster/namespaces?q=&counts=true",
	"/api/v1/cluster/namespaces", "/api/v1/cluster/namespaces?deleted=true",
	"/api/v1/cluster/info", "/api/v1/cluster/nodes", "/api/v1/cluster/nodes/g", "/api/v1/cluster/stats",
	"/api/v1/cluster/metrics", "/api/v1/cluster/telemetry/history", "/api/v1/cluster/events",
	"/api/v1/cluster/tenants", "/api/v1/cluster/groups/g/instances", "/api/v1/cluster/groups/g/namespaces",
	"/api/v1/cluster/groups/g/settings", "/api/v1/cluster/groups/g/terms", "/api/v1/cluster/namespaces/moves",
	"/api/v1/cluster/applications/origins", "/api/v1/account",
}

// runMatrix runs every case on one world.
func runMatrix(t *testing.T, w *mxWorld) *mxRun {
	run := &mxRun{byGroup: map[string]int{}, answers: map[string]mxAnswer{}}
	ran := map[string]bool{}
	for _, a := range w.actors {
		for _, s := range mxSituations {
			key := a.name + "/" + s
			if _, na := mxNotApplicable[key]; na {
				run.na += len(mxOps)
				continue
			}

			n := w.ns[a.situation[s]]
			if n == nil {
				t.Errorf("%s: no namespace and not in mxNotApplicable", key)
				continue
			}

			ran[key] = true
			t.Run(key, func(t *testing.T) {
				for _, op := range mxOps {
					t.Run(op.name, func(t *testing.T) { w.mxCell(t, run, a, s, n, op) })
				}
			})
		}
	}

	// Every actor × situation is run or listed N/A.
	for _, name := range mxActorNames {
		if w.byName[name] == nil {
			t.Errorf("actor %s is not in the world", name)
		}

		for _, s := range mxSituations {
			key := name + "/" + s
			if _, na := mxNotApplicable[key]; !na && !ran[key] {
				t.Errorf("%s is neither run nor N/A", key)
			}
		}
	}

	// The isolation property on every tenant and operator read.
	for _, a := range w.actors {
		if a.op {
			continue
		}

		for _, p := range mxTenantReads {
			path := p
			if a.app {
				path = tenantQ(a, p, "acme")
			}

			t.Run(a.name+"/reads"+strings.ReplaceAll(strings.SplitN(p, "?", 2)[0], "/", "_"), func(t *testing.T) {
				st, raw := w.do(http.MethodGet, path, a.token, "", false)
				run.cells++
				run.byGroup["tenant-reads"]++
				if v := w.mxScan(a, string(raw), nil, st); v != "" {
					run.mismatches++
					t.Errorf("ISOLATION GET %s → %d: %s", path, st, v)
				}
			})
		}
	}

	w.mxGraphCounts(t, run)
	w.mxStoreFailure(t, run)
	w.mxPortTrash(t, run)
	w.mxTeamCells(t, run)
	w.mxLifeCells(t, run)
	return run
}

// mxPortTrash asks the identity port itself for a grant on a trashed
// pin. The route refuses first (409, identity.go:2833), so only the port
// can show that the store keeps the rule too when a delete lands between
// the route's check and the write: "A deleted namespace takes no new
// grants" (trash.go), and the store answers ErrNamespaceNotPinned.
func (w *mxWorld) mxPortTrash(t *testing.T, run *mxRun) {
	for _, id := range w.nsOrder {
		n := w.ns[id]
		if !n.trashed {
			continue
		}

		t.Run("port/UpsertGrant/"+n.label, func(t *testing.T) {
			err := w.backend.store().UpsertGrant(context.Background(), w.probe, n.id, "read", nil)
			run.cells++
			run.byGroup["port"]++
			if errors.Is(err, postgres.ErrNamespaceNotPinned) {
				return
			}

			run.mismatches++
			t.Errorf("UpsertGrant on the trashed pin %s: err %v, want ErrNamespaceNotPinned", n.id, err)
		})
	}
}

// mxGraphCounts: the admin's graph counts each seat's effective read and
// write grants on the live pins of its own tenant, and names no seat of
// another tenant (§5.8; R6). The oracle counts from the world.
func (w *mxWorld) mxGraphCounts(t *testing.T, run *mxRun) {
	t.Run("adm/graph/granted_counts", func(t *testing.T) {
		adm := w.byName["adm"]
		st, raw := w.do(http.MethodGet, "/api/v1/tenant/graph", adm.token, "", false)
		run.cells++
		run.byGroup["graph"]++
		var graph struct {
			GrantedCounts map[string]map[string]int `json:"granted_counts"`
		}
		if st != http.StatusOK || json.Unmarshal(raw, &graph) != nil {
			t.Fatalf("graph: %d %s", st, raw)
		}

		want := map[string]map[string]int{}
		for seat, ten := range w.seatTen {
			if ten != "acme" {
				continue
			}

			for _, id := range w.nsOrder {
				n := w.ns[id]
				if n.tenant != "acme" || n.trashed {
					continue
				}

				if acc, _ := w.oEffective(seat, n); acc != "" {
					if want[seat] == nil {
						want[seat] = map[string]int{}
					}

					want[seat][acc]++
				}
			}
		}

		for seat, counts := range graph.GrantedCounts {
			if w.seatTen[seat] != "acme" {
				run.mismatches++
				t.Errorf("ISOLATION: acme's graph counts seat %s of tenant %q: %v", seat, w.seatTen[seat], counts)
				continue
			}

			for acc, c := range counts {
				if c != want[seat][acc] {
					w.graphMismatch(t, run, fmt.Sprintf("graph %s %s = %d, want %d", w.seatUser[seat], acc, c, want[seat][acc]))
				}
			}
		}

		for seat, counts := range want {
			for acc, c := range counts {
				if graph.GrantedCounts[seat][acc] != c {
					w.graphMismatch(t, run, fmt.Sprintf("graph %s %s = %d, want %d", w.seatUser[seat], acc, graph.GrantedCounts[seat][acc], c))
				}
			}
		}
	})
}

// graphMismatch fails a graph count.
func (w *mxWorld) graphMismatch(t *testing.T, run *mxRun, msg string) {
	t.Helper()
	run.mismatches++
	t.Errorf("%s", msg)
}

// mxStoreFailure: when the directory cannot read a grant it answers no
// ticket (RFC-0039 S6) and shows no record (fail closed).
// rule from code: cluster/pkg/api/namespaces.go:874-878 metaVisibleTo (a failed
// grant read hides the record: 404).
func (w *mxWorld) mxStoreFailure(t *testing.T, run *mxRun) {
	if !w.backend.failGrantReads(false) {
		run.na += 2 * 4
		return
	}

	for _, name := range []string{"peer", "dRead"} {
		a := w.byName[name]
		n := w.ns[a.situation["other"]]
		for _, c := range []struct {
			op, path string
			want     []int
		}{
			{"ticket.read", "/auth/ticket?ns=" + n.id + "&verbs=read", []int{http.StatusInternalServerError}},
			{"record", nsBase + n.id, []int{http.StatusNotFound, http.StatusInternalServerError}},
			{"columns", nsBase + n.id + "/columns", []int{http.StatusNotFound, http.StatusInternalServerError}},
			{"index.detail", nsBase + n.id + "/indexes", []int{http.StatusNotFound, http.StatusInternalServerError}},
		} {
			t.Run(name+"/other/grant-read-fails/"+c.op, func(t *testing.T) {
				w.backend.failGrantReads(true)
				st, raw := w.do(http.MethodGet, c.path, a.token, "", false)
				w.backend.failGrantReads(false)
				run.cells++
				run.byGroup["store-failure"]++
				ok := false
				for _, s := range c.want {
					ok = ok || st == s
				}

				if !ok || st/100 == 2 {
					run.mismatches++
					t.Errorf("GET %s with the grant read failing → %d %s, want one of %v (fail closed)", c.path, st, raw, c.want)
				}
			})
		}
	}
}

func (run *mxRun) summary(t *testing.T, backend string, took time.Duration) {
	groups := mxKeys(run.byGroup)
	parts := make([]string, 0, len(groups))
	for _, g := range groups {
		parts = append(parts, fmt.Sprintf("%s=%d", g, run.byGroup[g]))
	}

	t.Logf("MATRIX %s: cells run %d, N/A %d, mismatches %d, known defects %d, isolation exceptions %d, in %s; by group: %s",
		backend, run.cells, run.na, run.mismatches, run.known, len(run.isolation), took.Round(time.Millisecond), strings.Join(parts, " "))
	for _, d := range run.defects {
		t.Logf("defect: %s", d)
	}

	for _, i := range run.isolation {
		t.Logf("isolation exception: %s", i)
	}
}

// TestPermissionMatrixFull is the generated matrix on the in-memory fake.
func TestPermissionMatrixFull(t *testing.T) {
	start := time.Now()
	w, _ := newMatrixFake(t)
	run := runMatrix(t, w)
	run.summary(t, "fake", time.Since(start))
}

// TestPermissionMatrixPostgres runs the same matrix on Postgres and
// asserts the fake and Postgres give the same answer for every case.
func TestPermissionMatrixPostgres(t *testing.T) {
	start := time.Now()
	pg := newMatrixPG(t)
	pgRun := runMatrix(t, pg)
	pgRun.summary(t, "postgres", time.Since(start))

	fw, _ := newMatrixFake(t)
	fakeRun := &mxRun{byGroup: map[string]int{}, answers: map[string]mxAnswer{}}
	t.Run("fake-reference", func(t *testing.T) { fakeRun = runMatrix(t, fw) })

	keys := mxKeys(pgRun.answers)
	diff := 0
	for _, k := range keys {
		f, ok := fakeRun.answers[k]
		if !ok {
			continue
		}

		if !reflect.DeepEqual(f, pgRun.answers[k]) {
			diff++
			t.Errorf("CONFORMANCE %s: fake %+v, postgres %+v", k, f, pgRun.answers[k])
		}
	}

	sort.Strings(keys)
	t.Logf("CONFORMANCE: %d cells compared, %d differ", len(keys), diff)
}
