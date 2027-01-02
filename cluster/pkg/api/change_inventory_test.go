package api_test

// Each tenant-plane change writes one line that names the caller. A
// mutating route is either in changeRouteMessages or in plainRoutes.
// A route in neither fails.

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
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

// accountChangeMessages are written by the account routes. The fake
// directory has no accounts. TestAccountChangeLines runs them on Postgres.
var accountChangeMessages = map[string]bool{
	"account created a tenant":             true,
	"account left a tenant":                true,
	"account redeemed a person invitation": true,
}

func TestChangingRoutesAreInventoried(t *testing.T) {
	routes := registeredRoutes(t)
	sawHandle := false
	for _, route := range routes {
		if route == "GET /api/v1/query/endpoint" {
			sawHandle = true
		}

		if !mutatingRoute(route) {
			continue
		}

		_, change := changeRouteMessages[route]
		_, plain := plainRoutes[route]
		if change == plain {
			t.Errorf("route %s is %s", route, routeClass(change))
		}
	}

	if !sawHandle {
		t.Fatal("the inventory did not see mux.Handle for GET /api/v1/query/endpoint")
	}

	logs := driveChangingRoutes(t)
	for _, msg := range changeRouteMessages {
		if accountChangeMessages[msg] {
			continue
		}

		if len(logs.lines(t, msg)) == 0 {
			t.Errorf("no call wrote %q", msg)
		}
	}
}

func mutatingRoute(route string) bool {
	return strings.HasPrefix(route, "POST ") || strings.HasPrefix(route, "PUT ") ||
		strings.HasPrefix(route, "PATCH ") || strings.HasPrefix(route, "DELETE ")
}

func routeClass(change bool) string {
	if change {
		return "both a change and a plain route"
	}

	return "neither a change nor a plain route"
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

// driveChangingRoutes calls each changing route the fake directory can
// run and reads the line that call writes.
func driveChangingRoutes(t *testing.T) *logBuffer {
	t.Helper()
	logs := &logBuffer{}
	ts, _, _, srv := identityHarnessLogging(t, "", slog.New(slog.NewJSONHandler(logs, nil)))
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

	same := func(what string) {
		t.Helper()
		if len(logs.lines(t, what)) != seen[what] {
			t.Fatalf("the same %s wrote another line\n%s", what, logs.text())
		}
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
	must(call(t, ts, http.MethodPatch, "/api/v1/tenant/members/bob", alice, `{"is_admin":true}`), "admin again")
	same("admin set")
	must(call(t, ts, http.MethodPatch, "/api/v1/tenant/members/bob", alice, `{"is_admin":false}`), "demote")
	one("admin set", merge(seat, map[string]string{"username": "bob", "is_admin": "false"}))
	must(call(t, ts, http.MethodPatch, "/api/v1/tenant/members/bob", alice, `{"is_admin":false}`), "demote again")
	same("admin set")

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
	one("api key issued", merge(seat, map[string]string{"username": "alice"}))
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+key.Authenticator.ID+"?username=alice", alice, ""), "revoke key")
	one("authenticator revoked", merge(seat, map[string]string{"username": "alice", "authenticator": key.Authenticator.ID}))

	desk := newInvitedKey(t)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice,
		`{"username":"alice","kind":"public_key","public_key":"`+desk.b64+`","label":"desk"}`), "public key")
	one("public key registered", merge(seat, map[string]string{"username": "alice", "label": "desk"}))

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"bob"}`)
	must(resp, "enroll")
	var en struct {
		Token string `json:"token"`
	}
	decode(t, resp, &en)
	one("enrollment token minted", merge(seat, map[string]string{"username": "bob"}))
	host := newInvitedKey(t)
	must(call(t, ts, http.MethodPost, "/auth/enroll", "", `{"token":"`+en.Token+`","public_key":"`+host.b64+`","label":"laptop"}`), "enroll key")
	one("enrolled public key", map[string]string{"caller_kind": "bearer", "by": "bob", "tenant": "acme", "username": "bob", "label": "laptop"})

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"bob"}`)
	must(resp, "enroll again")
	var en2 struct {
		Token string `json:"token"`
	}
	decode(t, resp, &en2)
	one("enrollment token minted", merge(seat, map[string]string{"username": "bob"}))
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens/revoke", alice, `{"token":"`+en2.Token+`"}`), "revoke enroll")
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
	guest := newInvitedKey(t)
	resp = call(t, ts, http.MethodPost, "/auth/enroll", "", redeemBody(inv.Token, guest, "guest", guest.proof(inv.Token), ""))
	must(resp, "redeem")
	var made struct {
		Identity struct {
			Username string `json:"username"`
		} `json:"identity"`
	}
	decode(t, resp, &made)
	one("invitation redeemed", map[string]string{"caller_kind": "unknown", "by": "unknown", "tenant": "acme", "username": made.Identity.Username, "kind": "agent"})

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/invitations", alice, `{"kind":"agent","caps":["read"]}`)
	must(resp, "invitation 2")
	var inv2 struct {
		Invitation struct {
			ID string `json:"id"`
		} `json:"invitation"`
	}
	decode(t, resp, &inv2)
	one("invitation minted", merge(seat, map[string]string{"invitation": inv2.Invitation.ID}))
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/invitations/"+inv2.Invitation.ID, alice, ""), "revoke invitation")
	one("invitation revoked", merge(seat, map[string]string{"invitation": inv2.Invitation.ID}))

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/person-invitations", alice, `{}`)
	must(resp, "person invitation")
	var person struct {
		Invitation struct {
			ID string `json:"id"`
		} `json:"invitation"`
	}
	decode(t, resp, &person)
	one("person invitation minted", seat)
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/person-invitations/"+person.Invitation.ID, alice, ""), "revoke person")
	one("person invitation revoked", merge(seat, map[string]string{"id": person.Invitation.ID}))

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"orders","display_name":"orders","scope":{"tenant":"acme"}}`), "orders")
	one("namespace created", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))
	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"idx","display_name":"idx","scope":{"tenant":"acme"}}`)
	must(resp, "idx")
	var placed struct {
		NodeID string `json:"node_id"`
	}
	decode(t, resp, &placed)
	one("namespace created", merge(op, map[string]string{"namespace": "idx", "tenant": "acme"}))

	must(opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/orders?tenant=acme", `{"scope":{"topic":"sales"}}`), "scope")
	one("namespace scope set", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/orders/cordon?tenant=acme", ""), "cordon")
	one("namespace cordoned", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/orders/uncordon?tenant=acme", ""), "uncordon")
	one("namespace uncordoned", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/orders/durability?tenant=acme", `{"mode":"sync"}`), "durability")
	one("namespace durability set", merge(op, map[string]string{"namespace": "orders", "tenant": "acme", "mode": "sync"}))
	must(opCall(t, ts, http.MethodPut, "/api/v1/cluster/namespaces/orders/allowed-kinds?tenant=acme", `{"everyone":[],"by_grant":[]}`), "kinds")
	one("namespace allowed kinds set", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/orders/allowed-kinds?tenant=acme", ""), "kinds off")
	one("namespace allowed kinds removed", merge(op, map[string]string{"namespace": "orders", "tenant": "acme"}))

	indexLine := merge(op, map[string]string{"namespace": "idx", "tenant": "acme"})
	must(opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/idx/indexes?tenant=acme", `{"indexes":[{"name":"by_seq","type":"btree","column":"seq"}]}`), "patch indexes")
	one("namespace indexes set", indexLine)
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/idx/indexes?tenant=acme", `{"name":"by_user","type":"hash","column":"user"}`), "add index")
	one("namespace indexes set", indexLine)
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/idx/indexes/by_seq/rebuild?tenant=acme", ""), "rebuild")
	one("namespace indexes set", indexLine)
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/idx/indexes/by_user?tenant=acme", ""), "drop index")
	one("namespace indexes set", indexLine)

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

	nsLine := merge(op, map[string]string{"namespace": "orders", "tenant": "acme"})
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/orders?tenant=acme", ""), "trash")
	one("namespace moved to trash", nsLine)
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/orders/restore?tenant=acme", ""), "restore")
	one("namespace restored from trash", nsLine)
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/orders?tenant=acme", ""), "trash again")
	one("namespace moved to trash", nsLine)
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/orders/purge?tenant=acme", `{"confirm":"orders"}`), "purge")
	one("namespace purged", merge(op, map[string]string{"namespace": "orders", "tenant": "acme", "by": "operator"}))
	if len(logs.lines(t, "namespace purged")) != 1 {
		t.Fatal("a purge wrote more than one line")
	}

	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/members/bob", alice, ""), "remove")
	one("member removed", merge(seat, map[string]string{"username": "bob"}))
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"beta","admin":{"username":"bea","password":"`+adminPW+`"}}`), "beta")
	one("tenant created", merge(op, map[string]string{"tenant": "beta", "admin": "bea"}))
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/beta", ""), "delete beta")
	one("tenant deleted", merge(op, map[string]string{"tenant": "beta"}))

	priv, _ := seatApplication(t, ts, "coveapp", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "coveapp", priv, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok, `{"slug":"coveapp-t","display_name":"T","admin":{"username":"coveapp-admin","password":""}}`), "app tenant")
	one("tenant created", map[string]string{"caller_kind": "seat", "by": "coveapp", "tenant": "coveapp-t", "application": "coveapp", "admin": "coveapp-admin", "by_seat": "*", "jti": "*", "credential_kind": "*"})
	app := map[string]string{"caller_kind": "seat", "by": "coveapp", "tenant": "coveapp-t", "by_seat": "*", "jti": "*"}
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=coveapp-t", tok, `{"namespace":"coveapp-ns","display_name":"Widgets"}`), "app ns")
	one("application namespace created", merge(app, map[string]string{"namespace": "coveapp-ns", "application": "coveapp"}))
	must(call(t, ts, http.MethodPatch, "/api/v1/tenant/namespaces/coveapp-ns?tenant=coveapp-t", tok, `{"display_name":"Widgets 2"}`), "app patch")
	one("application namespace updated", merge(app, map[string]string{"namespace": "coveapp-ns"}))
	must(call(t, ts, http.MethodDelete, "/api/v1/tenant/namespaces/coveapp-ns?tenant=coveapp-t", tok, ""), "app trash")
	one("namespace moved to trash", merge(app, map[string]string{"namespace": "coveapp-ns"}))
	if last := logs.lines(t, "namespace moved to trash"); last[len(last)-1]["tenant"] == "_cluster" {
		t.Fatal("an application's trash line names _cluster")
	}

	must(call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces/coveapp-ns/restore?tenant=coveapp-t", tok, ""), "app restore")
	one("namespace restored from trash", merge(app, map[string]string{"namespace": "coveapp-ns"}))
	if last := logs.lines(t, "namespace restored from trash"); last[len(last)-1]["tenant"] == "_cluster" {
		t.Fatal("an application's restore line names _cluster")
	}

	must(opCall(t, ts, http.MethodPut, "/api/v1/cluster/applications/origins?username=coveapp", `{"origins":["https://coveapp.example"]}`), "origins")
	one("application cors origins set", merge(op, map[string]string{"application": "coveapp"}))
	must(opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/coveapp?tenant=_cluster", `{"act_as":true}`), "act_as")
	one("act_as set", merge(op, map[string]string{"username": "coveapp", "act_as": "true", "tenant": "_cluster"}))
	must(opCall(t, ts, http.MethodPatch, "/api/v1/tenant/members/coveapp?tenant=_cluster", `{"act_as":true}`), "act_as again")
	same("act_as set")
	must(opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/coveapp?tenant=_cluster", ""), "revoke app")
	one("application revoked", merge(op, map[string]string{"username": "coveapp", "tenant": "_cluster"}))

	_, _ = seatApplication(t, ts, "coveapp2", []string{"tenant.read"})
	must(opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/coveapp2?tenant=_cluster", ""), "revoke app 2")
	one("application revoked", merge(op, map[string]string{"username": "coveapp2", "tenant": "_cluster"}))
	must(opCall(t, ts, http.MethodDelete, "/api/v1/tenant/members/coveapp2?tenant=_cluster&purge=true", ""), "purge app 2")
	one("application purged", merge(op, map[string]string{"username": "coveapp2", "tenant": "_cluster"}))

	if placed.NodeID == "" {
		placed.NodeID = "g"
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"stuck","display_name":"stuck"}`), "stuck")
	one("namespace created", merge(op, map[string]string{"namespace": "stuck", "tenant": "acme"}))
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/stuck?tenant=acme", ""), "trash stuck")
	one("namespace moved to trash", merge(op, map[string]string{"namespace": "stuck", "tenant": "acme"}))
	srv.WithInstances(&fakeInstances{byGroup: map[string][]cluster.Instance{
		placed.NodeID: {{ID: "m1", Status: cluster.InstanceActive, ControlURL: "http://127.0.0.1:1"}},
	}})
	before := len(logs.lines(t, "namespace purged"))
	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/stuck/purge?tenant=acme", `{"confirm":"stuck"}`)
	if resp.StatusCode/100 == 2 {
		t.Fatalf("a failed teardown purged: %d", resp.StatusCode)
	}

	if len(logs.lines(t, "namespace purged")) != before {
		t.Fatal("a purge that did not finish wrote a line")
	}

	all := logs.text()
	for _, secret := range []string{adminPW, bobPW, "new-Secret-3", key.Key, en.Token, en2.Token, inv.Token, host.b64, desk.b64, alice} {
		if secret != "" && strings.Contains(all, secret) {
			t.Fatalf("the log holds a secret")
		}
	}

	return logs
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
