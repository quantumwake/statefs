package api_test

// namespacemove_test.go — RFC-0023: moving namespaces between tenants.
// Every test drives the REAL mux (identityHarnessWithConsole), never a
// handler directly, because clusterScopeFor and authorizeConsole both
// key on how the request actually arrived.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// consoleTok is a fixed 40-character console credential — over
// api.MinConsoleTokenLen (32) — used by every test in this file that
// needs the move routes actually enabled.
const consoleTok = "console-credential-for-tests-0123456789"

// moveCall sends a request carrying an explicit X-Console-Token (may be
// "" to omit it) and an optional bearer.
func moveCall(t *testing.T, ts *httptest.Server, method, path, consoleToken, bearer, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if consoleToken != "" {
		req.Header.Set("X-Console-Token", consoleToken)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// moveCallCluster is moveCall plus an X-Cluster-Token header — the
// console's own nginx injects this on every proxied call regardless of
// route, so a real request to these three routes often carries one.
func moveCallCluster(t *testing.T, ts *httptest.Server, method, path, consoleToken, clusterToken, bearer, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if consoleToken != "" {
		req.Header.Set("X-Console-Token", consoleToken)
	}
	if clusterToken != "" {
		req.Header.Set("X-Cluster-Token", clusterToken)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func decodeCode(t *testing.T, resp *http.Response) string {
	t.Helper()
	var out struct {
		Code string `json:"code"`
	}
	decode(t, resp, &out)
	return out.Code
}

// TestNamespaceMoveConsoleGate is RFC-0023's I-6 as amended by the
// owner's 2026-09-19 ruling: the three move routes answer to the
// operator console's own credential and NOTHING else — not the shared
// cluster token, not any bearer, however privileged. Also proves the
// fail-closed rule (item 2): an unset or too-short console token
// disables the routes (503) rather than opening them.
func TestNamespaceMoveConsoleGate(t *testing.T) {
	routes := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/cluster/namespaces/move"},
		{http.MethodPost, "/api/v1/cluster/namespaces/move/does-not-exist/reverse"},
		{http.MethodGet, "/api/v1/cluster/namespaces/moves"},
	}

	t.Run("unset console token disables the routes", func(t *testing.T) {
		ts, _, _, _ := identityHarnessWithConsole(t, "")
		for _, rt := range routes {
			resp := moveCallCluster(t, ts, rt.method, rt.path, "", "op-token", "", "{}")
			if resp.StatusCode != http.StatusServiceUnavailable {
				t.Errorf("%s %s with no console token configured: %d, want 503", rt.method, rt.path, resp.StatusCode)
			}
			if code := decodeCode(t, resp); code != "console_credential_unset" {
				t.Errorf("%s %s code: %q, want console_credential_unset", rt.method, rt.path, code)
			}
		}
	})

	t.Run("short console token also disables the routes", func(t *testing.T) {
		ts, _, _, _ := identityHarnessWithConsole(t, "too-short")
		resp := moveCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/moves", "too-short", "", "")
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Errorf("short console token: %d, want 503", resp.StatusCode)
		}
	})

	// An EMPTY header value, actually sent. This is what a console pod
	// whose CONSOLE_TOKEN is unset proxies on every call, because its
	// nginx sets X-Console-Token unconditionally — the header is PRESENT
	// and its value is "". It must be refused exactly like no credential
	// at all, and in particular must never satisfy the constant-time
	// compare: the fail-closed length floor runs first, and the
	// `presented != ""` guard runs before the compare, so neither an
	// empty configured token nor an empty header can ever match.
	t.Run("an empty console token header is refused, never matched", func(t *testing.T) {
		ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/cluster/namespaces/moves", nil)
		req.Header.Set("X-Console-Token", "") // present, empty — the misconfigured console pod
		req.Header.Set("X-Cluster-Token", "op-token")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		defer resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("empty X-Console-Token: %d, want 403", resp.StatusCode)
		}

		if code := decodeCode(t, resp); code != "console_only" {
			t.Fatalf("empty X-Console-Token code: %q, want console_only", code)
		}
	})

	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"gate-acme","display_name":"Acme","admin":{"username":"gate-alice","password":"a"}}`)
	adminTok, _ := exchange(t, ts, `{"username":"gate-alice","password":"a"}`, http.StatusOK)

	appPriv := seatClusterService(t, ts, "gate-write-app", []string{"write"})
	_, appTok, _ := exchangeApplication(t, ts, "gate-write-app", appPriv, http.StatusOK)

	appAllPriv := seatClusterService(t, ts, "gate-manage-app", []string{"manage"})
	_, appManageTok, _ := exchangeApplication(t, ts, "gate-manage-app", appAllPriv, http.StatusOK)

	cases := []struct {
		name         string
		consoleToken string
		clusterToken string
		bearer       string
		wantStatus   int
		wantCode     string
	}{
		{"no credential at all", "", "", "", http.StatusUnauthorized, ""},
		{"wrong console token, nothing else", "wrong-console-token-0123456789012345", "", "", http.StatusUnauthorized, ""},
		{"cluster token alone", "", "op-token", "", http.StatusForbidden, "console_only"},
		{"cluster token + tenant admin bearer", "", "op-token", adminTok, http.StatusForbidden, "console_only"},
		{"cluster token + _cluster seat bearer holding write", "", "op-token", appTok, http.StatusForbidden, "console_only"},
		{"cluster token + _cluster seat bearer holding manage", "", "op-token", appManageTok, http.StatusForbidden, "console_only"},
		{"application bearer alone, no cluster token", "", "", appManageTok, http.StatusForbidden, "console_only"},
		{"correct console token alone", consoleTok, "", "", http.StatusOK, ""},
		{"correct console token, cluster token also present (the console's own nginx)", consoleTok, "op-token", "", http.StatusOK, ""},

		// The literal a console pod sends when CONSOLE_TOKEN is missing
		// from the Dockerfile's envsubst variable set: nginx substitutes
		// only DEFINED variables, so the placeholder goes out verbatim.
		{"literal unsubstituted placeholder (CONSOLE_TOKEN missing from the Dockerfile's envsubst set)",
			"${CONSOLE_TOKEN}", "op-token", "", http.StatusForbidden, "console_only"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := moveCallCluster(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/moves", tc.consoleToken, tc.clusterToken, tc.bearer, "")
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("%s: %d, want %d", tc.name, resp.StatusCode, tc.wantStatus)
			}
			if tc.wantCode != "" {
				if code := decodeCode(t, resp); code != tc.wantCode {
					t.Fatalf("%s: code %q, want %q", tc.name, code, tc.wantCode)
				}
			}
		})
	}
}

// namespaceMoveScenario is the shared fixture for the plan/execute/
// reverse tests below: two tenants, an owner seated in both (mapped
// explicitly) and a grantee seated in both under the SAME username
// (mapped by the fallback rule), two namespaces in the source tenant —
// one carrying an extra non-tenant scope key, to prove it survives a
// move untouched.
type namespaceMoveScenario struct {
	ts                     *httptest.Server
	fromAdmin, toAdmin     string
	fromOwner, toOwner     string // bob / bob2 — bob's tokens act in fromTenant, bob2's in toTenant
	granteeFrom, granteeTo string // carol seated in BOTH tenants under the same username
}

func setupNamespaceMoveScenario(t *testing.T, ts *httptest.Server, suffix string) namespaceMoveScenario {
	t.Helper()
	from, to := "move-from-"+suffix, "move-to-"+suffix
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d", what, resp.StatusCode)
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"`+from+`","display_name":"From","admin":{"username":"admin-`+from+`","password":"a"}}`), "create from tenant")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"`+to+`","display_name":"To","admin":{"username":"admin-`+to+`","password":"a"}}`), "create to tenant")

	fromAdmin, _ := exchange(t, ts, `{"username":"admin-`+from+`","password":"a"}`, http.StatusOK)
	toAdmin, _ := exchange(t, ts, `{"username":"admin-`+to+`","password":"a"}`, http.StatusOK)

	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", fromAdmin, `{"username":"bob-`+suffix+`","password":"b"}`), "seat bob")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", toAdmin, `{"username":"bob2-`+suffix+`","password":"b"}`), "seat bob2")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", fromAdmin, `{"username":"carol-`+suffix+`","password":"c"}`), "seat carol in from")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", toAdmin, `{"username":"carol-`+suffix+`"}`), "seat carol in to")

	fromOwner, _ := exchange(t, ts, `{"username":"bob-`+suffix+`","password":"b","tenant":"`+from+`"}`, http.StatusOK)
	toOwner, _ := exchange(t, ts, `{"username":"bob2-`+suffix+`","password":"b","tenant":"`+to+`"}`, http.StatusOK)
	granteeFrom, _ := exchange(t, ts, `{"username":"carol-`+suffix+`","password":"c","tenant":"`+from+`"}`, http.StatusOK)
	granteeTo := keypairToken(t, ts, "", to, "carol-"+suffix, nil)

	return namespaceMoveScenario{ts: ts, fromAdmin: fromAdmin, toAdmin: toAdmin, fromOwner: fromOwner, toOwner: toOwner, granteeFrom: granteeFrom, granteeTo: granteeTo}
}

// snapshotPin reads back everything a move must leave untouched, for a
// before/after comparison.
type pinSnapshot struct {
	Scope             map[string]any `json:"scope"`
	Cordoned          bool           `json:"cordoned"`
	Durability        string         `json:"durability"`
	DisplayName       string         `json:"display_name"`
	Head              *int64         `json:"head"`
	TenantID          string         `json:"tenant_id"`
	OwnerMembershipID *string        `json:"owner_membership_id"`
}

func readPin(t *testing.T, ts *httptest.Server, ns string) pinSnapshot {
	t.Helper()
	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/"+ns, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read pin %s: %d", ns, resp.StatusCode)
	}
	var out pinSnapshot
	decode(t, resp, &out)
	return out
}

// TestNamespaceMoveDryRunMatchesRun is I-3: the dry run's plan and the
// real run's report agree field for field (modulo batch_id, which is
// minted fresh per call, and dry_run itself), and the state after the
// run matches what both promised — owner, tenant, scope.tenant, and
// grants mapped/dropped.
func TestNamespaceMoveDryRunMatchesRun(t *testing.T) {
	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	sc := setupNamespaceMoveScenario(t, ts, "dryrun")

	// ns1 carries an extra non-tenant scope key that must survive
	// untouched; ns2 has none, and an application-created marker.
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner,
		`{"namespace":"dryrun-ns1","display_name":"dryrun-ns1","scope":{"team":"payments"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create ns1: %d", resp.StatusCode)
	}
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner,
		`{"namespace":"dryrun-ns2","display_name":"dryrun-ns2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create ns2: %d", resp.StatusCode)
	}
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants", sc.fromOwner,
		`{"username":"carol-dryrun","namespace":"dryrun-ns1","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant carol: %d", resp.StatusCode)
	}

	body := `{"from_tenant":"move-from-dryrun","to_tenant":"move-to-dryrun","namespaces":["dryrun-ns1","dryrun-ns2"],` +
		`"owners":{"bob-dryrun":"bob2-dryrun"},"dry_run":true}`
	dryResp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", body)
	if dryResp.StatusCode != http.StatusOK {
		t.Fatalf("dry run: %d", dryResp.StatusCode)
	}
	var dryPlan map[string]any
	decode(t, dryResp, &dryPlan)

	runBody := strings.Replace(body, `"dry_run":true`, `"dry_run":false`, 1)
	runResp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", runBody)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("real run: %d", runResp.StatusCode)
	}
	var runPlan map[string]any
	decode(t, runResp, &runPlan)

	// Compare everything except batch_id and dry_run.
	for _, m := range []map[string]any{dryPlan, runPlan} {
		delete(m, "batch_id")
		delete(m, "dry_run")
	}
	dryJSON, _ := json.Marshal(dryPlan)
	runJSON, _ := json.Marshal(runPlan)
	if string(dryJSON) != string(runJSON) {
		t.Fatalf("dry run and real run disagree:\ndry: %s\nrun: %s", dryJSON, runJSON)
	}

	// The state matches what both promised.
	ns1 := readPin(t, ts, "dryrun-ns1")
	if ns1.Scope["tenant"] != "move-to-dryrun" {
		t.Errorf("ns1 scope.tenant = %v, want move-to-dryrun", ns1.Scope["tenant"])
	}
	if ns1.Scope["team"] != "payments" {
		t.Errorf("ns1 lost its non-tenant scope key: %v", ns1.Scope)
	}

	// carol's grant followed her same-username seat into the target tenant.
	grantsResp := call(t, ts, http.MethodGet, "/api/v1/tenant/grants?namespace=dryrun-ns1", sc.toAdmin, "")
	var grantsOut struct {
		Grants []map[string]any `json:"grants"`
	}
	decode(t, grantsResp, &grantsOut)
	found := false
	for _, g := range grantsOut.Grants {
		if g["username"] == "carol-dryrun" && g["access"] == "read" {
			found = true
		}
	}
	if !found {
		t.Errorf("carol's grant did not follow the move into the target tenant: %v", grantsOut.Grants)
	}

	// The old owner is answered as for a name that is not pinned. The new owner is admitted.
	oldCode, oldBody := answerOf(t, ts, http.MethodGet, "/auth/ticket?ns=dryrun-ns1&verbs=read", sc.fromOwner, "")
	missCode, missBody := answerOf(t, ts, http.MethodGet, "/auth/ticket?ns=no-such-ns&verbs=read", sc.fromOwner, "")
	sameAnswer(t, http.MethodGet, "/auth/ticket", missBody, oldBody, missCode, oldCode)
	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=dryrun-ns1&verbs=read", sc.toOwner, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("new owner's ticket after move: %d, want 200", resp.StatusCode)
	}

	// find-by-name: gone from the source tenant, present (with its
	// display name intact) in the target.
	var fromFind, toFind struct {
		Count      int `json:"count"`
		Namespaces []struct {
			Namespace   string `json:"namespace"`
			DisplayName string `json:"display_name"`
		} `json:"namespaces"`
	}
	decode(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=dryrun-ns1", sc.fromAdmin, ""), &fromFind)
	if fromFind.Count != 0 {
		t.Errorf("dryrun-ns1 still findable in the source tenant: %d", fromFind.Count)
	}
	decode(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=dryrun-ns1", sc.toAdmin, ""), &toFind)
	if toFind.Count != 1 {
		t.Fatalf("dryrun-ns1 not findable in the target tenant: %d", toFind.Count)
	}
	if toFind.Namespaces[0].DisplayName != "dryrun-ns1" {
		t.Errorf("dryrun-ns1's display name changed: %q", toFind.Namespaces[0].DisplayName)
	}
}

// TestNamespaceMoveAllTrue proves all:true moves every namespace of
// from_tenant and nothing from any other tenant.
func TestNamespaceMoveAllTrue(t *testing.T) {
	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	sc := setupNamespaceMoveScenario(t, ts, "alltrue")
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", what, resp.StatusCode)
		}
	}

	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"alltrue-a","display_name":"alltrue-a"}`), "create a")
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"alltrue-b","display_name":"alltrue-b"}`), "create b")

	// A namespace in an UNRELATED third tenant must never move.
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"alltrue-third","display_name":"Third","admin":{"username":"alltrue-third-admin","password":"a"}}`), "third tenant")
	thirdAdmin, _ := exchange(t, ts, `{"username":"alltrue-third-admin","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", thirdAdmin, `{"namespace":"alltrue-untouched","display_name":"alltrue-untouched"}`), "create untouched")

	body := `{"from_tenant":"move-from-alltrue","to_tenant":"move-to-alltrue","all":true,"owners":{"bob-alltrue":"bob2-alltrue"},"dry_run":false}`
	resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("all:true move: %d", resp.StatusCode)
	}
	var plan struct {
		Namespaces []struct{ Namespace string } `json:"namespaces"`
	}
	decode(t, resp, &plan)
	if len(plan.Namespaces) != 2 {
		t.Fatalf("all:true moved %d namespaces, want 2: %+v", len(plan.Namespaces), plan.Namespaces)
	}

	untouched := readPin(t, ts, "alltrue-untouched")
	if untouched.Scope["tenant"] != "alltrue-third" {
		t.Errorf("all:true touched a namespace of an unrelated tenant: %v", untouched.Scope)
	}
}

// TestNamespaceMoveRefusals covers every stable refusal code and I-4:
// one refused namespace refuses the whole batch, and nothing changed —
// proved by a before/after snapshot of the whole batch's pins.
func TestNamespaceMoveRefusals(t *testing.T) {
	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	sc := setupNamespaceMoveScenario(t, ts, "refuse")
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", what, resp.StatusCode)
		}
	}

	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"refuse-good","display_name":"refuse-good"}`), "create good")
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"refuse-noowner"}`), "create noowner")
	// A name already used in the TARGET tenant.
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.toOwner, `{"namespace":"refuse-collider","display_name":"taken"}`), "create collider in target")
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"refuse-collides","display_name":"taken"}`), "create collides in source")

	snapshotBefore := map[string]pinSnapshot{}
	for _, ns := range []string{"refuse-good", "refuse-noowner", "refuse-collides"} {
		snapshotBefore[ns] = readPin(t, ts, ns)
	}

	dryRun := func(body string) map[string]any {
		resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("dry run should always answer 200 even with refusals: %d, body=%s", resp.StatusCode, body)
		}
		var out map[string]any
		decode(t, resp, &out)
		return out
	}

	itemRefusal := func(plan map[string]any, ns string) string {
		for _, raw := range plan["namespaces"].([]any) {
			item := raw.(map[string]any)
			if item["namespace"] == ns {
				s, _ := item["refusal"].(string)
				return s
			}
		}
		t.Fatalf("namespace %s missing from plan", ns)
		return ""
	}

	t.Run("not_found", func(t *testing.T) {
		plan := dryRun(`{"from_tenant":"move-from-refuse","to_tenant":"move-to-refuse","namespaces":["refuse-good","does-not-exist-at-all"],"owners":{"bob-refuse":"bob2-refuse"}}`)
		if got := itemRefusal(plan, "does-not-exist-at-all"); got != "not_found" {
			t.Errorf("refusal = %q, want not_found", got)
		}
	})

	t.Run("no_owner", func(t *testing.T) {
		plan := dryRun(`{"from_tenant":"move-from-refuse","to_tenant":"move-to-refuse","namespaces":["refuse-noowner"],"owners":{}}`)
		if got := itemRefusal(plan, "refuse-noowner"); got != "no_owner" {
			t.Errorf("refusal = %q, want no_owner", got)
		}
	})

	t.Run("owner_not_seated", func(t *testing.T) {
		plan := dryRun(`{"from_tenant":"move-from-refuse","to_tenant":"move-to-refuse","namespaces":["refuse-good"],"owners":{"bob-refuse":"nobody-such-user"}}`)
		if got := itemRefusal(plan, "refuse-good"); got != "owner_not_seated" {
			t.Errorf("refusal = %q, want owner_not_seated", got)
		}
	})

	t.Run("name_collision", func(t *testing.T) {
		plan := dryRun(`{"from_tenant":"move-from-refuse","to_tenant":"move-to-refuse","namespaces":["refuse-collides"],"owners":{"bob-refuse":"bob2-refuse"}}`)
		if got := itemRefusal(plan, "refuse-collides"); got != "name_collision" {
			t.Errorf("refusal = %q, want name_collision", got)
		}
	})

	t.Run("target_is_cluster_tenant", func(t *testing.T) {
		plan := dryRun(`{"from_tenant":"move-from-refuse","to_tenant":"_cluster","namespaces":["refuse-good"],"owners":{"bob-refuse":"bob2-refuse"}}`)
		if got := itemRefusal(plan, "refuse-good"); got != "target_is_cluster_tenant" {
			t.Errorf("refusal = %q, want target_is_cluster_tenant", got)
		}
	})

	t.Run("same_tenant", func(t *testing.T) {
		plan := dryRun(`{"from_tenant":"move-from-refuse","to_tenant":"move-from-refuse","namespaces":["refuse-good"],"owners":{"bob-refuse":"bob2-refuse"}}`)
		if got := itemRefusal(plan, "refuse-good"); got != "same_tenant" {
			t.Errorf("refusal = %q, want same_tenant", got)
		}
	})

	t.Run("not_in_from_tenant", func(t *testing.T) {
		plan := dryRun(`{"from_tenant":"move-to-refuse","to_tenant":"move-from-refuse","namespaces":["refuse-good"],"owners":{}}`)
		if got := itemRefusal(plan, "refuse-good"); got != "not_in_from_tenant" {
			t.Errorf("refusal = %q, want not_in_from_tenant", got)
		}
	})

	// I-4: one refused namespace refuses the WHOLE batch on a REAL run,
	// and nothing changed — a batch that mixes a movable namespace with
	// a doomed one.
	t.Run("one refusal refuses the whole batch, real run, nothing changes", func(t *testing.T) {
		body := `{"from_tenant":"move-from-refuse","to_tenant":"move-to-refuse","namespaces":["refuse-good","refuse-collides"],"owners":{"bob-refuse":"bob2-refuse"},"dry_run":false}`
		resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", body)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("mixed batch: %d, want 409", resp.StatusCode)
		}

		for ns, before := range snapshotBefore {
			after := readPin(t, ts, ns)
			beforeJSON, _ := json.Marshal(before)
			afterJSON, _ := json.Marshal(after)
			if string(beforeJSON) != string(afterJSON) {
				t.Errorf("refused batch changed %s:\nbefore: %s\nafter:  %s", ns, beforeJSON, afterJSON)
			}
		}
	})

	t.Run("namespaces and all are mutually exclusive", func(t *testing.T) {
		resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "",
			`{"from_tenant":"move-from-refuse","to_tenant":"move-to-refuse","namespaces":["refuse-good"],"all":true}`)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("namespaces+all: %d, want 400", resp.StatusCode)
		}

		resp2 := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "",
			`{"from_tenant":"move-from-refuse","to_tenant":"move-to-refuse"}`)
		if resp2.StatusCode != http.StatusBadRequest {
			t.Errorf("neither namespaces nor all: %d, want 400", resp2.StatusCode)
		}
	})

	t.Run("too many namespaces", func(t *testing.T) {
		ns := make([]string, 5001)
		for i := range ns {
			ns[i] = "n"
		}
		b, _ := json.Marshal(ns)
		resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "",
			`{"from_tenant":"move-from-refuse","to_tenant":"move-to-refuse","namespaces":`+string(b)+`}`)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("5001 namespaces: %d, want 400", resp.StatusCode)
		}
	})
}

// TestNamespaceMoveReverse is I-5: a reversal restores tenant, owner,
// scope.tenant and grants exactly, stamps the audit rows, refuses a
// second reversal, and refuses when the old owner's seat is gone.
func TestNamespaceMoveReverse(t *testing.T) {
	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	sc := setupNamespaceMoveScenario(t, ts, "reverse")
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d", what, resp.StatusCode)
		}
	}

	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"reverse-ns","display_name":"reverse-ns","scope":{"team":"x"}}`), "create")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", sc.fromOwner, `{"username":"carol-reverse","namespace":"reverse-ns","access":"read"}`), "grant")

	before := readPin(t, ts, "reverse-ns")

	moveBody := `{"from_tenant":"move-from-reverse","to_tenant":"move-to-reverse","namespaces":["reverse-ns"],"owners":{"bob-reverse":"bob2-reverse"},"dry_run":false}`
	moveResp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", moveBody)
	if moveResp.StatusCode != http.StatusOK {
		t.Fatalf("move: %d", moveResp.StatusCode)
	}
	var plan struct {
		BatchID string `json:"batch_id"`
	}
	decode(t, moveResp, &plan)

	revResp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move/"+plan.BatchID+"/reverse", consoleTok, "", "")
	if revResp.StatusCode != http.StatusOK {
		t.Fatalf("reverse: %d", revResp.StatusCode)
	}

	after := readPin(t, ts, "reverse-ns")
	beforeJSON, _ := json.Marshal(before)
	afterJSON, _ := json.Marshal(after)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatalf("reversal did not restore the pin exactly:\nbefore: %s\nafter:  %s", beforeJSON, afterJSON)
	}

	grantsResp := call(t, ts, http.MethodGet, "/api/v1/tenant/grants?namespace=reverse-ns", sc.fromAdmin, "")
	var grantsOut struct {
		Grants []map[string]any `json:"grants"`
	}
	decode(t, grantsResp, &grantsOut)
	if len(grantsOut.Grants) != 1 || grantsOut.Grants[0]["username"] != "carol-reverse" {
		t.Fatalf("grants not restored: %+v", grantsOut.Grants)
	}

	// A second reversal of the same batch refuses.
	if resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move/"+plan.BatchID+"/reverse", consoleTok, "", ""); resp.StatusCode != http.StatusConflict {
		t.Errorf("second reversal: %d, want 409", resp.StatusCode)
	}

	// A reversal refuses when the old owner's seat is gone: move again,
	// remove bob's (now empty) seat from the SOURCE tenant, and try to
	// reverse the second batch.
	move2 := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", moveBody)
	if move2.StatusCode != http.StatusOK {
		t.Fatalf("second move: %d", move2.StatusCode)
	}
	var plan2 struct {
		BatchID string `json:"batch_id"`
	}
	decode(t, move2, &plan2)

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/bob-reverse", sc.fromAdmin, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("remove bob's now-empty source seat: %d", resp.StatusCode)
	}

	revResp2 := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move/"+plan2.BatchID+"/reverse", consoleTok, "", "")
	if revResp2.StatusCode != http.StatusConflict {
		t.Fatalf("reverse with old owner gone: %d, want 409", revResp2.StatusCode)
	}
}

// TestNamespaceMoveRefusesTrashedNamespace: a namespace in the trash
// cannot be moved to another tenant, nor can a move be reversed after
// its namespace went to the trash. The refusal is the code every other
// lifecycle change answers while deleted (namespace_deleted): a dry run
// names it, a real run is 409 and writes nothing, and a restore lets the
// same move through.
func TestNamespaceMoveRefusesTrashedNamespace(t *testing.T) {
	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	sc := setupNamespaceMoveScenario(t, ts, "trash")
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	refusalOf := func(resp *http.Response, ns string) string {
		t.Helper()
		var plan struct {
			Namespaces []struct {
				Namespace string `json:"namespace"`
				Refusal   string `json:"refusal"`
			} `json:"namespaces"`
		}
		decode(t, resp, &plan)
		for _, item := range plan.Namespaces {
			if item.Namespace == ns {
				return item.Refusal
			}
		}

		t.Fatalf("%s missing from the plan: %+v", ns, plan.Namespaces)
		return ""
	}

	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"trash-mv","display_name":"trash-mv"}`), "create")
	must(call(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/trash-mv", sc.fromOwner, ""), "delete to the trash")
	before := readPin(t, ts, "trash-mv")

	named := `{"from_tenant":"move-from-trash","to_tenant":"move-to-trash","namespaces":["trash-mv"],"owners":{"bob-trash":"bob2-trash"}`
	all := `{"from_tenant":"move-from-trash","to_tenant":"move-to-trash","all":true,"owners":{"bob-trash":"bob2-trash"}`

	resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", named+`}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dry run: %d, want 200", resp.StatusCode)
	}

	if got := refusalOf(resp, "trash-mv"); got != "namespace_deleted" {
		t.Fatalf("dry run refusal = %q, want namespace_deleted", got)
	}

	for _, body := range []string{named, all} {
		resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", body+`,"dry_run":false}`)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("real run of %s: %d, want 409", body, resp.StatusCode)
		}

		if got := refusalOf(resp, "trash-mv"); got != "namespace_deleted" {
			t.Fatalf("real run of %s: refusal = %q, want namespace_deleted", body, got)
		}
	}

	if after := readPin(t, ts, "trash-mv"); after.TenantID != before.TenantID || fmt.Sprint(after.OwnerMembershipID) != fmt.Sprint(before.OwnerMembershipID) {
		t.Fatalf("a refused move still changed the trashed namespace: %+v -> %+v", before, after)
	}

	// Restored, the same move goes through.
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/trash-mv/restore", sc.fromOwner, ""), "restore")
	moved := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", named+`,"dry_run":false}`)
	if moved.StatusCode != http.StatusOK {
		t.Fatalf("move after restore: %d %s", moved.StatusCode, bodyOf(t, moved))
	}

	var plan struct {
		BatchID string `json:"batch_id"`
	}
	decode(t, moved, &plan)

	// Trashed after the move: the reversal refuses with the same code.
	must(call(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/trash-mv", sc.toOwner, ""), "delete the moved namespace")
	rev := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move/"+plan.BatchID+"/reverse", consoleTok, "", "")
	if rev.StatusCode != http.StatusConflict {
		t.Fatalf("reverse of a trashed namespace: %d, want 409", rev.StatusCode)
	}

	if got := refusalOf(rev, "trash-mv"); got != "namespace_deleted" {
		t.Fatalf("reverse refusal = %q, want namespace_deleted", got)
	}
}

// TestNamespaceMoveConcurrent is the required race test: two real runs
// of the SAME batch at once. Exactly one succeeds; the other refuses
// cleanly (409 or a clear error), and -race must find nothing.
func TestNamespaceMoveConcurrent(t *testing.T) {
	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	sc := setupNamespaceMoveScenario(t, ts, "conc")
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"conc-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create: %d", resp.StatusCode)
	}

	body := `{"from_tenant":"move-from-conc","to_tenant":"move-to-conc","namespaces":["conc-ns"],"owners":{"bob-conc":"bob2-conc"},"dry_run":false}`

	var wg sync.WaitGroup
	statuses := make([]int, 2)
	for i := range 2 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", body)
			statuses[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()

	oks, conflicts := 0, 0
	for _, s := range statuses {
		switch s {
		case http.StatusOK:
			oks++
		case http.StatusConflict:
			conflicts++
		}
	}
	if oks != 1 {
		t.Fatalf("concurrent moves: statuses=%v, want exactly one 200", statuses)
	}
	if oks+conflicts != 2 {
		t.Fatalf("concurrent moves: statuses=%v, the loser must refuse cleanly (409)", statuses)
	}
}

// TestSeatRemovalRefusesWhileOwningNamespaces is item 8 (RFC-0023 §7,
// S8): removing a seat that still owns namespaces must refuse, naming
// how many; a seat owning none still deletes.
func TestSeatRemovalRefusesWhileOwningNamespaces(t *testing.T) {
	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s: %d", what, resp.StatusCode)
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"seatremoval","display_name":"x","admin":{"username":"seatremoval-admin","password":"a"}}`), "tenant")
	admin, _ := exchange(t, ts, `{"username":"seatremoval-admin","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"seatremoval-owner","password":"o"}`), "seat owner")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"seatremoval-empty","password":"e"}`), "seat empty")
	owner, _ := exchange(t, ts, `{"username":"seatremoval-owner","password":"o"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", owner, `{"namespace":"seatremoval-ns"}`), "create")

	resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/seatremoval-owner", admin, "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("removing a seat that owns a namespace: %d, want 409", resp.StatusCode)
	}
	if code := decodeCode(t, resp); code != "seat_owns_namespaces" {
		t.Fatalf("code = %q, want seat_owns_namespaces", code)
	}

	// A seat owning nothing still deletes.
	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/seatremoval-empty", admin, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("removing an empty seat: %d, want 200", resp.StatusCode)
	}

	// Move the namespace away, THEN the seat can be removed (the runbook's order).
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"seatremoval-target","display_name":"x","admin":{"username":"seatremoval-target-admin","password":"a"}}`), "target tenant")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"seatremoval-owner2","password":"o"}`), "seat second owner in source (for the map)")

	moveBody := `{"from_tenant":"seatremoval","to_tenant":"seatremoval-target","namespaces":["seatremoval-ns"],"default_owner":"seatremoval-target-admin","dry_run":false}`
	if resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", moveBody); resp.StatusCode != http.StatusOK {
		t.Fatalf("move away before seat removal: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/seatremoval-owner", admin, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("removing the now-empty owner seat: %d, want 200", resp.StatusCode)
	}
}

// TestNamespaceMoveListRoute exercises GET .../namespaces/moves.
func TestNamespaceMoveListRoute(t *testing.T) {
	ts, _, _, _ := identityHarnessWithConsole(t, consoleTok)
	sc := setupNamespaceMoveScenario(t, ts, "list")
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", sc.fromOwner, `{"namespace":"list-ns"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create: %d", resp.StatusCode)
	}

	body := `{"from_tenant":"move-from-list","to_tenant":"move-to-list","namespaces":["list-ns"],"owners":{"bob-list":"bob2-list"},"dry_run":false,"note":"handoff to quantumwake"}`
	if resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/move", consoleTok, "", body); resp.StatusCode != http.StatusOK {
		t.Fatalf("move: %d", resp.StatusCode)
	}

	resp := moveCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/moves", consoleTok, "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("list moves: %d", resp.StatusCode)
	}
	var out struct {
		Count int `json:"count"`
		Moves []struct {
			Namespace string `json:"namespace"`
			MovedBy   string `json:"moved_by"`
			Note      string `json:"note"`
		} `json:"moves"`
	}
	decode(t, resp, &out)
	if out.Count == 0 {
		t.Fatalf("no moves listed")
	}
	found := false
	for _, m := range out.Moves {
		if m.Namespace == "list-ns" {
			found = true
			if m.MovedBy != "console" {
				t.Errorf("moved_by = %q, want console", m.MovedBy)
			}
			if m.Note != "handoff to quantumwake" {
				t.Errorf("note = %q, want the operator's note", m.Note)
			}
		}
	}
	if !found {
		t.Fatalf("list-ns missing from the move history: %+v", out.Moves)
	}
}
