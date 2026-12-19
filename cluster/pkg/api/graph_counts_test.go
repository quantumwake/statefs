package api_test

import (
	"net/http"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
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

// TestGraphOmitsDirectNone is MX-3. A direct none names a namespace the
// seat cannot open. The graph drops that edge and the team grant the
// none hides. A direct read stays, and a team grant beside it stays.
// The grant list still returns the none row. Counts have no none key.
func TestGraphOmitsDirectNone(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","admin":{"username":"alice","password":"s3cret"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant create: %d", resp.StatusCode)
	}

	aliceTok, _ := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", aliceTok, `{"username":"bob","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat bob: %d", resp.StatusCode)
	}

	bobTok, _ := exchange(t, ts, `{"username":"bob","password":"hunter2"}`, http.StatusOK)
	for _, ns := range []string{"hidden", "shared", "solo"} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", aliceTok, `{"namespace":"`+ns+`","display_name":"`+ns+`"}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("create %s: %d", ns, resp.StatusCode)
		}
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants", aliceTok, `{"username":"bob","namespace":"shared","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant read: %d", resp.StatusCode)
	}

	alice, ok := ids.seatByUsername("alice")
	if !ok {
		t.Fatal("no alice")
	}

	bob, ok := ids.seatByUsername("bob")
	if !ok {
		t.Fatal("no bob")
	}

	ids.grants[bob.ID+"|hidden"] = cluster.GrantNone
	ids.grants[bob.ID+"|solo"] = cluster.GrantNone
	writers := ids.addTeam(alice.TenantID, "writers", bob.ID)
	ids.grantTeam(writers, "hidden", cluster.GrantWrite, nil, 0)
	ids.grantTeam(writers, "shared", cluster.GrantRead, nil, 0)

	type edge struct {
		Namespace string `json:"namespace"`
		Access    string `json:"access"`
		Source    string `json:"source"`
		Username  string `json:"username"`
	}
	type graphBody struct {
		Grants        []edge                    `json:"grants"`
		GrantedCounts map[string]map[string]int `json:"granted_counts"`
	}
	load := func(tok string) graphBody {
		t.Helper()
		resp := call(t, ts, http.MethodGet, "/api/v1/tenant/graph", tok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("graph: %d", resp.StatusCode)
		}

		var g graphBody
		decode(t, resp, &g)
		return g
	}
	names := func(edges []edge) map[string][]string {
		out := map[string][]string{}
		for _, e := range edges {
			if e.Username != "bob" {
				continue
			}

			if e.Access == cluster.GrantNone || e.Access == "" {
				t.Fatalf("graph edge access %q on %s", e.Access, e.Namespace)
			}

			out[e.Namespace] = append(out[e.Namespace], e.Source)
		}

		return out
	}

	for _, tok := range []string{bobTok, aliceTok} {
		got := names(load(tok).Grants)
		if _, hidden := got["hidden"]; hidden {
			t.Fatalf("graph names hidden: %v", got)
		}

		if _, solo := got["solo"]; solo {
			t.Fatalf("graph names solo: %v", got)
		}

		shared := map[string]bool{}
		for _, source := range got["shared"] {
			shared[source] = true
		}

		if !shared[cluster.GrantSourceDirect] || !shared["writers"] || len(got["shared"]) != 2 {
			t.Fatalf("shared edges %v, want direct and writers", got["shared"])
		}
	}

	bobGraph := load(bobTok)
	counts := bobGraph.GrantedCounts[bob.ID]
	if _, ok := counts[cluster.GrantNone]; ok || counts[""] != 0 {
		t.Fatalf("bob counts %v", counts)
	}

	if counts[cluster.GrantRead] != 1 || counts[cluster.GrantWrite] != 0 {
		t.Fatalf("bob counts %v, want one read", counts)
	}

	var listed struct {
		Grants []edge `json:"grants"`
	}
	decode(t, call(t, ts, http.MethodGet, "/api/v1/tenant/grants", aliceTok, ""), &listed)
	var noneRow, teamRow bool
	for _, e := range listed.Grants {
		if e.Username == "bob" && e.Namespace == "hidden" && e.Access == cluster.GrantNone && e.Source == cluster.GrantSourceDirect {
			noneRow = true
		}

		if e.Username == "bob" && e.Namespace == "hidden" && e.Source == "writers" {
			teamRow = true
		}
	}

	if !noneRow || !teamRow {
		t.Fatalf("grant list lost the none path: %+v", listed.Grants)
	}
}
