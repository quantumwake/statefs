package api_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// hideStore requires the 500 body and refuses the store text.
func hideStore(t *testing.T, text, secret string) {
	t.Helper()
	if !strings.Contains(text, "internal error") || strings.Contains(text, secret) {
		t.Fatalf("store text: %s", text)
	}
}

// TestTeamRouteCoverage is the team-route error answers. A bad body is
// 400. A seat the policy refuses is 403 before a lookup. A missing seat
// on a team is 404. A store error is 500 and the store text stays out
// of the body.
func TestTeamRouteCoverage(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, user := range []string{"carol", "dave"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"`+user+`","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("seat %s: %d", user, resp.StatusCode)
		}
	}

	dave, _ := exchange(t, ts, `{"username":"dave","password":"hunter2"}`, http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)

	for _, req := range []struct{ method, path string }{
		{http.MethodPatch, "/api/v1/tenant/teams/reviewers"},
		{http.MethodDelete, "/api/v1/tenant/teams/reviewers"},
		{http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave"},
		{http.MethodPut, "/api/v1/tenant/teams/reviewers/grants"},
		{http.MethodDelete, "/api/v1/tenant/teams/reviewers/grants?namespace=orders"},
	} {
		if resp := call(t, ts, req.method, req.path, "", ""); resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("no token %s %s: %d", req.method, req.path, resp.StatusCode)
		}
	}

	if text := teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{`), http.StatusBadRequest); !strings.Contains(text, "body must be {name}") {
		t.Fatalf("create body: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPatch, "/api/v1/tenant/teams/reviewers", alice, `{`), http.StatusBadRequest); !strings.Contains(text, "body must be {name}") {
		t.Fatalf("rename body: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{`), http.StatusBadRequest); !strings.Contains(text, "body must be {namespace, access, kinds?}") {
		t.Fatalf("grant body: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"access":"read"}`), http.StatusBadRequest); !strings.Contains(text, "body must be {namespace, access, kinds?}") {
		t.Fatalf("empty namespace: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPatch, "/api/v1/tenant/teams/reviewers", dave, `{"name":"editors"}`), http.StatusForbidden); !strings.Contains(text, "only an administrator with manage can do this") {
		t.Fatalf("dave rename: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers", dave, ""), http.StatusForbidden); !strings.Contains(text, "only an administrator with manage can do this") {
		t.Fatalf("dave delete: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"read","kinds":["post.decision"]}`), http.StatusBadRequest); !strings.Contains(text, "kinds need access write") {
		t.Fatalf("kinds on a read grant: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"write","kinds":[""]}`), http.StatusBadRequest); !strings.Contains(text, "a kind cannot be empty") {
		t.Fatalf("empty kind: %s", text)
	}

	if text := teamCode(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers/members/carol", alice, ""), http.StatusNotFound); !strings.Contains(text, "seat is not on this team") {
		t.Fatalf("carol is not on the team: %s", text)
	}

	ids.teamErr = errors.New("list teams store")
	hideStore(t, teamCode(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", alice, ""), http.StatusInternalServerError), "list teams store")
	ids.teamErr = nil

	ids.teamErr = errors.New("delete team store")
	hideStore(t, teamCode(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/teams/reviewers", alice, ""), http.StatusInternalServerError), "delete team store")
	ids.teamErr = nil
	listed := wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", alice, ""), http.StatusOK)
	if names := teamNamesOf(t, listed); len(names) != 1 || names[0] != "reviewers" {
		t.Fatalf("team after a store error: %v", names)
	}

	ids.teamErr = errors.New("add seat store")
	hideStore(t, teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusInternalServerError), "add seat store")
	ids.teamErr = nil
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusOK)

	renamed := wantJSON(t, call(t, ts, http.MethodPatch, "/api/v1/tenant/teams/reviewers", alice, `{"name":" editors "}`), http.StatusOK)
	if renamed["name"] != "editors" {
		t.Fatalf("rename answer: %v", renamed["name"])
	}

	nfc := wantJSON(t, call(t, ts, http.MethodPatch, "/api/v1/tenant/teams/editors", alice, "{\"name\":\" e\\u0301quipe \"}"), http.StatusOK)
	if nfc["name"] != "équipe" {
		t.Fatalf("rename NFC: %v", nfc["name"])
	}

	listed = wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/teams", alice, ""), http.StatusOK)
	if names := teamNamesOf(t, listed); len(names) != 1 || names[0] != "équipe" {
		t.Fatalf("stored rename: %v", names)
	}
}

// TestTeamMemberSecondCheckRefusesTheCallerSeat is the second ask in
// handleTeamMember. The first ask sees the path username. The second
// ask sees the membership that name resolved to. A token whose username
// is not that name, and whose membership is that seat, is refused there.
func TestTeamMemberSecondCheckRefusesTheCallerSeat(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	_, _ = exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)

	seat, ok := ids.seatByUsername("alice")
	if !ok {
		t.Fatal("alice has no seat")
	}

	tok, err := auth.NewJWT([]byte("test-secret"), nil).Mint(auth.Identity{
		IdentityID:   seat.IdentityID,
		Username:     "other-name",
		TenantID:     seat.TenantID,
		TenantSlug:   seat.TenantSlug,
		MembershipID: seat.ID,
		IsAdmin:      true,
		Caps:         []string{auth.CapRead, auth.CapWrite, auth.CapOwn, auth.CapManage},
	}.Claims(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	text := teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/alice", tok, ""), http.StatusForbidden)
	if !strings.Contains(text, "a seat cannot change its own membership") {
		t.Fatalf("second check: %s", text)
	}
}

// TestDirectGrantNamesTwoTeams is rule 8 when two teams grant the
// namespace. The refusal names both teams.
func TestDirectGrantNamesTwoTeams(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, user := range []string{"carol", "dave"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"`+user+`","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("seat %s: %d", user, resp.StatusCode)
		}
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"hunter2"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", carol, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("orders: %d", resp.StatusCode)
	}

	for _, name := range []string{"editors", "reviewers"} {
		wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"`+name+`"}`), http.StatusOK)
		wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/"+name+"/members/dave", alice, ""), http.StatusOK)
		wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/"+name+"/grants", alice, `{"namespace":"orders","access":"read"}`), http.StatusOK)
	}

	text := teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", carol, `{"username":"dave","namespace":"orders","access":"read"}`), http.StatusForbidden)
	if !strings.Contains(text, "The teams editors, reviewers grant this namespace.") {
		t.Fatalf("two teams: %s", text)
	}
}

// TestTeamGrantNamesStoreError is a failed read of the team names on a
// direct-grant change. The route answers 500. The store text stays out.
func TestTeamGrantNamesStoreError(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, user := range []string{"carol", "dave"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"`+user+`","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("seat %s: %d", user, resp.StatusCode)
		}
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"hunter2"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", carol, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("orders: %d", resp.StatusCode)
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"read"}`), http.StatusOK)
	ids.teamErr = errors.New("team names store")
	hideStore(t, teamCode(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", carol, `{"username":"dave","namespace":"orders","access":"read"}`), http.StatusInternalServerError), "team names store")
	ids.teamErr = nil
}

// TestTeamOwnerLookupStoreError is a failed owner lookup on the owner
// row of a team grant. The route answers 500. It does not turn the
// failure into a 404, and the store text stays out.
func TestTeamOwnerLookupStoreError(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"carol","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("carol: %d", resp.StatusCode)
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"hunter2"}`, http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)
	ids.ownerErr = errors.New("owner lookup store")
	hideStore(t, teamCode(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", carol, `{"namespace":"orders","access":"read"}`), http.StatusInternalServerError), "owner lookup store")
	ids.ownerErr = nil
}
