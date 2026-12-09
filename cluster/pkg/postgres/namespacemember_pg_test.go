// namespacemember_pg_test.go — statefs_cluster_namespace_member_state
// (D4-14 / RFC-0024) against a REAL Postgres.
//
// Why this file exists, alongside namespacemove_pg_test.go and
// promotionfloor_pg_test.go: the set-based upsert (unnest arrays, one
// statement for hundreds of entries), the ON CONFLICT COALESCE that must
// never erase a part a later beat did not report, the pin join every read
// makes, the CASCADE on instance delete, and the merged reader's fallback
// are all real Postgres behavior — nothing an in-memory fake reproduces
// faithfully.
//
// Running it (same database as the other _pg_test.go files):
//
//	docker run -d --rm --name pg-updates-test \
//	  -e POSTGRES_PASSWORD=pw -p 55433:5432 postgres:16
//	TEST_DATABASE_URL='postgres://postgres:pw@localhost:55433/postgres?sslmode=disable' \
//	  go test ./cluster/pkg/postgres/ -run 'NamespaceMemberState' -race -count=1
//	docker rm -f pg-updates-test
//
// SKIPPED unless TEST_DATABASE_URL (or the older TEST_PG_DSN) is set —
// via pgMoveStore (namespacemove_pg_test.go), which also gives every test
// its OWN schema so they never see each other's rows.
package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// memberStateFixture is one group with a registered instance and a
// namespace pinned to it.
type memberStateFixture struct {
	t      *testing.T
	store  *Store
	ctx    context.Context
	nodeID string
}

func newMemberStateFixture(t *testing.T) *memberStateFixture {
	t.Helper()
	s := pgMoveStore(t)
	ctx := context.Background()
	nodeID := "member-state-group"
	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register group: %v", err)
	}

	return &memberStateFixture{t: t, store: s, ctx: ctx, nodeID: nodeID}
}

// registerInstance registers an ACTIVE replica with no position of its
// own — the reports under test all come from UpsertNamespaceMemberState,
// never RegisterInstance's own Marks.
func (f *memberStateFixture) registerInstance(id string) {
	f.t.Helper()
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: id, NodeID: f.nodeID, Role: cluster.RoleReplica, Status: cluster.InstanceActive, BaseURL: "http://x",
	}); err != nil {
		f.t.Fatalf("register instance %s: %v", id, err)
	}
}

// pin pins ns to the fixture's group.
func (f *memberStateFixture) pin(ns string) {
	f.t.Helper()
	if _, err := f.store.Pin(f.ctx, ns, f.nodeID); err != nil {
		f.t.Fatalf("pin %s: %v", ns, err)
	}
}

// upsert applies one beat's batch for instanceID, failing the test on
// error.
func (f *memberStateFixture) upsert(instanceID string, updates ...cluster.NamespaceUpdate) {
	f.t.Helper()
	if err := f.store.UpsertNamespaceMemberState(f.ctx, instanceID, updates, time.Now().UTC()); err != nil {
		f.t.Fatalf("upsert for %s: %v", instanceID, err)
	}
}

// rowsOf counts this instance's stored rows, whatever their pin state —
// the raw table, never the pin-scoped reader.
func (f *memberStateFixture) rowsOf(instanceID string) int {
	f.t.Helper()
	var n int
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM statefs_cluster_namespace_member_state WHERE instance_id = $1`, instanceID).Scan(&n); err != nil {
		f.t.Fatalf("count rows of %s: %v", instanceID, err)
	}

	return n
}

// ── the set-based upsert ─────────────────────────────────────────────

// TestNamespaceMemberState_InsertThenUpdate: a first beat inserts; a
// second, for the same (instance, namespace), updates head/sizes in
// place — read back with a plain SELECT, never through the merge helper,
// so this proves the ROWS, not the Go-side overlay.
func TestNamespaceMemberState_InsertThenUpdate(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")

	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 10, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 10, TotalBytes: 100}})

	var head, totalBytes int64
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT head, total_bytes FROM statefs_cluster_namespace_member_state WHERE instance_id = 'm1' AND namespace = 'ns-a'`,
	).Scan(&head, &totalBytes); err != nil {
		t.Fatalf("read back: %v", err)
	}

	if head != 10 || totalBytes != 100 {
		t.Fatalf("row = {head:%d, total_bytes:%d}, want {10, 100}", head, totalBytes)
	}

	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 25, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 25, TotalBytes: 250}})

	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT head, total_bytes FROM statefs_cluster_namespace_member_state WHERE instance_id = 'm1' AND namespace = 'ns-a'`,
	).Scan(&head, &totalBytes); err != nil {
		t.Fatalf("read back after update: %v", err)
	}

	if head != 25 || totalBytes != 250 {
		t.Fatalf("row after update = {head:%d, total_bytes:%d}, want {25, 250} (in place, not a second row)", head, totalBytes)
	}

	if n := f.rowsOf("m1"); n != 1 {
		t.Fatalf("rowCount = %d, want 1 (ON CONFLICT DO UPDATE, never a duplicate)", n)
	}
}

// TestNamespaceMemberState_IndexStatePreservedWhenOmitted: a beat that
// reports index state, followed by a beat dirty by head alone (HasIndexes
// false), must NOT erase the previously stored index_json — the whole
// point of the tri-state (never reported / reported empty / reported
// populated).
func TestNamespaceMemberState_IndexStatePreservedWhenOmitted(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")

	indexes := map[string]cluster.IndexState{"by_user": {State: "ready", BuiltThrough: 9, Epoch: 1}}
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 10, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 10}, HasIndexes: true, Indexes: indexes})

	// Second beat: head alone moved; HasIndexes is false (not measured
	// this beat — see node/loops.go updatesSince's cost-control rule).
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 11, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 11}})

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	row := byInstance["m1"]["ns-a"]
	if row.marks.Written != 11 {
		t.Fatalf("head after second beat = %d, want 11", row.marks.Written)
	}

	if row.indexes == nil || row.indexes["by_user"].BuiltThrough != 9 {
		t.Fatalf("indexes = %v, want the FIRST beat's {by_user: built_through 9} preserved, not erased", row.indexes)
	}
}

// TestNamespaceMemberState_SizesPreservedWhenOmitted: the same
// preservation rule, for the six size columns (dirty by index state
// alone — HasSizes false).
func TestNamespaceMemberState_SizesPreservedWhenOmitted(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")

	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 10, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 10, TotalBytes: 500}})
	// Second beat: dirty by index state alone.
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 10, HasIndexes: true, Indexes: map[string]cluster.IndexState{"by_user": {State: "ready"}}})

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	row := byInstance["m1"]["ns-a"]
	if !row.hasSize || row.size.TotalBytes != 500 {
		t.Fatalf("size = %+v hasSize=%v, want the FIRST beat's TotalBytes 500 preserved", row.size, row.hasSize)
	}
}

// TestNamespaceMemberState_512EntriesOneStatement: UpdatesCap's default
// (512) in one call — the set-based upsert must not be a loop in
// disguise, and every row must land.
func TestNamespaceMemberState_512EntriesOneStatement(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")

	const n = 512
	updates := make([]cluster.NamespaceUpdate, n)
	for i := 0; i < n; i++ {
		ns := fmt.Sprintf("ns-%04d", i)
		f.pin(ns)
		updates[i] = cluster.NamespaceUpdate{Namespace: ns, Head: int64(i), HasSizes: true, Sizes: cluster.NamespaceSize{Rows: int64(i)}}
	}

	if err := f.store.UpsertNamespaceMemberState(f.ctx, "m1", updates, time.Now().UTC()); err != nil {
		t.Fatalf("upsert 512: %v", err)
	}

	if got := f.rowsOf("m1"); got != n {
		t.Fatalf("rowCount = %d, want %d", got, n)
	}
}

// TestNamespaceMemberState_DuplicateNamespaceInBatch: a batch naming the
// same namespace twice must not fail. Postgres refuses an ON CONFLICT DO
// UPDATE that would touch one row twice in a single command ("cannot
// affect row a second time") and fails the WHOLE statement, so one
// malformed report would otherwise cost every other namespace in the
// beat. The LAST entry wins.
func TestNamespaceMemberState_DuplicateNamespaceInBatch(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.pin("ns-b")

	if err := f.store.UpsertNamespaceMemberState(f.ctx, "m1", []cluster.NamespaceUpdate{
		{Namespace: "ns-a", Head: 1, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 1}},
		{Namespace: "ns-b", Head: 7, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 7}},
		{Namespace: "ns-a", Head: 2, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 2}},
	}, time.Now().UTC()); err != nil {
		t.Fatalf("upsert with a duplicated namespace: %v", err)
	}

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	if byInstance["m1"]["ns-a"].marks.Written != 2 {
		t.Fatalf("ns-a = %+v, want the LAST entry for it (head 2)", byInstance["m1"]["ns-a"].marks)
	}

	if byInstance["m1"]["ns-b"].marks.Written != 7 {
		t.Fatalf("ns-b = %+v, want 7 — one bad entry must not cost the rest of the batch", byInstance["m1"]["ns-b"].marks)
	}
}

// ── ownership scoping (on the READ side) ─────────────────────────────

// TestNamespaceMemberState_ReadsAreScopedToTheGroupsPins: a member may
// report a namespace pinned to a DIFFERENT group, or not pinned at all
// (it holds data a repin or a delete moved out from under it). The row is
// written — silently dropping it would break the drift count a member
// measures lost state against — and then IGNORED by every read here, so
// it can never be mistaken for evidence about this group.
func TestNamespaceMemberState_ReadsAreScopedToTheGroupsPins(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("owned")

	other := "member-state-other-group"
	if err := f.store.Register(f.ctx, cluster.Node{ID: other, BaseURL: "http://y"}); err != nil {
		t.Fatalf("register other group: %v", err)
	}

	if _, err := f.store.Pin(f.ctx, "elsewhere", other); err != nil {
		t.Fatalf("pin elsewhere: %v", err)
	}

	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "owned", Head: 1, HasSizes: true},
		cluster.NamespaceUpdate{Namespace: "elsewhere", Head: 2, HasSizes: true},    // pinned to a DIFFERENT group
		cluster.NamespaceUpdate{Namespace: "never-pinned", Head: 3, HasSizes: true}, // not pinned at all
	)

	if n := f.rowsOf("m1"); n != 3 {
		t.Fatalf("stored rows = %d, want all 3 written (scoping is a read-side rule)", n)
	}

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	visible := byInstance["m1"]
	if len(visible) != 1 {
		t.Fatalf("visible rows = %+v, want only 'owned' — the other two are not this group's namespaces", visible)
	}

	if _, ok := visible["owned"]; !ok {
		t.Fatalf("visible rows = %+v, want 'owned'", visible)
	}
}

// beat sends one heartbeat for instanceID carrying the capped detail a
// real member's buildHeartbeat would have built for `detail` — the blob
// half of the merge rule, written the way a real member writes it.
func (f *memberStateFixture) beat(instanceID string, seq, epoch int64, detail map[string]cluster.NamespaceSize) cluster.HeartbeatAck {
	f.t.Helper()
	hb := cluster.Heartbeat{
		Seq: seq, UpdatesEpoch: epoch,
		Marks: map[string]cluster.Marks{}, Sizes: map[string]cluster.NamespaceSize{},
		Indexes: map[string]map[string]cluster.IndexState{},
	}

	for ns, sz := range detail {
		hb.Marks[ns] = cluster.Marks{Heard: sz.Rows, Written: sz.Rows}
		hb.Sizes[ns] = sz
		hb.WrittenTotal += sz.Rows
	}

	ack, _, err := f.store.HeartbeatInstance(f.ctx, instanceID, hb)
	if err != nil {
		f.t.Fatalf("heartbeat %s (seq %d): %v", instanceID, seq, err)
	}

	return ack
}

// TestInstancesByGroup_CappedDetailWinsOverAStalerRow is the merge rule of
// RFC-0024 §6.4, and the reason it is the way round it is. The capped
// Marks/Sizes/Indexes detail is rewritten by EVERY beat, while a table row
// can lag by however many beats the per-beat cap needs to drain — so for
// the namespaces the detail names, the blob is never the older evidence
// and must win. It carries the index state too: an absent entry there has
// always meant "no index open on this member", so reading a row's index
// state for a namespace the detail describes would resurrect a
// declaration the member has since dropped.
func TestInstancesByGroup_CappedDetailWinsOverAStalerRow(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("in-detail")
	f.pin("row-only")

	// An older, capped beat is what put these rows on file.
	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "in-detail", Head: 5, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 5},
			HasIndexes: true, Indexes: map[string]cluster.IndexState{"by_user": {State: "ready", BuiltThrough: 5, Epoch: 1}}},
		cluster.NamespaceUpdate{Namespace: "row-only", Head: 900, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 900}},
	)

	// This beat's detail names in-detail at a FRESHER head, and no index.
	f.beat("m1", 1, 0, map[string]cluster.NamespaceSize{"in-detail": {Rows: 12, TotalBytes: 120}})

	members, err := f.store.InstancesByGroup(f.ctx, f.nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}

	if len(members) != 1 {
		t.Fatalf("members = %d, want 1", len(members))
	}

	m := members[0]
	if m.Marks["in-detail"].Written != 12 {
		t.Fatalf("Marks[in-detail] = %+v, want 12 from THIS beat's capped detail, not 5 from the staler row", m.Marks["in-detail"])
	}

	if m.Sizes["in-detail"].TotalBytes != 120 {
		t.Fatalf("Sizes[in-detail] = %+v, want this beat's own footprint", m.Sizes["in-detail"])
	}

	if _, resurrected := m.Indexes["in-detail"]; resurrected {
		t.Fatalf("Indexes = %+v, want no entry for in-detail — the beat's detail named no index for it", m.Indexes)
	}

	if m.Marks["row-only"].Written != 900 {
		t.Fatalf("Marks[row-only] = %+v, want 900 from the table — MarksCap must not hide it", m.Marks["row-only"])
	}
}

// TestInstancesByGroup_AMovedNamespaceLeavesTheBlobOnTheNextBeat is what
// closes the hazard a frozen blob would have opened. The capped detail is
// rewritten every beat, so a namespace the member no longer holds simply
// stops appearing in it — exactly as it did before this table existed —
// and cluster.FloorShortfall, which iterates the reference primary's
// marks, is never blocked on a namespace the group has lost.
func TestInstancesByGroup_AMovedNamespaceLeavesTheBlobOnTheNextBeat(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("still-here")
	f.pin("moved-away")

	f.beat("m1", 1, 0, map[string]cluster.NamespaceSize{
		"still-here": {Rows: 10}, "moved-away": {Rows: 72000},
	})
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "still-here", Head: 10, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 10}})

	target := "member-state-moved-target"
	if err := f.store.Register(f.ctx, cluster.Node{ID: target, BaseURL: "http://z"}); err != nil {
		t.Fatalf("register target group: %v", err)
	}

	if err := f.store.Repin(f.ctx, "moved-away", target); err != nil {
		t.Fatalf("repin: %v", err)
	}

	// The member's next beat no longer holds it, so its detail no longer
	// names it.
	f.beat("m1", 2, 0, map[string]cluster.NamespaceSize{"still-here": {Rows: 12}})

	members, err := f.store.InstancesByGroup(f.ctx, f.nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}

	if _, stale := members[0].Marks["moved-away"]; stale {
		t.Fatalf("Marks = %+v, want no entry for a namespace this group no longer owns — it would block every promotion", members[0].Marks)
	}

	if members[0].Marks["still-here"].Written != 12 {
		t.Fatalf("Marks[still-here] = %+v, want 12", members[0].Marks["still-here"])
	}
}

// ── cleanup ──────────────────────────────────────────────────────────

// TestNamespaceMemberState_CascadeOnInstanceDelete: deregistering an
// instance removes its member-state rows via the schema's ON DELETE
// CASCADE — no Go-side cleanup code needed or expected.
func TestNamespaceMemberState_CascadeOnInstanceDelete(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 1, HasSizes: true})

	removed, err := f.store.DeregisterInstance(f.ctx, "m1")
	if err != nil || !removed {
		t.Fatalf("deregister: removed=%v err=%v", removed, err)
	}

	if n := f.rowsOf("m1"); n != 0 {
		t.Fatalf("rowCount = %d after deregister, want 0 (ON DELETE CASCADE)", n)
	}
}

// TestNamespaceMemberState_UnpinLeavesRowsInvisibleNotDeleted: deleting a
// namespace's pin makes its rows invisible to every read here, and that
// is ENOUGH. Deleting them would shrink the row count a member measures
// directory drift against (HeartbeatAck.UpdatesKnown), so every namespace
// delete would cost each member of the group a full re-report pass for
// nothing.
func TestNamespaceMemberState_UnpinLeavesRowsInvisibleNotDeleted(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 1, HasSizes: true})

	if err := f.store.Unpin(f.ctx, "ns-a"); err != nil {
		t.Fatalf("unpin: %v", err)
	}

	if n := f.rowsOf("m1"); n != 1 {
		t.Fatalf("rowCount = %d after unpin, want the row kept (the drift count must not move)", n)
	}

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	if len(byInstance["m1"]) != 0 {
		t.Fatalf("visible rows = %+v, want none — an unpinned namespace is nobody's evidence", byInstance["m1"])
	}
}

// TestNamespaceMemberState_PinOfAReusedNameClearsOldRows: a name pinned
// again after a delete starts life over, so whatever a member reported
// about the previous incarnation goes with it — a re-created namespace
// must never inherit a head or an index state that predates it.
func TestNamespaceMemberState_PinOfAReusedNameClearsOldRows(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 5000, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 5000}})

	if err := f.store.Unpin(f.ctx, "ns-a"); err != nil {
		t.Fatalf("unpin: %v", err)
	}

	f.pin("ns-a") // the name is used again

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	if len(byInstance["m1"]) != 0 {
		t.Fatalf("visible rows = %+v, want none — the previous incarnation's head must not resurface", byInstance["m1"])
	}
}

// TestNamespaceMemberState_CleanupOnRepin: repinning a namespace to a
// different group also clears its old member-state rows. Leaving them
// inert would be wrong here in a way it is not for Unpin: a move BACK
// would make them visible again, and the old group's members — which
// still have the namespace in their acknowledged baselines — would never
// re-report it. Deleting them makes the old members' drift count notice.
func TestNamespaceMemberState_CleanupOnRepin(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 1, HasSizes: true})

	other := "member-state-repin-target"
	if err := f.store.Register(f.ctx, cluster.Node{ID: other, BaseURL: "http://z"}); err != nil {
		t.Fatalf("register target group: %v", err)
	}

	if err := f.store.Repin(f.ctx, "ns-a", other); err != nil {
		t.Fatalf("repin: %v", err)
	}

	var rowCount int
	if err := f.store.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM statefs_cluster_namespace_member_state WHERE namespace = 'ns-a'`).Scan(&rowCount); err != nil {
		t.Fatalf("count: %v", err)
	}

	if rowCount != 0 {
		t.Fatalf("rowCount = %d after repin, want 0 (the old group's evidence must not survive the move)", rowCount)
	}
}

// ── the drift signal ─────────────────────────────────────────────────

// TestHeartbeatInstance_AckCarriesUpdatesKnown: every accepted heartbeat
// answers how many namespace rows the directory holds for the reporting
// instance, which is what a member compares its own acknowledged baseline
// against. Counted BEFORE this beat's batch is applied (the API layer
// applies it after HeartbeatInstance returns), and it must FALL when rows
// go missing behind the member's back — here, a repin.
func TestHeartbeatInstance_AckCarriesUpdatesKnown(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.pin("ns-b")
	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "ns-a", Head: 1, HasSizes: true},
		cluster.NamespaceUpdate{Namespace: "ns-b", Head: 1, HasSizes: true},
	)

	ack, _, err := f.store.HeartbeatInstance(f.ctx, "m1", cluster.Heartbeat{Seq: 1, WrittenTotal: 2})
	if err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	if !ack.AcceptsUpdates || ack.UpdatesKnown != 2 {
		t.Fatalf("ack = %+v, want accepts_updates true and updates_known 2", ack)
	}

	target := "member-state-drift-target"
	if err := f.store.Register(f.ctx, cluster.Node{ID: target, BaseURL: "http://z"}); err != nil {
		t.Fatalf("register target group: %v", err)
	}

	if err := f.store.Repin(f.ctx, "ns-b", target); err != nil {
		t.Fatalf("repin: %v", err)
	}

	ack, _, err = f.store.HeartbeatInstance(f.ctx, "m1", cluster.Heartbeat{Seq: 2, WrittenTotal: 2})
	if err != nil {
		t.Fatalf("second heartbeat: %v", err)
	}

	if ack.UpdatesKnown != 1 {
		t.Fatalf("updates_known = %d after a repin took a row away, want 1 — the member must be able to notice", ack.UpdatesKnown)
	}
}

// ── the merged reader ────────────────────────────────────────────────

// TestInstancesByGroup_MergesNamespaceUpdatesOverLegacyBlob: a member
// with a legacy capped blob (RegisterInstance's own Marks/Sizes — this
// test seeds it directly to stand in for what a real heartbeat would
// have stored) PLUS namespace_member_state rows for namespaces the blob
// never carried: InstancesByGroup must show BOTH — the blob's own
// namespace untouched, and the new table's namespaces newly visible.
func TestInstancesByGroup_MergesNamespaceUpdatesOverLegacyBlob(t *testing.T) {
	f := newMemberStateFixture(t)
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: "m1", NodeID: f.nodeID, Role: cluster.RoleReplica, Status: cluster.InstanceActive, BaseURL: "http://x",
		WrittenTotal: 10, Marks: map[string]cluster.Marks{"blob-only": {Heard: 10, Written: 10}},
	}); err != nil {
		t.Fatalf("register instance: %v", err)
	}

	f.pin("blob-only")
	f.pin("table-only")
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "table-only", Head: 99, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 99}})

	members, err := f.store.InstancesByGroup(f.ctx, f.nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}

	if len(members) != 1 {
		t.Fatalf("members = %d, want 1", len(members))
	}

	m := members[0]
	if m.Marks["blob-only"].Written != 10 {
		t.Fatalf("Marks[blob-only] = %+v, want the legacy blob's Written 10 UNTOUCHED", m.Marks["blob-only"])
	}

	if m.Marks["table-only"].Written != 99 {
		t.Fatalf("Marks[table-only] = %+v, want 99 from namespace_member_state — MarksCap must not hide it", m.Marks["table-only"])
	}
}

// TestInstancesByGroup_NoRowsFallsBackToBlobUnchanged: an instance with
// ZERO rows in namespace_member_state (an old member, or a new one before
// its first Updates beat) is returned with its legacy blob exactly as
// scanInstance decoded it, PIN OR NO PIN — the fallback that guarantees
// the floor never sees LESS than it did before this table existed, and
// the reason an old member's reports are never filtered (its blob is
// rewritten every beat, so it cannot go stale).
func TestInstancesByGroup_NoRowsFallsBackToBlobUnchanged(t *testing.T) {
	f := newMemberStateFixture(t)
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: "old-member", NodeID: f.nodeID, Role: cluster.RoleReplica, Status: cluster.InstanceActive, BaseURL: "http://x",
		WrittenTotal: 5, Marks: map[string]cluster.Marks{"ns-a": {Heard: 5, Written: 5}},
	}); err != nil {
		t.Fatalf("register instance: %v", err)
	}

	members, err := f.store.InstancesByGroup(f.ctx, f.nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}

	if len(members) != 1 || members[0].Marks["ns-a"].Written != 5 {
		t.Fatalf("members = %+v, want the old member's blob unchanged", members)
	}
}

// TestNamespaceMemberState_EmptyIndexReportReplacesStoredState: HasIndexes
// true with NO open indexes (a nil map — the wire's omitempty drops an
// empty one) is a REPORT, not an omission: the stored state must become
// empty, or a dropped declaration's last state would stay on file forever.
func TestNamespaceMemberState_EmptyIndexReportReplacesStoredState(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")

	indexes := map[string]cluster.IndexState{"by_user": {State: "ready", BuiltThrough: 9, Epoch: 1}}
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 10, HasIndexes: true, Indexes: indexes})
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 10, HasIndexes: true}) // reported: nothing open

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	row := byInstance["m1"]["ns-a"]
	if row.indexes == nil || len(row.indexes) != 0 {
		t.Fatalf("indexes = %v, want a reported, EMPTY state (non-nil, no entries)", row.indexes)
	}
}

// ─── the process life (RFC-0024 §6.7) ────────────────────────────────────
//
// Instance ids are stable — StatefulSet pod names — so the rows a member
// wrote outlive its restart. The heartbeat's own epoch is what tells one
// process's life from the next, and the clear rides the heartbeat's own
// statement because two directory pods share one Postgres.

// TestHeartbeatInstance_ANewProcessLifeClearsTheRows: a member that came
// back holding nothing must not keep speaking through the rows its
// previous life wrote.
func TestHeartbeatInstance_ANewProcessLifeClearsTheRows(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.pin("ns-b")
	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "ns-a", Head: 72000, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 72000}},
		cluster.NamespaceUpdate{Namespace: "ns-b", Head: 5, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 5}},
	)

	ack := f.beat("m1", 1, 1000, map[string]cluster.NamespaceSize{"ns-a": {Rows: 72000}, "ns-b": {Rows: 5}})
	if ack.UpdatesKnown != 0 {
		t.Fatalf("updates_known = %d on the first beat of a new life, want 0 — it must describe the state AFTER the clear",
			ack.UpdatesKnown)
	}

	if n := f.rowsOf("m1"); n != 0 {
		t.Fatalf("rows = %d after a beat with a new epoch, want 0", n)
	}
}

// TestHeartbeatInstance_TheSameProcessLifeClearsNothing: the ordinary
// case. Every beat of one process life carries the same epoch, and none of
// them may touch the rows.
func TestHeartbeatInstance_TheSameProcessLifeClearsNothing(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")

	f.beat("m1", 1, 4242, map[string]cluster.NamespaceSize{"ns-a": {Rows: 1}})
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 1, HasSizes: true})

	ack := f.beat("m1", 2, 4242, map[string]cluster.NamespaceSize{"ns-a": {Rows: 1}})
	if n := f.rowsOf("m1"); n != 1 {
		t.Fatalf("rows = %d after a second beat of the SAME life, want the row kept", n)
	}

	if ack.UpdatesKnown != 1 {
		t.Fatalf("updates_known = %d, want 1", ack.UpdatesKnown)
	}
}

// TestHeartbeatInstance_RowsSurviveReRegistrationUntilTheFirstHeartbeat:
// a crash-looping member's kept position is EVIDENCE until it heartbeats
// (D4-13's position_kept_role), and its rows are part of that evidence.
// They must survive re-registration exactly as marks_json does, and go
// only when the new life actually reports.
func TestHeartbeatInstance_RowsSurviveReRegistrationUntilTheFirstHeartbeat(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 72000, HasSizes: true})

	f.registerInstance("m1") // the pod came back and re-registered
	if n := f.rowsOf("m1"); n != 1 {
		t.Fatalf("rows = %d after re-registration, want the row kept — a crash-looping member's position is evidence until it beats", n)
	}

	f.beat("m1", 1, 777, nil)
	if n := f.rowsOf("m1"); n != 0 {
		t.Fatalf("rows = %d after the new life's first heartbeat, want 0", n)
	}
}

// TestHeartbeatInstance_ARolledBackMemberLosesItsRows: epoch 0 is reserved
// for a member that sends none — one rolled back to a build with no
// Updates at all. Its rows would otherwise outrank the nothing it now
// says, for ever; after the clear, readers fall back to the capped blob it
// is still sending.
func TestHeartbeatInstance_ARolledBackMemberLosesItsRows(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.pin("ns-b")

	f.beat("m1", 1, 900, map[string]cluster.NamespaceSize{"ns-a": {Rows: 3}})
	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "ns-a", Head: 3, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 3}},
		cluster.NamespaceUpdate{Namespace: "ns-b", Head: 99, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 99}},
	)

	// Rolled back: the beat carries the capped detail and no epoch.
	f.beat("m1", 2, 0, map[string]cluster.NamespaceSize{"ns-a": {Rows: 4}})
	if n := f.rowsOf("m1"); n != 0 {
		t.Fatalf("rows = %d after a beat with no epoch against a stored one, want 0", n)
	}

	members, err := f.store.InstancesByGroup(f.ctx, f.nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}

	if members[0].Marks["ns-a"].Written != 4 {
		t.Fatalf("Marks[ns-a] = %+v, want 4 from the blob this member is still sending", members[0].Marks["ns-a"])
	}

	if _, stale := members[0].Marks["ns-b"]; stale {
		t.Fatalf("Marks = %+v, want nothing left from a row this member can no longer speak for", members[0].Marks)
	}
}

// ─── tombstones (RFC-0024 §6.6) ──────────────────────────────────────────

// TestNamespaceMemberState_TombstoneDeletesTheRow: a namespace the member
// has stopped holding leaves the table, in the same transaction as the
// rest of that beat's batch.
func TestNamespaceMemberState_TombstoneDeletesTheRow(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.pin("ns-b")
	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "ns-a", Head: 1, HasSizes: true},
		cluster.NamespaceUpdate{Namespace: "ns-b", Head: 2, HasSizes: true},
	)

	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "ns-a", Gone: true},
		cluster.NamespaceUpdate{Namespace: "ns-b", Head: 3, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 3}},
	)

	if n := f.rowsOf("m1"); n != 1 {
		t.Fatalf("rows = %d after a beat carrying one tombstone and one report, want 1", n)
	}

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	if _, ghost := byInstance["m1"]["ns-a"]; ghost {
		t.Fatalf("rows = %+v, want ns-a gone", byInstance["m1"])
	}

	if byInstance["m1"]["ns-b"].marks.Written != 3 {
		t.Fatalf("ns-b = %+v, want the report in the same batch to have landed", byInstance["m1"]["ns-b"].marks)
	}
}

// TestNamespaceMemberState_TombstoneIsScopedToTheReportingInstance: one
// member's tombstone must never take another member's row with it.
func TestNamespaceMemberState_TombstoneIsScopedToTheReportingInstance(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.registerInstance("m2")
	f.pin("ns-a")
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 1, HasSizes: true})
	f.upsert("m2", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 1, HasSizes: true})

	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Gone: true})

	if n := f.rowsOf("m1"); n != 0 {
		t.Fatalf("m1 rows = %d, want 0", n)
	}

	if n := f.rowsOf("m2"); n != 1 {
		t.Fatalf("m2 rows = %d, want its own row untouched", n)
	}
}

// TestNamespaceMemberState_TombstoneAndReportForOneNamespaceLastWins: the
// dedup rule, which is what keeps a delete from racing an upsert inside
// one statement. The member cannot produce such a batch (a namespace it
// holds cancels its own tombstone), but the directory reads a wire value
// and must not be breakable by one.
func TestNamespaceMemberState_TombstoneAndReportForOneNamespaceLastWins(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")

	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "ns-a", Gone: true},
		cluster.NamespaceUpdate{Namespace: "ns-a", Head: 9, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 9}},
	)

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read back: %v", err)
	}

	if byInstance["m1"]["ns-a"].marks.Written != 9 {
		t.Fatalf("ns-a = %+v, want the LAST entry for it (the report, head 9)", byInstance["m1"]["ns-a"].marks)
	}
}

// ─── Pin's cleanup is part of Pin's own statement (RFC-0024 §6.8) ────────

// TestNamespaceMemberState_PinCreatesAndClearsInOneStatement: creating a
// pin for a reused name clears the previous incarnation's rows; resolving
// a pin that already exists deletes nothing, so the hot path stays what it
// was.
func TestNamespaceMemberState_PinCreatesAndClearsInOneStatement(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-a")
	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "ns-a", Head: 5000, HasSizes: true})

	// The hot path: the pin already exists, and nothing may be deleted.
	f.pin("ns-a")
	if n := f.rowsOf("m1"); n != 1 {
		t.Fatalf("rows = %d after re-resolving an existing pin, want the row untouched", n)
	}

	// The name is deleted and used again: the rows start over with it.
	if err := f.store.Unpin(f.ctx, "ns-a"); err != nil {
		t.Fatalf("unpin: %v", err)
	}

	f.pin("ns-a")
	if n := f.rowsOf("m1"); n != 0 {
		t.Fatalf("rows = %d after the name was pinned again, want 0 — a recreated namespace must not inherit a head", n)
	}
}

// TestNamespaceMemberState_PinDoesNotOutliveAFailedCleanup is why the
// cleanup rides Pin's own statement rather than following it. Two
// statements can come apart: the pin is created, the cleanup fails, the
// caller sees an error — and the name is now pinned with the previous
// incarnation's rows attached, which nothing will ever clean up. Dropping
// the table is the bluntest way to make the cleanup fail; what it proves
// is atomicity, not the failure.
func TestNamespaceMemberState_PinDoesNotOutliveAFailedCleanup(t *testing.T) {
	f := newMemberStateFixture(t)
	if _, err := f.store.db.ExecContext(f.ctx, `DROP TABLE statefs_cluster_namespace_member_state`); err != nil {
		t.Fatalf("drop table: %v", err)
	}

	if _, err := f.store.Pin(f.ctx, "ns-a", f.nodeID); err == nil {
		t.Fatal("Pin succeeded with no member-state table, want the whole statement to fail")
	}

	if _, ok, err := f.store.Lookup(f.ctx, "ns-a"); err != nil || ok {
		t.Fatalf("lookup after a failed Pin: ok=%v err=%v, want no pin — the insert and its cleanup are one statement", ok, err)
	}
}

// ── namespaceMemberStateByInstance, a malformed row ──────────────────

// TestNamespaceMemberStateByInstance_MalformedIndexesNamesTheRow: the upsert
// only ever writes an object (or SQL NULL), but the column is plain JSONB,
// so a row from an older build, a manual repair or a bug can hold valid JSON
// of the wrong shape. The read must fail LOUDLY and say which
// (instance, namespace) row it was — one silent skip would hide the very
// row an operator needs to fix — and it must not hand back a partial map.
func TestNamespaceMemberStateByInstance_MalformedIndexesNamesTheRow(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-bad")

	tests := []struct {
		name string
		json string
	}{
		{name: "a string", json: `"x"`},
		{name: "a number", json: `5`},
		{name: "a boolean", json: `true`},
		{name: "an array", json: `[1, 2]`},
		{name: "an index that is not an object", json: `{"by_user": "ready"}`},
		{name: "an index with a mistyped field", json: `{"by_user": {"state": 5}}`},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := f.store.db.ExecContext(f.ctx,
				`INSERT INTO statefs_cluster_namespace_member_state (instance_id, namespace, head, indexes_json)
				 VALUES ('m1', 'ns-bad', 1, $1::jsonb)
				 ON CONFLICT (instance_id, namespace) DO UPDATE SET indexes_json = EXCLUDED.indexes_json`, tc.json); err != nil {
				t.Fatalf("seed malformed row: %v", err)
			}

			byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
			if err == nil {
				t.Fatalf("read of indexes_json %s = nil error, want a decode error", tc.json)
			}

			if !strings.Contains(err.Error(), "m1/ns-bad") {
				t.Fatalf("error = %q, want it to name the row as instance/namespace (m1/ns-bad)", err)
			}

			if byInstance != nil {
				t.Fatalf("result = %+v on error, want nil — never a partial read", byInstance)
			}
		})
	}
}

// TestNamespaceMemberStateByInstance_JSONNullIsNotReported: a JSON null in
// the column is the one legitimate "not reported" spelling besides SQL NULL,
// so it reads back clean with no index state — it is not "malformed".
func TestNamespaceMemberStateByInstance_JSONNullIsNotReported(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("ns-null")

	if _, err := f.store.db.ExecContext(f.ctx,
		`INSERT INTO statefs_cluster_namespace_member_state (instance_id, namespace, head, indexes_json)
		 VALUES ('m1', 'ns-null', 1, 'null'::jsonb)`); err != nil {
		t.Fatalf("seed null row: %v", err)
	}

	byInstance, err := namespaceMemberStateByInstance(f.ctx, f.store.db, f.nodeID, []string{"m1"})
	if err != nil {
		t.Fatalf("read of indexes_json null = %v, want no error", err)
	}

	if row := byInstance["m1"]["ns-null"]; row.indexes != nil {
		t.Fatalf("indexes = %v, want nil (never reported) for a JSON null", row.indexes)
	}
}

// ── InstancesForNamespace: the route answer's replica read ───────────

// TestInstancesForNamespace_OneNamespaceOnly: every member comes back with
// the resolved namespace's position and nothing about any other namespace —
// no second Marks entry, no Sizes, no Indexes — whether the position came
// from a table row or the member's capped blob. This is the property the
// route answer's tenant-facing replica list rests on (SR-29).
func TestInstancesForNamespace_OneNamespaceOnly(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.registerInstance("m2")
	f.registerInstance("m3")
	for _, ns := range []string{"mine", "other-a", "other-b"} {
		f.pin(ns)
	}

	// m1 reports through the table only; m2 through the capped blob only;
	// m3 has reported nothing about "mine".
	f.upsert("m1",
		cluster.NamespaceUpdate{Namespace: "mine", Head: 40, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 40}},
		cluster.NamespaceUpdate{Namespace: "other-a", Head: 5000, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 5000}})
	f.beat("m2", 1, 0, map[string]cluster.NamespaceSize{"mine": {Rows: 90}, "other-b": {Rows: 6000}})
	f.upsert("m3", cluster.NamespaceUpdate{Namespace: "other-a", Head: 7000, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 7000}})

	got, err := f.store.InstancesForNamespace(f.ctx, f.nodeID, "mine")
	if err != nil {
		t.Fatalf("InstancesForNamespace: %v", err)
	}

	positions := map[string]int64{}
	for _, in := range got {
		if len(in.Sizes) != 0 || in.SizesTotal != nil || len(in.Indexes) != 0 {
			t.Fatalf("%s carries per-namespace detail beyond the position: %+v", in.ID, in)
		}

		for ns := range in.Marks {
			if ns != "mine" {
				t.Fatalf("%s carries marks for %q, a namespace nobody asked about", in.ID, ns)
			}
		}

		positions[in.ID] = in.Marks["mine"].Written
	}

	want := map[string]int64{"m1": 40, "m2": 90, "m3": 0}
	if fmt.Sprint(positions) != fmt.Sprint(want) {
		t.Fatalf("positions on mine: got %v, want %v", positions, want)
	}

	if _, has := got[indexOfInstance(got, "m3")].Marks["mine"]; has {
		t.Fatal("a member that reported nothing about the namespace has no marks for it, not a zero entry")
	}
}

// TestInstancesForNamespace_BlobWinsOverAStalerRow: the same precedence as
// the merged reader (RFC-0024 §6.4) — the blob is rewritten by every beat,
// so where it names the namespace it is never the older evidence.
func TestInstancesForNamespace_BlobWinsOverAStalerRow(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	f.pin("mine")

	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "mine", Head: 10, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 10}})
	f.beat("m1", 1, 0, map[string]cluster.NamespaceSize{"mine": {Rows: 25}})

	got, err := f.store.InstancesForNamespace(f.ctx, f.nodeID, "mine")
	if err != nil {
		t.Fatalf("InstancesForNamespace: %v", err)
	}

	if len(got) != 1 || got[0].Marks["mine"].Written != 25 {
		t.Fatalf("the blob's 25 wins over the row's 10: %+v", got)
	}
}

// TestInstancesForNamespace_RowOfANamespacePinnedElsewhereIsIgnored: the pin
// join is the same scoping rule every per-namespace read makes — a row for a
// namespace now pinned to another group is not evidence about this one.
func TestInstancesForNamespace_RowOfANamespacePinnedElsewhereIsIgnored(t *testing.T) {
	f := newMemberStateFixture(t)
	f.registerInstance("m1")
	if err := f.store.Register(f.ctx, cluster.Node{ID: "elsewhere", BaseURL: "http://y"}); err != nil {
		t.Fatalf("register other group: %v", err)
	}

	if _, err := f.store.Pin(f.ctx, "moved", "elsewhere"); err != nil {
		t.Fatalf("pin moved: %v", err)
	}

	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "moved", Head: 33, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 33}})

	got, err := f.store.InstancesForNamespace(f.ctx, f.nodeID, "moved")
	if err != nil {
		t.Fatalf("InstancesForNamespace: %v", err)
	}

	if len(got) != 1 || len(got[0].Marks) != 0 {
		t.Fatalf("no position for a namespace pinned to another group: %+v", got)
	}
}

// TestInstancesForNamespace_UnknownGroupIsEmpty: no members, no error.
func TestInstancesForNamespace_UnknownGroupIsEmpty(t *testing.T) {
	f := newMemberStateFixture(t)
	got, err := f.store.InstancesForNamespace(f.ctx, "no-such-group", "mine")
	if err != nil || len(got) != 0 {
		t.Fatalf("an unknown group answers nothing: %+v, %v", got, err)
	}
}

func indexOfInstance(in []cluster.Instance, id string) int {
	for i := range in {
		if in[i].ID == id {
			return i
		}
	}

	return -1
}

// TestInstancesForNamespace_MarksWithoutSizesTakesTheRow: a blob entry in
// Marks but not Sizes is outside the capped detail, so the table row wins —
// the merged reader's rule, so the route answer and the console agree.
func TestInstancesForNamespace_MarksWithoutSizesTakesTheRow(t *testing.T) {
	f := newMemberStateFixture(t)
	f.pin("mine")
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: "m1", NodeID: f.nodeID, Role: cluster.RoleReplica, Status: cluster.InstanceActive, BaseURL: "http://x",
		Marks: map[string]cluster.Marks{"mine": {Heard: 5, Written: 5}},
	}); err != nil {
		t.Fatalf("register: %v", err)
	}

	f.upsert("m1", cluster.NamespaceUpdate{Namespace: "mine", Head: 60, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: 60}})

	for _, read := range []func() ([]cluster.Instance, error){
		func() ([]cluster.Instance, error) { return f.store.InstancesForNamespace(f.ctx, f.nodeID, "mine") },
		func() ([]cluster.Instance, error) { return f.store.InstancesByGroup(f.ctx, f.nodeID) },
	} {
		got, err := read()
		if err != nil || len(got) != 1 || got[0].Marks["mine"].Written != 60 {
			t.Fatalf("the row's 60 wins over a marks-only blob entry, in both readers: %+v, %v", got, err)
		}
	}
}
