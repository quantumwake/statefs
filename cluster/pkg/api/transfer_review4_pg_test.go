package api_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// A repin without data starts a new history, so a failed copy recorded under
// the earlier one is not the same life and still blocks a move there.
func TestRepinWithoutDataStartsANewIncarnation(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	// life in ga; a failed copy left a prefix of ga's history in gb
	if err := r.store.RecordLeftover(ctx, r.ns, r.gb, "11111111-1111-1111-1111-111111111111", cluster.LeftoverFailedCopy); err != nil {
		t.Fatal(err)
	}
	resp := opCall(t, r.ts, http.MethodPost, "/api/v1/cluster/state/"+r.ns+"/repin", `{"node_id":"`+r.gc+`","without_data":true}`)
	wantStatus(t, resp, http.StatusOK, "repin to gc")
	if g, _ := r.pin(); g != r.gc {
		t.Fatalf("pin = %s", g)
	}
	_, same, found, err := r.store.LeftoverIn(ctx, r.ns, r.gb)
	t.Logf("after repin-without-data: leftover in gb found=%v sameLife=%v err=%v", found, same, err)
	codes, st := r.checkCodes(r.gb)
	t.Logf("check gc->gb: status %d codes %v", st, codes)
	wantCode(t, codes, st, "target_has_old_copy")
}

// A new pin is never created in a group that holds a leftover of the name.
func TestCreatePinRefusesAGroupWithALeftover(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	ns := "newpin-" + r.run
	if err := r.store.RecordLeftover(ctx, ns, r.gc, "11111111-1111-1111-1111-111111111111", cluster.LeftoverMoved); err != nil {
		t.Fatal(err)
	}
	g, err := r.store.Pin(ctx, ns, r.gc)
	if err == nil {
		t.Fatalf("Pin put the new name in %s, which holds a moved leftover of it", g)
	}
}

// A done move hides only the debt of its source group (the old copy). A debt
// on a member of its target group is still paid.
func TestDoneMoveStillPaysATargetMemberDebt(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	b2 := r.inst(r.gb, 2)
	old, err := r.store.CreateTransfer(ctx, cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb})
	if err != nil {
		t.Fatal(err)
	}
	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET state = 'failed', release_owed = ARRAY[$2]::text[] WHERE id = $1`, old.ID, b2)
	// the retry of the same move works: gb is the OWNER now
	next := r.start(r.gb)
	r.fake.ImportFn = r.importAndReport
	done := r.drive(r.worker, next.ID)
	if done.State != cluster.TransferDone {
		t.Fatalf("setup: %s %s", done.State, done.Error)
	}
	for i := 0; i < 5; i++ {
		_, _ = r.worker.RunOnce(ctx)
	}
	if n := r.fake.Count("release:" + b2); n == 0 {
		t.Fatalf("the debt on %s was settled without a release call", b2)
	}
	after := r.get(old.ID)
	if len(after.ReleaseOwed) != 0 {
		t.Fatalf("gb owns the namespace, %s is alive in gb and is never released: owed=%v attempts=%d calls=%d", b2, after.ReleaseOwed, after.ReleaseAttempts, r.fake.Count("release:"+b2))
	}
}

// A repin to the group that already owns the namespace changes no history: a
// failed copy recorded before it is still the same life, and may be retried.
func TestRepinToTheSameGroupKeepsTheIncarnation(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	if err := r.store.RecordLeftover(ctx, r.ns, r.gb, "11111111-1111-1111-1111-111111111111", cluster.LeftoverFailedCopy); err != nil {
		t.Fatal(err)
	}
	owner, _ := r.pin()
	resp := opCall(t, r.ts, http.MethodPost, "/api/v1/cluster/state/"+r.ns+"/repin", `{"node_id":"`+owner+`","without_data":true}`)
	wantStatus(t, resp, http.StatusOK, "repin to its own group")
	_, same, found, err := r.store.LeftoverIn(ctx, r.ns, r.gb)
	if err != nil || !found || !same {
		t.Fatalf("after a repin to the same group: found=%v sameLife=%v err=%v; want the same life", found, same, err)
	}
}
