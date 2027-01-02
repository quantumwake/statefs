package api_test

// A namespace of another organization answers as a namespace that is not
// pinned. A name seated only in another organization answers as a name
// that does not exist. The two answers are the same status and the same
// body.

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func answerOf(t *testing.T, ts *httptest.Server, method, path, tok, body string) (int, []byte) {
	t.Helper()
	resp := call(t, ts, method, path, tok, body)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}

	return resp.StatusCode, raw
}

func sameAnswer(t *testing.T, method, path string, missing, foreign []byte, missingCode, foreignCode int) {
	t.Helper()
	if missingCode != http.StatusNotFound || foreignCode != http.StatusNotFound || !bytes.Equal(missing, foreign) {
		t.Fatalf("%s %s: missing %d %s, other organization %d %s", method, path, missingCode, missing, foreignCode, foreign)
	}
}

func TestAbsentAnswerMatchesAnotherOrganization(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"s3cret"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"pw"}}`)
	alice, _ := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	mallory, _ := exchange(t, ts, `{"username":"mallory","password":"pw"}`, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", alice, `{"namespace":"orders"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create orders: %d", resp.StatusCode)
	}
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", mallory, `{"namespace":"theirs"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create theirs: %d", resp.StatusCode)
	}
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"bob","password":"pw"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat bob: %d", resp.StatusCode)
	}

	routes := []struct {
		method, path, body string
	}{
		{http.MethodGet, "/auth/ticket?ns=%s&verbs=read", ""},
		{http.MethodPatch, "/api/v1/cluster/namespaces/%s", `{"scope":{"note":"x"}}`},
		{http.MethodPost, "/api/v1/cluster/namespaces/%s/durability", `{"mode":"async"}`},
		{http.MethodPost, "/api/v1/cluster/namespaces/%s/cordon", ""},
		{http.MethodPost, "/api/v1/cluster/namespaces/%s/uncordon", ""},
		{http.MethodDelete, "/api/v1/cluster/namespaces/%s", ""},
		{http.MethodPost, "/api/v1/cluster/namespaces/%s/restore", ""},
		{http.MethodPost, "/api/v1/cluster/namespaces/%s/purge", `{}`},
		{http.MethodPatch, "/api/v1/cluster/namespaces/%s/indexes", `{"indexes":[]}`},
		{http.MethodPost, "/api/v1/cluster/namespaces/%s/indexes", `{"name":"by_k","type":"btree","column":"k"}`},
		{http.MethodDelete, "/api/v1/cluster/namespaces/%s/indexes/by_k", ""},
		{http.MethodPost, "/api/v1/cluster/namespaces/%s/indexes/by_k/rebuild", ""},
	}

	for _, rt := range routes {
		missCode, missBody := answerOf(t, ts, rt.method, fmt.Sprintf(rt.path, "missing"), alice, rt.body)
		otherCode, otherBody := answerOf(t, ts, rt.method, fmt.Sprintf(rt.path, "theirs"), alice, rt.body)
		sameAnswer(t, rt.method, rt.path, missBody, otherBody, missCode, otherCode)
	}

	ownCode, _ := answerOf(t, ts, http.MethodGet, "/auth/ticket?ns=orders&verbs=read", alice, "")
	if ownCode != http.StatusOK {
		t.Fatalf("ticket on orders: %d, want 200", ownCode)
	}

	nobodyCode, nobodyBody := answerOf(t, ts, http.MethodDelete, "/api/v1/tenant/members/nobody", alice, "")
	malloryCode, malloryBody := answerOf(t, ts, http.MethodDelete, "/api/v1/tenant/members/mallory", alice, "")
	sameAnswer(t, http.MethodDelete, "/api/v1/tenant/members/{name}", nobodyBody, malloryBody, nobodyCode, malloryCode)
	if !bytes.Contains(nobodyBody, []byte("unknown identity")) {
		t.Fatalf("member answer %s, want unknown identity", nobodyBody)
	}

	if resp := call(t, ts, http.MethodDelete, "/api/v1/tenant/members/bob", alice, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete bob: %d, want 200", resp.StatusCode)
	}
}
