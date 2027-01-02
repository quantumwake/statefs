package api_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
)

// TestSeatNowHoldsNothing: a token made before a removal is refused on
// the members, the grants, the ticket and a create (403 seat_retired).
// The route answers 404. A token made before a demotion answers 401
// token_out_of_date on those same doors, including the route. A token
// made after the demotion is a member again. Each request reads the
// seat once.
func TestSeatNowHoldsNothing(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	admin, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"bob","password":"b","is_admin":true}`), "bob")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"cara","password":"c","is_admin":true}`), "cara")
	bob, _ := exchange(t, ts, `{"username":"bob","password":"b"}`, http.StatusOK)
	cara, _ := exchange(t, ts, `{"username":"cara","password":"c"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"orders","display_name":"orders"}`), "orders")

	acme := ids.tenants["acme"].ID
	if _, err := ids.SetMembershipAdmin(context.Background(), acme, "bob", false); err != nil {
		t.Fatal(err)
	}

	if ok, err := ids.RetireMembership(context.Background(), acme, "cara"); err != nil || !ok {
		t.Fatalf("retire cara: %v %v", ok, err)
	}

	refuse := func(who, tok, method, path, body string, status int, text string) {
		t.Helper()
		before := ids.byIDReads
		resp := call(t, ts, method, path, tok, body)
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}

		if resp.StatusCode != status || !strings.Contains(string(raw), text) {
			t.Fatalf("%s %s %s: %d %s, want %d containing %q", who, method, path, resp.StatusCode, raw, status, text)
		}

		if got := ids.byIDReads - before; got != 1 {
			t.Fatalf("%s %s read the seat %d times, want 1", who, path, got)
		}
	}

	for _, c := range []struct {
		who, tok, text string
		status         int
		route          int
		routeText      string
	}{
		{"demoted", bob, "token_out_of_date", http.StatusUnauthorized, http.StatusUnauthorized, "token_out_of_date"},
		{"removed", cara, "seat_retired", http.StatusForbidden, http.StatusNotFound, "namespace not pinned"},
	} {
		refuse(c.who, c.tok, http.MethodGet, "/api/v1/tenant/members", "", c.status, c.text)
		refuse(c.who, c.tok, http.MethodGet, "/api/v1/tenant/grants", "", c.status, c.text)
		refuse(c.who, c.tok, http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", c.status, c.text)
		refuse(c.who, c.tok, http.MethodGet, "/api/v1/cluster/route/orders", "", c.route, c.routeText)
		refuse(c.who, c.tok, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"born-`+c.who+`","display_name":"born"}`, c.status, c.text)
	}

	// A token made after the demotion is a member. The seat is not an
	// administrator, and the token still opens its own namespace.
	again, _ := exchange(t, ts, `{"username":"bob","password":"b"}`, http.StatusOK)
	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/members", again, "")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"username":"bob"`) || !strings.Contains(string(raw), `"is_admin":false`) {
		t.Fatalf("token after demotion on members: %d %s, want 200 and bob not an administrator", resp.StatusCode, raw)
	}

	resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=orders&verbs=read", again, "")
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token after demotion on its namespace: %d %s, want 200", resp.StatusCode, raw)
	}

	// A live administrator still passes, and that request reads the seat once.
	before := ids.byIDReads
	must(call(t, ts, http.MethodGet, "/api/v1/tenant/members", admin, ""), "alice members")
	if got := ids.byIDReads - before; got != 1 {
		t.Fatalf("a live administrator read the seat %d times, want 1", got)
	}
}

// TestSeatNowClosed covers the other answers of the seat read: a missing
// row, a seat in another tenant, and a lookup that fails.
func TestSeatNowClosed(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	admin, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"ned","password":"n"}`), "ned")
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin, `{"namespace":"orders","display_name":"orders"}`), "orders")
	tok, _ := exchange(t, ts, `{"username":"ned","password":"n"}`, http.StatusOK)
	seat, ok := ids.seatByUsername("ned")
	if !ok {
		t.Fatal("no seat ned")
	}

	seat.TenantID = "t-other"
	ids.memberships[seat.ID] = seat
	resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=orders&verbs=read", tok, "")
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "seat_retired") {
		t.Fatalf("other tenant: %d %s, want 403 seat_retired", resp.StatusCode, raw)
	}

	delete(ids.memberships, seat.ID)
	resp = call(t, ts, http.MethodGet, "/api/v1/tenant/grants", tok, "")
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(raw), "seat_retired") {
		t.Fatalf("missing seat: %d %s, want 403 seat_retired", resp.StatusCode, raw)
	}

	ids.byIDErr = errors.New("db down")
	resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=orders&verbs=read", tok, "")
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("lookup failed on the ticket: %d %s, want 500", resp.StatusCode, raw)
	}

	resp = call(t, ts, http.MethodGet, "/api/v1/cluster/route/orders", tok, "")
	raw, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("lookup failed on the route: %d %s, want 500", resp.StatusCode, raw)
	}

	ids.byIDErr = nil
}

// readBody reads the answer and closes it.
func readBody(t *testing.T, resp *http.Response) (int, string) {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, string(raw)
}

// TestSeatNowRemovedApplication: an application route reads that seat.
// After the seat is removed, the same token answers 403 seat_retired.
func TestSeatNowRemovedApplication(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "gone-app", []string{"tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "gone-app", priv, http.StatusOK)
	status, raw := readBody(t, call(t, ts, http.MethodGet, "/api/v1/cluster/tenants", tok, ""))
	if status != http.StatusOK {
		t.Fatalf("a live application lists tenants: %d %s", status, raw)
	}

	status, raw = readBody(t, call(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins", tok, ""))
	if status != http.StatusOK {
		t.Fatalf("a live application reads its origins: %d %s", status, raw)
	}

	cluster := ids.tenants["_cluster"].ID
	if ok, err := ids.RetireMembership(context.Background(), cluster, "gone-app"); err != nil || !ok {
		t.Fatalf("retire application: %v %v", ok, err)
	}

	before := ids.byIDReads
	status, raw = readBody(t, call(t, ts, http.MethodGet, "/api/v1/cluster/tenants", tok, ""))
	if status != http.StatusForbidden || !strings.Contains(raw, "seat_retired") {
		t.Fatalf("a removed application: %d %s, want 403 seat_retired", status, raw)
	}

	if got := ids.byIDReads - before; got != 1 {
		t.Fatalf("a removed application read the seat %d times, want 1", got)
	}

	before = ids.byIDReads
	status, raw = readBody(t, call(t, ts, http.MethodGet, "/api/v1/cluster/applications/origins", tok, ""))
	if status != http.StatusForbidden || !strings.Contains(raw, "seat_retired") {
		t.Fatalf("a removed application on origins: %d %s, want 403 seat_retired", status, raw)
	}

	if got := ids.byIDReads - before; got != 1 {
		t.Fatalf("origins read the seat %d times, want 1", got)
	}
}

// TestSeatNowActAsReadsTheApplication: an act_as token reads the target
// and the application. A live seat that lost act_as answers 401. A
// removed application answers 403. Each of those reads the seat twice.
func TestSeatNowActAsReadsTheApplication(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "seat-act")
	signed := assertion.Sign(priv, "seat-act", time.Now())
	tok, _ := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusOK)
	status, raw := readBody(t, call(t, ts, http.MethodGet, "/api/v1/tenant/members", tok, ""))
	if status == http.StatusUnauthorized || strings.Contains(raw, "seat_retired") || strings.Contains(raw, "token_out_of_date") {
		t.Fatalf("a live act_as token: %d %s", status, raw)
	}

	cluster := ids.tenants["_cluster"].ID
	if ok, err := ids.SetMembershipActAs(context.Background(), cluster, "seat-act", false); err != nil || !ok {
		t.Fatalf("clear act_as: %v %v", ok, err)
	}

	before := ids.byIDReads
	status, raw = readBody(t, call(t, ts, http.MethodGet, "/api/v1/tenant/members", tok, ""))
	if status != http.StatusUnauthorized || !strings.Contains(raw, "token_out_of_date") {
		t.Fatalf("act_as removed: %d %s, want 401 token_out_of_date", status, raw)
	}

	if got := ids.byIDReads - before; got != 2 {
		t.Fatalf("act_as removed read the seat %d times, want 2", got)
	}

	if ok, err := ids.SetMembershipActAs(context.Background(), cluster, "seat-act", true); err != nil || !ok {
		t.Fatalf("restore act_as: %v %v", ok, err)
	}

	if ok, err := ids.RetireMembership(context.Background(), cluster, "seat-act"); err != nil || !ok {
		t.Fatalf("retire application: %v %v", ok, err)
	}

	before = ids.byIDReads
	status, raw = readBody(t, call(t, ts, http.MethodGet, "/api/v1/tenant/members", tok, ""))
	if status != http.StatusForbidden || !strings.Contains(raw, "seat_retired") {
		t.Fatalf("a removed application on act_as: %d %s, want 403 seat_retired", status, raw)
	}

	if got := ids.byIDReads - before; got != 2 {
		t.Fatalf("a removed application on act_as read the seat %d times, want 2", got)
	}
}

// TestSeatNowDeletedKey: a cluster token that names its issue is out of
// date once that key is gone. The seat itself is read once.
func TestSeatNowDeletedKey(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "key-app", []string{"tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "key-app", priv, http.StatusOK)
	var identityID, authID string
	for id, a := range ids.auths {
		if a.Username == "key-app" && a.Kind == "public_key" {
			identityID, authID = a.IdentityID, id
		}
	}

	if authID == "" {
		t.Fatal("no key for key-app")
	}

	if ok, err := ids.DeleteAuthenticator(context.Background(), identityID, authID); err != nil || !ok {
		t.Fatalf("delete key: %v %v", ok, err)
	}

	before := ids.byIDReads
	status, raw := readBody(t, call(t, ts, http.MethodGet, "/api/v1/cluster/tenants", tok, ""))
	if status != http.StatusUnauthorized || !strings.Contains(raw, "token_out_of_date") {
		t.Fatalf("a deleted key: %d %s, want 401 token_out_of_date", status, raw)
	}

	if got := ids.byIDReads - before; got != 1 {
		t.Fatalf("a deleted key read the seat %d times, want 1", got)
	}
}

// TestSeatNowActAsDeletedKey: a deleted application key ends the act_as
// tokens it minted. The same token is admitted while the key is there.
func TestSeatNowActAsDeletedKey(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	priv, tenant, target := actAsFixture(t, ts, "key-act")
	signed := assertion.Sign(priv, "key-act", time.Now())
	tok, _ := exchange(t, ts, fmt.Sprintf(`{"assertion":%q,"tenant":%q,"act_as":%q}`, signed, tenant, target), http.StatusOK)
	status, raw := readBody(t, call(t, ts, http.MethodGet, "/api/v1/tenant/members", tok, ""))
	if status != http.StatusOK {
		t.Fatalf("a live act_as token: %d %s", status, raw)
	}

	var identityID, authID string
	for id, a := range ids.auths {
		if a.Username == "key-act" && a.Kind == "public_key" {
			identityID, authID = a.IdentityID, id
		}
	}

	if authID == "" {
		t.Fatal("no key for key-act")
	}

	if ok, err := ids.DeleteAuthenticator(context.Background(), identityID, authID); err != nil || !ok {
		t.Fatalf("delete key: %v %v", ok, err)
	}

	status, raw = readBody(t, call(t, ts, http.MethodGet, "/api/v1/tenant/members", tok, ""))
	if status != http.StatusUnauthorized || !strings.Contains(raw, "token_out_of_date") {
		t.Fatalf("a deleted key on act_as: %d %s, want 401 token_out_of_date", status, raw)
	}
}
