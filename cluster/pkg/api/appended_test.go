// appended_test.go — delta 14 / RFC-0018 §11 at the API layer: the
// `order=last_append` query parameter on BOTH namespace-find paths
// (?q= via findByName/IdentityStore.FindByName and ?scope= via
// handleNamespaceFind/ScopeStore.FindByScope), its 400 on any other
// value, and handleInstanceHeartbeat's wiring of RecordAppends.
package api_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// errRecordAppendsBoom is TestInstanceHeartbeat_RecordsAppends's injected
// RecordAppends failure — any non-nil error proves the same thing.
var errRecordAppendsBoom = errors.New("record appends: boom")

// namespaceFindRow is the wire shape this test decodes — just the fields
// delta 14 added or that order the response.
type namespaceFindRow struct {
	Namespace    string     `json:"namespace"`
	Head         int64      `json:"head"`
	LastAppendAt *time.Time `json:"last_append_at,omitempty"`
}

type namespaceFindResponse struct {
	Namespaces []namespaceFindRow `json:"namespaces"`
}

// TestFindByName_OrderLastAppend: ?q=&order=last_append lists the most
// recently stamped namespace first and a never-stamped one last, and
// composes with the D-A10 viewer narrowing — a stranger's namespace (the
// most recently stamped of all) never appears for a viewer who cannot see
// it, though it does for the operator/admin's unnarrowed view.
func TestFindByName_OrderLastAppend(t *testing.T) {
	ts, ids, _ := identityHarness(t)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"d14","display_name":"Delta14","admin":{"username":"admin14","password":"s3cret"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant create: %d", resp.StatusCode)
	}

	admin, _ := exchange(t, ts, `{"username":"admin14","password":"s3cret"}`, http.StatusOK)
	tenantID := ids.tenants["d14"].ID

	late, early, never, strangers := "late-ns", "early-ns", "never-ns", "strangers-ns"
	for _, ns := range []string{late, early, never, strangers} {
		ids.names[ns] = ns
		ids.owners[ns] = [2]string{tenantID, ""}
	}

	// strangers is owned by a membership no viewer here equals, holds no
	// grant, and sponsors nothing — invisible to a narrowed viewer no
	// matter how it stamps, but visible in the operator/admin's whole-wall
	// view (viewerFor answers "" for an admin seat).
	ids.owners[strangers] = [2]string{tenantID, "owner-nobody-here-is"}

	lateAt := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	earlyAt := lateAt.Add(-time.Hour)
	strangersAt := lateAt.Add(time.Hour) // most recent of all

	ids.head[late], ids.lastAppendAt[late] = 2, lateAt
	ids.head[early], ids.lastAppendAt[early] = 1, earlyAt
	ids.head[strangers], ids.lastAppendAt[strangers] = 3, strangersAt
	// never: left unset — never stamped.

	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=&order=last_append", admin, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("find order=last_append: %d, want 200", resp.StatusCode)
	}

	var out namespaceFindResponse
	decode(t, resp, &out)

	// admin14 is the tenant's admin seat (viewerFor answers "" for it —
	// the whole tenant wall), so strangers DOES appear here, first (it is
	// the most recently stamped).
	want := []string{strangers, late, early, never}
	if len(out.Namespaces) != len(want) {
		t.Fatalf("namespaces = %v, want %v", namespaceNames(out.Namespaces), want)
	}

	for i, row := range out.Namespaces {
		if row.Namespace != want[i] {
			t.Fatalf("namespaces[%d] = %q, want %q — full order %v", i, row.Namespace, want[i], namespaceNames(out.Namespaces))
		}
	}

	if out.Namespaces[3].Head != 0 || out.Namespaces[3].LastAppendAt != nil {
		t.Fatalf("never-stamped row = %+v, want head=0 last_append_at=nil", out.Namespaces[3])
	}

	if out.Namespaces[0].Head != 3 || out.Namespaces[0].LastAppendAt == nil || !out.Namespaces[0].LastAppendAt.Equal(strangersAt) {
		t.Fatalf("most-recent row = %+v, want head=3 last_append_at=%v", out.Namespaces[0], strangersAt)
	}
}

// namespaceNames is failure-output-only.
func namespaceNames(rows []namespaceFindRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Namespace
	}

	return out
}

// TestFindByName_OrderBogusIs400: any order value other than "" or
// "last_append" is refused before either store method runs, naming the
// two the message accepts.
func TestFindByName_OrderBogusIs400(t *testing.T) {
	ts, _, _ := identityHarness(t)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"d14b","display_name":"D14B","admin":{"username":"admin14b","password":"s3cret"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant create: %d", resp.StatusCode)
	}

	admin, _ := exchange(t, ts, `{"username":"admin14b","password":"s3cret"}`, http.StatusOK)

	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=&order=bogus", admin, "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("order=bogus: %d, want 400", resp.StatusCode)
	}

	var out struct {
		Error string `json:"error"`
	}
	decode(t, resp, &out)
	if out.Error == "" {
		t.Fatalf("400 body carried no message: %+v", out)
	}
}

// TestFindByScope_OrderLastAppend: the ?scope= path takes the identical
// `order=last_append` treatment as ?q= — same fields, same ordering, same
// 400 on a bogus value. Uses scopedHarness (fakeScopes, a bearer carrying
// {"firm":"acme"}) rather than identityHarness, since scope search is the
// P12/bearer-claims surface, not the tenant/identity one.
func TestFindByScope_OrderLastAppend(t *testing.T) {
	ts, scopes := scopedHarness(t)

	late, early, never := "scope-late", "scope-early", "scope-never"
	for _, ns := range []string{late, early, never} {
		scopes.scopes[ns] = map[string]any{"firm": "acme"}
	}

	lateAt := time.Date(2026, 9, 14, 8, 0, 0, 0, time.UTC)
	earlyAt := lateAt.Add(-30 * time.Minute)
	scopes.head[late], scopes.lastAppendAt[late] = 5, lateAt
	scopes.head[early], scopes.lastAppendAt[early] = 3, earlyAt

	resp := call(t, ts, http.MethodGet, `/api/v1/cluster/namespaces?scope={"firm":"acme"}&order=last_append`, "acme-key", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("scope find order=last_append: %d, want 200", resp.StatusCode)
	}

	var out namespaceFindResponse
	decode(t, resp, &out)

	want := []string{late, early, never}
	if len(out.Namespaces) != len(want) {
		t.Fatalf("namespaces = %v, want %v", namespaceNames(out.Namespaces), want)
	}

	for i, row := range out.Namespaces {
		if row.Namespace != want[i] {
			t.Fatalf("namespaces[%d] = %q, want %q — full order %v", i, row.Namespace, want[i], namespaceNames(out.Namespaces))
		}
	}

	if out.Namespaces[0].Head != 5 || out.Namespaces[0].LastAppendAt == nil || !out.Namespaces[0].LastAppendAt.Equal(lateAt) {
		t.Fatalf("most-recent row = %+v, want head=5 last_append_at=%v", out.Namespaces[0], lateAt)
	}

	if out.Namespaces[2].Head != 0 || out.Namespaces[2].LastAppendAt != nil {
		t.Fatalf("never-stamped row = %+v, want head=0 last_append_at=nil", out.Namespaces[2])
	}

	// The 400 half, on the same path.
	resp = call(t, ts, http.MethodGet, `/api/v1/cluster/namespaces?scope={"firm":"acme"}&order=bogus`, "acme-key", "")
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("scope find order=bogus: %d, want 400", resp.StatusCode)
	}
}

// TestInstanceHeartbeat_RecordsAppends proves handleInstanceHeartbeat's
// wiring of RecordAppends (delta 14 / RFC-0018 §11): called with the
// heartbeat's own group id, its Appended map, and the SAME receive time
// the ack's liveness stamp uses; never called for a heartbeat that is
// itself rejected (unknown instance); and a RecordAppends error is
// logged but never fails the heartbeat (the ack still comes back 200).
func TestInstanceHeartbeat_RecordsAppends(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{{ID: "default.g-0", NodeID: "g", Status: cluster.InstanceActive}}

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat",
		`{"written_total":10,"appended":{"ns1":10},"appended_overflow":0}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat: %d, want 200", resp.StatusCode)
	}

	instances.mu.Lock()
	calls := append([]recordedAppendsCall{}, instances.recordedAppends...)
	observedAt := instances.lastObservedAt
	instances.mu.Unlock()

	if len(calls) != 1 {
		t.Fatalf("RecordAppends called %d time(s), want 1: %+v", len(calls), calls)
	}

	if calls[0].nodeID != "g" || calls[0].appended["ns1"] != 10 {
		t.Fatalf("RecordAppends call = %+v, want nodeID=g appended={ns1:10}", calls[0])
	}

	// I-2: the stamp is the heartbeat's OWN receive time — the exact
	// instant HeartbeatInstance returned — not a fresh clock read at the
	// handler, which a mere non-zero check would happily accept.
	if !calls[0].at.Equal(observedAt) {
		t.Fatalf("RecordAppends at = %v, want the heartbeat's own ReceivedAt %v", calls[0].at, observedAt)
	}

	// An unknown instance's heartbeat is itself rejected (404) — RecordAppends
	// must not run for it at all.
	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/ghost/heartbeat",
		`{"written_total":1,"appended":{"ns2":1}}`)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown instance heartbeat: %d, want 404", resp.StatusCode)
	}

	instances.mu.Lock()
	stillOne := len(instances.recordedAppends)
	instances.mu.Unlock()
	if stillOne != 1 {
		t.Fatalf("RecordAppends ran for a rejected heartbeat: %d calls, want still 1", stillOne)
	}

	// RecordAppends failing must not fail the heartbeat itself.
	instances.mu.Lock()
	instances.recordAppendsErr = errRecordAppendsBoom
	instances.mu.Unlock()

	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat",
		`{"written_total":11,"appended":{"ns1":20}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat with a failing RecordAppends: %d, want 200 (best effort)", resp.StatusCode)
	}
}

// errUpsertUpdatesBoom is TestInstanceHeartbeat_AppliesNamespaceUpdates's
// injected UpsertNamespaceMemberState failure.
var errUpsertUpdatesBoom = errors.New("upsert namespace member state: boom")

// ackUpdates is the part of a heartbeat ack the namespace-update tests
// read (D4-14 / RFC-0024).
type ackUpdates struct {
	AcceptsUpdates bool  `json:"accepts_updates"`
	UpdatesApplied bool  `json:"updates_applied"`
	UpdatesKnown   int64 `json:"updates_known"`
}

// TestInstanceHeartbeat_AppliesNamespaceUpdates proves
// handleInstanceHeartbeat's wiring of UpsertNamespaceMemberState (D4-14 /
// RFC-0024): called with the heartbeat's own instance id and its Updates
// batch; never called when a beat carries no Updates at all (nothing
// dirty, or an old member); and the ack tells the member this directory
// reads Updates (accepts_updates).
func TestInstanceHeartbeat_AppliesNamespaceUpdates(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{{ID: "default.g-0", NodeID: "g", Status: cluster.InstanceActive}}

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat",
		`{"written_total":10,"updates":[{"namespace":"ns1","head":10,"has_sizes":true,"sizes":{"rows":10}}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat: %d, want 200", resp.StatusCode)
	}

	var ack ackUpdates
	decode(t, resp, &ack)
	if !ack.AcceptsUpdates || !ack.UpdatesApplied {
		t.Fatalf("ack = %+v, want accepts_updates and updates_applied both true", ack)
	}

	instances.mu.Lock()
	calls := append([]upsertedUpdatesCall{}, instances.upsertedUpdates...)
	instances.mu.Unlock()

	if len(calls) != 1 {
		t.Fatalf("UpsertNamespaceMemberState called %d time(s), want 1: %+v", len(calls), calls)
	}

	if calls[0].instanceID != "default.g-0" || len(calls[0].updates) != 1 || calls[0].updates[0].Namespace != "ns1" {
		t.Fatalf("call = %+v, want instance default.g-0, one update for ns1", calls[0])
	}

	// A beat with no Updates at all must not call it — never once per
	// heartbeat regardless of content — and is trivially applied.
	resp = opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat", `{"written_total":11}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat with no updates: %d, want 200", resp.StatusCode)
	}

	ack = ackUpdates{}
	decode(t, resp, &ack)
	if !ack.UpdatesApplied {
		t.Fatal("ack.updates_applied = false for a beat carrying no updates, want true (an empty batch is applied)")
	}

	instances.mu.Lock()
	stillOne := len(instances.upsertedUpdates)
	instances.mu.Unlock()
	if stillOne != 1 {
		t.Fatalf("UpsertNamespaceMemberState ran for a beat with no Updates: %d calls, want still 1", stillOne)
	}
}

// TestInstanceHeartbeat_FailedUpsertDoesNotAcknowledge: an apply that
// FAILED must still answer 200 (the lease is what a heartbeat is for) but
// must say updates_applied=false, so the member keeps those namespaces
// dirty and re-sends them. Answering a clean ack here is the silent loss
// the two-phase baseline exists to prevent: the directory would hold
// nothing for them and the member would never mention them again until
// they changed.
func TestInstanceHeartbeat_FailedUpsertDoesNotAcknowledge(t *testing.T) {
	ts, _, instances := indexHarness(t)
	instances.byGroup["g"] = []cluster.Instance{{ID: "default.g-0", NodeID: "g", Status: cluster.InstanceActive}}

	instances.mu.Lock()
	instances.upsertErr = errUpsertUpdatesBoom
	instances.mu.Unlock()

	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/instances/default.g-0/heartbeat",
		`{"written_total":12,"updates":[{"namespace":"ns1","head":12,"has_sizes":true,"sizes":{"rows":12}}]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat with a failing UpsertNamespaceMemberState: %d, want 200 (the lease still renews)", resp.StatusCode)
	}

	var ack ackUpdates
	decode(t, resp, &ack)
	if ack.UpdatesApplied {
		t.Fatal("ack.updates_applied = true after a failed apply — the member would acknowledge state the directory never stored")
	}

	if !ack.AcceptsUpdates {
		t.Fatal("ack.accepts_updates = false, want true — a failed apply does not stop this directory reading Updates")
	}
}
