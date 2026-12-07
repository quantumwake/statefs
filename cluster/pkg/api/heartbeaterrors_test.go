package api_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestInstanceHeartbeat_StoreErrorIs503NotReregister pins STAB-REP-1: the
// member answers a heartbeat 404 by demoting itself and re-registering as a
// REPLICA, so a 404 must mean exactly "the directory does not know you". A
// transient store error — one managed-Postgres blip, shared by every group
// — must be a 503 the member treats as silence, or the whole fleet's
// primaries depose themselves at once.
func TestInstanceHeartbeat_StoreErrorIs503NotReregister(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{{ID: "default.g-0", NodeID: "g", Status: cluster.InstanceActive}}

	// The store fails the way postgres.Store wraps it: a plain error, not
	// ErrNodeNotFound.
	instances.mu.Lock()
	instances.hbErr = errors.New("heartbeat instance: pq: connection reset by peer")
	instances.mu.Unlock()

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat", `{"written_total":10}`)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("heartbeat during a store failure: %d, want 503 (a 404 would depose a healthy primary)", resp.StatusCode)
	}

	// Once the store answers again, the same instance is served.
	instances.mu.Lock()
	instances.hbErr = nil
	instances.mu.Unlock()
	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat", `{"written_total":11}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat after the store recovered: %d, want 200", resp.StatusCode)
	}

	// And an instance the directory truly does not know is still the 404
	// that means re-register.
	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/ghost/heartbeat", `{"written_total":1}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown instance: %d, want 404", resp.StatusCode)
	}
}
