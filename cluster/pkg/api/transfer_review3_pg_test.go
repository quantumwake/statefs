package api_test

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// review 3: the source leader is cut off from the directory (not restarted).
// The move fails, the release cannot reach it, the reaper marks it DEAD, the
// sweep drops the debt. The member comes back (same process, the freeze is in
// its memory) and nobody ever releases it.
func TestReview3DeadThenBackMemberStaysFrozen(t *testing.T) {
	r := newXferRig(t)
	var mu sync.Mutex
	frozen := map[string]bool{}
	cutOff := true
	leader := r.inst(r.ga, 1)
	r.fake.PrepareFn = func(m cluster.Instance, _, _ string) (cluster.TransferPrepared, error) {
		mu.Lock()
		frozen[m.ID] = true
		mu.Unlock()
		return cluster.TransferPrepared{Head: 100, Watermark: 100}, nil
	}
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "boom"}
	}
	r.fake.ReleaseFn = func(m cluster.Instance, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		if m.ID == leader && cutOff {
			return errors.New("context deadline exceeded")
		}

		delete(frozen, m.ID)
		return nil
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferFailed || len(done.ReleaseOwed) != 1 {
		t.Fatalf("setup: state %s owed %v", done.State, done.ReleaseOwed)
	}

	// heartbeat silence: the reaper marks it DEAD
	r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, leader)
	for i := 0; i < 3; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	// the partition ends; the same process registers again
	mu.Lock()
	cutOff = false
	mu.Unlock()
	r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'ACTIVE' WHERE instance_id = $1`, leader)
	for i := 0; i < 10; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	mu.Lock()
	still := frozen[leader]
	mu.Unlock()
	after := r.get(done.ID)
	if still {
		t.Fatalf("the member is back and reachable, still frozen, and the transfer owes nothing: owed=%v attempts=%d", after.ReleaseOwed, after.ReleaseAttempts)
	}
}

// review 3: a newer transfer that ends before it prepares, while the member
// that the OLD transfer owes is DEAD, hides the old debt for ever.
func TestReview3NewerTransferHidesDebtOfDeadMember(t *testing.T) {
	r := newXferRig(t)
	var mu sync.Mutex
	frozen := map[string]bool{}
	cutOff := true
	leader := r.inst(r.ga, 1)
	r.fake.PrepareFn = func(m cluster.Instance, _, _ string) (cluster.TransferPrepared, error) {
		mu.Lock()
		frozen[m.ID] = true
		mu.Unlock()
		return cluster.TransferPrepared{Head: 100, Watermark: 100}, nil
	}
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "boom"}
	}
	r.fake.ReleaseFn = func(m cluster.Instance, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		if m.ID == leader && cutOff {
			return errors.New("context deadline exceeded")
		}

		delete(frozen, m.ID)
		return nil
	}

	old := r.drive(r.worker, r.start(r.gb).ID)
	if old.State != cluster.TransferFailed || len(old.ReleaseOwed) != 1 {
		t.Fatalf("setup: state %s owed %v", old.State, old.ReleaseOwed)
	}

	// Keep the old debt from being swept (and dropped) before the newer one exists.
	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET release_next_at = now() + interval '1 hour' WHERE id = $1`, old.ID)
	r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, leader)
	// The operator starts a second move and cancels it before the worker prepares.
	next, err := r.store.CreateTransfer(context.Background(), cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gc})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.store.RequestTransferCancel(context.Background(), next.ID); err != nil {
		t.Fatal(err)
	}

	ended := r.drive(r.worker, next.ID)
	mu.Lock()
	cutOff = false
	mu.Unlock()
	r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'ACTIVE' WHERE instance_id = $1`, leader)
	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET release_next_at = now() WHERE id = $1`, old.ID)
	for i := 0; i < 10; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	mu.Lock()
	still := frozen[leader]
	mu.Unlock()
	if still {
		t.Fatalf("newer transfer %s owed=%v; old transfer owed=%v; the member is reachable and still frozen", ended.State, ended.ReleaseOwed, r.get(old.ID).ReleaseOwed)
	}
}

// flakyGroups makes the member list fail while down is set.
type flakyGroups struct {
	api.InstanceStore
	down *atomic.Bool
}

func (f flakyGroups) InstancesByGroupLite(ctx context.Context, g string) ([]cluster.Instance, error) {
	if f.down.Load() {
		return nil, errors.New("roster unreadable")
	}

	return f.InstanceStore.InstancesByGroupLite(ctx, g)
}

// A member-list read error is not "gone": the debt stays, and a later sweep
// releases the member.
func TestOwedReleaseSurvivesARosterReadError(t *testing.T) {
	r := newXferRig(t)
	var down atomic.Bool
	r.instStr = func(s *postgres.Store) api.InstanceStore { return flakyGroups{InstanceStore: s, down: &down} }
	r.serve()
	var cutOff atomic.Bool
	cutOff.Store(true)
	leader := r.inst(r.ga, 1)
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "boom"}
	}
	r.fake.ReleaseFn = func(m cluster.Instance, _ string) error {
		if m.ID == leader && cutOff.Load() {
			return errors.New("deadline")
		}

		return nil
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if len(done.ReleaseOwed) != 1 {
		t.Fatalf("owed = %v", done.ReleaseOwed)
	}

	down.Store(true)
	for i := 0; i < 3; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	if after := r.get(done.ID); len(after.ReleaseOwed) != 1 {
		t.Fatalf("a roster read error dropped the debt: %v", after.ReleaseOwed)
	}

	down.Store(false)
	cutOff.Store(false)
	for i := 0; i < 3; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	if after := r.get(done.ID); len(after.ReleaseOwed) != 0 {
		t.Fatalf("the member answers and is still owed: %v", after.ReleaseOwed)
	}
}

// When the roster cannot be read at the end of a move, the leaders that the row
// recorded are owed, not forgotten.
func TestAbortWithUnreadableRosterOwesTheRecordedLeaders(t *testing.T) {
	r := newXferRig(t)
	var down atomic.Bool
	r.instStr = func(s *postgres.Store) api.InstanceStore { return flakyGroups{InstanceStore: s, down: &down} }
	r.serve()
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		down.Store(true)
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "boom"}
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	want := map[string]bool{r.inst(r.ga, 1): true, r.inst(r.gb, 1): true}
	if len(done.ReleaseOwed) != 2 || !want[done.ReleaseOwed[0]] || !want[done.ReleaseOwed[1]] {
		t.Fatalf("owed = %v, want both recorded leaders", done.ReleaseOwed)
	}
}

// A DEAD member of either group may hold a freeze or a mark and come back as
// the same process: the abort records it as owed (it cannot call it).
func TestAbortRecordsDeadMembersAsOwed(t *testing.T) {
	r := newXferRig(t)
	dead := r.inst(r.ga, 2)
	r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, dead)
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "boom"}
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if len(done.ReleaseOwed) != 1 || done.ReleaseOwed[0] != dead {
		t.Fatalf("owed = %v, want [%s]", done.ReleaseOwed, dead)
	}

	if r.fake.Count("release:"+dead) != 0 {
		t.Fatalf("a dead member was called: %v", r.fake.Calls())
	}
}

// A newer transfer that is done, or that prepared on the member, hides the old
// debt for it; one that ended before it prepared hides nothing.
func TestOwedReleaseHiddenOnlyByATransferThatOwnsTheFreeze(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	leader := r.inst(r.ga, 1)
	old, err := r.store.CreateTransfer(ctx, cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb})
	if err != nil {
		t.Fatal(err)
	}

	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET state = 'failed', release_owed = ARRAY[$2]::text[] WHERE id = $1`, old.ID, leader)
	newer, err := r.store.CreateTransfer(ctx, cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb})
	if err != nil {
		t.Fatal(err)
	}

	owed := func() []string {
		// the sweep settles what a newer transfer took over: owe it again for each case
		r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET release_owed = ARRAY[$2]::text[], release_next_at = now() WHERE id = $1`, old.ID, leader)
		list, err := r.store.OwedReleases(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}

		for _, tr := range list {
			if tr.ID == old.ID {
				return tr.ReleaseOwed
			}
		}

		return nil
	}

	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET state = 'cancelled' WHERE id = $1`, newer.ID)
	if got := owed(); len(got) != 1 {
		t.Fatalf("a newer transfer that ended before prepare hid the debt: %v", got)
	}

	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET source_leader = $2 WHERE id = $1`, newer.ID, leader)
	if got := owed(); len(got) != 0 {
		t.Fatalf("a newer transfer that prepared on the member did not take over: %v", got)
	}

	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET source_leader = '', state = 'done' WHERE id = $1`, newer.ID)
	if got := owed(); len(got) != 0 {
		t.Fatalf("a done move leaves the old copy frozen on purpose: %v", got)
	}
}

// RFC-0036 §4.2 rule 2: a repin never puts a name in a group that holds a
// leftover of it.
func TestRepinRefusesAGroupWithALeftover(t *testing.T) {
	r := newXferRig(t)
	if err := r.store.RecordLeftover(context.Background(), r.ns, r.gc, "11111111-1111-1111-1111-111111111111", cluster.LeftoverMoved); err != nil {
		t.Fatal(err)
	}

	resp := opCall(t, r.ts, http.MethodPost, "/api/v1/cluster/state/"+r.ns+"/repin", `{"node_id":"`+r.gc+`","without_data":true}`)
	wantStatus(t, resp, http.StatusConflict, "repin into a group with a leftover")
	var out struct{ Code string }
	decode(t, resp, &out)
	if out.Code != "target_has_old_copy" {
		t.Fatalf("code = %q", out.Code)
	}

	if g, _ := r.pin(); g != r.ga {
		t.Fatalf("the refused repin moved the namespace to %s", g)
	}
}

// A failed copy is retried only for the SAME life of the name. After a delete
// and a new create (a new pin incarnation) the old files may be another
// namespace's: the check refuses.
func TestFailedCopyOfAnEarlierLifeBlocksTheTarget(t *testing.T) {
	r := newXferRig(t)
	if err := r.store.RecordLeftover(context.Background(), r.ns, r.gb, "11111111-1111-1111-1111-111111111111", cluster.LeftoverFailedCopy); err != nil {
		t.Fatal(err)
	}

	r.sqlExec(`UPDATE statefs_cluster_namespace_pin SET incarnation = gen_random_uuid() WHERE namespace = $1`, r.ns) // deleted and created again
	codes, st := r.checkCodes(r.gb)
	wantCode(t, codes, st, "target_has_old_copy")
}
