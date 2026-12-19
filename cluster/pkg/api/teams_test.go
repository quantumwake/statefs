package api_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

func teamCode(t *testing.T, resp *http.Response, code int) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != code {
		t.Fatalf("%s %s: %d, want %d: %s", resp.Request.Method, resp.Request.URL.RequestURI(), resp.StatusCode, code, b)
	}

	return string(b)
}

func wantJSON(t *testing.T, resp *http.Response, code int) map[string]any {
	t.Helper()
	raw := teamCode(t, resp, code)
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("json: %v body %s", err, raw)
	}

	return out
}

func teamNamesOf(t *testing.T, body map[string]any) []string {
	t.Helper()
	raw, ok := body["teams"].([]any)
	if !ok {
		t.Fatalf("teams: %v", body["teams"])
	}

	var names []string
	for _, item := range raw {
		team, _ := item.(map[string]any)
		name, _ := team["name"].(string)
		names = append(names, name)
	}

	return names
}

func oneTeam(t *testing.T, body map[string]any, name string) map[string]any {
	t.Helper()
	raw, _ := body["teams"].([]any)
	for _, item := range raw {
		team, _ := item.(map[string]any)
		if team["name"] == name {
			return team
		}
	}

	t.Fatalf("team %s missing in %v", name, body)
	return nil
}

// TestTeamRoutesPermissions is the team-route oracle. An administrator
// with manage makes a team, adds a seat, and sets a grant. A seat sees
// only its own teams. The seat itself cannot join. An application is
// refused before the handler.
func TestTeamRoutesPermissions(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant: %d", resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"carol","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("carol: %d %s", resp.StatusCode, teamCode(t, resp, resp.StatusCode))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"dave","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("dave: %d", resp.StatusCode)
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"hunter2"}`, http.StatusOK)
	dave, _ := exchange(t, ts, `{"username":"dave","password":"hunter2"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", carol, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("orders: %d %s", resp.StatusCode, teamCode(t, resp, resp.StatusCode))
	}

	listed := wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", dave, ""), http.StatusOK)
	if names := teamNamesOf(t, listed); len(names) != 0 {
		t.Fatalf("dave before a team: %v", names)
	}

	if resp := call(t, ts, http.MethodGet, "/api/v1/tenant/teams", "", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", resp.StatusCode)
	}

	if text := teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":""}`), http.StatusBadRequest); !strings.Contains(text, "empty") {
		t.Fatalf("empty name: %s", text)
	}

	for _, name := range []string{"direct", "Direct", " direct ", "di\u200brect"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"`+name+`"}`); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("name %q: %d", name, resp.StatusCode)
		}
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/teams", dave, `{"name":"nope"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("dave create: %d, want 403", resp.StatusCode)
	}

	if !strings.Contains(teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", dave, `{"name":"nope"}`), http.StatusForbidden), "only an administrator with manage can do this") {
		t.Fatal("dave create text")
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate: %d, want 409", resp.StatusCode)
	}

	if !strings.Contains(teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/alice", alice, ""), http.StatusForbidden), "a seat cannot change its own membership") {
		t.Fatal("self add text")
	}

	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusOK)

	listed = wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", dave, ""), http.StatusOK)
	team := oneTeam(t, listed, "reviewers")
	if team["seat_count"] != float64(1) || team["grant_count"] != float64(0) {
		t.Fatalf("counts %+v", team)
	}

	seats, _ := team["seats"].([]any)
	if len(seats) != 1 || seats[0] != "dave" {
		t.Fatalf("seats %v", seats)
	}

	carolList := wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", carol, ""), http.StatusOK)
	if names := teamNamesOf(t, carolList); len(names) != 0 {
		t.Fatalf("carol is not on a team: %v", names)
	}

	aliceList := wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", alice, ""), http.StatusOK)
	if names := teamNamesOf(t, aliceList); len(names) != 1 || names[0] != "reviewers" {
		t.Fatalf("alice sees every team: %v", names)
	}

	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"read"}`), http.StatusOK)
	listed = wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", dave, ""), http.StatusOK)
	team = oneTeam(t, listed, "reviewers")
	grants, _ := team["grants"].([]any)
	if team["grant_count"] != float64(1) || len(grants) != 1 {
		t.Fatalf("grant list %+v", team)
	}

	grant, _ := grants[0].(map[string]any)
	kinds, _ := grant["kinds"].([]any)
	if grant["namespace"] != "orders" || grant["access"] != "read" || len(kinds) != 0 {
		t.Fatalf("read grant %+v", grant)
	}

	wantJSON(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers/grants?namespace=orders", carol, ""), http.StatusOK)
	if text := teamCode(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers/grants?namespace=orders", alice, ""), http.StatusNotFound); !strings.Contains(text, "team grant not found") {
		t.Fatalf("second delete: %s", text)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers/grants", alice, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("delete grant without a namespace: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/Direct/grants?namespace=orders", alice, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("delete grant named direct: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/Direct/members/dave", alice, ""); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("remove seat named direct: %d", resp.StatusCode)
	}

	ids.teamGrantErr = errors.New("team grant store")
	if text := teamCode(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers/grants?namespace=orders", alice, ""), http.StatusInternalServerError); !strings.Contains(text, "internal error") || strings.Contains(text, "team grant store") {
		t.Fatalf("delete grant store error: %s", text)
	}

	ids.teamGrantErr = nil

	if resp := call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carol, `{"namespace":"orders","access":"write","kinds":[]}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("owner with kinds: %d, want 403", resp.StatusCode)
	}

	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carol, `{"namespace":"orders","access":"write"}`), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice,
		`{"namespace":"orders","access":"write","kinds":["post.decision"]}`), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carol, `{"namespace":"orders","access":"write"}`), http.StatusOK)
	listed = wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", dave, ""), http.StatusOK)
	team = oneTeam(t, listed, "reviewers")
	grants, _ = team["grants"].([]any)
	grant, _ = grants[0].(map[string]any)
	kinds, _ = grant["kinds"].([]any)
	if grant["access"] != "write" || len(kinds) != 1 || kinds[0] != "post.decision" {
		t.Fatalf("owner omitted kinds and cleared them: %+v", grant)
	}

	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice,
		`{"namespace":"orders","access":"write","kinds":[]}`), http.StatusOK)
	listed = wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", dave, ""), http.StatusOK)
	team = oneTeam(t, listed, "reviewers")
	grants, _ = team["grants"].([]any)
	grant, _ = grants[0].(map[string]any)
	kinds, _ = grant["kinds"].([]any)
	if len(kinds) != 0 {
		t.Fatalf("explicit empty kinds: %+v", grant)
	}

	if resp := call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", dave, `{"namespace":"orders","access":"read"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("dave grant: %d, want 403", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPut, "/api/v1/tenant/teams/missing/grants", alice, `{"namespace":"orders","access":"read"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing team grant: %d, want 404", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"none"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("team grant none: %d, want 400", resp.StatusCode)
	}

	wantJSON(t, call(t, ts, http.MethodPatch, "/api/v1/tenant/teams/reviewers", alice, `{"name":"editors"}`), http.StatusOK)
	listed = wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", dave, ""), http.StatusOK)
	if names := teamNamesOf(t, listed); len(names) != 1 || names[0] != "editors" {
		t.Fatalf("renamed: %v", names)
	}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/tenant/teams/editors", alice, `{"name":"direct"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("rename to direct: %d", resp.StatusCode)
	}

	wantJSON(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/editors/members/dave", alice, ""), http.StatusOK)
	listed = wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", dave, ""), http.StatusOK)
	if names := teamNamesOf(t, listed); len(names) != 0 {
		t.Fatalf("dave after remove: %v", names)
	}

	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/editors/members/dave", alice, ""), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/editors", alice, ""), http.StatusOK)
	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/editors", alice, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete: %d, want 404", resp.StatusCode)
	}

	wantJSON(t, opCall(t, ts, http.MethodPost, "/api/v1/tenant/teams?tenant=acme", `{"name":"ops"}`), http.StatusOK)
	ev := teamCode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/events", ""), http.StatusOK)
	if !strings.Contains(ev, `"kind":"team"`) || !strings.Contains(ev, "team ops created by operator") {
		t.Fatalf("team event missing: %s", ev)
	}

	priv, _ := seatApplication(t, ts, "team-app", []string{"tenant.read", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "team-app", priv, http.StatusOK)
	if !strings.Contains(teamCode(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams?tenant=acme", tok, ""), http.StatusForbidden), "an application may not call this route") {
		t.Fatal("application team route text")
	}
}

// TestTeamTenantWall keeps one organization's teams off another
// organization's token.
func TestTeamTenantWall(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"pw"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"pw"}`, http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)

	listed := wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", mallory, ""), http.StatusOK)
	if names := teamNamesOf(t, listed); len(names) != 0 {
		t.Fatalf("other tenant sees %v", names)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers", mallory, ""); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("other tenant delete: %d, want 404", resp.StatusCode)
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", mallory, `{"name":"reviewers"}`), http.StatusOK)
	listed = wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", alice, ""), http.StatusOK)
	if names := teamNamesOf(t, listed); len(names) != 1 || names[0] != "reviewers" {
		t.Fatalf("acme after the other tenant's create: %v", names)
	}
}

// TestDirectGrantOverTeamNeedsManage is rule 8. An owner, and the
// sponsor of that owner, are refused on the direct grant of a seat
// whose team grants the namespace. An administrator is allowed. A seat
// with no team grant keeps today's rule.
func TestDirectGrantOverTeamNeedsManage(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, user := range []string{"carol", "dave", "eve", "sam"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"`+user+`","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("seat %s: %d", user, resp.StatusCode)
		}
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"hunter2"}`, http.StatusOK)
	sam, _ := exchange(t, ts, `{"username":"sam","password":"hunter2"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", carol, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("orders: %d %s", resp.StatusCode, teamCode(t, resp, resp.StatusCode))
	}

	carolSeat, ok := ids.seatByUsername("carol")
	samSeat, samOK := ids.seatByUsername("sam")
	if !ok || !samOK {
		t.Fatal("carol or sam has no seat")
	}

	ids.sponsorSeat(carolSeat.ID, samSeat.ID, "own")
	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"write"}`), http.StatusOK)

	body := `{"username":"dave","namespace":"orders","access":"read"}`
	for _, tok := range []string{carol, sam} {
		text := teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", tok, body), http.StatusForbidden)
		if !strings.Contains(text, "only an administrator with manage can change this grant") || !strings.Contains(text, "reviewers") {
			t.Fatalf("rule 8 text: %s", text)
		}

		del := teamCode(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=dave&namespace=orders", tok, ""), http.StatusForbidden)
		if !strings.Contains(del, "reviewers") {
			t.Fatalf("rule 8 delete: %s", del)
		}
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", alice, body), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=dave&namespace=orders", alice, ""), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", carol, `{"username":"eve","namespace":"orders","access":"read"}`), http.StatusOK)

	priv, _ := seatApplication(t, ts, "grant-app", []string{"tenant.create", "member.create"})
	_, tok, _ := exchangeApplication(t, ts, "grant-app", priv, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"appco","display_name":"App","admin":{"username":"app-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("app tenant: %d %s", resp.StatusCode, teamCode(t, resp, resp.StatusCode))
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=appco", tok, `{"username":"agent","password":""}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("agent: %d %s", resp.StatusCode, teamCode(t, resp, resp.StatusCode))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=appco", `{"namespace":"app-orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("app namespace: %d", resp.StatusCode)
	}

	wantJSON(t, opCall(t, ts, http.MethodPost, "/api/v1/tenant/teams?tenant=appco", `{"name":"reviewers"}`), http.StatusOK)
	wantJSON(t, opCall(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/agent?tenant=appco", ""), http.StatusOK)
	wantJSON(t, opCall(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants?tenant=appco", `{"namespace":"app-orders","access":"read"}`), http.StatusOK)
	text := teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=appco", tok,
		`{"username":"agent","namespace":"app-orders","access":"read"}`), http.StatusForbidden)
	if !strings.Contains(text, "reviewers") {
		t.Fatalf("application rule 8: %s", text)
	}
}

// TestTeamSeatRefusalIsThePolicy is the owner row of rule 9 and the
// one refusal a seat gets. The policy decides. A missing seat or a
// missing namespace does not change that refusal. An administrator
// with manage still gets the store's 404.
func TestTeamSeatRefusalIsThePolicy(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"pw"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, user := range []string{"carol", "dave", "sam"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"`+user+`","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("seat %s: %d", user, resp.StatusCode)
		}
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"hunter2"}`, http.StatusOK)
	dave, _ := exchange(t, ts, `{"username":"dave","password":"hunter2"}`, http.StatusOK)
	sam, _ := exchange(t, ts, `{"username":"sam","password":"hunter2"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", carol, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("orders: %d", resp.StatusCode)
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)
	manage := "only an administrator with manage can do this"
	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/nobody", dave, ""), http.StatusForbidden); !strings.Contains(text, manage) {
		t.Fatalf("dave add: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers/members/nobody", dave, ""), http.StatusForbidden); !strings.Contains(text, manage) {
		t.Fatalf("dave remove: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", dave, `{"namespace":"missing","access":"read"}`), http.StatusForbidden); !strings.Contains(text, manage) {
		t.Fatalf("dave missing namespace: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers/grants?namespace=missing", dave, ""), http.StatusForbidden); !strings.Contains(text, manage) {
		t.Fatalf("dave delete missing: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"no-such","access":"read"}`), http.StatusNotFound); !strings.Contains(text, "namespace not in this tenant") {
		t.Fatalf("admin missing namespace: %s", text)
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", carol, `{"kind":"api_key","label":"ro","caps":["read"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read-only key: %d", resp.StatusCode)
	}

	var ro struct {
		Key string `json:"key"`
	}
	decode(t, resp, &ro)
	carolRead, _ := exchange(t, ts, `{"api_key":"`+ro.Key+`","tenant":"acme"}`, http.StatusOK)
	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carolRead, `{"namespace":"orders","access":"write"}`), http.StatusForbidden); !strings.Contains(text, "lacks the own capability") {
		t.Fatalf("owner without own: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carolRead, `{"namespace":"orders","access":"read"}`), http.StatusForbidden); !strings.Contains(text, "lacks the own capability") {
		t.Fatalf("owner without own, read: %s", text)
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", carol, `{"kind":"api_key","label":"read-own","caps":["read","own"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read and own key: %d", resp.StatusCode)
	}

	decode(t, resp, &ro)
	carolReadOwn, _ := exchange(t, ts, `{"api_key":"`+ro.Key+`","tenant":"acme"}`, http.StatusOK)
	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carolReadOwn, `{"namespace":"orders","access":"write"}`), http.StatusForbidden); !strings.Contains(text, "lacks the write capability") {
		t.Fatalf("owner without write: %s", text)
	}

	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carolReadOwn, `{"namespace":"orders","access":"read"}`), http.StatusOK)
	carolSeat, ok := ids.seatByUsername("carol")
	samSeat, samOK := ids.seatByUsername("sam")
	if !ok || !samOK {
		t.Fatal("carol or sam has no seat")
	}

	ids.sponsorSeat(carolSeat.ID, samSeat.ID, "own")
	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", sam, `{"namespace":"orders","access":"read"}`), http.StatusForbidden); !strings.Contains(text, manage) {
		t.Fatalf("sponsor grant: %s", text)
	}

	ids.owners["foreign"] = [2]string{ids.tenants["other"].ID, carolSeat.ID}
	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carol, `{"namespace":"foreign","access":"read"}`), http.StatusForbidden); !strings.Contains(text, manage) {
		t.Fatalf("other tenant: %s", text)
	}

	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusOK)
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", carol, `{"kind":"api_key","label":"nomanage","caps":["read","write","own"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("owner key without manage: %d", resp.StatusCode)
	}

	decode(t, resp, &ro)
	for id, m := range ids.memberships {
		if m.Username != "carol" {
			continue
		}

		m.IsAdmin = true
		ids.memberships[id] = m
	}

	carolAdmin, claims := exchange(t, ts, `{"api_key":"`+ro.Key+`","tenant":"acme"}`, http.StatusOK)
	if admin, _ := claims["claims"].(map[string]any)["is_admin"].(bool); !admin {
		t.Fatalf("owner key is not an administrator: %v", claims["claims"])
	}

	text := teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", carolAdmin, `{"username":"dave","namespace":"orders","access":"read"}`), http.StatusForbidden)
	if !strings.Contains(text, "only an administrator with manage can change this grant") || !strings.Contains(text, "reviewers") {
		t.Fatalf("admin without manage: %s", text)
	}

	retireSeatDirectly(ids, "acme", "dave")
	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusNotFound); !strings.Contains(text, "not a live member") {
		t.Fatalf("retired seat: %s", text)
	}
}

// TestTeamGrantOwnerNeedsOwn is each capability set on the owner path.
// A direct grant already needs own. A team grant on the owner's own
// namespace needs it too. An administrator with manage does not.
func TestTeamGrantOwnerNeedsOwn(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"carol","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("carol: %d", resp.StatusCode)
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"hunter2"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", carol, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("orders: %d", resp.StatusCode)
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)
	seat, ok := ids.seatByUsername("carol")
	if !ok {
		t.Fatal("carol has no seat")
	}

	narrow := teamGrantToken(t, seat, false, []string{auth.CapRead, auth.CapWrite})
	if text := teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", narrow, `{"username":"carol","namespace":"orders","access":"read"}`), http.StatusForbidden); !strings.Contains(text, "lacks the own capability") {
		t.Fatalf("direct grant: %s", text)
	}

	words := []string{auth.CapRead, auth.CapWrite, auth.CapOwn, auth.CapManage}
	for mask := 0; mask < 16; mask++ {
		var set []string
		for i, word := range words {
			if mask&(1<<i) != 0 {
				set = append(set, word)
			}
		}

		tok := teamGrantToken(t, seat, false, set)
		has := func(word string) bool {
			for _, c := range set {
				if c == word {
					return true
				}
			}

			return false
		}

		label := strings.Join(set, ",")
		if label == "" {
			label = "none"
		}

		putRead, putWrite, del := teamGrantAnswers(has(auth.CapRead), has(auth.CapWrite), has(auth.CapOwn) || has(auth.CapManage))
		teamGrantCheck(t, ts, tok, label+" put read", http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", `{"namespace":"orders","access":"read"}`, putRead)
		teamGrantCheck(t, ts, tok, label+" put write", http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", `{"namespace":"orders","access":"write"}`, putWrite)
		wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"read"}`), http.StatusOK)
		teamGrantCheck(t, ts, tok, label+" delete", http.MethodDelete, "/api/v1/tenant/teams/reviewers/grants?namespace=orders", "", del)
	}

	aliceSeat, ok := ids.seatByUsername("alice")
	if !ok {
		t.Fatal("alice has no seat")
	}

	admin := teamGrantToken(t, aliceSeat, true, []string{auth.CapRead, auth.CapManage})
	teamGrantCheck(t, ts, admin, "admin manage put", http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", `{"namespace":"orders","access":"write"}`, teamGrantWant{code: http.StatusOK})
	teamGrantCheck(t, ts, admin, "admin manage delete", http.MethodDelete, "/api/v1/tenant/teams/reviewers/grants?namespace=orders", "", teamGrantWant{code: http.StatusOK})
	noRead := teamGrantToken(t, aliceSeat, true, []string{auth.CapManage})
	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", noRead, `{"name":"desk"}`), http.StatusOK)
	teamGrantCheck(t, ts, noRead, "admin manage without read", http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", `{"namespace":"orders","access":"read"}`, teamGrantWant{code: http.StatusOK})
}

// teamGrantAnswers is the owner path for one capability set. read is
// the door. own is Can(own), so manage counts. write is the access cap.
// Each text is the whole error value. A substring of the door sentence
// also matches the owner refusal "it would grant".
func teamGrantAnswers(read, write, own bool) (putRead, putWrite, del teamGrantWant) {
	if !read {
		door := teamGrantWant{code: http.StatusForbidden, text: "this credential lacks the read capability"}
		return door, door, door
	}

	if !own {
		no := teamGrantWant{code: http.StatusForbidden, text: "this credential lacks the own capability"}
		return no, no, no
	}

	putRead = teamGrantWant{code: http.StatusOK}
	del = teamGrantWant{code: http.StatusOK}
	if write {
		putWrite = teamGrantWant{code: http.StatusOK}
	} else {
		putWrite = teamGrantWant{code: http.StatusForbidden, text: "this credential lacks the write capability it would grant"}
	}

	return putRead, putWrite, del
}

type teamGrantWant struct {
	code int
	text string
}

func teamGrantCheck(t *testing.T, ts *httptest.Server, tok, label, method, path, body string, want teamGrantWant) {
	t.Helper()
	raw := teamCode(t, call(t, ts, method, path, tok, body), want.code)
	if want.text == "" {
		return
	}

	var parsed struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(raw), &parsed) != nil || parsed.Error != want.text {
		t.Fatalf("%s: error %q, want %q (%s)", label, parsed.Error, want.text, raw)
	}
}

func teamGrantToken(t *testing.T, seat postgres.Membership, admin bool, caps []string) string {
	t.Helper()
	tok, err := auth.NewJWT([]byte("test-secret"), nil).Mint(auth.Identity{
		IdentityID:   seat.IdentityID,
		Username:     seat.Username,
		TenantID:     seat.TenantID,
		TenantSlug:   seat.TenantSlug,
		MembershipID: seat.ID,
		IsAdmin:      admin,
		Caps:         caps,
	}.Claims(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	return tok
}
