package api_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestSeatedOutsideHidesAKeyMadeInTheOtherOrganization: a person sits in
// two organizations. The admin of the first does not see a key that was
// made in the second, and cannot revoke it. The list and the graph are
// the two reads that ask seatedOutside.
func TestSeatedOutsideHidesAKeyMadeInTheOtherOrganization(t *testing.T) {
	ts, _, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"first","admin":{"username":"ada","password":"pw"}}`)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"second","admin":{"username":"bea","password":"pw"}}`)
	bea, _ := exchange(t, ts, `{"username":"bea","password":"pw","tenant":"second"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=second", bea, `{"username":"pat","password":"pat-pw"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat pat in the second organization: %d", resp.StatusCode)
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=second", bea, `{"username":"pat","kind":"api_key","label":"made-in-second"}`)
	keyID := mintedID(t, resp)
	if keyID == "" {
		t.Fatal("the second organization minted no key")
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=first", `{"username":"pat"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat pat in the first organization: %d", resp.StatusCode)
	}

	ada, _ := exchange(t, ts, `{"username":"ada","password":"pw","tenant":"first"}`, http.StatusOK)
	list := readOK(t, call(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?username=pat&tenant=first", ada, ""))
	if strings.Contains(list, "made-in-second") {
		t.Fatalf("the first organization lists a key made in the second\n%s", list)
	}

	graph := readOK(t, call(t, ts, http.MethodGet, "/api/v1/tenant/graph?tenant=first", ada, ""))
	if strings.Contains(graph, "made-in-second") {
		t.Fatalf("the first organization's graph shows a key made in the second\n%s", graph)
	}

	resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+keyID+"?username=pat&tenant=first", ada, "")
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("revoke of a key made in the second organization: %d %s, want 403", resp.StatusCode, b)
	}

	still := readOK(t, call(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?username=pat&tenant=second", bea, ""))
	if !strings.Contains(still, "made-in-second") {
		t.Fatalf("the key is gone from the organization that made it\n%s", still)
	}
}

// TestSeatedOutsideShowsEveryKeyOfASingleSeat: a person with one seat
// keeps every key visible to that organization's admin, including a key
// with no tenant stamp. seatedOutside is what leaves that key in the list.
func TestSeatedOutsideShowsEveryKeyOfASingleSeat(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"only","admin":{"username":"ada","password":"pw"}}`)
	ada, _ := exchange(t, ts, `{"username":"ada","password":"pw","tenant":"only"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members?tenant=only", ada, `{"username":"sam","password":"sam-pw"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat sam: %d", resp.StatusCode)
	}

	resp := call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators?tenant=only", ada, `{"username":"sam","kind":"api_key","label":"made-here"}`)
	if mintedID(t, resp) == "" {
		t.Fatal("the organization minted no key")
	}

	sam := ids.identities["sam"]
	if sam.ID == "" {
		t.Fatal("sam has no identity")
	}

	if _, err := ids.AddAuthenticator(context.Background(), sam.ID, "api_key", "", "legacy-material", "sk_leg", "legacy", nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	list := readOK(t, call(t, ts, http.MethodGet, "/api/v1/tenant/authenticators?username=sam&tenant=only", ada, ""))
	for _, label := range []string{"made-here", "legacy"} {
		if !strings.Contains(list, label) {
			t.Fatalf("the admin does not see %q\n%s", label, list)
		}
	}

	graph := readOK(t, call(t, ts, http.MethodGet, "/api/v1/tenant/graph?tenant=only", ada, ""))
	if !strings.Contains(graph, "legacy") {
		t.Fatalf("the graph hides the unstamped key\n%s", graph)
	}
}

func readOK(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d %s", resp.StatusCode, b)
	}

	return string(b)
}
