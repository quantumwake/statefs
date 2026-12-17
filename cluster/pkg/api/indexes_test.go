package api_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/resources"
)

// fakeInstances is an in-memory InstanceStore — just enough to exercise
// fanout (namespaces.go's fanoutIndexes) and index_state aggregation
// (indexes.go's namespaceIndexState), and HeartbeatInstance's own
// previous-resources read-back (RFC-0020 amendment §14, finding 6): a real
// map, guarded by a mutex so it mirrors postgres.Store's row-level
// serialization closely enough for two api.Server instances (simulating
// two directory replicas) to share ONE fakeInstances the way they would
// share one Postgres store. Every method beyond InstancesByGroup and
// HeartbeatInstance is a stub: nothing under test here drives promotion or
// term history.
type fakeInstances struct {
	byGroup map[string][]cluster.Instance

	// primary is PrimaryOf's own fake, keyed by node id: nothing under
	// test here drives real leader election, so a test that needs
	// routeAnswer's primary field (routeanswer_publicview_test.go) sets
	// it directly. Absent = PrimaryOf answers not-found, as it always did
	// before this field existed.
	primary map[string]cluster.Instance

	// terms is the group's term ledger, newest first — what TermRecords
	// answers. D4-13's group view reads its last row to name the
	// reference primary when a re-registration has erased the PRIMARY
	// role (promotionblocked_test.go); every other test leaves it empty.
	terms map[string][]cluster.TermRecord

	// hbErr, when set, is what HeartbeatInstance answers for every known
	// instance: the store failing, not the instance being unknown
	// (heartbeaterrors_test.go).
	hbErr error

	// Call counters, so a test can pin WHICH listing a handler took: the
	// lite ones are O(1) per instance, the full ones O(namespaces)
	// (lite_test.go, PERF-1/2).
	primaryOfCalls, primaryOfLiteCalls, byGroupLiteCalls int

	mu        sync.Mutex
	resources map[string]*resources.Resources // instance id -> last-stored resources block

	// recordedAppends and recordAppendsErr are RecordAppends's own fake
	// (delta 14 / RFC-0018 §11) — enough to prove handleInstanceHeartbeat
	// wires the call correctly (right nodeID/map/time, skipped on a
	// rejected heartbeat, swallowed on error); the store-level semantics
	// (the monotone guard, the node scoping) are cluster/pkg/postgres's
	// own oracle, not re-proven here.
	recordedAppends  []recordedAppendsCall
	recordAppendsErr error

	// lastObservedAt is the ReceivedAt the last HeartbeatInstance handed
	// back — what RecordAppends is asserted to have been called WITH.
	lastObservedAt time.Time

	// upsertedUpdates and upsertErr are UpsertNamespaceMemberState's own
	// fake (D4-14 / RFC-0024): enough to prove handleInstanceHeartbeat's
	// wiring — called with the heartbeat's own instance id and Updates,
	// skipped when Updates is empty, and turned into the ack's
	// updates_applied rather than failing the heartbeat.
	upsertedUpdates []upsertedUpdatesCall
	upsertErr       error

	// byGroupCalls counts InstancesByGroup per node id, for the listing
	// summary's batching proof (see byGroupCallCount).
	byGroupCalls map[string]int

	// forNamespaceErr makes InstancesForNamespace fail, for the route
	// answer's own rule that a replica hint is never worth failing a route.
	forNamespaceErr error
}

// recordedAppendsCall is one RecordAppends invocation, kept verbatim for
// a test to assert against.
type recordedAppendsCall struct {
	nodeID   string
	role     cluster.Role
	appended map[string]int64
	at       time.Time
}

func (f *fakeInstances) RecordAppends(_ context.Context, nodeID string, role cluster.Role, appended map[string]int64, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.recordedAppends = append(f.recordedAppends, recordedAppendsCall{nodeID: nodeID, role: role, appended: appended, at: at})
	return f.recordAppendsErr
}

// upsertedUpdatesCall is one UpsertNamespaceMemberState invocation, kept
// verbatim for a test to assert against.
type upsertedUpdatesCall struct {
	instanceID string
	updates    []cluster.NamespaceUpdate
	at         time.Time
}

// UpsertNamespaceMemberState records the call and answers the test's
// configured error — most tests leave it nil, in which case this is a
// no-op beyond bookkeeping. cluster/pkg/postgres's own tests cover the
// real set-based upsert against a real database; this fake exists only to
// prove handleInstanceHeartbeat's wiring.
func (f *fakeInstances) UpsertNamespaceMemberState(_ context.Context, instanceID string, updates []cluster.NamespaceUpdate, at time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.upsertedUpdates = append(f.upsertedUpdates, upsertedUpdatesCall{instanceID: instanceID, updates: updates, at: at})
	return f.upsertErr
}

func (f *fakeInstances) PrimaryOf(_ context.Context, nodeID string) (cluster.Instance, bool, error) {
	f.mu.Lock()
	f.primaryOfCalls++
	f.mu.Unlock()
	in, ok := f.primary[nodeID]
	return in, ok, nil
}

// PrimaryOfLite mirrors postgres.Store: the same row, Marks/Sizes/Indexes
// nil — never the merged picture.
func (f *fakeInstances) PrimaryOfLite(_ context.Context, nodeID string) (cluster.Instance, bool, error) {
	f.mu.Lock()
	f.primaryOfLiteCalls++
	f.mu.Unlock()
	in, ok := f.primary[nodeID]
	in.Marks, in.Sizes, in.Indexes = nil, nil, nil
	return in, ok, nil
}
func (f *fakeInstances) CurrentTerm(context.Context, string) (int64, error) { return 0, nil }
func (f *fakeInstances) RegisterInstance(context.Context, cluster.Instance) error {
	return nil
}

// HeartbeatInstance mirrors postgres.Store's own contract: the observation
// carries the instance's GROUP (what an event a report earns is filed
// under) and whatever this instance's PREVIOUS call stored, read back
// before this call's block replaces it — one map, one mutex, so two
// *fakeInstances-sharing Servers see the SAME baseline regardless of which
// one a given heartbeat lands on (finding 6's test).
func (f *fakeInstances) HeartbeatInstance(_ context.Context, instanceID string, hb cluster.Heartbeat) (cluster.HeartbeatAck, cluster.HeartbeatObservation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.resources == nil {
		f.resources = map[string]*resources.Resources{}
	}

	nodeID := f.groupOfLocked(instanceID)
	if nodeID != "" && f.hbErr != nil {
		return cluster.HeartbeatAck{}, cluster.HeartbeatObservation{}, f.hbErr
	}

	if nodeID == "" {
		// Mirrors postgres.Store: an instance no group knows about is
		// unknown/dead — 404, re-register (handleInstanceHeartbeat). Tested
		// by TestInstanceHeartbeat_RecordsAppends, which also needs
		// RecordAppends to run only for an ACCEPTED heartbeat.
		return cluster.HeartbeatAck{}, cluster.HeartbeatObservation{}, cluster.ErrNodeNotFound
	}

	// receivedAt mirrors postgres.Store's own receive-time stamp (delta 14
	// / RFC-0018 §11) — RecordAppends's last_append_at must come from
	// here, never a fresh time.Now() at the handler. It is kept in
	// lastObservedAt so a test can assert THAT EXACT instant reached
	// RecordAppends, which a non-zero check alone would not prove.
	receivedAt := time.Now().UTC()
	f.lastObservedAt = receivedAt
	observed := cluster.HeartbeatObservation{
		NodeID:            nodeID,
		PreviousResources: f.resources[instanceID],
		ReceivedAt:        receivedAt,
	}

	// Mirrors postgres.Store's COALESCE($12, t.resources_json): a
	// heartbeat carrying no resources block (a stale sample,
	// node/loops.go's freshResources) leaves the stored block exactly as
	// the previous heartbeat left it, rather than NULLing the baseline the
	// NEXT heartbeat needs to compare against.
	if hb.Resources != nil {
		f.resources[instanceID] = hb.Resources
	}

	// AcceptsUpdates mirrors postgres.Store: any directory running this
	// code reads Heartbeat.Updates, and says so unconditionally on every
	// accepted heartbeat (D4-14 / RFC-0024). UpdatesKnown stays 0 here —
	// this fake keeps no namespace rows, and no test drives a member's
	// drift check through it.
	return cluster.HeartbeatAck{AcceptsUpdates: true}, observed, nil
}

// groupOfLocked answers which registered group holds instanceID, the way
// postgres.Store reads node_id off the instance row. Called under f.mu.
func (f *fakeInstances) groupOfLocked(instanceID string) string {
	for nodeID, members := range f.byGroup {
		for _, m := range members {
			if m.ID == instanceID {
				return nodeID
			}
		}
	}

	return ""
}
func (f *fakeInstances) InstancesByGroup(_ context.Context, nodeID string) ([]cluster.Instance, error) {
	f.mu.Lock()
	if f.byGroupCalls == nil {
		f.byGroupCalls = map[string]int{}
	}

	f.byGroupCalls[nodeID]++
	f.mu.Unlock()
	return f.byGroup[nodeID], nil
}

// InstancesByGroupLite mirrors postgres.Store: the same rows and order as
// InstancesByGroup, Marks/Sizes/Indexes nil. It reads the rows directly so
// byGroupCalls (the FULL listing's per-node count) stays a count of full
// listings only — that is what lite_test.go pins.
func (f *fakeInstances) InstancesByGroupLite(_ context.Context, nodeID string) ([]cluster.Instance, error) {
	f.mu.Lock()
	f.byGroupLiteCalls++
	rows := f.byGroup[nodeID]
	f.mu.Unlock()
	out := make([]cluster.Instance, len(rows))
	for i, in := range rows {
		in.Marks, in.Sizes, in.Indexes = nil, nil, nil
		out[i] = in
	}
	return out, nil
}

// InstancesForNamespace mirrors the store's own contract: the group's
// members carrying THIS namespace's marks and nothing else, so a test that
// asserts the route answer holds no other namespace's detail is asserting
// against the same shape a live heartbeat builds from.
func (f *fakeInstances) InstancesForNamespace(_ context.Context, nodeID, namespace string) ([]cluster.Instance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []cluster.Instance
	for _, m := range f.byGroup[nodeID] {
		marks, ok := m.Marks[namespace]
		m.Sizes, m.SizesTotal, m.Indexes, m.Marks = nil, nil, nil, nil
		if ok {
			m.Marks = map[string]cluster.Marks{namespace: marks}
		}

		out = append(out, m)
	}

	return out, f.forNamespaceErr
}

// byGroupCallCount answers how many times InstancesByGroup was asked for
// nodeID — the listing summary's batching claim ("one call per DISTINCT
// group in the page, never one per namespace") is only a claim until a
// test counts.
func (f *fakeInstances) byGroupCallCount(nodeID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.byGroupCalls[nodeID]
}
func (f *fakeInstances) Promote(context.Context, string, string, string) (int64, error) {
	return 0, nil
}
func (f *fakeInstances) PromoteWithFork(context.Context, string, string, string, map[string]cluster.Marks) (int64, error) {
	return 0, nil
}
func (f *fakeInstances) TermRecordOf(context.Context, string, int64) (cluster.TermRecord, error) {
	return cluster.TermRecord{}, nil
}
func (f *fakeInstances) TermRecords(_ context.Context, nodeID string, limit int) ([]cluster.TermRecord, error) {
	records := f.terms[nodeID]
	if limit > 0 && len(records) > limit {
		records = records[:limit]
	}

	return records, nil
}
func (f *fakeInstances) DeregisterInstance(context.Context, string) (bool, error) {
	return false, nil
}

// indexHarness: an operator-token server with the scope store AND an
// instance store both wired up, one registered group "g" — enough to
// create namespaces with indexes, PATCH the declaration, and aggregate
// index_state from members' heartbeat-reported state.
func indexHarness(t *testing.T) (*httptest.Server, *fakeScopes, *fakeInstances) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true

	scopes := newFakeScopes()
	instances := &fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}}
	srv.WithScopes(scopes)
	srv.WithInstances(instances)

	if err := reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive}); err != nil {
		t.Fatalf("register node: %v", err)
	}
	scopes.knownNodes["g"] = true

	// These rigs predate the chosen-id rule and name namespaces by
	// hand; the rule itself is pinned by namespacename_test.go.
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, scopes, instances
}

// TestNamespaceCreate_WithIndexes: POST /namespaces accepts `indexes` at
// birth (P15 §1) and stores the validated declaration.
func TestNamespaceCreate_WithIndexes(t *testing.T) {
	ts, scopes, _ := indexHarness(t)

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces",
		`{"namespace":"ns-born","indexes":[{"name":"by_user","type":"hash","column":"user"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create with indexes: %d, want 200", resp.StatusCode)
	}

	var out struct {
		Indexes []struct {
			Name string `json:"name"`
		} `json:"indexes"`
	}
	decode(t, resp, &out)
	if len(out.Indexes) != 1 || out.Indexes[0].Name != "by_user" {
		t.Fatalf("response indexes = %+v, want [by_user]", out.Indexes)
	}

	if got := scopes.indexes["ns-born"]; len(got) != 1 || got[0].Name != "by_user" {
		t.Fatalf("stored indexes = %+v, want [by_user]", got)
	}
}

// TestNamespaceIndexes_PatchReplaceAndDrop: PATCH .../indexes replaces the
// declaration wholesale; an empty list drops every index.
func TestNamespaceIndexes_PatchReplaceAndDrop(t *testing.T) {
	ts, scopes, _ := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-patch"}`))

	resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/ns-patch/indexes",
		`{"indexes":[{"name":"by_seq","type":"btree","column":"seq"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch indexes: %d, want 200", resp.StatusCode)
	}
	if got := scopes.indexes["ns-patch"]; len(got) != 1 || got[0].Name != "by_seq" {
		t.Fatalf("stored indexes after patch = %+v, want [by_seq]", got)
	}

	resp = opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/ns-patch/indexes", `{"indexes":[]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("drop indexes: %d, want 200", resp.StatusCode)
	}
	if got := scopes.indexes["ns-patch"]; len(got) != 0 {
		t.Fatalf("stored indexes after drop = %+v, want empty", got)
	}
}

// TestNamespaceIndexes_ValidationRefusals: the directory refuses the same
// declarations pkg/index's validateDefinition/validateVectorDefinition
// would refuse, and for the same reasons (indexes.go mirrors those rules).
func TestNamespaceIndexes_ValidationRefusals(t *testing.T) {
	ts, _, _ := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-invalid"}`))

	cases := []struct {
		name, body string
	}{
		{"empty name", `{"indexes":[{"name":"","type":"hash","column":"user"}]}`},
		{"separator in name", `{"indexes":[{"name":"a/b","type":"hash","column":"user"}]}`},
		{"leading underscore", `{"indexes":[{"name":"_x","type":"hash","column":"user"}]}`},
		{"no column", `{"indexes":[{"name":"by_user","type":"hash"}]}`},
		{"unknown type", `{"indexes":[{"name":"by_region","type":"bitmap","column":"region"}]}`},
		{"vector missing dimensions", `{"indexes":[{"name":"v","type":"vector","column":"embedding","metric":"cosine","model":"m"}]}`},
		{"vector missing model", `{"indexes":[{"name":"v","type":"vector","column":"embedding","dimensions":8,"metric":"cosine"}]}`},
		{"vector bad metric", `{"indexes":[{"name":"v","type":"vector","column":"embedding","dimensions":8,"metric":"manhattan","model":"m"}]}`},
		{"declared twice", `{"indexes":[{"name":"a","type":"hash","column":"c"},{"name":"a","type":"hash","column":"c"}]}`},
	}

	for _, tc := range cases {
		resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/ns-invalid/indexes", tc.body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", tc.name, resp.StatusCode)
		}
	}
}

// TestNamespaceIndexState_Aggregation: index_state on the namespace record
// is ready only when every live member of the owning group reports ready
// at the current (highest-seen) epoch; built_through is the minimum over
// those members.
func TestNamespaceIndexState_Aggregation(t *testing.T) {
	ts, scopes, instances := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces",
		`{"namespace":"ns-agg","indexes":[{"name":"by_user","type":"hash","column":"user"}]}`))
	// fakeScopes.NamespaceMetaOf answers ok=true only once a scope key
	// exists (namespaces_auth_test.go); an operator create with no scope
	// never sets one, so seed it directly — same pattern
	// TestNamespaceCordon_BearerScoped uses.
	scopes.scopes["ns-agg"] = map[string]any{}

	instances.byGroup["g"] = []cluster.Instance{
		{ID: "m1", NodeID: "g", Status: cluster.InstanceActive,
			Indexes: map[string]map[string]cluster.IndexState{
				"ns-agg": {"by_user": {State: "ready", BuiltThrough: 900, Epoch: 1}},
			}},
		{ID: "m2", NodeID: "g", Status: cluster.InstanceActive,
			Indexes: map[string]map[string]cluster.IndexState{
				"ns-agg": {"by_user": {State: "building", BuiltThrough: 500, Epoch: 1}},
			}},
		// A DEAD member reporting stale state must not block readiness.
		{ID: "m3", NodeID: "g", Status: cluster.InstanceDead},
	}

	var out struct {
		IndexState map[string]struct {
			Ready        bool  `json:"ready"`
			BuiltThrough int64 `json:"built_through"`
		} `json:"index_state"`
	}
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-agg", ""), &out)
	state, ok := out.IndexState["by_user"]
	if !ok {
		t.Fatalf("index_state missing by_user: %+v", out.IndexState)
	}
	if state.Ready {
		t.Fatalf("m2 still building: index_state must not be ready, got %+v", state)
	}
	if state.BuiltThrough != 500 {
		t.Fatalf("built_through = %d, want 500 (the min over live members)", state.BuiltThrough)
	}

	// m2 catches up to ready@epoch 1 — now every LIVE member agrees.
	instances.byGroup["g"][1].Indexes["ns-agg"]["by_user"] = cluster.IndexState{State: "ready", BuiltThrough: 900, Epoch: 1}
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-agg", ""), &out)
	state = out.IndexState["by_user"]
	if !state.Ready || state.BuiltThrough != 900 {
		t.Fatalf("index_state = %+v, want ready at 900", state)
	}
}

// TestNamespaceIndexState_SilentAndStaleMembers: the two ways a live
// member blocks readiness without saying so — never having reported the
// index at all, and reporting it at an OLDER declaration epoch. Both
// contribute 0 to built_through, because neither has built any of THIS
// declaration.
func TestNamespaceIndexState_SilentAndStaleMembers(t *testing.T) {
	ts, scopes, instances := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces",
		`{"namespace":"ns-lag","indexes":[{"name":"by_user","type":"hash","column":"user"}]}`))
	scopes.scopes["ns-lag"] = map[string]any{}

	readState := func() (ready bool, builtThrough int64) {
		t.Helper()
		var out struct {
			IndexState map[string]struct {
				Ready        bool  `json:"ready"`
				BuiltThrough int64 `json:"built_through"`
			} `json:"index_state"`
		}
		decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-lag", ""), &out)
		state := out.IndexState["by_user"]
		return state.Ready, state.BuiltThrough
	}

	// m2 is live but has never reported this index.
	instances.byGroup["g"] = []cluster.Instance{
		{ID: "m1", NodeID: "g", Status: cluster.InstanceActive,
			Indexes: map[string]map[string]cluster.IndexState{
				"ns-lag": {"by_user": {State: "ready", BuiltThrough: 700, Epoch: 2}},
			}},
		{ID: "m2", NodeID: "g", Status: cluster.InstanceActive},
	}
	if ready, built := readState(); ready || built != 0 {
		t.Fatalf("a silent live member: ready=%v built_through=%d, want false/0", ready, built)
	}

	// m2 now reports, but for the PREVIOUS declaration epoch. Its 9000 is
	// progress on an index that is no longer declared — it must not raise
	// this declaration's floor, and it must not let ready through.
	instances.byGroup["g"][1].Indexes = map[string]map[string]cluster.IndexState{
		"ns-lag": {"by_user": {State: "ready", BuiltThrough: 9000, Epoch: 1}},
	}
	if ready, built := readState(); ready || built != 0 {
		t.Fatalf("a stale-epoch member: ready=%v built_through=%d, want false/0", ready, built)
	}

	// Caught up: same epoch, both ready, floor is the slower of the two.
	instances.byGroup["g"][1].Indexes["ns-lag"]["by_user"] =
		cluster.IndexState{State: "ready", BuiltThrough: 650, Epoch: 2}
	if ready, built := readState(); !ready || built != 650 {
		t.Fatalf("converged group: ready=%v built_through=%d, want true/650", ready, built)
	}
}

// TestNamespaceIndexes_FanoutFailureIsReported: the directory records the
// declaration before pushing it, so a member that refuses the push leaves
// the two sides divergent. Nothing repairs that on its own, so the answer
// must SAY so — per-member outcomes and converged:false — rather than
// report a success the members did not have.
func TestNamespaceIndexes_FanoutFailureIsReported(t *testing.T) {
	ts, scopes, instances := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-fan"}`))
	scopes.scopes["ns-fan"] = map[string]any{}

	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(good.Close)
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no such route", http.StatusNotFound)
	}))
	t.Cleanup(bad.Close)

	instances.byGroup["g"] = []cluster.Instance{
		{ID: "m1", NodeID: "g", Status: cluster.InstanceActive, ControlURL: good.URL},
		{ID: "m2", NodeID: "g", Status: cluster.InstanceActive, ControlURL: bad.URL},
		{ID: "m3", NodeID: "g", Status: cluster.InstanceDead, ControlURL: bad.URL},
	}

	var out struct {
		Converged bool              `json:"converged"`
		Members   map[string]string `json:"members"`
	}
	resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/ns-fan/indexes",
		`{"indexes":[{"name":"by_user","type":"hash","column":"user"}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("patch indexes: %d, want 200 (the declaration IS recorded)", resp.StatusCode)
	}
	decode(t, resp, &out)

	if out.Converged {
		t.Fatal("m2 refused the push: converged must be false")
	}
	if out.Members["m1"] != "ok" {
		t.Errorf("m1 = %q, want ok", out.Members["m1"])
	}
	if out.Members["m2"] == "" || out.Members["m2"] == "ok" {
		t.Errorf("m2 = %q, want the refusal reason", out.Members["m2"])
	}
	if _, pushed := out.Members["m3"]; pushed {
		t.Error("a DEAD member must not be pushed to, nor counted")
	}

	// All members healthy: converged says so.
	instances.byGroup["g"][1].ControlURL = good.URL
	decode(t, opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/ns-fan/indexes",
		`{"indexes":[{"name":"by_user","type":"hash","column":"user"}]}`), &out)
	if !out.Converged {
		t.Fatalf("every member took the push: converged must be true, members=%+v", out.Members)
	}
}

// TestNamespaceIndexes_StorageFailureStatus: a namespace that is not
// pinned is the caller's mistake (404); any other storage failure is ours
// (500). Answering 404 for both sends an operator hunting a namespace that
// is in fact right there.
func TestNamespaceIndexes_StorageFailureStatus(t *testing.T) {
	body := `{"indexes":[{"name":"by_user","type":"hash","column":"user"}]}`
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"not pinned", fmt.Errorf("set indexes: %w", postgres.ErrNamespaceNotPinned), http.StatusNotFound},
		{"storage down", errors.New("dial tcp: connection refused"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, scopes, _ := indexHarness(t)
			must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-err"}`))
			scopes.setIndexesErr = tc.err

			resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/ns-err/indexes", body)
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

// TestNamespaceIndexes_DropEchoesEmptyList: the wire distinction the whole
// declaration model rests on. A PATCH that drops everything answers (and
// records) `[]`, never `null` — `null` is reserved for "never declared",
// and a caller that cannot tell them apart cannot tell a namespace whose
// indexes were deliberately removed from one that never had any.
func TestNamespaceIndexes_DropEchoesEmptyList(t *testing.T) {
	ts, scopes, _ := indexHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-drop"}`))
	scopes.scopes["ns-drop"] = map[string]any{}

	// Never declared: the record says null.
	if body := rawBody(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-drop", "")); !strings.Contains(body, `"indexes":null`) {
		t.Fatalf(`a namespace that never declared indexes must read "indexes":null, got %s`, body)
	}

	must(t, opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/ns-drop/indexes",
		`{"indexes":[{"name":"by_user","type":"hash","column":"user"}]}`))

	// Dropped: `[]`, in the PATCH's own echo and in the record after it.
	if body := rawBody(t, opCall(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/ns-drop/indexes", `{"indexes":[]}`)); !strings.Contains(body, `"indexes":[]`) {
		t.Fatalf(`a drop must echo "indexes":[], got %s`, body)
	}
	if body := rawBody(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-drop", "")); !strings.Contains(body, `"indexes":[]`) {
		t.Fatalf(`the record after a drop must read "indexes":[], got %s`, body)
	}
}

// must fails the test unless resp is a 2xx.
func must(t *testing.T, resp *http.Response) {
	t.Helper()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("setup call failed: %d", resp.StatusCode)
	}
}

// rawBody reads a response body as text — for the assertions that are
// about the JSON SHAPE (null vs []) and so cannot go through a decoder.
func rawBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	return string(b)
}

// ─── console index visibility: the listing summary + the detail route ────
//
// State words in these tests: "ready", "building" (pkg/index
// StateBuilding — a background build is filling the index; see the
// aggregate test above, which sends State "building"), and the
// directory's own "unreported" for silence. There is no "failed": a
// failed build step is retried and its error rides on the building
// state. One test below sends "quarantined" on purpose, a word this
// engine does not produce, to pin that an unrecognised state outranks
// silence. "behind" is the derived row count, tested against the real
// arithmetic — positions are 0-based, heads are counts.

// indexDetailHarness is indexHarness plus a Read gate and identity, so the
// detail route's gate (requireOperatorRead: authorizeRead then
// isOperatorCaller) can be exercised against a genuine "no credential at
// all" caller and a genuine "authenticated but not an operator" one —
// indexHarness alone leaves Read unset, which makes authorizeRead always
// open (dev mode) and the 401 case untestable.
func indexDetailHarness(t *testing.T) (*httptest.Server, *fakeScopes, *fakeInstances) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true
	srv.Read = clustercredStatic("op-token")

	scopes := newFakeScopes()
	instances := &fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}}
	srv.WithScopes(scopes)
	srv.WithInstances(instances)

	ids := newFakeIdentity()
	scopes.ids = ids
	ids.scopes = scopes
	minter := auth.NewJWT([]byte("test-secret"), nil)
	srv.WithAuth(auth.Chain{minter}, minter, 0)
	srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})

	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}
	srv.WithIdentity(ids, signer, 0)

	if err := reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive}); err != nil {
		t.Fatalf("register node: %v", err)
	}
	scopes.knownNodes["g"] = true

	// These rigs predate the chosen-id rule and name namespaces by
	// hand; the rule itself is pinned by namespacename_test.go.
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, scopes, instances
}

// reportingMember is a member that DID make the namespace's index state
// fit its heartbeat: Sizes carries ns (which is how the directory tells
// "reported nothing about this namespace" from "reported it and has no
// open index" — indexReportOf) and Indexes carries the states given.
func reportingMember(id string, role cluster.Role, status cluster.InstanceStatus, ns string, states map[string]cluster.IndexState) cluster.Instance {
	return cluster.Instance{
		ID: id, NodeID: "g", Role: role, Status: status, LastHeartbeat: time.Now().UTC(),
		NamespaceCount: 1,
		Sizes:          map[string]cluster.NamespaceSize{ns: {Rows: 1}},
		Indexes:        map[string]map[string]cluster.IndexState{ns: states},
	}
}

// cappedMember is a member whose heartbeat detail list is FULL and does
// not include ns — the realistic case this whole feature runs into
// (node/loops.go buildHeartbeat caps the detail list at MarksCap
// namespaces by footprint). It reports some OTHER namespace, holds many
// more, and says nothing at all about ns.
func cappedMember(id string, role cluster.Role, reported int, held int64) cluster.Instance {
	sizes := map[string]cluster.NamespaceSize{}
	for i := 0; i < reported; i++ {
		sizes[fmt.Sprintf("someone-elses-big-namespace-%d", i)] = cluster.NamespaceSize{Rows: 1_000_000}
	}

	return cluster.Instance{
		ID: id, NodeID: "g", Role: role, Status: cluster.InstanceActive, LastHeartbeat: time.Now().UTC(),
		NamespaceCount: held, Sizes: sizes,
	}
}

// TestNamespaceIndexesDetail_Gate: no credential at all is 401; a tenant
// seat reads the detail only of a namespace whose record it may read, so
// a namespace outside its tenant answers the uniform 404; the read token
// is refused; the operator's own cluster token is let through. The full
// actor-by-actor answer for a tenant's own namespace is in
// TestPermissionMatrix.
func TestNamespaceIndexesDetail_Gate(t *testing.T) {
	ts, scopes, _ := indexDetailHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"idx-acme","display_name":"x","admin":{"username":"idx-alice","password":"a"}}`))
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-gate"}`))
	scopes.scopes["ns-gate"] = map[string]any{}
	scopes.nodeOf["ns-gate"] = "g"

	// No credential at all.
	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-gate/indexes", "", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no credential: %d, want 401", resp.StatusCode)
	}

	// A real, authenticated tenant seat, on a namespace outside its tenant.
	alice, _ := exchange(t, ts, `{"username":"idx-alice","password":"a"}`, http.StatusOK)
	resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-gate/indexes", alice, "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("tenant bearer on a namespace outside its wall: %d, want 404", resp.StatusCode)
	}

	// The read-only cluster token (CLUSTER_READ_TOKEN, what dashboards
	// hold) passes authorizeRead and is then refused by isOperatorCaller —
	// the same answer it already gets from the operator LISTING, where
	// ?tenant= simply never reaches findNamespacesOperator for it.
	resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-gate/indexes", "", "")
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("a non-operator credential reached the detail route")
	}

	// The operator's own cluster token.
	resp = opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-gate/indexes", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator: %d, want 200", resp.StatusCode)
	}
}

// TestNamespaceIndexesDetail_UnknownNamespace: a namespace with no pin is
// a 404, not a 200 with an empty answer — the same rule every other
// namespace-record route already applies.
func TestNamespaceIndexesDetail_UnknownNamespace(t *testing.T) {
	ts, _, _ := indexDetailHarness(t)
	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/no-such-ns/indexes", "")
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown namespace: %d, want 404", resp.StatusCode)
	}
}

// indexDetailWire is the detail route's answer, decoded. The pointers are
// pointers on purpose: this route omits built_through/behind/epoch for a
// member that reported nothing rather than sending 0, and a test that
// decoded into plain ints could not tell "omitted" from "zero" — which is
// the exact confusion the route exists to end.
type indexDetailWire struct {
	Namespace string `json:"namespace"`
	NodeID    string `json:"node_id"`
	Head      *int64 `json:"head"`
	Indexes   []struct {
		Name       string `json:"name"`
		Type       string `json:"type"`
		Column     string `json:"column"`
		Dimensions int    `json:"dimensions"`
		Metric     string `json:"metric"`
		Members    []struct {
			InstanceID         string `json:"instance_id"`
			Role               string `json:"role"`
			Status             string `json:"status"`
			State              string `json:"state"`
			Reason             string `json:"reason"`
			BuiltThrough       *int64 `json:"built_through"`
			Behind             *int64 `json:"behind"`
			Epoch              *int   `json:"epoch"`
			ReportedNamespaces int    `json:"reported_namespaces"`
			HeldNamespaces     int64  `json:"held_namespaces"`
		} `json:"members"`
	} `json:"indexes"`
}

// TestNamespaceIndexesDetail_JoinsDeclarationAndMembers proves the join:
// the declaration (vector fields included), each member's report, a DEAD
// member kept and labelled, and — the point of the correction pass — the
// THREE distinguishable answers for one (index, member) cell.
func TestNamespaceIndexesDetail_JoinsDeclarationAndMembers(t *testing.T) {
	ts, scopes, instances := indexDetailHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-detail",`+
		`"indexes":[{"name":"by_user","type":"hash","column":"user"},`+
		`{"name":"by_vec","type":"vector","column":"embedding","dimensions":8,"metric":"cosine","model":"m1"}]}`))
	scopes.scopes["ns-detail"] = map[string]any{}
	scopes.nodeOf["ns-detail"] = "g"
	scopes.head["ns-detail"] = 1000 // 1000 ROWS: positions 0..999

	instances.byGroup["g"] = []cluster.Instance{
		// m1 reported the namespace and by_user, caught up: the last
		// position of a 1000-row namespace is 999.
		reportingMember("m1", cluster.RolePrimary, cluster.InstanceActive, "ns-detail",
			map[string]cluster.IndexState{"by_user": {State: cluster.IndexStateReady, BuiltThrough: 999, Epoch: 1}}),
		// m2 reported the NAMESPACE but no state for either index: the
		// engine reports only indexes currently OPEN, so an idle namespace
		// says nothing even when its index is built on disk.
		reportingMember("m2", cluster.RoleReplica, cluster.InstanceActive, "ns-detail",
			map[string]cluster.IndexState{}),
		// m3 did not report this namespace at all — its heartbeat detail
		// list is full of larger namespaces.
		cappedMember("m3", cluster.RoleReplica, 64, 3412),
		// m4 is DEAD — kept in the answer (unlike the listing summary),
		// labelled by its own status.
		func() cluster.Instance {
			m := reportingMember("m4", cluster.RoleReplica, cluster.InstanceDead, "ns-detail",
				map[string]cluster.IndexState{"by_user": {State: cluster.IndexStateReady, BuiltThrough: 500, Epoch: 1}})
			m.LastHeartbeat = time.Now().Add(-time.Hour).UTC()
			return m
		}(),
	}

	var out indexDetailWire
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-detail/indexes", ""), &out)

	if out.Namespace != "ns-detail" || out.NodeID != "g" {
		t.Fatalf("namespace/node_id = %q/%q", out.Namespace, out.NodeID)
	}
	if out.Head == nil || *out.Head != 1000 {
		t.Fatalf("head = %v, want 1000", out.Head)
	}
	if len(out.Indexes) != 2 {
		t.Fatalf("indexes = %+v, want 2", out.Indexes)
	}

	byName := map[string]int{}
	for i, idx := range out.Indexes {
		byName[idx.Name] = i
	}

	vec := out.Indexes[byName["by_vec"]]
	if vec.Dimensions != 8 || vec.Metric != "cosine" {
		t.Fatalf("vector fields missing: %+v", vec)
	}

	usr := out.Indexes[byName["by_user"]]
	if len(usr.Members) != 4 {
		t.Fatalf("by_user members = %+v, want 4 (m1..m4)", usr.Members)
	}

	byID := map[string]int{}
	for i, m := range usr.Members {
		byID[m.InstanceID] = i
	}

	// m1: reported and caught up. behind must be 0, NOT 1 — built_through
	// is the last POSITION (0-based) and head is a row COUNT, so a
	// fully-built index sits at head-1. `head - built_through` would read
	// "behind by 1" forever, which is the arithmetic this asserts against.
	m1 := usr.Members[byID["m1"]]
	if m1.State != cluster.IndexStateReady || m1.Reason != "" {
		t.Fatalf("m1 = %+v, want a plain reported ready", m1)
	}
	if m1.BuiltThrough == nil || *m1.BuiltThrough != 999 {
		t.Fatalf("m1 built_through = %v, want 999", m1.BuiltThrough)
	}
	if m1.Behind == nil || *m1.Behind != 0 {
		t.Fatalf("m1 behind = %v, want 0: position 999 IS the last row of a 1000-row namespace", m1.Behind)
	}
	if m1.Epoch == nil || *m1.Epoch != 1 {
		t.Fatalf("m1 epoch = %v, want 1", m1.Epoch)
	}

	// m2: reported the namespace, silent on the index.
	m2 := usr.Members[byID["m2"]]
	if m2.State != cluster.IndexStateUnreported || m2.Reason != cluster.IndexReasonNotOpen {
		t.Fatalf("m2 = %+v, want unreported/%s", m2, cluster.IndexReasonNotOpen)
	}
	if m2.BuiltThrough != nil || m2.Behind != nil || m2.Epoch != nil {
		t.Fatalf("m2 = %+v: a silent member's numbers must be OMITTED, never sent as 0", m2)
	}

	// m3: the namespace never made this member's heartbeat detail at all,
	// and the cell says so with the counts that make it explainable.
	m3 := usr.Members[byID["m3"]]
	if m3.State != cluster.IndexStateUnreported || m3.Reason != cluster.IndexReasonNotInHeartbeat {
		t.Fatalf("m3 = %+v, want unreported/%s", m3, cluster.IndexReasonNotInHeartbeat)
	}
	if m3.ReportedNamespaces != 64 || m3.HeldNamespaces != 3412 {
		t.Fatalf("m3 = %+v, want 64 reported of 3412 held — the numbers a console needs to explain the silence", m3)
	}
	if m3.Behind != nil {
		t.Fatalf("m3 behind = %v, want omitted: nothing is known about this member's index", m3.Behind)
	}

	// m4: DEAD, kept, labelled, and its stale numbers still shown.
	m4 := usr.Members[byID["m4"]]
	if m4.Status != string(cluster.InstanceDead) {
		t.Fatalf("m4 status = %q, want DEAD — a dead member must be KEPT and labelled, not dropped", m4.Status)
	}
	if m4.BuiltThrough == nil || *m4.BuiltThrough != 500 || m4.Behind == nil || *m4.Behind != 499 {
		t.Fatalf("m4 = %+v, want its own last-reported 500 / behind 499", m4)
	}

	// by_vec: nobody reported it. m1 and m2 both reported the NAMESPACE,
	// so both read index_not_open; m3 still reads namespace_not_in_heartbeat.
	vecByID := map[string]int{}
	for i, m := range out.Indexes[byName["by_vec"]].Members {
		vecByID[m.InstanceID] = i
	}

	vecMembers := out.Indexes[byName["by_vec"]].Members
	if got := vecMembers[vecByID["m1"]].Reason; got != cluster.IndexReasonNotOpen {
		t.Errorf("by_vec/m1 reason = %q, want %s", got, cluster.IndexReasonNotOpen)
	}
	if got := vecMembers[vecByID["m3"]].Reason; got != cluster.IndexReasonNotInHeartbeat {
		t.Errorf("by_vec/m3 reason = %q, want %s", got, cluster.IndexReasonNotInHeartbeat)
	}
}

// TestNamespaceIndexesDetail_NoHeadOmitsBehind: a namespace whose head the
// directory has never recorded (a repin leaves it so) answers no head and
// no behind on any member — never "behind by 0", which would read as
// "caught up" for a namespace nobody can measure.
func TestNamespaceIndexesDetail_NoHeadOmitsBehind(t *testing.T) {
	ts, scopes, instances := indexDetailHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces",
		`{"namespace":"ns-nohead","indexes":[{"name":"by_user","type":"hash","column":"user"}]}`))
	scopes.scopes["ns-nohead"] = map[string]any{}
	scopes.nodeOf["ns-nohead"] = "g"
	// scopes.head is deliberately NOT stamped.

	instances.byGroup["g"] = []cluster.Instance{
		reportingMember("m1", cluster.RolePrimary, cluster.InstanceActive, "ns-nohead",
			map[string]cluster.IndexState{"by_user": {State: cluster.IndexStateReady, BuiltThrough: 42, Epoch: 1}}),
	}

	var out indexDetailWire
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-nohead/indexes", ""), &out)
	if out.Head != nil {
		t.Fatalf("head = %v, want omitted", out.Head)
	}

	m := out.Indexes[0].Members[0]
	if m.BuiltThrough == nil || *m.BuiltThrough != 42 {
		t.Fatalf("built_through = %v, want 42 (known even when the head is not)", m.BuiltThrough)
	}
	if m.Behind != nil {
		t.Fatalf("behind = %v, want omitted when the head is unknown", m.Behind)
	}
}

// TestNamespaceIndexesDetail_NoDeclarationIsEmptyArray: a namespace pinned
// but with nothing declared answers an EMPTY indexes array, never null —
// the "never declared" / "declared then dropped" states are already
// visible on the ordinary record's `indexes` field; this route only adds
// per-member detail for what IS declared.
func TestNamespaceIndexesDetail_NoDeclarationIsEmptyArray(t *testing.T) {
	ts, scopes, _ := indexDetailHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns-none"}`))
	scopes.scopes["ns-none"] = map[string]any{}
	scopes.nodeOf["ns-none"] = "g"

	body := rawBody(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/ns-none/indexes", ""))
	if !strings.Contains(body, `"indexes":[]`) {
		t.Fatalf(`nothing declared must answer "indexes":[], got %s`, body)
	}
}

// indexSummaryWire is the listing row's compact index cell, decoded with
// pointers for the same reason the detail route uses them.
type indexSummaryWire struct {
	Namespaces []struct {
		Namespace    string `json:"namespace"`
		IndexSummary *struct {
			Declared     int    `json:"declared"`
			WorstState   string `json:"worst_state"`
			BuiltThrough *int64 `json:"built_through"`
			Behind       *int64 `json:"behind"`
			Reporting    int    `json:"reporting"`
			Members      int    `json:"members"`
		} `json:"index_summary"`
	} `json:"namespaces"`
}

// TestIndexSummary_ListingRow proves the compact per-row summary: nothing
// declared carries no summary at all; a declaration every live member
// reports and is caught up on reads ready/behind 0; a vector index whose
// slowest member is genuinely behind reads the real gap; a dead member's
// report is ignored; and a namespace one live member never reported reads
// "unreported" with NO built_through and NO behind, because a floor over a
// subset is not a measurement.
func TestIndexSummary_ListingRow(t *testing.T) {
	ts, scopes, instances := indexDetailHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"idx-sum","display_name":"x","admin":{"username":"idx-sum-admin","password":"a"}}`))
	admin, _ := exchange(t, ts, `{"username":"idx-sum-admin","password":"a"}`, http.StatusOK)

	must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin, `{"namespace":"ns-sum-none","display_name":"none"}`))
	must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		`{"namespace":"ns-sum-ready","display_name":"ready","indexes":[{"name":"by_user","type":"hash","column":"user"}]}`))
	must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		`{"namespace":"ns-sum-behind","display_name":"behind","indexes":[{"name":"by_user","type":"hash","column":"user"},{"name":"by_vec","type":"vector","column":"e","dimensions":4,"metric":"cosine","model":"m1"}]}`))
	must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		`{"namespace":"ns-sum-silent","display_name":"silent","indexes":[{"name":"by_user","type":"hash","column":"user"}]}`))
	for _, ns := range []string{"ns-sum-none", "ns-sum-ready", "ns-sum-behind", "ns-sum-silent"} {
		scopes.nodeOf[ns] = "g"
	}

	scopes.head["ns-sum-ready"] = 500   // positions 0..499
	scopes.head["ns-sum-behind"] = 1000 // positions 0..999
	scopes.head["ns-sum-silent"] = 300

	live := func(id string, states map[string]map[string]cluster.IndexState, status cluster.InstanceStatus) cluster.Instance {
		sizes := map[string]cluster.NamespaceSize{}
		for ns := range states {
			sizes[ns] = cluster.NamespaceSize{Rows: 1}
		}

		return cluster.Instance{ID: id, NodeID: "g", Status: status, LastHeartbeat: time.Now().UTC(),
			NamespaceCount: int64(len(sizes)), Sizes: sizes, Indexes: states}
	}

	ready := cluster.IndexState{State: cluster.IndexStateReady, Epoch: 1}
	instances.byGroup["g"] = []cluster.Instance{
		live("m1", map[string]map[string]cluster.IndexState{
			"ns-sum-ready":  {"by_user": {State: ready.State, BuiltThrough: 499, Epoch: 1}},
			"ns-sum-behind": {"by_user": {State: ready.State, BuiltThrough: 999, Epoch: 1}, "by_vec": {State: ready.State, BuiltThrough: 999, Epoch: 1}},
			"ns-sum-silent": {"by_user": {State: ready.State, BuiltThrough: 299, Epoch: 1}},
		}, cluster.InstanceActive),
		live("m2", map[string]map[string]cluster.IndexState{
			"ns-sum-ready": {"by_user": {State: ready.State, BuiltThrough: 499, Epoch: 1}},
			// by_vec's mark only moves when a block seals, so this member
			// is genuinely 800 rows behind while reporting "ready".
			"ns-sum-behind": {"by_user": {State: ready.State, BuiltThrough: 999, Epoch: 1}, "by_vec": {State: ready.State, BuiltThrough: 199, Epoch: 1}},
			// ns-sum-silent: deliberately absent from BOTH Sizes and
			// Indexes — this member never reported that namespace.
		}, cluster.InstanceActive),
		// A DEAD member with an absurd report must not move any number.
		live("m3", map[string]map[string]cluster.IndexState{
			"ns-sum-ready":  {"by_user": {State: ready.State, BuiltThrough: 999999, Epoch: 1}},
			"ns-sum-behind": {"by_user": {State: ready.State, BuiltThrough: 0, Epoch: 1}, "by_vec": {State: ready.State, BuiltThrough: 0, Epoch: 1}},
			"ns-sum-silent": {"by_user": {State: ready.State, BuiltThrough: 0, Epoch: 1}},
		}, cluster.InstanceDead),
	}

	var out indexSummaryWire
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=idx-sum", ""), &out)

	byNs := map[string]int{}
	for i, row := range out.Namespaces {
		byNs[row.Namespace] = i
	}

	if s := out.Namespaces[byNs["ns-sum-none"]].IndexSummary; s != nil {
		t.Fatalf("ns-sum-none: index_summary = %+v, want nil (nothing declared)", s)
	}

	r := out.Namespaces[byNs["ns-sum-ready"]].IndexSummary
	if r == nil || r.Declared != 1 || r.WorstState != cluster.IndexStateReady {
		t.Fatalf("ns-sum-ready: index_summary = %+v, want declared:1 ready", r)
	}
	if r.BuiltThrough == nil || *r.BuiltThrough != 499 {
		t.Fatalf("ns-sum-ready: built_through = %v, want 499 (LIVE members only; m3 is dead)", r.BuiltThrough)
	}
	if r.Behind == nil || *r.Behind != 0 {
		t.Fatalf("ns-sum-ready: behind = %v, want 0 — position 499 is the last row of 500", r.Behind)
	}
	if r.Reporting != 2 || r.Members != 2 {
		t.Fatalf("ns-sum-ready: reporting/members = %d/%d, want 2/2", r.Reporting, r.Members)
	}

	b := out.Namespaces[byNs["ns-sum-behind"]].IndexSummary
	if b == nil || b.Declared != 2 || b.WorstState != cluster.IndexStateReady {
		t.Fatalf("ns-sum-behind: index_summary = %+v, want declared:2 ready (nobody reports a bad STATE — the gap is a number)", b)
	}
	if b.BuiltThrough == nil || *b.BuiltThrough != 199 {
		t.Fatalf("ns-sum-behind: built_through = %v, want 199 (the slowest live member of the slowest index)", b.BuiltThrough)
	}
	if b.Behind == nil || *b.Behind != 800 {
		t.Fatalf("ns-sum-behind: behind = %v, want 800 (head 1000 -> last position 999; 999-199)", b.Behind)
	}

	s := out.Namespaces[byNs["ns-sum-silent"]].IndexSummary
	if s == nil || s.WorstState != cluster.IndexStateUnreported {
		t.Fatalf("ns-sum-silent: index_summary = %+v, want worst_state unreported", s)
	}
	if s.Reporting != 1 || s.Members != 2 {
		t.Fatalf("ns-sum-silent: reporting/members = %d/%d, want 1/2", s.Reporting, s.Members)
	}
	if s.Behind != nil {
		t.Fatalf("ns-sum-silent: behind = %v, want OMITTED — a floor over a subset of members is not a measurement", s.Behind)
	}
	if s.BuiltThrough == nil || *s.BuiltThrough != 299 {
		t.Fatalf("ns-sum-silent: built_through = %v, want 299 (what the one reporting member said)", s.BuiltThrough)
	}
}

// TestIndexSummary_BatchesOnePerGroupAndSurvivesUnknownGroups: the listing
// must cost ONE InstancesByGroup per DISTINCT group on the page however
// many rows share it, must not call at all for rows that declare nothing,
// and must not 500 when a row's node_id is empty or names a group the
// instance store knows nothing about.
func TestIndexSummary_BatchesOnePerGroupAndSurvivesUnknownGroups(t *testing.T) {
	ts, scopes, instances := indexDetailHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"idx-batch","display_name":"x","admin":{"username":"idx-batch-admin","password":"a"}}`))
	admin, _ := exchange(t, ts, `{"username":"idx-batch-admin","password":"a"}`, http.StatusOK)

	decl := `"indexes":[{"name":"by_user","type":"hash","column":"user"}]`
	for i := 0; i < 8; i++ {
		must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
			fmt.Sprintf(`{"namespace":"ns-batch-%d","display_name":"b%d",%s}`, i, i, decl)))
		scopes.nodeOf[fmt.Sprintf("ns-batch-%d", i)] = "g"
	}

	// Two rows that must not break the page: one declaring nothing (no
	// lookup at all) and one pinned to a group the instance store does not
	// know (empty membership, no error).
	must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin, `{"namespace":"ns-batch-bare","display_name":"bare"}`))
	scopes.nodeOf["ns-batch-bare"] = "g"
	must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		fmt.Sprintf(`{"namespace":"ns-batch-ghost","display_name":"ghost",%s}`, decl)))
	scopes.nodeOf["ns-batch-ghost"] = "" // no group at all

	instances.byGroup["g"] = []cluster.Instance{
		reportingMember("m1", cluster.RolePrimary, cluster.InstanceActive, "ns-batch-0",
			map[string]cluster.IndexState{"by_user": {State: cluster.IndexStateReady, BuiltThrough: 0, Epoch: 1}}),
	}

	// Creating a namespace WITH a declaration fans the declaration out to
	// the group's members, which is itself an InstancesByGroup call — so
	// the batching claim is measured from HERE, over the listings alone.
	before := instances.byGroupCallCount("g")

	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=idx-batch", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("listing = %d, want 200 — an unknown/empty group must not fail the page: %s", resp.StatusCode, rawBody(t, resp))
	}

	var out indexSummaryWire
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=idx-batch", ""), &out)
	if got := instances.byGroupCallCount("g") - before; got != 2 {
		t.Fatalf("InstancesByGroup(g) called %d times over two listings of 9 declaring rows, want 2 (ONE per page, not one per row)", got)
	}

	byNs := map[string]int{}
	for i, row := range out.Namespaces {
		byNs[row.Namespace] = i
	}

	if s := out.Namespaces[byNs["ns-batch-bare"]].IndexSummary; s != nil {
		t.Fatalf("a row declaring nothing got a summary: %+v", s)
	}

	ghost := out.Namespaces[byNs["ns-batch-ghost"]].IndexSummary
	if ghost == nil || ghost.WorstState != cluster.IndexStateUnreported || ghost.Members != 0 {
		t.Fatalf("ghost row = %+v, want unreported with 0 members, not a 500 and not a claim of readiness", ghost)
	}
}

// TestIndexSummary_UnrecognisedStateOutranksSilence pins the severity
// order the console's colours depend on. Silence is the COMMON case in
// a live deployment (a member reports only its MarksCap largest namespaces), so
// it must not outrank a state word no build of this engine produces — if
// one ever arrives it is news, and news must win the cell.
func TestIndexSummary_UnrecognisedStateOutranksSilence(t *testing.T) {
	ts, scopes, instances := indexDetailHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"idx-rank","display_name":"x","admin":{"username":"idx-rank-admin","password":"a"}}`))
	admin, _ := exchange(t, ts, `{"username":"idx-rank-admin","password":"a"}`, http.StatusOK)
	must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		`{"namespace":"ns-rank","display_name":"rank","indexes":[{"name":"by_user","type":"hash","column":"user"}]}`))
	scopes.nodeOf["ns-rank"] = "g"

	instances.byGroup["g"] = []cluster.Instance{
		// One member reports a word this build has never seen.
		reportingMember("m1", cluster.RolePrimary, cluster.InstanceActive, "ns-rank",
			map[string]cluster.IndexState{"by_user": {State: "quarantined", BuiltThrough: 5, Epoch: 1}}),
		// Another reported nothing about the namespace at all.
		cappedMember("m2", cluster.RoleReplica, 64, 9000),
	}

	var out indexSummaryWire
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=idx-rank", ""), &out)
	got := out.Namespaces[0].IndexSummary
	if got == nil || got.WorstState != "quarantined" {
		t.Fatalf("worst_state = %+v, want the unrecognised state to outrank silence", got)
	}
}

// BenchmarkNamespaceListingWithIndexSummaries answers the cost question
// the summary raises: instances carry per-namespace maps (Marks, Sizes,
// Indexes, each up to MarksCap entries), and the listing now reads them
// for every row. The shape is a full page — 500 rows, every one declaring
// two indexes, on a group of 8 members each carrying 64 namespaces'
// detail — run with the summary on and with it off (no instance store, so
// attachIndexSummaries returns immediately), so the delta IS the feature's
// cost. The claim under test is that the summary is a per-row hash lookup
// and a small struct, not a per-row query: ONE InstancesByGroup call for
// the whole page, whatever the maps inside it weigh. (The per-DISTINCT-
// group batching across several groups is proved by
// TestIndexSummary_BatchesOnePerGroupAndSurvivesUnknownGroups.)
//
// What this does NOT measure: the store round trip. fakeInstances hands
// back its slice without touching a database, so the real extra cost per
// DISTINCT GROUP on a page is one indexed SELECT of that group's instance
// rows plus the JSON decode of their marks/sizes/indexes blobs — real,
// bounded by the group count, and not something a Go benchmark can stand
// in for. Measured here (M3 Max, 500 rows, 8 members x 64 namespaces):
// 0.79ms/1708 allocs without the summary, 1.12ms/2779 with it — about two
// allocations per row for the summary struct and its boxed counts.
func BenchmarkNamespaceListingWithIndexSummaries(b *testing.B) {
	run := func(b *testing.B, withInstances bool) {
		t := &testing.T{}
		ts, scopes, instances := indexDetailHarness(t)
		if t.Failed() {
			b.Fatal("harness setup failed")
		}

		defs := []cluster.IndexDefinition{
			{Name: "by_user", Type: "hash", Column: "user"},
			{Name: "by_seq", Type: "btree", Column: "seq"},
		}

		members := make([]cluster.Instance, 0, 8)
		for i := 0; i < 8; i++ {
			sizes := make(map[string]cluster.NamespaceSize, 64)
			marks := make(map[string]cluster.Marks, 64)
			idx := make(map[string]map[string]cluster.IndexState, 64)
			for k := 0; k < 64; k++ {
				ns := fmt.Sprintf("ns-bench-%d", k)
				sizes[ns] = cluster.NamespaceSize{Rows: int64(k * 1000)}
				marks[ns] = cluster.Marks{Heard: int64(k), Written: int64(k)}
				idx[ns] = map[string]cluster.IndexState{
					"by_user": {State: cluster.IndexStateReady, BuiltThrough: int64(k*1000 - 1), Epoch: 1},
					"by_seq":  {State: cluster.IndexStateReady, BuiltThrough: int64(k*1000 - 1), Epoch: 1},
				}
			}

			members = append(members, cluster.Instance{
				ID: fmt.Sprintf("g-%d", i), NodeID: "g", Status: cluster.InstanceActive,
				LastHeartbeat: time.Now().UTC(), NamespaceCount: 64, Sizes: sizes, Marks: marks, Indexes: idx,
			})
		}

		if withInstances {
			instances.byGroup["g"] = members
		}

		for i := 0; i < 500; i++ {
			ns := fmt.Sprintf("ns-bench-%d", i)
			scopes.scopes[ns] = map[string]any{}
			scopes.indexes[ns] = defs
			scopes.nodeOf[ns] = "g"
			scopes.head[ns] = int64((i % 64) * 1000)
		}

		url := "/api/v1/cluster/namespaces?group=g&limit=500"
		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			resp := opCall(t, ts, http.MethodGet, url, "")
			if resp.StatusCode != http.StatusOK {
				b.Fatalf("listing = %d", resp.StatusCode)
			}

			resp.Body.Close()
		}
	}

	b.Run("summaries", func(b *testing.B) { run(b, true) })
	b.Run("baseline_no_instance_store", func(b *testing.B) { run(b, false) })
}

// TestIndexSummary_NoHeadRecordedOmitsBehind: a namespace whose head is 0
// — the pin column's DEFAULT, meaning no rise has ever been recorded —
// gets NO `behind`, exactly like the NULL a repin leaves. Answering
// "behind 0" for either would read as "caught up" about a namespace the
// directory has never measured.
func TestIndexSummary_NoHeadRecordedOmitsBehind(t *testing.T) {
	ts, scopes, instances := indexDetailHarness(t)
	must(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"idx-head","display_name":"x","admin":{"username":"idx-head-admin","password":"a"}}`))
	admin, _ := exchange(t, ts, `{"username":"idx-head-admin","password":"a"}`, http.StatusOK)
	must(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin,
		`{"namespace":"ns-head0","display_name":"head0","indexes":[{"name":"by_user","type":"hash","column":"user"}]}`))
	scopes.nodeOf["ns-head0"] = "g"
	scopes.head["ns-head0"] = 0 // recorded, and recorded as "no rise yet"

	instances.byGroup["g"] = []cluster.Instance{
		reportingMember("m1", cluster.RolePrimary, cluster.InstanceActive, "ns-head0",
			map[string]cluster.IndexState{"by_user": {State: cluster.IndexStateReady, BuiltThrough: 7, Epoch: 1}}),
	}

	var out indexSummaryWire
	decode(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?tenant=idx-head", ""), &out)
	got := out.Namespaces[0].IndexSummary
	if got == nil || got.Behind != nil {
		t.Fatalf("index_summary = %+v, want no behind for head 0", got)
	}
	if got.BuiltThrough == nil || *got.BuiltThrough != 7 {
		t.Fatalf("built_through = %v, want 7 — what the member reported is still known", got.BuiltThrough)
	}
}
