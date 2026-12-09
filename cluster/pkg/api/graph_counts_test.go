package api_test

import (
	"net/http"
	"testing"
)

// TestGraphNamespaceCountIsWhatTheSeatCanOpen: the graph's namespace_count
// for an ordinary member is the namespaces that member can open (the same
// set its namespace search lists), never the tenant's total. Reported from
// the console: a member saw "12 namespaces" with one shared namespace in
// the list. An admin's count stays the whole tenant.
func TestGraphNamespaceCountIsWhatTheSeatCanOpen(t *testing.T) {
	ts, _, _ := identityHarness(t)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","admin":{"username":"alice","password":"s3cret"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant create: %d", resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"bob","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat bob: %d", resp.StatusCode)
	}

	bob, _ := exchange(t, ts, `{"username":"bob","password":"hunter2"}`, http.StatusOK)

	// alice owns three namespaces and shares one with bob.
	for _, ns := range []string{"a-one", "a-two", "a-three"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", alice, `{"namespace":"`+ns+`","display_name":"`+ns+`"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("create %s: %d", ns, resp.StatusCode)
		}
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants", alice, `{"username":"bob","namespace":"a-two","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant: %d", resp.StatusCode)
	}

	count := func(tok string) int {
		t.Helper()
		var g struct {
			NamespaceCount int `json:"namespace_count"`
		}
		resp := call(t, ts, http.MethodGet, "/api/v1/tenant/graph", tok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("graph: %d", resp.StatusCode)
		}

		decode(t, resp, &g)
		return g.NamespaceCount
	}

	listed := func(tok string) int {
		t.Helper()
		var page struct {
			Namespaces []map[string]any `json:"namespaces"`
		}
		decode(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=", tok, ""), &page)
		return len(page.Namespaces)
	}

	if got := count(alice); got != 3 {
		t.Fatalf("admin namespace_count = %d, want 3 (the tenant)", got)
	}

	if got, want := count(bob), listed(bob); got != 1 || got != want {
		t.Fatalf("member namespace_count = %d, search lists %d; want 1 for both (only the shared one)", got, want)
	}

	// bob's own namespace counts too.
	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"b-own","display_name":"b-own"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("bob create: %d", resp.StatusCode)
	}

	if got := count(bob); got != 2 {
		t.Fatalf("member namespace_count after creating one = %d, want 2", got)
	}

	if got := count(alice); got != 4 {
		t.Fatalf("admin namespace_count = %d, want 4", got)
	}
}
