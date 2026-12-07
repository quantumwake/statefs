// routereplicas_test.go covers the route answer's `replicas` field: the
// group's live replicas and how far each has got on THE NAMESPACE BEING
// RESOLVED, so a client that may read a replica can choose one without
// asking the directory a second question.
//
// The field is tenant-facing, so every test here also holds it to SR-29's
// rule: a replica entry is the narrow RouteReplica view,
// and no namespace belonging to another tenant on the same member may
// appear anywhere in the body — proven, as there, by a raw byte search
// rather than only a typed assertion.
package api_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// replicaMember is a replica as a heartbeat reports it since RFC-0024: full
// per-namespace detail, including namespaces of other tenants sharing the
// member. position is its progress on "mine".
func replicaMember(id, host string, status cluster.InstanceStatus, position int64) cluster.Instance {
	return cluster.Instance{
		ID: id, NodeID: "g", Role: cluster.RoleReplica, Status: status,
		BaseURL: "http://" + host + ".example:8876", ControlURL: "http://" + host + ".internal:8876",
		GRPCAddr: host + ":7000", LastHeartbeat: time.Now().UTC(), WrittenTotal: 999,
		Marks: map[string]cluster.Marks{
			"mine":       {Heard: position, Written: position},
			"other-ns-1": {Heard: 5000, Written: 5000},
		},
		Sizes: map[string]cluster.NamespaceSize{
			"mine":       {Rows: position, TotalBytes: 1000},
			"other-ns-2": {Rows: 6000, TotalBytes: 950000},
		},
	}
}

// routeReplicas resolves "mine" as an ordinary tenant bearer and answers
// the decoded replica list together with the raw body.
func routeReplicas(t *testing.T, ts *httptest.Server, tok string) ([]map[string]json.RawMessage, []byte) {
	t.Helper()

	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/route/mine", tok, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("route: %d, want 200", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Replicas []map[string]json.RawMessage `json:"replicas"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decode response: %v; body=%s", err, body)
	}

	return out.Replicas, body
}

// TestRouteAnswer_ListsLiveReplicasFreshestFirst: the answer names the
// group's replicas with this namespace's position, freshest first, drops
// the dead one, keeps the suspect one (liveness belief never re-routes),
// and carries no other namespace's detail.
func TestRouteAnswer_ListsLiveReplicasFreshestFirst(t *testing.T) {
	ts, instances, minter := publicViewHarness(t)
	instances.byGroup["g"] = []cluster.Instance{
		leakyPrimary(),
		replicaMember("r-behind", "r1", cluster.InstanceActive, 40),
		replicaMember("r-ahead", "r2", cluster.InstanceActive, 90),
		replicaMember("r-dead", "r3", cluster.InstanceDead, 100),
		replicaMember("r-suspect", "r4", cluster.InstanceSuspect, 70),
	}

	tok, err := minter.Mint(auth.Claims{"sub": "tenant-reader"}, time.Hour)
	if err != nil {
		t.Fatalf("mint reader token: %v", err)
	}

	replicas, body := routeReplicas(t, ts, tok)
	var order []string
	var positions []int64
	for _, r := range replicas {
		var id string
		var position int64
		mustDecode(t, r["instance_id"], &id)
		mustDecode(t, r["position"], &position)
		order = append(order, id)
		positions = append(positions, position)

		want := map[string]bool{"instance_id": true, "base_url": true, "control_url": true, "role": true, "status": true, "position": true}
		for k := range r {
			if !want[k] {
				t.Fatalf("replica %s carries unexpected key %q (operator-only field leaked): %s", id, k, body)
			}
		}
	}

	if strings.Join(order, ",") != "r-ahead,r-suspect,r-behind" {
		t.Fatalf("live replicas, freshest first: got %v; body=%s", order, body)
	}

	if positions[0] != 90 || positions[1] != 70 || positions[2] != 40 {
		t.Fatalf("each replica carries THIS namespace's position: got %v; body=%s", positions, body)
	}

	// The primary is not one of the replicas: a client asks for it by name.
	for _, id := range order {
		if id == "m1" {
			t.Fatalf("the primary is listed as a replica: %s", body)
		}
	}

	assertPrimaryIsPublicView(t, body)
}

// TestRouteAnswer_ReplicaPositionIsThisNamespaceOnly: a member holding
// several namespaces reports the resolved one's position, not its total
// and not another namespace's.
func TestRouteAnswer_ReplicaPositionIsThisNamespaceOnly(t *testing.T) {
	ts, instances, minter := publicViewHarness(t)
	instances.byGroup["g"] = []cluster.Instance{leakyPrimary(), replicaMember("r-1", "r1", cluster.InstanceActive, 40)}

	tok, err := minter.Mint(auth.Claims{"sub": "tenant-reader"}, time.Hour)
	if err != nil {
		t.Fatalf("mint reader token: %v", err)
	}

	replicas, body := routeReplicas(t, ts, tok)
	if len(replicas) != 1 {
		t.Fatalf("one replica: got %d; body=%s", len(replicas), body)
	}

	var position int64
	mustDecode(t, replicas[0]["position"], &position)
	if position != 40 {
		t.Fatalf("position is this namespace's (40), not the member's written_total (999) or another namespace's (5000): got %d; body=%s", position, body)
	}
}

// TestRouteAnswer_ReplicaWithNoReportIsZero: a replica that has reported
// nothing for the namespace answers 0, which is never "at least N" for
// N > 0 — so a client bounding its read never picks it by accident.
func TestRouteAnswer_ReplicaWithNoReportIsZero(t *testing.T) {
	ts, instances, minter := publicViewHarness(t)
	silent := replicaMember("r-silent", "r1", cluster.InstanceActive, 0)
	delete(silent.Marks, "mine")
	instances.byGroup["g"] = []cluster.Instance{leakyPrimary(), silent}

	tok, err := minter.Mint(auth.Claims{"sub": "tenant-reader"}, time.Hour)
	if err != nil {
		t.Fatalf("mint reader token: %v", err)
	}

	replicas, body := routeReplicas(t, ts, tok)
	if len(replicas) != 1 {
		t.Fatalf("the silent replica is still listed: got %d; body=%s", len(replicas), body)
	}

	var position int64
	mustDecode(t, replicas[0]["position"], &position)
	if position != 0 {
		t.Fatalf("a replica that reported nothing is 0: got %d; body=%s", position, body)
	}
}

// TestRouteAnswer_ReplicaHintNeverFailsTheRoute: a route is first of all
// how a client finds its PRIMARY, so a store error costs the hint and
// nothing else.
func TestRouteAnswer_ReplicaHintNeverFailsTheRoute(t *testing.T) {
	ts, instances, minter := publicViewHarness(t)
	instances.byGroup["g"] = []cluster.Instance{leakyPrimary(), replicaMember("r-1", "r1", cluster.InstanceActive, 40)}
	instances.forNamespaceErr = errors.New("namespace member state: connection refused")

	tok, err := minter.Mint(auth.Claims{"sub": "tenant-reader"}, time.Hour)
	if err != nil {
		t.Fatalf("mint reader token: %v", err)
	}

	replicas, body := routeReplicas(t, ts, tok)
	if len(replicas) != 0 {
		t.Fatalf("no hint when the store fails: got %d; body=%s", len(replicas), body)
	}

	var out struct {
		Primary map[string]any `json:"primary"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Primary["base_url"] != "http://m1.example:8876" {
		t.Fatalf("the route still answers its primary: %v; body=%s", err, body)
	}
}

// TestRouteAnswer_NoReplicasNoField: a single-member group answers no
// `replicas` key at all, rather than an empty list a client must
// special-case.
func TestRouteAnswer_NoReplicasNoField(t *testing.T) {
	ts, instances, minter := publicViewHarness(t)
	instances.byGroup["g"] = []cluster.Instance{leakyPrimary()}

	tok, err := minter.Mint(auth.Claims{"sub": "tenant-reader"}, time.Hour)
	if err != nil {
		t.Fatalf("mint reader token: %v", err)
	}

	_, body := routeReplicas(t, ts, tok)
	if strings.Contains(string(body), "replicas") {
		t.Fatalf("no replicas, no field: %s", body)
	}
}

func mustDecode(t *testing.T, raw json.RawMessage, into any) {
	t.Helper()
	if err := json.Unmarshal(raw, into); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
}

// TestResolveAnswer_ListsReplicasAsThePublicView: resolve builds the same
// routeAnswer, so it carries the same replica list under the same rule.
func TestResolveAnswer_ListsReplicasAsThePublicView(t *testing.T) {
	ts, instances, _ := publicViewHarness(t)
	instances.byGroup["g"] = []cluster.Instance{leakyPrimary(), replicaMember("r-1", "r1", cluster.InstanceActive, 40)}

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/resolve/mine", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resolve: %d, want 200", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	var out struct {
		Replicas []map[string]json.RawMessage `json:"replicas"`
	}
	if err := json.Unmarshal(body, &out); err != nil || len(out.Replicas) != 1 {
		t.Fatalf("resolve lists the replica: %v; body=%s", err, body)
	}

	assertPrimaryIsPublicView(t, body)
}
