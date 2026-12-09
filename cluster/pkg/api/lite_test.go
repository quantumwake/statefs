package api_test

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestRouteAnswer_TakesThePrimaryLite pins PERF-1:
// the route answer keeps five scalars of the primary, so it must read the
// primary's row alone and never pay for the group's O(namespaces)
// per-namespace merge. The answer itself is unchanged.
func TestRouteAnswer_TakesThePrimaryLite(t *testing.T) {
	ts, instances, minter := publicViewHarness(t)
	instances.byGroup["g"] = []cluster.Instance{leakyPrimary()}

	tok, err := minter.Mint(auth.Claims{"sub": "tenant-reader"}, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/route/mine", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("route: %d, want 200", resp.StatusCode)
	}
	body, _ := io.ReadAll(resp.Body)

	instances.mu.Lock()
	full, lite := instances.primaryOfCalls, instances.primaryOfLiteCalls
	instances.mu.Unlock()
	if lite != 1 || full != 0 {
		t.Fatalf("route answer read the primary: lite=%d full=%d; want lite once and never the O(namespaces) full read", lite, full)
	}

	var out struct {
		Primary map[string]any `json:"primary"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Primary["base_url"] != "http://m1.example:8876" {
		t.Fatalf("the route still answers its primary from the lite read: %v; body=%s", err, body)
	}
	assertPrimaryIsPublicView(t, body)
}

// TestGroupInstances_LiteUnlessLeaderless pins PERF-2's other half: the
// console's two-second group view reads only the rows' scalars, so with a
// live primary it takes the lite listing and nothing else; the one reader
// that needs per-namespace marks — the D4-13 promotion-blocked facts —
// only exists when the group is leaderless, and that is the only case
// that pays for the full merge.
func TestGroupInstances_LiteUnlessLeaderless(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{
		{ID: "g-0", NodeID: "g", Role: cluster.RolePrimary, Status: cluster.InstanceActive, BaseURL: "http://g0"},
		{ID: "g-1", NodeID: "g", Role: cluster.RoleReplica, Status: cluster.InstanceActive, BaseURL: "http://g1"},
	}

	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/groups/g/instances", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("group view: %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	instances.mu.Lock()
	lite, full := instances.byGroupLiteCalls, instances.byGroupCalls["g"]
	instances.mu.Unlock()
	if lite != 1 || full != 0 {
		t.Fatalf("with a live primary the group view took lite=%d full=%d listings; want the lite one alone", lite, full)
	}

	// Leaderless: the lite read shows no live primary, so the full one
	// follows — once — for the floor facts.
	instances.byGroup["g"][0].Status = cluster.InstanceDead
	resp = opCall(t, ts, http.MethodGet, "/api/v1/cluster/groups/g/instances", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("leaderless group view: %d, want 200", resp.StatusCode)
	}
	resp.Body.Close()
	instances.mu.Lock()
	lite, full = instances.byGroupLiteCalls, instances.byGroupCalls["g"]
	instances.mu.Unlock()
	if lite != 2 || full != 1 {
		t.Fatalf("leaderless: lite=%d full=%d; want the lite read first and exactly one full read behind it", lite, full)
	}
}

// TestRouteAnswer_BaseURLFollowsTheLivePrimary pins a fixed defect: the node
// row keeps the URL of whichever member registered last, even after that
// member has left, so the route's base_url is the live primary's. With no
// live primary the row is all there is, and it is answered as before.
func TestRouteAnswer_BaseURLFollowsTheLivePrimary(t *testing.T) {
	ts, instances, minter := publicViewHarness(t)
	tok, err := minter.Mint(auth.Claims{"sub": "tenant-reader"}, time.Hour)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	baseURL := func() string {
		t.Helper()
		resp := call(t, ts, http.MethodGet, "/api/v1/cluster/route/mine", tok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("route: %d, want 200", resp.StatusCode)
		}
		var out struct {
			BaseURL string `json:"base_url"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.BaseURL
	}

	// The node row says http://g:1 (a member that has since gone); the
	// primary is m1.
	if got := baseURL(); got != "http://m1.example:8876" {
		t.Fatalf("base_url = %q with a live primary, want the primary's http://m1.example:8876", got)
	}

	dead := leakyPrimary()
	dead.Status = cluster.InstanceDead
	instances.mu.Lock()
	instances.primary["g"] = dead
	instances.mu.Unlock()
	if got := baseURL(); got != "http://g:1" {
		t.Fatalf("base_url = %q with the primary DEAD, want the node row's http://g:1", got)
	}

	// A live primary that registered no URL is no address at all; the
	// answer keeps the row rather than an empty base_url.
	blank := leakyPrimary()
	blank.BaseURL = ""
	instances.mu.Lock()
	instances.primary["g"] = blank
	instances.mu.Unlock()
	if got := baseURL(); got != "http://g:1" {
		t.Fatalf("base_url = %q with the primary's URL empty, want the node row's http://g:1", got)
	}
}
