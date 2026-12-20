package api_test

// A direct grant of none is set by the grant route, not by a test that
// writes the row. PERMISSIONS.md §5.8.

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestDirectGrantNone is the grant route for access none: the owner needs
// own and does not need read or write, a kinds list is 400, and a none
// written by the route over a team grant takes the seat out of that grant.
func TestDirectGrantNone(t *testing.T) {
	logs := &logBuffer{}
	ts, ids, _, _ := identityHarnessLogging(t, "", slog.New(slog.NewJSONHandler(logs, nil)))
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	for _, user := range []string{"carol", "dave"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"`+user+`","password":"pw-`+user+`"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", user, resp.StatusCode, bodyOf(t, resp))
		}
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"pw-carol"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", carol, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("orders: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	carolSeat, ok := ids.seatByUsername("carol")
	if !ok {
		t.Fatal("carol has no seat")
	}

	daveSeat, ok := ids.seatByUsername("dave")
	if !ok {
		t.Fatal("dave has no seat")
	}

	ownOnly := teamGrantToken(t, carolSeat, false, []string{auth.CapOwn})
	post := func(tok, body string) *http.Response {
		t.Helper()
		return call(t, ts, http.MethodPost, "/api/v1/tenant/grants", tok, body)
	}

	if text := teamCode(t, post(ownOnly, `{"username":"dave","namespace":"orders","access":"admin"}`), http.StatusBadRequest); !strings.Contains(text, "access must be read, write, or none") {
		t.Fatalf("bad access: %s", text)
	}

	if text := teamCode(t, post(ownOnly, `{"username":"dave","namespace":"orders","access":"read"}`), http.StatusForbidden); !strings.Contains(text, "lacks the read capability") {
		t.Fatalf("read without read: %s", text)
	}

	if text := teamCode(t, post(ownOnly, `{"username":"dave","namespace":"orders","access":"write"}`), http.StatusForbidden); !strings.Contains(text, "lacks the write capability") {
		t.Fatalf("write without write: %s", text)
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", alice, `{"username":"dave","namespace":"orders","access":"write","kinds":["post.decision"]}`), http.StatusOK)
	if kinds := ids.grantKinds[daveSeat.ID+"|orders"]; len(kinds) != 1 || kinds[0] != "post.decision" {
		t.Fatalf("kinds before none: %v", kinds)
	}

	body := wantJSON(t, post(ownOnly, `{"username":"dave","namespace":"orders","access":"none"}`), http.StatusOK)
	granted, _ := body["granted"].(map[string]any)
	if granted["username"] != "dave" || granted["namespace"] != "orders" || granted["access"] != "none" {
		t.Fatalf("granted: %v", granted)
	}

	if _, ok := granted["kinds"]; ok {
		t.Fatalf("kinds in the answer: %v", granted)
	}

	if ids.grants[daveSeat.ID+"|orders"] != cluster.GrantNone {
		t.Fatalf("stored %q", ids.grants[daveSeat.ID+"|orders"])
	}

	if _, ok := ids.grantKinds[daveSeat.ID+"|orders"]; ok {
		t.Fatal("none kept the kinds")
	}

	cleared := false
	for _, line := range logs.lines(t, "grant kinds cleared") {
		if line["username"] == "dave" && line["namespace"] == "orders" {
			cleared = true
		}
	}

	if !cleared {
		t.Fatalf("no grant kinds cleared line:\n%s", logs.text())
	}

	if text := teamCode(t, post(ownOnly, `{"username":"dave","namespace":"orders","access":"none","kinds":["post.decision"]}`), http.StatusBadRequest); !strings.Contains(text, "a grant of none has no kinds") {
		t.Fatalf("none with kinds: %s", text)
	}

	if ids.grants[daveSeat.ID+"|orders"] != cluster.GrantNone {
		t.Fatal("the 400 wrote a grant")
	}

	empty := wantJSON(t, post(ownOnly, `{"username":"dave","namespace":"orders","access":"none","kinds":[]}`), http.StatusOK)
	granted, _ = empty["granted"].(map[string]any)
	if _, ok := granted["kinds"]; ok || granted["access"] != "none" {
		t.Fatalf("empty kinds: %v", granted)
	}

	if text := teamCode(t, post(ownOnly, `{"username":"dave","namespace":"orders","access":"read","kinds":[]}`), http.StatusForbidden); !strings.Contains(text, "only a tenant administrator or the operator may set allowed kinds") {
		t.Fatalf("kinds on a read grant: %s", text)
	}

	noOwn := teamGrantToken(t, carolSeat, false, []string{auth.CapRead, auth.CapWrite})
	if text := teamCode(t, post(noOwn, `{"username":"dave","namespace":"orders","access":"none"}`), http.StatusForbidden); !strings.Contains(text, "lacks the own capability") {
		t.Fatalf("no own: %s", text)
	}

	daveOwn := teamGrantToken(t, daveSeat, false, []string{auth.CapOwn})
	if text := teamCode(t, post(daveOwn, `{"username":"dave","namespace":"orders","access":"none"}`), http.StatusForbidden); !strings.Contains(text, "only the namespace's owner") {
		t.Fatalf("not the owner: %s", text)
	}

	// A caller who holds read, but does not own the namespace, is refused
	// by the owner check. The read-or-write branch must not replace that
	// refusal with "lacks the read capability".
	daveRead := teamGrantToken(t, daveSeat, false, []string{auth.CapRead, auth.CapOwn})
	if text := teamCode(t, post(daveRead, `{"username":"carol","namespace":"orders","access":"read"}`), http.StatusForbidden); !strings.Contains(text, "only the namespace's owner") || strings.Contains(text, "lacks the read capability") {
		t.Fatalf("owner check wins: %s", text)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=dave&namespace=orders", alice, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	wantJSON(t, call(t, ts, http.MethodPost, "/api/v1/tenant/teams", alice, `{"name":"reviewers"}`), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", alice, ""), http.StatusOK)
	wantJSON(t, call(t, ts, http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", alice, `{"namespace":"orders","access":"write"}`), http.StatusOK)
	if access := seatAccess(t, ts, alice, "dave", "orders"); access != cluster.GrantWrite {
		t.Fatalf("team grant before none: %q", access)
	}

	if text := teamCode(t, post(carol, `{"username":"dave","namespace":"orders","access":"none"}`), http.StatusForbidden); !strings.Contains(text, "only an administrator with manage can change this grant") || !strings.Contains(text, "reviewers") {
		t.Fatalf("rule 8: %s", text)
	}

	if _, ok := ids.grants[daveSeat.ID+"|orders"]; ok {
		t.Fatal("rule 8 wrote a direct none")
	}

	body = wantJSON(t, post(alice, `{"username":"dave","namespace":"orders","access":"none"}`), http.StatusOK)
	granted, _ = body["granted"].(map[string]any)
	if granted["access"] != "none" {
		t.Fatalf("admin none: %v", granted)
	}

	if access := seatAccess(t, ts, alice, "dave", "orders"); access != "" {
		t.Fatalf("none over the team grant still reaches orders as %q", access)
	}

	listed := wantJSON(t, call(t, ts, http.MethodGet, "/api/v1/tenant/grants?username=dave&namespace=orders", alice, ""), http.StatusOK)
	raw, _ := listed["grants"].([]any)
	var direct map[string]any
	for _, item := range raw {
		row, _ := item.(map[string]any)
		if row["source"] == "direct" && row["username"] == "dave" {
			direct = row
		}
	}

	if direct["access"] != "none" || direct["replaces_team"] != true {
		t.Fatalf("grant list: %v", raw)
	}

	op := wantJSON(t, opCall(t, ts, http.MethodPost, "/api/v1/tenant/grants?tenant=acme", `{"username":"dave","namespace":"orders","access":"none"}`), http.StatusOK)
	granted, _ = op["granted"].(map[string]any)
	if granted["access"] != "none" || granted["username"] != "dave" {
		t.Fatalf("operator: %v", granted)
	}

	saw := false
	for _, line := range logs.lines(t, "grant set") {
		if line["access"] == "none" && line["username"] == "dave" && line["namespace"] == "orders" {
			saw = true
		}
	}

	if !saw {
		t.Fatalf("no grant set line for none:\n%s", logs.text())
	}
}

// seatAccess is the effective access of username on namespace, or "" when
// the seat view does not list it.
func seatAccess(t *testing.T, ts *httptest.Server, tok, username, namespace string) string {
	t.Helper()
	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/access/seat?username="+username, tok, "")
	var page viewPage
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("seat view: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	decode(t, resp, &page)
	for _, it := range page.Items {
		if it.Namespace == namespace {
			return it.Effective.Access
		}
	}

	return ""
}
