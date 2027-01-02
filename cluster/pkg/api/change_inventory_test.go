package api_test

// Each tenant-plane change writes one line that names the caller. A
// mutating route is either in changeRouteMessages or in plainRoutes.
// A route in neither fails.

import (
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// changeRouteMessages is the change line a successful call writes.
// A route with two outcomes lists the ordinary one. The other outcome
// is in otherChangeMessages.
var changeRouteMessages = map[string]string{
	"POST /api/v1/cluster/tenants":                                "tenant created",
	"DELETE /api/v1/cluster/tenants/{slug}":                       "tenant deleted",
	"PUT /api/v1/cluster/tenants/{slug}/settings":                 "tenant namespace retention set",
	"PATCH /api/v1/cluster/tenants/{slug}":                        "tenant renamed",
	"PUT /api/v1/cluster/applications/origins":                    "application cors origins set",
	"POST /api/v1/tenant/members":                                 "member added",
	"PATCH /api/v1/tenant/members/{name}":                         "admin set",
	"DELETE /api/v1/tenant/members/{name}":                        "member removed",
	"POST /api/v1/tenant/members/{name}/password":                 "password set",
	"POST /api/v1/tenant/authenticators":                          "api key issued",
	"DELETE /api/v1/tenant/authenticators/{id}":                   "authenticator revoked",
	"POST /api/v1/tenant/enroll-tokens":                           "enrollment token minted",
	"POST /api/v1/tenant/enroll-tokens/revoke":                    "enrollment token revoked",
	"POST /api/v1/tenant/invitations":                             "invitation minted",
	"DELETE /api/v1/tenant/invitations/{id}":                      "invitation revoked",
	"POST /api/v1/account/tenants":                                "account created a tenant",
	"DELETE /api/v1/account/tenants/{slug}":                       "account left a tenant",
	"POST /api/v1/account/invitations/redeem":                     "account redeemed a person invitation",
	"POST /api/v1/tenant/person-invitations":                      "person invitation minted",
	"DELETE /api/v1/tenant/person-invitations/{id}":               "person invitation revoked",
	"POST /api/v1/tenant/grants":                                  "grant set",
	"DELETE /api/v1/tenant/grants":                                "grant removed",
	"POST /api/v1/tenant/teams":                                   "team created",
	"PATCH /api/v1/tenant/teams/{name}":                           "team renamed",
	"DELETE /api/v1/tenant/teams/{name}":                          "team deleted",
	"PUT /api/v1/tenant/teams/{name}/members/{username}":          "team seat added",
	"DELETE /api/v1/tenant/teams/{name}/members/{username}":       "team seat removed",
	"PUT /api/v1/tenant/teams/{name}/grants":                      "team grant set",
	"DELETE /api/v1/tenant/teams/{name}/grants":                   "team grant removed",
	"POST /api/v1/tenant/namespaces":                              "application namespace created",
	"PATCH /api/v1/tenant/namespaces/{ns}":                        "application namespace updated",
	"DELETE /api/v1/tenant/namespaces/{ns}":                       "namespace moved to trash",
	"POST /api/v1/tenant/namespaces/{ns}/restore":                 "namespace restored from trash",
	"POST /auth/enroll":                                           "enrolled public key",
	"POST /api/v1/cluster/namespaces":                             "namespace created",
	"PATCH /api/v1/cluster/namespaces/{ns}":                       "namespace scope set",
	"DELETE /api/v1/cluster/namespaces/{ns}":                      "namespace moved to trash",
	"POST /api/v1/cluster/namespaces/{ns}/cordon":                 "namespace cordoned",
	"POST /api/v1/cluster/namespaces/{ns}/uncordon":               "namespace uncordoned",
	"POST /api/v1/cluster/namespaces/{ns}/restore":                "namespace restored from trash",
	"POST /api/v1/cluster/namespaces/{ns}/purge":                  "namespace purged",
	"POST /api/v1/cluster/namespaces/{ns}/durability":             "namespace durability set",
	"PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds":           "namespace allowed kinds set",
	"DELETE /api/v1/cluster/namespaces/{ns}/allowed-kinds":        "namespace allowed kinds removed",
	"PATCH /api/v1/cluster/namespaces/{ns}/indexes":               "namespace indexes set",
	"POST /api/v1/cluster/namespaces/{ns}/indexes":                "namespace indexes set",
	"DELETE /api/v1/cluster/namespaces/{ns}/indexes/{name}":       "namespace indexes set",
	"POST /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild": "namespace indexes set",
}

// otherChangeMessages are the second outcome of a route already listed.
var otherChangeMessages = []string{
	"act_as set",
	"public key registered",
	"application revoked",
	"application purged",
	"member disabled (identity provider seat)",
	"invitation redeemed",
	"account created by a person invitation",
	"revoked a former admin's person invitations",
	"grant kinds set",
	"grant kinds cleared",
}

// builtChangeMessages are written from a verb, so the words are not one
// string in the source.
var builtChangeMessages = map[string]string{
	"namespace cordoned":              `logChange(r, "namespace "+verb`,
	"namespace uncordoned":            `logChange(r, "namespace "+verb`,
	"namespace allowed kinds set":     `logChange(r, "namespace allowed kinds "+what`,
	"namespace allowed kinds removed": `logChange(r, "namespace allowed kinds "+what`,
}

// plainRoutes do not change the tenant plane. A session, a check, a
// node, a group, or the console's own move and transfer.
var plainRoutes = map[string]string{
	"POST /api/v1/cluster/register":                                         "a node joins",
	"POST /api/v1/cluster/heartbeat":                                        "a node heartbeat",
	"POST /api/v1/cluster/telemetry":                                        "telemetry",
	"POST /auth/login":                                                      "a session",
	"POST /auth/introspect":                                                 "a session check",
	"POST /api/v1/tenant/authenticators/verify":                             "a check, not a change",
	"POST /api/v1/account":                                                  "an account record",
	"POST /auth/token":                                                      "a session",
	"POST /auth/oidc/code":                                                  "a session",
	"POST /api/v1/cluster/resolve/{id}":                                     "a placement",
	"POST /api/v1/cluster/namespaces/move":                                  "the console moves namespaces",
	"POST /api/v1/cluster/namespaces/move/{id}/reverse":                     "the console reverses a move",
	"POST /api/v1/cluster/namespaces/{ns}/transfers":                        "the console starts a transfer",
	"POST /api/v1/cluster/transfers/{id}/cancel":                            "the console cancels a transfer",
	"POST /api/v1/cluster/groups/{id}/promote":                              "a group",
	"DELETE /api/v1/cluster/groups/{id}/instances/{iid}":                    "a group",
	"DELETE /api/v1/cluster/groups/{id}/members/{instance}/pending-deletes": "a group",
	"POST /api/v1/cluster/instances/register":                               "an instance",
	"POST /api/v1/cluster/instances/{id}/heartbeat":                         "an instance",
	"POST /api/v1/cluster/nodes/{id}/cordon":                                "a node",
	"POST /api/v1/cluster/nodes/{id}/uncordon":                              "a node",
	"DELETE /api/v1/cluster/nodes/{id}":                                     "a node",
	"POST /api/v1/cluster/state/{id}/repin":                                 "a placement",
}

// plainLogMessages are Info lines that are not a tenant-plane change.
var plainLogMessages = map[string]bool{
	"id_token re-activated a disabled seat":                  true,
	"id_token seat already created by a concurrent exchange": true,
	"seated on first sight from an id_token":                 true,
	"login":                                                  true,
	"account created":                                        true,
	"account display facts recorded":                         true,
	"access":                                                 true,
	"node registered":                                        true,
	"index declaration fanned out":                           true,
	"namespace transfer done":                                true,
	"namespace transfer created":                             true,
	"namespace transfer cancel requested":                    true,
	"signature verified":                                     true,
	"oidc code redeemed":                                     true,
	"oidc code rejected by the provider":                     true,
	"sponsored agent refused":                                true,
	"sponsored credential refused":                           true,
	"instance deregistered — retention pin released on next leader prune": true,
	"switchover via leader":                 true,
	"manual promotion":                      true,
	"namespace updates backlog":             true,
	"namespace move executed":               true,
	"namespace move reversed":               true,
	"grants removed with namespace":         true,
	"namespace deleted, pending on members": true,
	"namespace deleted":                     true,
	"token issued":                          true,
}

var handleFuncPattern = regexp.MustCompile(`HandleFunc\("((?:POST|PUT|PATCH|DELETE) [^"]+)"`)

var infoLiteral = regexp.MustCompile(`\.log\.Info\(\s*"([^"]*)"`)

func TestChangingRoutesAreInventoried(t *testing.T) {
	server, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, m := range handleFuncPattern.FindAllStringSubmatch(string(server), -1) {
		route := m[1]
		if seen[route] {
			continue
		}

		seen[route] = true
		_, change := changeRouteMessages[route]
		_, plain := plainRoutes[route]
		if change == plain {
			t.Errorf("route %s is %s", route, routeClass(change))
		}
	}

	src := apiSource(t)
	for route, msg := range changeRouteMessages {
		if !messageWritten(src, msg) {
			t.Errorf("route %s: change line %q is not written", route, msg)
		}
	}

	for _, msg := range otherChangeMessages {
		if !messageWritten(src, msg) {
			t.Errorf("change line %q is not written", msg)
		}
	}

	for _, m := range infoLiteral.FindAllStringSubmatch(src, -1) {
		msg := m[1]
		if msg == "" || plainLogMessages[msg] {
			continue
		}

		t.Errorf("Info line %q is not a change line and not an allowed operational line", msg)
	}
}

func routeClass(change bool) string {
	if change {
		return "both a change and a plain route"
	}

	return "neither a change nor a plain route"
}

func messageWritten(src, msg string) bool {
	if built, ok := builtChangeMessages[msg]; ok && strings.Contains(src, built) {
		return true
	}

	return strings.Contains(src, `"`+msg+`"`)
}

func apiSource(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(".", func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}

		b.Write(body)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return b.String()
}

// TestTenantChangeNamesTheActor drives each changing route the fake
// directory can do, and checks the new line names the caller.
func TestTenantChangeNamesTheActor(t *testing.T) {
	logs := &logBuffer{}
	ts, _, _, _ := identityHarnessLogging(t, "", slog.New(slog.NewJSONHandler(logs, nil)))
	const adminPW, bobPW = "admin-Secret-1", "bob-Secret-2"
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	op := map[string]string{"caller_kind": "operator", "by": "operator", "credential_kind": "cluster_token"}
	seen := map[string]int{}
	one := func(what string, want map[string]string) {
		t.Helper()
		got := logs.lines(t, what)
		if len(got) != seen[what]+1 {
			t.Fatalf("%s: %d lines, want %d\n%s", what, len(got), seen[what]+1, logs.text())
		}

		seen[what] = len(got)
		wantFields(t, got[len(got)-1], want)
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","admin":{"username":"alice","password":"`+adminPW+`"}}`), "tenant")
	one("tenant created", merge(op, map[string]string{"tenant": "acme", "admin": "alice"}))

	must(opCall(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/acme", `{"display_name":"Acme"}`), "rename")
	one("tenant renamed", merge(op, map[string]string{"tenant": "acme", "display_name": "Acme"}))

	must(opCall(t, ts, http.MethodPut, "/api/v1/cluster/tenants/acme/settings", `{"namespace_retention_days":30}`), "retention")
	one("tenant namespace retention set", merge(op, map[string]string{"tenant": "acme", "days": "30"}))

	alice, _ := exchange(t, ts, `{"username":"alice","password":"`+adminPW+`"}`, http.StatusOK)
	seat := map[string]string{"caller_kind": "seat", "by": "alice", "tenant": "acme", "credential_kind": "password", "by_seat": "*", "jti": "*"}

	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"bob","password":"`+bobPW+`"}`), "bob")
	one("member added", merge(seat, map[string]string{"username": "bob"}))

	must(call(t, ts, http.MethodPatch, "/api/v1/tenant/members/bob", alice, `{"is_admin":true}`), "admin")
	one("admin set", merge(seat, map[string]string{"username": "bob", "is_admin": "true"}))

	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members/bob/password", alice, `{"password":"new-Secret-3"}`), "password")
	one("password set", merge(seat, map[string]string{"username": "bob"}))

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice, `{"username":"alice","kind":"api_key","label":"k","caps":["read","write","own","manage"]}`)
	must(resp, "key")
	var key struct {
		Key           string `json:"key"`
		Authenticator struct {
			ID string `json:"id"`
		} `json:"authenticator"`
	}
	decode(t, resp, &key)
	one("api key issued", merge(seat, map[string]string{"username": "alice", "prefix": "*", "sponsored": "false"}))

	gone := call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/no-such-key?username=alice", alice, "")
	if gone.StatusCode/100 == 2 {
		t.Fatal("a missing key was revoked")
	}

	if len(logs.lines(t, "authenticator revoked")) != 0 {
		t.Fatal("a missing key wrote a change line")
	}

	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+key.Authenticator.ID+"?username=alice", alice, ""), "revoke key")
	one("authenticator revoked", merge(seat, map[string]string{"username": "alice", "authenticator": key.Authenticator.ID}))

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"bob"}`)
	must(resp, "enroll")
	var en struct {
		Token string `json:"token"`
	}
	decode(t, resp, &en)
	one("enrollment token minted", merge(seat, map[string]string{"username": "bob"}))
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens/revoke", alice, `{"token":"`+en.Token+`"}`), "revoke enroll")
	one("enrollment token revoked", seat)

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", alice, `{"kind":"agent","caps":["read"]}`)
	must(resp, "invitation")
	var inv struct {
		Token      string `json:"token"`
		Invitation struct {
			ID string `json:"id"`
		} `json:"invitation"`
	}
	decode(t, resp, &inv)
	one("invitation minted", merge(seat, map[string]string{"invitation": inv.Invitation.ID, "kind": "agent"}))
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/invitations/"+inv.Invitation.ID, alice, ""), "revoke invitation")
	one("invitation revoked", merge(seat, map[string]string{"invitation": inv.Invitation.ID}))

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"orders","display_name":"orders","scope":{"tenant":"acme"}}`), "orders")
	one("namespace created", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))

	must(opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/orders?tenant=acme", `{"scope":{"topic":"sales"}}`), "scope")
	one("namespace scope set", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/orders/cordon?tenant=acme", ""), "cordon")
	one("namespace cordoned", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/orders/durability?tenant=acme", `{"mode":"sync"}`), "durability")
	one("namespace durability set", merge(op, map[string]string{"namespace": "orders", "tenant": "acme", "mode": "sync"}))

	must(opCall(t, ts, http.MethodPut, "/api/v1/cluster/namespaces/orders/allowed-kinds?tenant=acme", `{"everyone":[],"by_grant":[]}`), "kinds")
	one("namespace allowed kinds set", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))

	must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", alice, `{"username":"bob","namespace":"orders","access":"read"}`), "grant")
	one("grant set", merge(seat, map[string]string{"username": "bob", "namespace": "orders"}))
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=bob&namespace=orders", alice, ""), "ungrant")
	one("grant removed", merge(seat, map[string]string{"username": "bob", "namespace": "orders"}))

	must(call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"ops"}`), "team")
	one("team created", merge(seat, map[string]string{"team": "ops"}))
	must(call(t, ts, http.MethodPatch, "/api/v1/tenant/teams/ops", alice, `{"name":"ops2"}`), "team rename")
	one("team renamed", merge(seat, map[string]string{"team": "ops", "name": "ops2"}))
	must(call(t, ts, http.MethodPut, "/api/v1/tenant/teams/ops2/members/bob", alice, ""), "team seat")
	one("team seat added", merge(seat, map[string]string{"team": "ops2", "username": "bob"}))
	must(call(t, ts, http.MethodPut, "/api/v1/tenant/teams/ops2/grants", alice, `{"namespace":"orders","access":"read"}`), "team grant")
	one("team grant set", merge(seat, map[string]string{"team": "ops2", "namespace": "orders", "access": "read"}))
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/ops2/grants?namespace=orders", alice, ""), "team ungrant")
	one("team grant removed", merge(seat, map[string]string{"team": "ops2", "namespace": "orders"}))
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/ops2/members/bob", alice, ""), "team unseat")
	one("team seat removed", merge(seat, map[string]string{"team": "ops2", "username": "bob"}))
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/ops2", alice, ""), "team delete")
	one("team deleted", merge(seat, map[string]string{"team": "ops2"}))

	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/orders?tenant=acme", ""), "trash")
	one("namespace moved to trash", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))

	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/members/bob", alice, ""), "remove")
	one("member removed", merge(seat, map[string]string{"username": "bob"}))

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"beta","admin":{"username":"bea","password":"`+adminPW+`"}}`), "beta")
	one("tenant created", merge(op, map[string]string{"tenant": "beta", "admin": "bea"}))
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/beta", ""), "delete beta")
	one("tenant deleted", merge(op, map[string]string{"tenant": "beta"}))

	all := logs.text()
	for _, secret := range []string{adminPW, bobPW, "new-Secret-3", key.Key, en.Token, inv.Token, alice} {
		if secret != "" && strings.Contains(all, secret) {
			t.Fatalf("the log holds a secret")
		}
	}
}

func merge(a, b map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range a {
		out[k] = v
	}

	for k, v := range b {
		out[k] = v
	}

	return out
}
