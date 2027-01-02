package api_test

// The route and the record read the seat before the name. A token from
// before a demotion gets one answer for a name in another organization
// and for a name that does not exist. A removed seat gets one answer for
// both, and that answer stays the 404 of a name that is not pinned.

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func seatMatchAnswer(t *testing.T, ts *httptest.Server, method, path, tok string) (int, []byte) {
	t.Helper()
	resp := call(t, ts, method, path, tok, "")
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, raw
}

func seatMatchSame(t *testing.T, what string, missingCode int, missing []byte, foreignCode int, foreign []byte) {
	t.Helper()
	if missingCode != foreignCode || !bytes.Equal(missing, foreign) {
		t.Fatalf("%s: missing %d %s, other organization %d %s", what, missingCode, missing, foreignCode, foreign)
	}
}

func TestSeatAnswerMatchesForAForeignNameAndAMissingName(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"s3cret"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create acme: %d", resp.StatusCode)
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"pw"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create other: %d", resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"pw"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice,
		`{"username":"bob","password":"b","is_admin":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat bob: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice,
		`{"username":"cara","password":"c","is_admin":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat cara: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", mallory, `{"namespace":"theirs"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create theirs: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", alice, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create orders: %d", resp.StatusCode)
	}

	bob, _ := exchange(t, ts, `{"username":"bob","password":"b"}`, http.StatusOK)
	cara, _ := exchange(t, ts, `{"username":"cara","password":"c"}`, http.StatusOK)
	acme := ids.tenants["acme"].ID
	if _, err := ids.SetMembershipAdmin(context.Background(), acme, "bob", false); err != nil {
		t.Fatal(err)
	}

	if ok, err := ids.RetireMembership(context.Background(), acme, "cara"); err != nil || !ok {
		t.Fatalf("retire cara: %v %v", ok, err)
	}

	routes := []struct{ name, missing, foreign string }{
		{"route", "/api/v1/cluster/route/missing", "/api/v1/cluster/route/theirs"},
		{"record", "/api/v1/cluster/namespaces/missing", "/api/v1/cluster/namespaces/theirs"},
	}
	for _, rt := range routes {
		code, body := seatMatchAnswer(t, ts, http.MethodGet, rt.missing, bob)
		otherCode, otherBody := seatMatchAnswer(t, ts, http.MethodGet, rt.foreign, bob)
		seatMatchSame(t, "demoted "+rt.name, code, body, otherCode, otherBody)
		if code != http.StatusUnauthorized || !bytes.Contains(body, []byte("token_out_of_date")) {
			t.Fatalf("demoted %s: %d %s, want 401 token_out_of_date", rt.name, code, body)
		}

		code, body = seatMatchAnswer(t, ts, http.MethodGet, rt.missing, cara)
		otherCode, otherBody = seatMatchAnswer(t, ts, http.MethodGet, rt.foreign, cara)
		seatMatchSame(t, "removed "+rt.name, code, body, otherCode, otherBody)
		if code != http.StatusNotFound || !bytes.Contains(body, []byte("namespace not pinned")) {
			t.Fatalf("removed %s: %d %s, want 404 namespace not pinned", rt.name, code, body)
		}

		code, body = seatMatchAnswer(t, ts, http.MethodGet, rt.missing, alice)
		otherCode, otherBody = seatMatchAnswer(t, ts, http.MethodGet, rt.foreign, alice)
		seatMatchSame(t, "live "+rt.name, code, body, otherCode, otherBody)
		if code != http.StatusNotFound || !bytes.Contains(body, []byte("namespace not pinned")) {
			t.Fatalf("live %s: %d %s, want 404 namespace not pinned", rt.name, code, body)
		}
	}

	ownCode, ownBody := seatMatchAnswer(t, ts, http.MethodGet, "/api/v1/cluster/route/orders", alice)
	if ownCode != http.StatusOK {
		t.Fatalf("live route of orders: %d %s, want 200", ownCode, ownBody)
	}
}
