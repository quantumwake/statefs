// appnamespaces_test.go — the HTTP-level oracles for the RFC-0019
// amendment (application-managed namespaces): create/idempotent-create,
// the confinement refusal a foreign application meets on every route,
// PATCH's relabel+merge, DELETE's teardown and its second-call 404, the
// GET list's tenant+creator narrowing, the "no read, no write" ruling
// (a refused ticket), the grants door needing no code change (§3 of the
// amendment spec), and the per-route scope table (§15.10's discipline:
// driven at the REAL mux, never a direct handler call — see
// clusterScopeFor's own doc comment for why).
package api_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TestAppNamespaceCreateStampsCreatorAndIsIdempotent is oracles 1 and 2:
// the pin exists with tenant_id = the tenant, owner_membership_id = nil,
// created_by_membership_id = the application's own membership; and
// creating the same name again is idempotent — 200 both times, the
// record unchanged (a different scope on the second call never replaces
// the first).
func TestAppNamespaceCreateStampsCreatorAndIsIdempotent(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, seatID := seatApplication(t, ts, "appns-create", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-create", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-create-t","display_name":"C","admin":{"username":"appns-create-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-create-t", tok,
		`{"namespace":"appns-create-ns","display_name":"Widgets","scope":{"tags":["x"]}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Namespace             string `json:"namespace"`
		CreatedByMembershipID string `json:"created_by_membership_id"`
		DisplayName           string `json:"display_name"`
	}
	decode(t, resp, &out)
	if out.Namespace != "appns-create-ns" || out.CreatedByMembershipID != seatID {
		t.Fatalf("create answer = %+v, want namespace=appns-create-ns created_by_membership_id=%s", out, seatID)
	}

	tenant := ids.tenants["appns-create-t"]
	rec, ok := ids.owners["appns-create-ns"]
	if !ok || rec[0] != tenant.ID || rec[1] != "" {
		t.Fatalf("owners[ns] = %v (ok=%v), want {tenantID:%s, owner:\"\"}", rec, ok, tenant.ID)
	}

	if ids.createdBy["appns-create-ns"] != seatID {
		t.Fatalf("createdBy[ns] = %q, want %s", ids.createdBy["appns-create-ns"], seatID)
	}

	// Oracle 2: a second POST of the same name, with a DIFFERENT scope and
	// display name, must not replace anything — 200, "existing":true, the
	// ORIGINAL record echoed back.
	resp2 := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-create-t", tok,
		`{"namespace":"appns-create-ns","display_name":"Should Not Apply","scope":{"tags":["y"]}}`)
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("re-create same name: %d %s", resp2.StatusCode, bodyOf(t, resp2))
	}

	var out2 struct {
		Existing bool `json:"existing"`
	}
	decode(t, resp2, &out2)
	if !out2.Existing {
		t.Fatalf("re-create answer = %+v, want existing=true", out2)
	}

	// The display name lives on the identity store's side of the pin row
	// (see applications_round3_test.go's own note): the fake keeps it in
	// its own map rather than on NamespaceMeta, so it is checked there.
	if ids.names["appns-create-ns"] != "Widgets" {
		t.Fatalf("names[ns] after re-create = %q, want unchanged Widgets", ids.names["appns-create-ns"])
	}
}

// TestAppNamespaceRefusesForeignApplication is oracle 3: a second
// application — its own seat, its own tenant — is refused naming another
// application's namespace on create-by-name, PATCH and DELETE, and its
// GET never lists it.
func TestAppNamespaceRefusesForeignApplication(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv1, _ := seatApplication(t, ts, "appns-owner", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok1, _ := exchangeApplication(t, ts, "appns-owner", priv1, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok1,
		`{"slug":"appns-owner-t","display_name":"O","admin":{"username":"appns-owner-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner creates its tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-owner-t", tok1,
		`{"namespace":"appns-foreign-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner creates the namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	priv2, _ := seatApplication(t, ts, "appns-foreign", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok2, _ := exchangeApplication(t, ts, "appns-foreign", priv2, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok2,
		`{"slug":"appns-foreign-t","display_name":"F","admin":{"username":"appns-foreign-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("foreign application creates its OWN tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// Create-by-name: the foreign application names the SAME namespace,
	// inside its OWN (validly confined) tenant. NamespaceCreator finds it
	// already exists with a different creator — 403.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-foreign-t", tok2,
		`{"namespace":"appns-foreign-ns"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("foreign create-by-name: %d, want 403", resp.StatusCode)
	}

	// PATCH/DELETE: the foreign application's own tenant does not match
	// this namespace's tenant — applicationOwnsNamespace's tenant check
	// refuses it 404, the same wording ownsNamespace uses.
	if resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/namespaces/appns-foreign-ns?tenant=appns-foreign-t", tok2,
		`{"display_name":"stolen"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign PATCH: %d, want 404", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/namespaces/appns-foreign-ns?tenant=appns-foreign-t", tok2, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign DELETE: %d, want 404", resp.StatusCode)
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant=appns-foreign-t", tok2, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("foreign GET: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Namespaces []struct {
			Namespace string `json:"namespace"`
		} `json:"namespaces"`
	}
	decode(t, resp, &out)
	for _, m := range out.Namespaces {
		if m.Namespace == "appns-foreign-ns" {
			t.Fatalf("foreign GET leaked another application's namespace: %v", out.Namespaces)
		}
	}
}

// TestAppNamespacePatchRelabelsAndMergesScope is oracle 4: PATCH replaces
// display_name and MERGES scope (existing keys survive); tenant, owner
// and creator are unchanged after it.
func TestAppNamespacePatchRelabelsAndMergesScope(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, seatID := seatApplication(t, ts, "appns-patch", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-patch", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-patch-t","display_name":"P","admin":{"username":"appns-patch-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-patch-t", tok,
		`{"namespace":"appns-patch-ns","display_name":"Before","scope":{"tags":["a"]}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/namespaces/appns-patch-ns?tenant=appns-patch-t", tok,
		`{"display_name":"After","scope":{"env":"prod"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out postgres.NamespaceMeta
	decode(t, resp, &out)

	// The display name lives on the identity store's side of the pin row
	// (see applications_round3_test.go's own note): the fake keeps it in
	// its own map rather than on NamespaceMeta, so it is checked there,
	// not on the echoed response.
	if ids.names["appns-patch-ns"] != "After" {
		t.Fatalf("names[ns] = %q, want After", ids.names["appns-patch-ns"])
	}

	if _, hasTags := out.Scope["tags"]; !hasTags {
		t.Fatalf("scope lost an existing key on merge: %v", out.Scope)
	}

	if out.Scope["env"] != "prod" {
		t.Fatalf("scope did not gain the new key: %v", out.Scope)
	}

	// At least one required, both absent is refused.
	if resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/namespaces/appns-patch-ns?tenant=appns-patch-t", tok, `{}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("empty PATCH body: %d, want 400", resp.StatusCode)
	}

	tenant := ids.tenants["appns-patch-t"]
	rec := ids.owners["appns-patch-ns"]
	if rec[0] != tenant.ID || rec[1] != "" {
		t.Fatalf("PATCH touched tenant/owner: %v, want {%s, \"\"}", rec, tenant.ID)
	}

	if ids.createdBy["appns-patch-ns"] != seatID {
		t.Fatalf("PATCH touched the creator: %q, want unchanged %s", ids.createdBy["appns-patch-ns"], seatID)
	}
}

// TestAppNamespaceDeleteRemovesPinThenSecondDelete404s is oracle 5, as
// the trash changed it: the delete moves the namespace to the trash, a
// second delete is idempotent (200, already) and keeps the first dates,
// and only once purged does a delete answer 404.
func TestAppNamespaceDeleteRemovesPinThenSecondDelete404s(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-del", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-del", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-del-t","display_name":"D","admin":{"username":"appns-del-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-del-t", tok,
		`{"namespace":"appns-del-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/namespaces/appns-del-ns?tenant=appns-del-t", tok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var again struct {
		Already bool `json:"already"`
	}
	resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/namespaces/appns-del-ns?tenant=appns-del-t", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second delete (in the trash): %d, want 200", resp.StatusCode)
	}

	if decode(t, resp, &again); !again.Already {
		t.Fatal("second delete did not say already")
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/appns-del-ns/purge", `{"confirm":"appns-del-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("purge now: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/namespaces/appns-del-ns?tenant=appns-del-t", tok, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("delete after the purge: %d, want 404", resp.StatusCode)
	}
}

// TestAppNamespaceListOnlyWhatThisApplicationCreated is oracle 6: an
// operator-created namespace in the SAME tenant (created_by nil) is
// absent from the application's own list, and order=last_append is
// accepted (an unknown order is still refused 400, the same door the
// find route uses).
func TestAppNamespaceListOnlyWhatThisApplicationCreated(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-list", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "appns-list", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-list-t","display_name":"L","admin":{"username":"appns-list-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-list-t", tok,
		`{"namespace":"appns-list-mine"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=appns-list-t", `{"namespace":"appns-list-operator"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator creates a namespace in the same tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant=appns-list-t", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Namespaces []struct {
			Namespace string `json:"namespace"`
		} `json:"namespaces"`
	}
	decode(t, resp, &out)
	if len(out.Namespaces) != 1 || out.Namespaces[0].Namespace != "appns-list-mine" {
		t.Fatalf("list = %v, want exactly [appns-list-mine] (the operator-created one must be absent)", out.Namespaces)
	}

	if resp := call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant=appns-list-t&order=last_append", tok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("order=last_append: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant=appns-list-t&order=bogus", tok, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("order=bogus: %d, want 400", resp.StatusCode)
	}
}

// TestAppNamespaceApplicationRefusedTicketOnItsOwnNamespace is oracle 7:
// the "no read, no write" ruling — the application holds no ticket and no
// grant on what it creates, so /auth/ticket refuses it on its own
// namespace exactly as it refuses any other cluster seat mistaking
// itself for a tenant (see TestClusterSeatCannotCreateOrReadNamespacesAsATenant).
func TestAppNamespaceApplicationRefusedTicketOnItsOwnNamespace(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-ticket", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-ticket", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-ticket-t","display_name":"T","admin":{"username":"appns-ticket-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-ticket-t", tok,
		`{"namespace":"appns-ticket-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=appns-ticket-ns&verbs=read", tok, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("application minted a ticket on its own namespace: %d, want 403", resp.StatusCode)
	}
}

// TestAppNamespaceGrantsAndRevokesOnCreatedNamespace is the amendment's
// §3 (grants — verify, do not assume): a namespace this application
// created carries NO seated owner (owner_membership_id nil), and the
// contract requires the grants door to accept exactly that shape when
// created_by is the calling application. handleGrants needed NO code
// change for this: tenantAdminPower already answers true for a
// cluster-seated actor, and its POST/DELETE branches then check only
// tenant_id, never owner_membership_id — this test is the proof, not an
// assumption.
func TestAppNamespaceGrantsAndRevokesOnCreatedNamespace(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-grants", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "appns-grants", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-grants-t","display_name":"G","admin":{"username":"appns-grants-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=appns-grants-t", tok,
		`{"username":"appns-grants-agent","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat agent: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-grants-t", tok,
		`{"namespace":"appns-grants-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=appns-grants-t", tok,
		`{"username":"appns-grants-agent","namespace":"appns-grants-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant on an application-created (ownerless) namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/grants?tenant=appns-grants-t", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list grants: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Grants []struct {
			Username  string `json:"username"`
			Namespace string `json:"namespace"`
		} `json:"grants"`
	}
	decode(t, resp, &out)
	if len(out.Grants) != 1 || out.Grants[0].Username != "appns-grants-agent" || out.Grants[0].Namespace != "appns-grants-ns" {
		t.Fatalf("grant list = %v, want exactly appns-grants-agent/appns-grants-ns", out.Grants)
	}

	if resp := call(t, ts, http.MethodDelete,
		"/api/v1/tenant/grants?tenant=appns-grants-t&username=appns-grants-agent&namespace=appns-grants-ns", tok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestAppNamespaceRoutesDemandTheirOwnScope is oracle 8: each of the four
// routes passes ONLY with the scope clusterSeatRoutes names for it and is
// 403 with either of the other two; ?tenant=_cluster is refused on all
// four regardless of scope (confinedTenant's own refusal, reached before
// applicationActor's further one).
func TestAppNamespaceRoutesDemandTheirOwnScope(t *testing.T) {
	ts, _, _ := identityHarness(t)

	rows := []struct{ scope, method, path, body string }{
		{"member.create", http.MethodPost, "/api/v1/tenant/namespaces?tenant=%s", `{"namespace":"appns-scope-ghost-create"}`},
		{"tenant.read", http.MethodGet, "/api/v1/tenant/namespaces?tenant=%s", ""},
		{"member.create", http.MethodPatch, "/api/v1/tenant/namespaces/ghost?tenant=%s", `{"display_name":"x"}`},
		{"member.create", http.MethodDelete, "/api/v1/tenant/namespaces/ghost?tenant=%s", ""},
	}

	// One application per scope, each with tenant.create so it owns a
	// tenant of its own to name — confinedTenant refuses any other.
	scopes := []string{"member.create", "tenant.read", "enroll.mint"}
	tokens := map[string]string{}
	tenants := map[string]string{}
	for i, scope := range scopes {
		name := fmt.Sprintf("appns-scope-%d", i)
		slug := name + "-t"
		priv, _ := seatApplication(t, ts, name, []string{"tenant.create", scope})
		_, tok, _ := exchangeApplication(t, ts, name, priv, http.StatusOK)
		if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
			fmt.Sprintf(`{"slug":%q,"display_name":"S","admin":{"username":%q,"password":""}}`, slug, name+"-admin")); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s creates its own tenant: %d %s", name, resp.StatusCode, bodyOf(t, resp))
		}

		tokens[scope] = tok
		tenants[scope] = slug
	}

	for _, row := range rows {
		for _, held := range scopes {
			path := fmt.Sprintf(row.path, tenants[held])
			resp := call(t, ts, row.method, path, tokens[held], row.body)
			if held == row.scope {
				// The target is deliberately unpinned/nonexistent, so the
				// answer past the door is a 400/404 about THAT — never a
				// 403, which would mean the door itself refused.
				if resp.StatusCode == http.StatusForbidden {
					t.Errorf("%s %s holding %s → 403, want the door to pass it (%s)",
						row.method, row.path, held, bodyOf(t, resp))
				}

				continue
			}

			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s holding only %s → %d, want 403 (the row needs %s)",
					row.method, row.path, held, resp.StatusCode, row.scope)
			}
		}
	}

	for _, row := range rows {
		for _, held := range scopes {
			path := fmt.Sprintf(row.path, postgres.ClusterTenantSlug)
			resp := call(t, ts, row.method, path, tokens[held], row.body)
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("%s %s?tenant=_cluster holding %s → %d, want 403", row.method, row.path, held, resp.StatusCode)
			}
		}
	}
}

// TestAppNamespaceReuseIsPerTenant: the correction pass over the first
// build — idempotent create is per TENANT, not per creator alone. An
// application holds several tenants, and a name it created in one of them
// must not answer 200 under another: that answer would tell the caller
// its namespace lives in the tenant it just named, and a portal acting on
// it would then grant seats of the wrong tenant onto it.
func TestAppNamespaceReuseIsPerTenant(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, seatID := seatApplication(t, ts, "appns-two-t", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-two-t", priv, http.StatusOK)

	for _, slug := range []string{"appns-two-a", "appns-two-b"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
			fmt.Sprintf(`{"slug":%q,"display_name":"T","admin":{"username":%q,"password":""}}`, slug, slug+"-admin")); resp.StatusCode != http.StatusOK {
			t.Fatalf("create tenant %s: %d %s", slug, resp.StatusCode, bodyOf(t, resp))
		}
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-two-a", tok,
		`{"namespace":"appns-two-ns","display_name":"A"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create in tenant a: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// The same application, the same name, its OTHER tenant.
	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-two-b", tok,
		`{"namespace":"appns-two-ns","display_name":"B"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("re-create under the other tenant = %d %s, want 403", resp.StatusCode, bodyOf(t, resp))
	}

	// And the record stayed in the tenant that made it.
	tenantA := ids.tenants["appns-two-a"]
	if rec := ids.owners["appns-two-ns"]; rec[0] != tenantA.ID {
		t.Fatalf("owners[ns] = %v, want it still in %s", rec, tenantA.ID)
	}

	if ids.createdBy["appns-two-ns"] != seatID {
		t.Fatalf("createdBy[ns] = %q, want %s (unchanged)", ids.createdBy["appns-two-ns"], seatID)
	}

	// Its own tenant still answers the idempotent 200.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-two-a", tok,
		`{"namespace":"appns-two-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("re-create in its own tenant = %d %s, want 200", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestAppNamespaceNeedsAGrantEvenThoughUnowned: the correction pass —
// an application-created namespace has NO seated owner by design, and the
// ticket path treats an ownerless pin as tenant-wide, so without this the
// grants the application hands out would decide nothing and every seat it
// ever seated in the tenant could read and write every namespace it
// created. A creator on the pin is therefore a gate in its own right:
// non-admin seats need a grant, exactly as they would for a namespace
// another member owns. An operator-created ownerless pin (no creator)
// keeps the old tenant-wide behaviour, which nothing here should change.
func TestAppNamespaceNeedsAGrantEvenThoughUnowned(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-gate", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-gate", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-gate-t","display_name":"G","admin":{"username":"appns-gate-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=appns-gate-t", tok,
		`{"username":"appns-gate-member","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat member: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	member := keypairToken(t, ts, "", "appns-gate-t", "appns-gate-member", nil)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-gate-t", tok,
		`{"namespace":"appns-gate-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// No grant yet: refused, though the namespace has no owner at all.
	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=appns-gate-ns&verbs=read", member, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("seat without a grant minted a ticket on an application-created namespace: %d %s, want 403",
			resp.StatusCode, bodyOf(t, resp))
	}

	// The application grants read; read opens, write stays shut.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=appns-gate-t", tok,
		`{"username":"appns-gate-member","namespace":"appns-gate-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant read: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=appns-gate-ns&verbs=read", member, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("granted read ticket: %d %s, want 200", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=appns-gate-ns&verbs=write", member, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a read grant minted a WRITE ticket: %d, want 403", resp.StatusCode)
	}

	// An OPERATOR-created ownerless namespace in the same tenant keeps the
	// standing tenant-wide behaviour — this change gates creators, not
	// every ownerless pin.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=appns-gate-t",
		`{"namespace":"appns-gate-operator-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=appns-gate-operator-ns&verbs=read", member, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator-created ownerless namespace stopped being tenant-wide: %d %s, want 200",
			resp.StatusCode, bodyOf(t, resp))
	}
}

// TestAppNamespaceCreatorFenceInsideItsOwnTenant: the sharpest form of
// the confinement — an operator-created namespace INSIDE the tenant this
// application created. Tenancy alone would let it through; created_by is
// what keeps it out, on every route.
func TestAppNamespaceCreatorFenceInsideItsOwnTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-fence", []string{"tenant.create", "member.create", "tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "appns-fence", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-fence-t","display_name":"F","admin":{"username":"appns-fence-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=appns-fence-t",
		`{"namespace":"appns-fence-operator-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator namespace in the application's tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	for _, probe := range []struct {
		method, path, body string
	}{
		{http.MethodPatch, "/api/v1/tenant/namespaces/appns-fence-operator-ns?tenant=appns-fence-t", `{"display_name":"mine now"}`},
		{http.MethodDelete, "/api/v1/tenant/namespaces/appns-fence-operator-ns?tenant=appns-fence-t", ""},
		{http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-fence-t", `{"namespace":"appns-fence-operator-ns"}`},
	} {
		if resp := call(t, ts, probe.method, probe.path, tok, probe.body); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s %s = %d %s, want 403 (not a namespace this application created)",
				probe.method, probe.path, resp.StatusCode, bodyOf(t, resp))
		}
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/namespaces?tenant=appns-fence-t", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var listed struct {
		Namespaces []postgres.NamespaceMeta `json:"namespaces"`
	}
	decode(t, resp, &listed)
	for _, meta := range listed.Namespaces {
		if meta.Namespace == "appns-fence-operator-ns" {
			t.Fatalf("the list leaked a namespace the application did not create: %+v", listed.Namespaces)
		}
	}
}

// TestAppNamespaceRoutesRefuseTheOperator: these four routes are for
// applications only. The operator presents a cluster credential and would
// otherwise arrive through operatorActor with no membership to stamp as a
// creator — a namespace nobody could then manage. It has its own full
// plane at /api/v1/cluster/namespaces, exercised everywhere else.
func TestAppNamespaceRoutesRefuseTheOperator(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"appns-op-t","display_name":"O","admin":{"username":"appns-op-admin","password":"a"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	for _, probe := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-op-t", `{"namespace":"appns-op-ns"}`},
		{http.MethodGet, "/api/v1/tenant/namespaces?tenant=appns-op-t", ""},
		{http.MethodPatch, "/api/v1/tenant/namespaces/appns-op-ns?tenant=appns-op-t", `{"display_name":"x"}`},
		{http.MethodDelete, "/api/v1/tenant/namespaces/appns-op-ns?tenant=appns-op-t", ""},
	} {
		if resp := opCall(t, ts, probe.method, probe.path, probe.body); resp.StatusCode != http.StatusForbidden {
			t.Fatalf("operator %s %s = %d %s, want 403", probe.method, probe.path, resp.StatusCode, bodyOf(t, resp))
		}
	}
}

// TestAppNamespaceHiddenFromFindWithoutAGrant: parity between find and
// tickets (D-A10), now that a creator gates the ticket. An
// application-created namespace is unowned by design, and "unowned" used
// to mean visible to every seat in the tenant — which would have listed
// the name, label and scope of a namespace the seat could never open.
// The grant is what makes it appear, and taking the grant away takes it
// off the list again.
func TestAppNamespaceHiddenFromFindWithoutAGrant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-find", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-find", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-find-t","display_name":"F","admin":{"username":"appns-find-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=appns-find-t", tok,
		`{"username":"appns-find-member","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat member: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	member := keypairToken(t, ts, "", "appns-find-t", "appns-find-member", nil)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-find-t", tok,
		`{"namespace":"appns-find-ns","display_name":"Team room"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	sees := func(who string) bool {
		t.Helper()

		resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=Team", who, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("find: %d %s", resp.StatusCode, bodyOf(t, resp))
		}

		var out struct {
			Namespaces []postgres.NamespaceMeta `json:"namespaces"`
		}
		decode(t, resp, &out)
		for _, meta := range out.Namespaces {
			if meta.Namespace == "appns-find-ns" {
				return true
			}
		}

		return false
	}

	if sees(member) {
		t.Fatal("an ungranted seat found an application-created namespace — find must answer what a ticket would")
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=appns-find-t", tok,
		`{"username":"appns-find-member","namespace":"appns-find-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant read: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if !sees(member) {
		t.Fatal("a granted seat could not find the namespace it may open")
	}
}

// TestAppNamespaceScopeCannotNameAnotherTenant: a review finding.
// scope is a free-form blob the writer controls, and parts of the system
// READ it as an authorisation fact, so an application able to write
// {"tenant":"someone-else"} could hand a namespace in its OWN tenant to a
// stranger's admin to relabel or delete. Create and PATCH both refuse a
// tenant key that is not this tenant's, and the server stamps the right
// one either way.
func TestAppNamespaceScopeCannotNameAnotherTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-spoof", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-spoof", priv, http.StatusOK)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"appns-spoof-victim","display_name":"V","admin":{"username":"appns-spoof-victim-admin","password":"v"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("victim tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-spoof-t","display_name":"S","admin":{"username":"appns-spoof-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-spoof-t", tok,
		`{"namespace":"appns-spoof-ns","scope":{"tenant":"appns-spoof-victim"}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("create with a foreign scope.tenant = %d %s, want 400", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-spoof-t", tok,
		`{"namespace":"appns-spoof-ns","scope":{"kind":"conversation"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/namespaces/appns-spoof-ns?tenant=appns-spoof-t", tok,
		`{"scope":{"tenant":"appns-spoof-victim"}}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PATCH with a foreign scope.tenant = %d %s, want 400", resp.StatusCode, bodyOf(t, resp))
	}

	// The server stamped its own tenant key, which is what lets a granted
	// member discover the namespace by scope.
	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/appns-spoof-ns", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("meta: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var meta postgres.NamespaceMeta
	decode(t, resp, &meta)
	if meta.Scope["tenant"] != "appns-spoof-t" {
		t.Fatalf("stored scope = %v, want the server's own tenant key", meta.Scope)
	}
}

// TestAppNamespaceHiddenFromScopeFindAndMeta: a review finding —
// the ?q= search was narrowed, but ?scope= and the single-namespace meta
// route are the same disclosure through other doors. An ungranted seat
// must not read the name, label or scope of a namespace it could never
// open; a grant opens all three at once.
func TestAppNamespaceHiddenFromScopeFindAndMeta(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-scope", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-scope", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-scope-t","display_name":"S","admin":{"username":"appns-scope-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=appns-scope-t", tok,
		`{"username":"appns-scope-member","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat member: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	member := keypairToken(t, ts, "", "appns-scope-t", "appns-scope-member", nil)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-scope-t", tok,
		`{"namespace":"appns-scope-ns","display_name":"Room","scope":{"kind":"conversation"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	findsByScope := func() bool {
		t.Helper()

		resp := call(t, ts, http.MethodGet, `/api/v1/cluster/namespaces?scope={"kind":"conversation"}`, member, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("scope find: %d %s", resp.StatusCode, bodyOf(t, resp))
		}

		var out struct {
			Namespaces []postgres.NamespaceMeta `json:"namespaces"`
		}
		decode(t, resp, &out)
		for _, meta := range out.Namespaces {
			if meta.Namespace == "appns-scope-ns" {
				return true
			}
		}

		return false
	}

	if findsByScope() {
		t.Fatal("?scope= listed an application-created namespace to a seat with no grant")
	}

	if resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/appns-scope-ns", member, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("meta route for an ungranted seat = %d %s, want 404", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=appns-scope-t", tok,
		`{"username":"appns-scope-member","namespace":"appns-scope-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant read: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if !findsByScope() {
		t.Fatal("a granted seat could not find the namespace by scope")
	}

	if resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/appns-scope-ns", member, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("meta route for a granted seat = %d %s, want 200", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestAppNamespaceDeleteTakesItsGrantsWithIt: a review finding —
// statefs_grant has no foreign key to the pin, so a deleted namespace
// used to leave its grants behind, and recreating the same explicit name
// handed the old grantees their access back on a namespace the new
// creator never shared with them. Deleting is ordinary lifecycle for an
// application, so this is a normal path, not a corner.
func TestAppNamespaceDeleteTakesItsGrantsWithIt(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "appns-sweep", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-sweep", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-sweep-t","display_name":"S","admin":{"username":"appns-sweep-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=appns-sweep-t", tok,
		`{"username":"appns-sweep-member","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat member: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	member := keypairToken(t, ts, "", "appns-sweep-t", "appns-sweep-member", nil)

	create := func() {
		t.Helper()

		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-sweep-t", tok,
			`{"namespace":"appns-sweep-ns"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("create namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
		}
	}

	create()
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=appns-sweep-t", tok,
		`{"username":"appns-sweep-member","namespace":"appns-sweep-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant read: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=appns-sweep-ns&verbs=read", member, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("granted ticket before the delete: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/namespaces/appns-sweep-ns?tenant=appns-sweep-t", tok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// In the trash the grantee reads nothing: the same 404 as no namespace.
	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=appns-sweep-ns&verbs=read", member, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("grantee ticket on a deleted namespace: %d, want 404", resp.StatusCode)
	}

	// Purged (the grants go with the teardown), then the same name again,
	// freshly created and never shared.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/appns-sweep-ns/purge", `{"confirm":"appns-sweep-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("purge now: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	create()
	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=appns-sweep-ns&verbs=read", member, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a grant survived the delete and reopened a recreated namespace: %d %s, want 403",
			resp.StatusCode, bodyOf(t, resp))
	}
}

// TestAppNamespaceBearerCannotStampOverAnApplicationsClaim: the bearer
// half of the create race. With
// the application's claim atomic, the remaining hole was the OPERATOR
// plane's own stamp — a blind UPDATE that would write its tenant and
// owner over a pin an application had just claimed, leaving a namespace
// whose creator says one thing and whose owner says another. The bearer
// path claims too, so the second create is refused and changes nothing.
func TestAppNamespaceBearerCannotStampOverAnApplicationsClaim(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, seatID := seatApplication(t, ts, "appns-race", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "appns-race", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appns-race-t","display_name":"R","admin":{"username":"appns-race-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=appns-race-t", tok,
		`{"username":"appns-race-member","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat member: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	member := keypairToken(t, ts, "", "appns-race-t", "appns-race-member", nil)

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/namespaces?tenant=appns-race-t", tok,
		`{"namespace":"appns-race-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application create: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// The member names the SAME namespace on the operator plane. It
	// already exists, so the reuse guard answers first — and even if it
	// did not, the claim below it would.
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", member,
		`{"namespace":"appns-race-ns","scope":{"mine":"now"}}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("bearer create over an application's namespace = %d %s, want 403", resp.StatusCode, bodyOf(t, resp))
	}

	rec := ids.owners["appns-race-ns"]
	if rec[1] != "" {
		t.Fatalf("owner_membership_id = %q, want it still empty — a bearer stamped over the application's claim", rec[1])
	}

	if ids.createdBy["appns-race-ns"] != seatID {
		t.Fatalf("createdBy = %q, want %s (unchanged)", ids.createdBy["appns-race-ns"], seatID)
	}

	// And the application still manages it.
	if resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/namespaces/appns-race-ns?tenant=appns-race-t", tok,
		`{"display_name":"still mine"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application PATCH after the race: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestAppNamespaceLosingCreateLeavesTheScopeAlone: "nothing touched" has to include the scope. The
// operator-plane create wrote the scope BEFORE claiming ownership, so a
// create that then LOST the claim had already replaced the winner's
// scope: the pin stayed in the winner's tenant while its scope named the
// loser's, which took the namespace out of its own tenant's ?scope=
// discovery (grant-holders included) until its creator patched it back.
//
// The race is driven through the fake's claimLoses seam, because the
// reuse guard answers first for a name that already exists — the window
// this covers is the one where the name was free at the guard and taken
// by the time the claim ran.
func TestAppNamespaceLosingCreateLeavesTheScopeAlone(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"appns-scoperace-t","display_name":"S","admin":{"username":"appns-scoperace-admin","password":"a"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	admin, _ := exchange(t, ts, `{"username":"appns-scoperace-admin","password":"a","tenant":"appns-scoperace-t"}`, http.StatusOK)
	ids.claimLoses["appns-scoperace-ns"] = true

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		`{"namespace":"appns-scoperace-ns","scope":{"kind":"stolen"}}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("losing create = %d %s, want 403", resp.StatusCode, bodyOf(t, resp))
	}

	// The scope must be untouched. Through the operator's own record
	// route: either no scope was ever written (404 from the fake's scope
	// store) or, on a rig where the pin exists for another reason, it
	// certainly does not carry the loser's keys.
	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/appns-scoperace-ns", "")
	if resp.StatusCode == http.StatusOK {
		var meta postgres.NamespaceMeta
		decode(t, resp, &meta)
		if meta.Scope["kind"] == "stolen" {
			t.Fatalf("a losing create wrote its scope %v — the claim must come first", meta.Scope)
		}
	}
}

// TestScopeFindChecksThePinsTenant: the ?scope= search matched on containment alone, so a pin
// living in tenant A whose scope merely SAID tenant B was listed to B's
// admin, while the record route, PATCH and DELETE all answered 404 about
// it. A search that shows what every other route denies exists is the
// same disclosure by a different door. The pin's own tenant_id decides
// here too, for admins as much as for anyone else.
func TestScopeFindChecksThePinsTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	for _, tenant := range []struct{ slug, admin, password string }{
		{"scopewall-a", "scopewall-a-admin", "a"},
		{"scopewall-b", "scopewall-b-admin", "b"},
	} {
		if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
			`{"slug":"`+tenant.slug+`","display_name":"T","admin":{"username":"`+tenant.admin+`","password":"`+tenant.password+`"}}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("tenant %s: %d %s", tenant.slug, resp.StatusCode, bodyOf(t, resp))
		}
	}

	// Only the operator can write a scope naming a tenant that is not the
	// pin's — the application routes refuse it outright now — so the
	// operator plants exactly the row the probe needs.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=scopewall-a",
		`{"namespace":"scopewall-ns","scope":{"tenant":"scopewall-b","kind":"planted"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("plant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	adminB, _ := exchange(t, ts, `{"username":"scopewall-b-admin","password":"b","tenant":"scopewall-b"}`, http.StatusOK)

	resp := call(t, ts, http.MethodGet, `/api/v1/cluster/namespaces?scope={"kind":"planted"}`, adminB, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scope find: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out struct {
		Namespaces []postgres.NamespaceMeta `json:"namespaces"`
	}
	decode(t, resp, &out)
	for _, meta := range out.Namespaces {
		if meta.Namespace == "scopewall-ns" {
			t.Fatalf("?scope= listed a pin from another tenant because its scope named this one: %+v", meta)
		}
	}

	// And the wall narrows nothing it should not: a namespace genuinely in
	// tenant A, scoped to A, is still found by A's own admin.
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=scopewall-a",
		`{"namespace":"scopewall-honest-ns","scope":{"tenant":"scopewall-a","kind":"planted"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("honest namespace: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	adminA, _ := exchange(t, ts, `{"username":"scopewall-a-admin","password":"a","tenant":"scopewall-a"}`, http.StatusOK)
	resp = call(t, ts, http.MethodGet, `/api/v1/cluster/namespaces?scope={"kind":"planted"}`, adminA, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("owner tenant scope find: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	decode(t, resp, &out)
	found := false
	for _, meta := range out.Namespaces {
		if meta.Namespace == "scopewall-honest-ns" {
			found = true
		}
	}

	if !found {
		t.Fatalf("a tenant's own, honestly scoped namespace vanished from ?scope=: %+v", out.Namespaces)
	}
}

// TestDisplayNameClashLeavesAUsableNamespace: moving the scope write after the claim put a unique-display-
// name collision BETWEEN the claim and the scope, so a 409 left a pin
// that was owned but unscoped — and since the record route and the
// lifecycle routes check that the scope carries the caller's own tenant,
// neither the owner nor the tenant's admin could then see or delete it.
// A retried POST answered "already exists" without repairing anything,
// so only the operator could clear it. The label is written LAST now: a
// collision leaves a namespace that is claimed, scoped and usable, and
// only unnamed.
func TestDisplayNameClashLeavesAUsableNamespace(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"clash-t","display_name":"C","admin":{"username":"clash-admin","password":"c"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	admin, _ := exchange(t, ts, `{"username":"clash-admin","password":"c","tenant":"clash-t"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		`{"namespace":"clash-first","display_name":"Team room","scope":{"tenant":"clash-t"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("first create: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// The same display name again, on a different namespace: the label
	// collides, and the create says so.
	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		`{"namespace":"clash-second","display_name":"Team room","scope":{"tenant":"clash-t"}}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("colliding display name = %d %s, want 409", resp.StatusCode, bodyOf(t, resp))
	}

	// What it left behind must still be the owner's to see and to remove.
	if resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/clash-second", admin, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner's record read after the clash = %d %s, want 200 — the namespace exists and is theirs",
			resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/clash-second", admin,
		`{"scope":{"repaired":"yes"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner's PATCH after the clash = %d %s, want 200", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/clash-second", admin, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner's DELETE after the clash = %d %s, want 200", resp.StatusCode, bodyOf(t, resp))
	}
}
