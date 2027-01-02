package api_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestSeatNowHoldsNothing: a token made before a removal or a demotion
// is refused on the members, the grants and the ticket, and the route
// answers 404. A token made after the demotion is a member again.
// Each of those requests reads the seat once.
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
		who, tok string
	}{{"demoted", bob}, {"removed", cara}} {
		refuse(c.who, c.tok, http.MethodGet, "/api/v1/tenant/members", "", http.StatusForbidden, "seat_retired")
		refuse(c.who, c.tok, http.MethodGet, "/api/v1/tenant/grants", "", http.StatusForbidden, "seat_retired")
		refuse(c.who, c.tok, http.MethodGet, "/auth/ticket?ns=orders&verbs=read", "", http.StatusForbidden, "seat_retired")
		refuse(c.who, c.tok, http.MethodGet, "/api/v1/cluster/route/orders", "", http.StatusNotFound, "namespace not pinned")
		refuse(c.who, c.tok, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"born-`+c.who+`","display_name":"born"}`, http.StatusForbidden, "seat_retired")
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
	if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(raw), "namespace not pinned") {
		t.Fatalf("lookup failed on the route: %d %s, want 404", resp.StatusCode, raw)
	}

	ids.byIDErr = nil
}
