package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/pkg/resources"
)

// TestInstanceHeartbeat_OOMKillReachesTheEventsFeed proves the wiring
// resourceevents_internal_test.go's unit tests don't touch: a real POST
// .../instances/{id}/heartbeat carrying a resources block with a risen
// memory_oom_kills lands an event GET /api/v1/cluster/events can see
// (RFC-0020 amendment §14) — the first heartbeat (no previous reading)
// must not emit, and the ack must still come back 200 either way.
func TestInstanceHeartbeat_OOMKillReachesTheEventsFeed(t *testing.T) {
	ts, _, instances := indexHarness(t)
	// The member must belong to a group: the event a rise earns is FILED
	// under the group (Event.Node), with the instance named in the message,
	// because the console's event filter offers group ids (RFC-0020
	// amendment §14.6's event rule).
	instances.byGroup["g"] = []cluster.Instance{{ID: "default.g-0", NodeID: "g", Status: cluster.InstanceActive}}

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat",
		`{"written_total":1,"resources":{"sampled_at":"2026-09-14T00:00:00Z","platform":"linux","memory_oom_kills":1}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first heartbeat: %d, want 200", resp.StatusCode)
	}

	var events []api.Event
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/events", ""), &events)
	for _, ev := range events {
		if ev.Kind == "memory_oom_kill" {
			t.Fatalf("first-ever reading emitted an event: %+v (want none — no previous count to compare against)", ev)
		}
	}

	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat",
		`{"written_total":1,"resources":{"sampled_at":"2026-09-14T00:00:02Z","platform":"linux","memory_oom_kills":2}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second heartbeat: %d, want 200", resp.StatusCode)
	}

	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/events", ""), &events)
	found := false
	for _, ev := range events {
		if ev.Kind != "memory_oom_kill" {
			continue
		}

		found = true
		want := "member default.g-0 OOM-killed 1 time(s)"
		if ev.Level != "error" || ev.Node != "g" || ev.Message != want {
			t.Fatalf("oom event = %+v, want level=error node=g (the GROUP, which the console's filter offers) message=%q", ev, want)
		}
	}

	if !found {
		t.Fatalf("a rise in memory_oom_kills (1 -> 2) produced no memory_oom_kill event: %+v", events)
	}
}

// TestInstanceHeartbeat_OOMKillBaselineSurvivesAcrossReplicas proves the
// OOM-kill baseline survives across directory replicas: a deployment can
// run two behind one store, and a member's heartbeats can land on either
// one. Two independent api.Server
// instances (simulating the two replicas) share ONE fakeInstances (the
// fake store, mirroring postgres.Store's own read-back-the-previous-row
// contract) — the FIRST heartbeat (no previous reading) lands on replica
// A, and the SECOND (the rise) lands on replica B. Comparing against the
// row's own baseline, not either replica's own memory, earns exactly ONE
// event for the one genuine rise — not zero (each replica's own tracker
// seeing only half the story) and not two (each replica independently
// detecting its own "first" rise).
func TestInstanceHeartbeat_OOMKillBaselineSurvivesAcrossReplicas(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	store := &fakeInstances{byGroup: map[string][]cluster.Instance{
		"g": {{ID: "default.g-0", NodeID: "g", Status: cluster.InstanceActive}},
	}}

	newReplica := func() *httptest.Server {
		srv := api.New(router, reg, dir, "op-token", discard())
		srv.AllowPrivateNodes = true
		srv.WithInstances(store)
		srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
		ts := httptest.NewServer(srv.Handler())
		t.Cleanup(ts.Close)
		return ts
	}

	replicaA := newReplica()
	replicaB := newReplica()

	if err := reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive}); err != nil {
		t.Fatalf("register node: %v", err)
	}

	// First heartbeat (a first reading — no previous block yet) lands on
	// replica A.
	resp := opCall(t, replicaA, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat",
		`{"written_total":1,"resources":{"sampled_at":"2026-09-14T00:00:00Z","platform":"linux","memory_oom_kills":1}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first heartbeat (replica A): %d, want 200", resp.StatusCode)
	}

	// Second heartbeat — the rise, 1 -> 2 — lands on replica B instead.
	// Replica B has never seen this instance before in ITS OWN memory; the
	// shared store is what gives it the correct baseline.
	resp = opCall(t, replicaB, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat",
		`{"written_total":1,"resources":{"sampled_at":"2026-09-14T00:00:02Z","platform":"linux","memory_oom_kills":2}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second heartbeat (replica B): %d, want 200", resp.StatusCode)
	}

	// Each replica owns its own event feed; the claim is about the TOTAL
	// count of memory_oom_kill events recorded across both.
	var total int
	for _, ts := range []*httptest.Server{replicaA, replicaB} {
		var events []api.Event
		decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/events", ""), &events)
		for _, ev := range events {
			if ev.Kind == "memory_oom_kill" {
				total++
			}
		}
	}

	if total != 1 {
		t.Fatalf("total memory_oom_kill events across both replicas = %d, want exactly 1", total)
	}
}

// TestFakeInstances_StaleHeartbeatKeepsResourcesBlock proves the fake
// store mirrors postgres.Store's COALESCE($12, t.resources_json) fix: a
// heartbeat whose resources block is nil (node/loops.go's freshResources
// drops a stale sample rather than send it) must not blank the STORED
// block, or the next heartbeat's comparison has no baseline and a rise
// spanning the stale gap (an OOM kill that happened while the collector
// was wedged) goes unreported.
func TestFakeInstances_StaleHeartbeatKeepsResourcesBlock(t *testing.T) {
	instances := &fakeInstances{byGroup: map[string][]cluster.Instance{
		"g": {{ID: "default.g-0", NodeID: "g", Status: cluster.InstanceActive}},
	}}
	ctx := context.Background()

	oomKills := func(n int64) *resources.Resources { return &resources.Resources{MemoryOOMKills: &n} }

	// First heartbeat stores oom_kills=1.
	if _, _, err := instances.HeartbeatInstance(ctx, "default.g-0", cluster.Heartbeat{WrittenTotal: 1, Seq: 1, Resources: oomKills(1)}); err != nil {
		t.Fatalf("first heartbeat: %v", err)
	}

	// A stale heartbeat carries no resources block at all.
	_, observed, err := instances.HeartbeatInstance(ctx, "default.g-0", cluster.Heartbeat{WrittenTotal: 2, Seq: 2})
	if err != nil {
		t.Fatalf("stale heartbeat: %v", err)
	}

	if previous := observed.PreviousResources; previous == nil || previous.MemoryOOMKills == nil || *previous.MemoryOOMKills != 1 {
		t.Fatalf("previous resources on the stale heartbeat = %+v, want memory_oom_kills=1 (the first heartbeat's block)", previous)
	}

	// The FOLLOWING present heartbeat must compare against the block the
	// stale heartbeat left untouched (oom_kills=1), not nil.
	_, observed, err = instances.HeartbeatInstance(ctx, "default.g-0", cluster.Heartbeat{WrittenTotal: 3, Seq: 3, Resources: oomKills(2)})
	if err != nil {
		t.Fatalf("following heartbeat: %v", err)
	}

	if previous := observed.PreviousResources; previous == nil || previous.MemoryOOMKills == nil || *previous.MemoryOOMKills != 1 {
		t.Fatalf("previous resources after the stale gap = %+v, want memory_oom_kills=1 (the block survived the blockless heartbeat)", previous)
	}
}
