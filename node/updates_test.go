// updates_test.go — per-namespace updates (Heartbeat.Updates, node/loops.go
// updatesSince/takeUpdates/settleUpdates): dirty detection across head,
// sizes and index state; the cap, tiers and drain reserve (mirroring
// appended_test.go's own coverage for the mechanism this generalizes);
// the two-phase baseline (a beat that was not applied must be re-sent, an
// applied one must not); the drift check that repairs rows lost behind
// the member's back; the restart drain; and the ack-negotiated switch
// between Updates and the legacy capped Marks/Sizes/Indexes detail.
// White-box (package node) so tests can inspect n.ackedUpdates/
// n.pendingUpdates directly rather than infer them from the wire.
package node

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// noIndexes is the indexesFor closure for tests that do not care about
// index state at all.
func noIndexes(string) map[string]cluster.IndexState { return nil }

// updatesBaselineNode is a Node with nothing but what updatesSince reads —
// the cap and the four baseline maps. Mirrors appended_test.go's own
// baselineNode, for the same reason: no engine can be made to fail one
// read on demand, nor produce two exactly equal dirty entries reproducibly.
func updatesBaselineNode(updatesCap int) *Node {
	return &Node{
		cfg:                Config{UpdatesCap: updatesCap},
		log:                slog.New(slog.NewTextHandler(io.Discard, nil)),
		ackedUpdates:       map[string]updateBaseline{},
		pendingUpdates:     map[string]updateBaseline{},
		owedTombstones:     map[string]struct{}{},
		pendingTombstones:  map[string]struct{}{},
		sampledUpdateHeads: map[string]int64{},
		updateWaitSince:    map[string]uint64{},
		updatesEpoch:       processEpoch(),
	}
}

// TestUpdatesSince_DirtyByHeadReported: a namespace never acknowledged
// before is dirty at its full head — the baseline for a namespace not
// yet acknowledged is the zero value.
func TestUpdatesSince_DirtyByHeadReported(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a", "b"}
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 10}, "b": {Rows: 4}}

	updates, overflow := n.updatesSince(held, sizes, noIndexes)
	n.commitPendingUpdates()

	if len(updates) != 2 || overflow != 0 {
		t.Fatalf("updates=%v overflow=%d, want both namespaces dirty", updates, overflow)
	}

	byNS := map[string]cluster.NamespaceUpdate{}
	for _, u := range updates {
		byNS[u.Namespace] = u
	}

	if byNS["a"].Head != 10 || !byNS["a"].HasSizes || byNS["a"].Sizes.Rows != 10 {
		t.Fatalf("update[a] = %+v, want head 10 with sizes attached", byNS["a"])
	}

	if n.ackedUpdates["a"].head != 10 || n.ackedUpdates["b"].head != 4 {
		t.Fatalf("ackedUpdates = %+v, want {a:10, b:4} after commit", n.ackedUpdates)
	}
}

// TestUpdatesSince_UnchangedNotReported: a second beat with nothing
// changed — same head, same sizes, same (absent) indexes — carries no
// update for a namespace once its baseline is acknowledged.
func TestUpdatesSince_UnchangedNotReported(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a"}
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 10, TotalBytes: 100}}

	n.updatesSince(held, sizes, noIndexes)
	n.commitPendingUpdates()

	updates, overflow := n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 0 || overflow != 0 {
		t.Fatalf("updates=%v overflow=%d, want none (nothing changed since the acknowledged baseline)", updates, overflow)
	}
}

// TestUpdatesSince_DirtyBySizesOnlyWithoutHeadChange: a compaction pass
// can move bytes from WAL to blocks with the row count — and so the head
// — unchanged. That must still be reported: sizes are compared by the
// WHOLE struct, not by Rows alone.
func TestUpdatesSince_DirtyBySizesOnlyWithoutHeadChange(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a"}
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 10, WALBytes: 1000, BlockBytes: 0, TotalBytes: 1000}}

	n.updatesSince(held, sizes, noIndexes)
	n.commitPendingUpdates()

	compacted := map[string]cluster.NamespaceSize{"a": {Rows: 10, WALBytes: 0, BlockBytes: 1000, TotalBytes: 1000}}
	updates, _ := n.updatesSince(held, compacted, noIndexes)
	if len(updates) != 1 || updates[0].Head != 10 || !updates[0].HasSizes {
		t.Fatalf("updates=%v, want one dirty-by-sizes entry for a (head unchanged, bytes moved WAL->blocks)", updates)
	}

	if updates[0].HasIndexes {
		t.Fatalf("update[a].HasIndexes = true, want false — indexes were never dirty here")
	}
}

// TestUpdatesSince_DirtyByIndexesOnly: an index finishing its backfill
// with no new rows (head and sizes unchanged) must still be reported —
// the whole reason indexesFor is consulted for every namespace, not only
// ones already dirty by head.
func TestUpdatesSince_DirtyByIndexesOnly(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a"}
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 10}}

	n.updatesSince(held, sizes, noIndexes)
	n.commitPendingUpdates()

	building := map[string]cluster.IndexState{"by_user": {State: "ready", BuiltThrough: 10, Epoch: 1}}
	indexesFor := func(ns string) map[string]cluster.IndexState { return building }

	updates, _ := n.updatesSince(held, sizes, indexesFor)
	if len(updates) != 1 || updates[0].HasSizes {
		t.Fatalf("updates=%v, want one dirty-by-indexes entry, sizes NOT attached (unchanged)", updates)
	}

	if !updates[0].HasIndexes || updates[0].Indexes["by_user"].State != "ready" {
		t.Fatalf("update[a].Indexes = %v, want {by_user: ready}", updates[0].Indexes)
	}
}

// TestUpdatesSince_CapAndOverflowCarriesToNextBeat: with UpdatesCap=1 and
// two namespaces dirty in the same beat, only one is sent; the other's
// un-advanced (never-acknowledged) baseline means it is still dirty — and
// now the only candidate — on the next beat.
func TestUpdatesSince_CapAndOverflowCarriesToNextBeat(t *testing.T) {
	n := updatesBaselineNode(1)
	held := []string{"big", "small"}
	sizes := map[string]cluster.NamespaceSize{"big": {Rows: 10}, "small": {Rows: 5}}

	updates, overflow := n.updatesSince(held, sizes, noIndexes)
	n.commitPendingUpdates()

	if len(updates) != 1 || overflow != 1 {
		t.Fatalf("updates=%v overflow=%d, want exactly one sent and one overflowed", updates, overflow)
	}

	sent := updates[0].Namespace
	other := map[string]string{"big": "small", "small": "big"}[sent]
	if _, acked := n.ackedUpdates[other]; acked {
		t.Fatalf("ackedUpdates[%s] acknowledged, want it to remain dirty (it overflowed)", other)
	}

	updates, overflow = n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 1 || updates[0].Namespace != other || overflow != 0 {
		t.Fatalf("second beat: updates=%v overflow=%d, want exactly {%s} carried over from the overflow", updates, overflow, other)
	}
}

// TestUpdatesSince_TwoPhaseBaseline_FailedPOSTResends: a beat's dirty
// entries must NOT become acknowledged unless the commit actually runs —
// the fix for reportedHeads's build-time-advance weakness. A failed
// heartbeat (commit skipped) leaves the same namespace dirty; a
// successful one clears it.
func TestUpdatesSince_TwoPhaseBaseline_FailedPOSTResends(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a"}
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 10}}

	updates, _ := n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 1 {
		t.Fatalf("first beat: updates=%v, want one dirty entry", updates)
	}

	// Simulate a failed heartbeat POST: settleUpdates is never reached, so
	// the pending baseline must be discarded, never acked.
	if _, acked := n.ackedUpdates["a"]; acked {
		t.Fatalf("ackedUpdates[a] set before commit — the baseline must not advance until the POST succeeds")
	}

	// Same beat's inputs, re-diffed (as the next tick would do after a
	// failed send): still dirty.
	updates, _ = n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 1 || updates[0].Head != 10 {
		t.Fatalf("beat after a failed POST: updates=%v, want a still resent (never acknowledged)", updates)
	}

	// Now the POST succeeds: commit, and the namespace stops being dirty.
	n.commitPendingUpdates()
	updates, _ = n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 0 {
		t.Fatalf("beat after a successful commit: updates=%v, want none (acknowledged)", updates)
	}
}

// TestUpdatesSince_TwoPhaseBaseline_StaleNamespaceNotOverwrittenByLaterBeat:
// between an unacknowledged send and its (never-arriving) ack, a further
// local change to the SAME namespace must still end up as the pending
// baseline that eventually commits — pendingUpdates is replaced wholesale
// each beat with what THAT beat proposes, never merged with a stale one.
func TestUpdatesSince_TwoPhaseBaseline_StaleNamespaceNotOverwrittenByLaterBeat(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a"}

	n.updatesSince(held, map[string]cluster.NamespaceSize{"a": {Rows: 10}}, noIndexes)
	// POST for beat 1 is still "in flight" (never committed) when beat 2
	// builds against fresher local state.
	n.updatesSince(held, map[string]cluster.NamespaceSize{"a": {Rows: 20}}, noIndexes)
	n.commitPendingUpdates() // only beat 2's POST succeeds

	if n.ackedUpdates["a"].head != 20 {
		t.Fatalf("ackedUpdates[a].head = %d, want 20 (the latest beat's proposal, not beat 1's)", n.ackedUpdates["a"].head)
	}
}

// TestUpdatesSince_RestartDrainsWithoutStarvingActivity: after a restart
// (or after the feature's baseline starts fresh) every held namespace is
// dirty at once; the moved-first/drain-reserve tiering must still get a
// continuously busy namespace out within a couple of beats, exactly as
// appendedSince's own restart tests require of Appended.
func TestUpdatesSince_RestartDrainsWithoutStarvingActivity(t *testing.T) {
	const (
		idleNamespaces = 5000
		slots          = 512
	)

	n := updatesBaselineNode(slots)
	held := make([]string, 0, idleNamespaces+1)
	sizes := map[string]cluster.NamespaceSize{"busy": {Rows: 3}}
	held = append(held, "busy")
	for i := 0; i < idleNamespaces; i++ {
		name := fmt.Sprintf("idle-%04d", i)
		held = append(held, name)
		sizes[name] = cluster.NamespaceSize{Rows: int64(100_000 + i)}
	}

	updates, overflow := n.updatesSince(held, sizes, noIndexes)
	n.commitPendingUpdates()
	if len(updates) != slots || overflow != int64(idleNamespaces+1-slots) {
		t.Fatalf("beat 1: %d updates, %d overflow — want a full cap (%d) and the rest overflowed", len(updates), overflow, slots)
	}

	sizes["busy"] = cluster.NamespaceSize{Rows: 6}
	updates, _ = n.updatesSince(held, sizes, noIndexes)
	n.commitPendingUpdates()

	found := false
	for _, u := range updates {
		if u.Namespace == "busy" && u.Head == 6 {
			found = true
		}
	}

	if !found {
		t.Fatalf("beat 2: busy (head 6) not reported among %d updates — observed activity must outrank a 5,000-namespace backlog", len(updates))
	}
}

// TestUpdatesSince_QuietDirtyNeverStarvesBehindSaturatedActivity: the
// same drain-reserve protection Appended already has, proven for Updates
// — a namespace dirtied once and then quiet must still land within a few
// beats even while more than UpdatesCap namespaces are dirty every beat.
func TestUpdatesSince_QuietDirtyNeverStarvesBehindSaturatedActivity(t *testing.T) {
	const (
		busyNamespaces = 600
		slots          = 512
	)

	n := updatesBaselineNode(slots)
	held := make([]string, 0, busyNamespaces+1)
	sizes := map[string]cluster.NamespaceSize{}
	for i := 0; i < busyNamespaces; i++ {
		name := fmt.Sprintf("busy-%04d", i)
		held = append(held, name)
		sizes[name] = cluster.NamespaceSize{Rows: int64(1000 + i)}
	}

	n.updatesSince(held, sizes, noIndexes) // beat 1: cold-start backlog
	n.commitPendingUpdates()

	held = append(held, "quiet")
	sizes["quiet"] = cluster.NamespaceSize{Rows: 7}

	reported := 0
	for beat := 2; beat <= 20 && reported == 0; beat++ {
		for i := 0; i < busyNamespaces; i++ {
			name := fmt.Sprintf("busy-%04d", i)
			sizes[name] = cluster.NamespaceSize{Rows: sizes[name].Rows + int64(10+i)}
		}

		updates, _ := n.updatesSince(held, sizes, noIndexes)
		n.commitPendingUpdates()
		for _, u := range updates {
			if u.Namespace == "quiet" && u.Head == 7 {
				reported = beat
			}
		}
	}

	if reported == 0 {
		t.Fatal("a namespace dirtied once and then quiet was never reported behind 600 continuously busy ones — the drain reserve does not work for Updates")
	}

	t.Logf("quiet update reported on beat %d", reported)
	if reported > 4 {
		t.Fatalf("quiet update first reported on beat %d, want it within a few beats", reported)
	}
}

// TestBuildHeartbeat_CappedDetailRidesEveryBeat is F1's rule and the
// reason for it. The capped Marks/Sizes/Indexes detail is filled on EVERY
// beat, whatever the last ack said, so the instance row's blob columns are
// rewritten every beat and can never freeze: two directory pods sit behind
// one Service during a rollout, and an OLD pod answering the next beat
// would otherwise rewrite those columns to {} from a member's empty maps —
// with a rollback leaving them that way. Only Updates is negotiated:
// building a batch for a directory that ignores it would mean nothing ever
// acknowledges it, so every namespace stays dirty and is re-sent on every
// beat for the whole rollout.
func TestBuildHeartbeat_CappedDetailRidesEveryBeat(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	ctx := context.Background()

	appendRows(t, n, ctx, "a", 10)

	hb, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("buildHeartbeat: %v", err)
	}

	if len(hb.Marks) == 0 || len(hb.Sizes) == 0 {
		t.Fatalf("Marks/Sizes = %v/%v, want populated before any ack (old-directory-safe default)", hb.Marks, hb.Sizes)
	}

	if len(hb.Updates) != 0 {
		t.Fatalf("Updates = %v, want none before an ack said the directory reads them", hb.Updates)
	}

	n.updatesAccepted = true
	hb, err = n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("second buildHeartbeat: %v", err)
	}

	if hb.Marks["a"].Written != 10 || hb.Sizes["a"].Rows != 10 {
		t.Fatalf("Marks/Sizes = %v/%v, want the capped detail STILL filled once AcceptsUpdates — the blob must be rewritten every beat",
			hb.Marks, hb.Sizes)
	}

	if len(hb.Updates) == 0 {
		t.Fatalf("Updates = %v, want the namespace reported as dirty on the first beat that may carry them", hb.Updates)
	}

	// Not latched: a regression back to an old directory replica stops the
	// batch within one beat, and the detail is unaffected either way.
	n.updatesAccepted = false
	hb, err = n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("third buildHeartbeat: %v", err)
	}

	if len(hb.Sizes) == 0 || len(hb.Updates) != 0 {
		t.Fatalf("Sizes = %v Updates = %v, want the detail kept and no batch once updatesAccepted reverts to false", hb.Sizes, hb.Updates)
	}
}

// TestBuildHeartbeat_CarriesTheProcessEpoch: the epoch rides EVERY beat,
// whatever the directory understands — it is the directory that acts on
// it — and is fixed for the process's life. Zero is reserved on the wire
// for "a member that sends none", so it must never be the value a running
// member sends.
func TestBuildHeartbeat_CarriesTheProcessEpoch(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	n.updatesEpoch = processEpoch()
	ctx := context.Background()

	appendRows(t, n, ctx, "a", 1)

	first, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("buildHeartbeat: %v", err)
	}

	if first.UpdatesEpoch == 0 {
		t.Fatal("UpdatesEpoch = 0, want this process's non-zero start time on every beat")
	}

	n.updatesAccepted = true
	second, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("second buildHeartbeat: %v", err)
	}

	if second.UpdatesEpoch != first.UpdatesEpoch {
		t.Fatalf("UpdatesEpoch moved between beats (%d -> %d), want it fixed for the process's life",
			first.UpdatesEpoch, second.UpdatesEpoch)
	}
}

// TestSettleUpdates_UnappliedBatchIsNotAcknowledged: the ack's
// updates_applied is what decides whether a beat's proposal becomes the
// baseline. A heartbeat that SUCCEEDED but whose batch the directory
// failed to store must leave every namespace in it dirty — otherwise the
// member goes quiet about state the directory never took, which is the
// silent loss the two-phase baseline exists to prevent.
func TestSettleUpdates_UnappliedBatchIsNotAcknowledged(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a"}
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 10}}

	updates, _ := n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 1 {
		t.Fatalf("first beat: updates=%v, want one dirty entry", updates)
	}

	// The POST succeeded; the directory's apply did not.
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: false})
	if len(n.ackedUpdates) != 0 {
		t.Fatalf("ackedUpdates = %v after an unapplied batch, want empty", n.ackedUpdates)
	}

	updates, _ = n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 1 || updates[0].Head != 10 {
		t.Fatalf("beat after an unapplied batch: updates=%v, want a resent", updates)
	}

	// Now the directory stores it: the namespace goes quiet.
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true, UpdatesKnown: 0})
	updates, _ = n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 0 {
		t.Fatalf("beat after an applied batch: updates=%v, want none", updates)
	}
}

// TestSettleUpdates_DriftClearsTheBaseline: the ack's updates_known says
// how many rows the directory actually holds for this instance. Fewer
// than this member believes it reported means rows went missing behind
// its back — a repin dropped them, a restored directory database is older
// than the member's memory of it. The baseline must go, so everything is
// re-reported under the normal cap; without this the member would stay
// silent about them until they happened to change.
func TestSettleUpdates_DriftClearsTheBaseline(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a", "b"}
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 10}, "b": {Rows: 20}}

	n.updatesSince(held, sizes, noIndexes)
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true, UpdatesKnown: 0})
	if len(n.ackedUpdates) != 2 {
		t.Fatalf("ackedUpdates = %v, want both namespaces acknowledged", n.ackedUpdates)
	}

	// A healthy beat: the directory holds exactly what was reported.
	n.updatesSince(held, sizes, noIndexes)
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true, UpdatesKnown: 2})
	if len(n.ackedUpdates) != 2 {
		t.Fatalf("ackedUpdates = %v after a matching count, want the baseline kept", n.ackedUpdates)
	}

	if updates, _ := n.updatesSince(held, sizes, noIndexes); len(updates) != 0 {
		t.Fatalf("updates = %v on a quiet beat with a matching count, want none", updates)
	}

	// One row vanished behind the member's back.
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true, UpdatesKnown: 1})
	if len(n.ackedUpdates) != 0 {
		t.Fatalf("ackedUpdates = %v after the directory reported fewer rows, want the baseline dropped", n.ackedUpdates)
	}

	updates, _ := n.updatesSince(held, sizes, noIndexes)
	if len(updates) != 2 {
		t.Fatalf("updates = %v after drift, want BOTH namespaces re-reported", updates)
	}
}

// TestSettleUpdates_OldDirectoryNeverDrifts: an old directory sets
// neither accepts_updates nor updates_known, and a member talking to one
// sends no Updates at all. The zero updates_known must not be read as
// drift — there is no baseline to protect and nothing to re-drain.
func TestSettleUpdates_OldDirectoryNeverDrifts(t *testing.T) {
	n := updatesBaselineNode(512)
	held := []string{"a"}
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 10}}

	n.updatesSince(held, sizes, noIndexes)
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true})
	if len(n.ackedUpdates) != 1 {
		t.Fatalf("ackedUpdates = %v, want one acknowledged namespace", n.ackedUpdates)
	}

	// A beat that lands on an OLD directory replica mid-rollout.
	n.settleUpdates(cluster.HeartbeatAck{})
	if len(n.ackedUpdates) != 1 {
		t.Fatalf("ackedUpdates = %v after an old directory's ack, want it untouched", n.ackedUpdates)
	}

	if n.updatesAccepted {
		t.Fatal("updatesAccepted = true after an old directory's ack, want false")
	}
}

// ─── tombstones: the directory's rows and the member's acknowledged set
// are the SAME set (RFC-0024 §6.6) ────────────────────────────────────────

// updatesSink is the directory's side of the bargain, reduced to the one
// thing the drift check reads: which namespaces it holds a row for. A beat
// applies its batch — tombstones delete, everything else upserts — and the
// NEXT ack reports the count. Enough to prove the invariant the whole
// mechanism rests on: in steady state the count equals len(ackedUpdates).
type updatesSink struct{ rows map[string]struct{} }

func newUpdatesSink() *updatesSink { return &updatesSink{rows: map[string]struct{}{}} }

func (s *updatesSink) apply(updates []cluster.NamespaceUpdate) {
	for _, u := range updates {
		if u.Gone {
			delete(s.rows, u.Namespace)
			continue
		}

		s.rows[u.Namespace] = struct{}{}
	}
}

// beat runs one whole heartbeat against the sink: build the batch, apply
// it, settle the ack. updates_known is counted BEFORE the batch, exactly
// as HeartbeatInstance counts it.
func beat(n *Node, sink *updatesSink, held []string, sizes map[string]cluster.NamespaceSize) []cluster.NamespaceUpdate {
	known := int64(len(sink.rows))
	updates, _ := n.updatesSince(held, sizes, noIndexes)
	sink.apply(updates)
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true, UpdatesKnown: known})
	return updates
}

// TestUpdates_DeletedNamespaceIsTombstonedAndTheRowGoes: a namespace the
// member stops holding must leave the directory's table, or it is a ghost
// the member will never mention again.
func TestUpdates_DeletedNamespaceIsTombstonedAndTheRowGoes(t *testing.T) {
	n := updatesBaselineNode(512)
	sink := newUpdatesSink()
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 1}, "b": {Rows: 2}}

	beat(n, sink, []string{"a", "b"}, sizes)
	if len(sink.rows) != 2 {
		t.Fatalf("rows = %v, want both namespaces reported", sink.rows)
	}

	delete(sizes, "b")
	updates := beat(n, sink, []string{"a"}, sizes)

	var tombstoned bool
	for _, u := range updates {
		if u.Namespace == "b" && u.Gone {
			tombstoned = true
		}
	}

	if !tombstoned {
		t.Fatalf("updates = %+v, want a tombstone for the namespace this member stopped holding", updates)
	}

	if _, ghost := sink.rows["b"]; ghost {
		t.Fatalf("rows = %v, want b's row deleted", sink.rows)
	}

	if len(sink.rows) != len(n.ackedUpdates) {
		t.Fatalf("directory rows = %d, acknowledged = %d — the two must be the same set in steady state",
			len(sink.rows), len(n.ackedUpdates))
	}
}

// TestUpdates_UnappliedTombstoneIsResent: a tombstone is two-phase like
// every other entry. A beat the directory did not apply leaves the debt
// standing, and the next beat owes it again.
func TestUpdates_UnappliedTombstoneIsResent(t *testing.T) {
	n := updatesBaselineNode(512)
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 1}}

	n.updatesSince([]string{"a"}, sizes, noIndexes)
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true})

	delete(sizes, "a")
	updates, _ := n.updatesSince(nil, sizes, noIndexes)
	if len(updates) != 1 || !updates[0].Gone {
		t.Fatalf("updates = %+v, want one tombstone", updates)
	}

	// The directory could not store the beat.
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: false})
	updates, _ = n.updatesSince(nil, sizes, noIndexes)
	if len(updates) != 1 || !updates[0].Gone || updates[0].Namespace != "a" {
		t.Fatalf("updates = %+v after an unapplied beat, want the tombstone re-sent", updates)
	}

	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true})
	updates, _ = n.updatesSince(nil, sizes, noIndexes)
	if len(updates) != 0 {
		t.Fatalf("updates = %+v after the tombstone landed, want nothing further", updates)
	}
}

// TestUpdates_ReappearanceCancelsTheTombstone: a namespace recreated
// before its tombstone was sent must not be deleted from under its own
// fresh report — the ordinary update overwrites the row anyway.
func TestUpdates_ReappearanceCancelsTheTombstone(t *testing.T) {
	n := updatesBaselineNode(512)
	sizes := map[string]cluster.NamespaceSize{"a": {Rows: 5}}

	n.updatesSince([]string{"a"}, sizes, noIndexes)
	n.settleUpdates(cluster.HeartbeatAck{AcceptsUpdates: true, UpdatesApplied: true})

	// Gone, and the beat that would have carried the tombstone never landed.
	delete(sizes, "a")
	n.updatesSince(nil, sizes, noIndexes)

	// Back, under the same name, before anything was acknowledged.
	sizes["a"] = cluster.NamespaceSize{Rows: 1}
	updates, _ := n.updatesSince([]string{"a"}, sizes, noIndexes)
	if len(updates) != 1 {
		t.Fatalf("updates = %+v, want exactly the recreated namespace's report", updates)
	}

	if updates[0].Gone {
		t.Fatalf("updates = %+v, want a report, not a tombstone — the namespace is held again", updates)
	}

	if len(n.owedTombstones) != 0 {
		t.Fatalf("owedTombstones = %v, want the debt cancelled by the namespace's return", n.owedTombstones)
	}
}

// TestUpdates_GhostRowsWouldMaskALostRow is the masked-loss
// scenario, and the reason tombstones exist at all. A member deletes forty
// namespaces over a process's life and then ONE live row disappears behind
// its back. The drift check compares a COUNT: with forty ghosts on file
// the count never falls below the acknowledged set, the repair never
// fires, and the lost namespace stays unreported for as long as it does
// not change — which for a quiet namespace is for ever. With tombstones
// the two sets stay equal and the loss is visible on the next beat.
func TestUpdates_GhostRowsWouldMaskALostRow(t *testing.T) {
	const doomed = 40

	n := updatesBaselineNode(512)
	sink := newUpdatesSink()
	sizes := map[string]cluster.NamespaceSize{"live": {Rows: 7}}
	held := []string{"live"}
	for i := 0; i < doomed; i++ {
		name := fmt.Sprintf("doomed-%02d", i)
		held = append(held, name)
		sizes[name] = cluster.NamespaceSize{Rows: int64(i + 1)}
	}

	beat(n, sink, held, sizes)
	if len(sink.rows) != doomed+1 {
		t.Fatalf("rows = %d, want all %d reported on the first beat", len(sink.rows), doomed+1)
	}

	// Forty namespaces deleted one per beat, as they would be over a
	// process's life.
	for i := 0; i < doomed; i++ {
		name := fmt.Sprintf("doomed-%02d", i)
		delete(sizes, name)
		held = heldNames(sizes)
		beat(n, sink, held, sizes)
	}

	t.Logf("after %d deletions: directory rows = %d, acknowledged = %d", doomed, len(sink.rows), len(n.ackedUpdates))

	// One LIVE row now disappears behind the member's back (a repin, a
	// restored database). Nothing tells the member. Whether it is NOTICED
	// turns entirely on the two sets above being equal: a directory still
	// holding forty ghosts reports a count that never falls below the
	// acknowledged size, and the repair never fires.
	delete(sink.rows, "live")

	// The next two beats: the first carries the ack whose count is short
	// and drops the baseline, the second re-reports under the normal cap.
	beat(n, sink, held, sizes)
	beat(n, sink, held, sizes)

	if _, back := sink.rows["live"]; !back {
		t.Fatalf("rows = %v, want the lost row re-reported — forty ghost rows must not hide it", sink.rows)
	}
}

// heldNames is the held set as buildHeartbeat derives it: the namespaces
// this beat could measure.
func heldNames(sizes map[string]cluster.NamespaceSize) []string {
	names := make([]string, 0, len(sizes))
	for ns := range sizes {
		names = append(names, ns)
	}

	return names
}

// ─── the batch's byte budget (RFC-0024 §6.9) ─────────────────────────────

// TestTakeUpdates_ByteBudgetBoundsTheBatch: 512 dirty namespaces with long
// names and several index states each would pass a quarter of a megabyte
// on the wire at the entry cap alone. The batch must stop at
// updatesByteBudget, count the rest as overflow exactly as a count
// overflow, and drain them over the following beats.
func TestTakeUpdates_ByteBudgetBoundsTheBatch(t *testing.T) {
	const namespaces = 512

	n := updatesBaselineNode(namespaces)
	sizes := map[string]cluster.NamespaceSize{}
	states := map[string]cluster.IndexState{}
	for i := 0; i < 6; i++ {
		states[fmt.Sprintf("index-name-number-%02d", i)] = cluster.IndexState{State: "ready", BuiltThrough: 1000, Epoch: 1}
	}

	for i := 0; i < namespaces; i++ {
		sizes[fmt.Sprintf("tenant-with-a-very-long-namespace-name-%s-%04d", strings.Repeat("x", 160), i)] =
			cluster.NamespaceSize{Rows: int64(i + 1)}
	}

	held := heldNames(sizes)
	indexesFor := func(string) map[string]cluster.IndexState { return states }

	updates, overflow := n.updatesSince(held, sizes, indexesFor)
	if len(updates) >= namespaces {
		t.Fatalf("updates = %d of %d, want the byte budget to bite before the entry cap does", len(updates), namespaces)
	}

	if overflow != int64(namespaces-len(updates)) {
		t.Fatalf("overflow = %d, want the %d entries that did not fit", overflow, namespaces-len(updates))
	}

	encoded, err := json.Marshal(updates)
	if err != nil {
		t.Fatalf("marshal batch: %v", err)
	}

	if len(encoded) > updatesByteBudget {
		t.Fatalf("encoded batch = %d bytes, want at most the %d-byte budget", len(encoded), updatesByteBudget)
	}

	t.Logf("batch: %d entries, %d encoded bytes, %d overflowed", len(updates), len(encoded), overflow)

	// Everything overflowed drains over following beats, exactly as a
	// count overflow does.
	reported := map[string]struct{}{}
	for _, u := range updates {
		reported[u.Namespace] = struct{}{}
	}

	for round := 0; round < 20 && len(reported) < namespaces; round++ {
		n.commitPendingUpdates()
		more, _ := n.updatesSince(held, sizes, indexesFor)
		for _, u := range more {
			reported[u.Namespace] = struct{}{}
		}
	}

	if len(reported) != namespaces {
		t.Fatalf("reported %d of %d namespaces after 20 further beats, want the whole backlog drained", len(reported), namespaces)
	}
}

// TestTakeUpdates_OneOversizedEntryStillGoesOut: an entry larger than the
// whole budget must still be sent, or a namespace whose index declaration
// is enormous would never be reported at all.
func TestTakeUpdates_OneOversizedEntryStillGoesOut(t *testing.T) {
	n := updatesBaselineNode(512)
	huge := strings.Repeat("n", updatesByteBudget*2)
	sizes := map[string]cluster.NamespaceSize{huge: {Rows: 1}, "small": {Rows: 2}}

	updates, overflow := n.updatesSince(heldNames(sizes), sizes, noIndexes)
	if len(updates) != 1 || overflow != 1 {
		t.Fatalf("updates = %d overflow = %d, want exactly one entry sent and one overflowed", len(updates), overflow)
	}
}
