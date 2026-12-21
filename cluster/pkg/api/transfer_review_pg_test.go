package api_test

// transfer_review_pg_test.go — RFC-0036 step 3, the tests that an independent
// review proved necessary: each one failed on the first build of the worker.
// Same rig and rules as transfer_pg_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// sqlExec runs one statement on the test database, for what no route does
// (a member that dies, a lease that another worker takes).
func (r *xferRig) sqlExec(query string, args ...any) {
	r.t.Helper()
	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		r.t.Fatal(err)
	}

	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		r.t.Fatal(err)
	}
}

// ---------------------------------------------------------------- the compare

// The target members report the namespace ONLY through the Updates table (it
// is outside the capped blob of 64 namespaces). During a transfer the pin is
// still the source group, so a read that joins the pin sees no row at all.
func TestTransferCompareSeesUpdatesRows(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	r.fake.ImportFn = func(_ cluster.Instance, _, _ string, head int64) (cluster.TransferImported, error) {
		for _, id := range []string{r.inst(r.gb, 1), r.inst(r.gb, 2)} {
			hb := cluster.Heartbeat{
				Marks: map[string]cluster.Marks{"other-big": {Heard: 5, Written: 5}},
				Sizes: map[string]cluster.NamespaceSize{"other-big": {Rows: 5, TotalBytes: 1 << 30}},
			}
			if _, _, err := r.store.HeartbeatInstance(ctx, id, hb); err != nil {
				t.Error(err)
			}

			up := []cluster.NamespaceUpdate{{Namespace: r.ns, Head: head, HasSizes: true, Sizes: cluster.NamespaceSize{Rows: head, TotalBytes: 10}}}
			if err := r.store.UpsertNamespaceMemberState(ctx, id, up, time.Now()); err != nil {
				t.Error(err)
			}
		}

		return cluster.TransferImported{Head: head, Done: true}, nil
	}

	if done := r.drive(r.worker, r.start(r.gb).ID); done.State != cluster.TransferDone {
		t.Fatalf("state = %s (%s)", done.State, done.Error)
	}
}

// An empty namespace is not in any member's heartbeat; there is nothing to
// compare, and it moves.
func TestTransferEmptyNamespaceMoves(t *testing.T) {
	r := newXferRig(t)
	r.fake.Head = 0
	if done := r.drive(r.worker, r.start(r.gb).ID); done.State != cluster.TransferDone {
		t.Fatalf("state = %s (%s)", done.State, done.Error)
	}

	if g, _ := r.pin(); g != r.gb {
		t.Fatalf("group = %s, want %s", g, r.gb)
	}
}

// A member that is DEAD never reports; the compare asks the live ones only.
func TestTransferCompareSkipsDeadMembers(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = func(_ cluster.Instance, _, _ string, head int64) (cluster.TransferImported, error) {
		r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, r.inst(r.gb, 2))
		r.report(r.inst(r.gb, 1), head)
		return cluster.TransferImported{Head: head, Done: true}, nil
	}

	if done := r.drive(r.worker, r.start(r.gb).ID); done.State != cluster.TransferDone {
		t.Fatalf("state = %s (%s)", done.State, done.Error)
	}
}

// ------------------------------------------------------------------- tickets

type pinHook struct {
	*postgres.Store
	after func()
}

func (h *pinHook) NamespacePin(ctx context.Context, ns string) (postgres.NamespacePin, bool, error) {
	pin, ok, err := h.Store.NamespacePin(ctx, ns)
	if h.after != nil {
		h.after()
	}

	return pin, ok, err
}

func (r *xferRig) adminToken(name string) string {
	r.t.Helper()
	ctx := context.Background()
	ident, err := r.store.CreateIdentity(ctx, name+"-"+r.run, "person", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	m, err := r.store.AddMembership(ctx, ident.ID, r.tenant.ID, true, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	id := auth.Identity{
		Username: ident.Username, IdentityID: ident.ID, Kind: "person", TenantSlug: r.tenant.Slug, TenantID: r.tenant.ID,
		MembershipID: m.ID, IsAdmin: true, Caps: []string{auth.CapRead, auth.CapWrite},
	}
	tok, err := r.mint.Mint(id.Claims(), time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}

	return tok
}

// A ticket request that is in flight while the transfer switches must not
// get a WRITE ticket that names the old group. The hook runs the whole
// transfer to its end right after the request read the pin. The request must
// be refused (it saw the transfer first), or its ticket must name the owner.
func TestTransferTicketInFlightAcrossTheSwitch(t *testing.T) {
	r := newXferRig(t)
	hook := &pinHook{Store: r.store}
	r.identity = func(*postgres.Store) api.IdentityStore { return hook }
	r.serve()
	tok := r.adminToken("xfer-bob")
	r.fake.ImportFn = r.importAndReport
	tr := r.start(r.gb)
	var once atomic.Bool
	hook.after = func() {
		if once.CompareAndSwap(false, true) {
			if done := r.drive(r.worker, tr.ID); done.State != cluster.TransferDone {
				t.Errorf("state = %s (%s)", done.State, done.Error)
			}
		}
	}

	resp := call(t, r.ts, http.MethodGet, "/auth/ticket?ns="+r.ns+"&verbs=write", tok, "")
	if resp.StatusCode == http.StatusLocked {
		return
	}

	wantStatus(t, resp, http.StatusOK, "write ticket")
	owner, _ := r.pin()
	if p, _ := mintKinds(t, r.ts, tok, r.ns, "write"); p.Group != owner {
		t.Fatalf("a write ticket names group %q; the owner is %q", p.Group, owner)
	}
}

// The same request, as the other order: the transfer starts AFTER the check.
// The switch waits for the margin, and the ticket ends before it. The test
// proves the wait: with one the ticket's end is before TicketsEndAt.
func TestTransferTicketEndsBeforeTheSwitchCanRun(t *testing.T) {
	r := newXferRig(t)
	tok := r.adminToken("xfer-carol")
	p, _ := mintKinds(t, r.ts, tok, r.ns, "write")
	r.srv.SetTransferTicketMargin(0)
	tr := r.start(r.gb)
	if !time.Unix(p.Exp, 0).Before(tr.TicketsEndAt.Add(time.Second)) {
		t.Fatalf("a ticket minted before the transfer ends at %d; the switch may run at %s", p.Exp, tr.TicketsEndAt)
	}
}

// --------------------------------------------------------------------- abort

// The transfer fails because the target group lost its leader. The source
// leader was frozen by prepare; it must be released, and so is every other
// member that could hold a mark, each on its own.
func TestTransferAbortReleasesEveryMember(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE node_id = $1`, r.gb)
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 502, Message: "gone"}
	}

	r.fake.ReleaseFn = func(m cluster.Instance, _ string) error {
		if m.ID == r.inst(r.ga, 2) {
			return errors.New("replica unreachable") // one failure must not stop the rest
		}

		return nil
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferFailed || !strings.Contains(done.Error, "has no leader") {
		t.Fatalf("state %s (%s)", done.State, done.Error)
	}

	for _, id := range []string{r.inst(r.ga, 1), r.inst(r.ga, 2), r.inst(r.gb, 1)} {
		if r.fake.Count("release:"+id) == 0 {
			t.Errorf("no release on %s: %v", id, r.fake.Calls())
		}
	}

	if !strings.Contains(done.Error, "release on source "+r.inst(r.ga, 2)+" failed") || !strings.Contains(done.Error, "released source "+r.inst(r.ga, 1)) {
		t.Fatalf("the results are not recorded: %q", done.Error)
	}
}

// A leader that changed since prepare: the OLD leader holds the freeze, and it
// is released even when it is not the leader any more.
func TestTransferAbortReleasesTheLeaderThatPrepared(t *testing.T) {
	r := newXferRig(t)
	var imports atomic.Int32
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		if imports.Add(1) == 1 {
			if _, err := r.store.Promote(context.Background(), r.ga, r.inst(r.ga, 2), "test"); err != nil {
				t.Error(err)
			}

			r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, r.inst(r.ga, 1))
		}

		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 404, Message: "stop"}
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferFailed {
		t.Fatalf("state %s (%s)", done.State, done.Error)
	}

	if r.fake.Count("release:"+r.inst(r.ga, 1)) == 0 {
		t.Fatalf("the old leader (it prepared) was not released: %v", r.fake.Calls())
	}
}

// A worker that lost its lease must not release marks or touch the cordon.
func TestTransferAbortNeedsTheLease(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET lease_owner = 'someone-else', lease_until = now() + interval '1 hour'
		            WHERE namespace = $1 AND state = 'copying'`, r.ns)
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 404, Message: "stop"}
	}

	tr := r.start(r.gb)
	_, _ = r.worker.RunOnce(context.Background())
	for i := 0; i < 5; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	if r.fake.Count("release:") != 0 {
		t.Fatalf("a worker without the lease released members: %v", r.fake.Calls())
	}

	if got := r.get(tr.ID); got.State != cluster.TransferCopying {
		t.Fatalf("a worker without the lease changed the state to %s", got.State)
	}

	if _, cordoned := r.pin(); !cordoned {
		t.Fatal("a worker without the lease changed the cordon")
	}
}

// A lease that is lost stops the work that is in flight.
func TestTransferLostLeaseStopsTheWork(t *testing.T) {
	r := newXferRig(t)
	// Long enough that a busy machine does not lose the lease before the
	// import starts. The worker sees the new owner at its next renewal, a
	// third of this.
	r.worker.Lease = 3 * time.Second
	stopped := make(chan struct{})
	r.fake.ImportFn = nil
	block := make(chan struct{})
	r.fake.BlockImport = block
	tr := r.start(r.gb)
	go func() {
		defer close(stopped)
		_, _ = r.worker.RunOnce(context.Background())
	}()

	waitFor(t, func() bool { return r.fake.Count("import:") == 1 })
	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET lease_owner = 'someone-else', lease_until = now() + interval '1 hour' WHERE id = $1`, tr.ID)
	select {
	case <-stopped:
	case <-time.After(30 * time.Second):
		close(block)
		t.Fatal("the worker kept working after it lost the lease")
	}

	if got := r.get(tr.ID); got.State != cluster.TransferCopying {
		t.Fatalf("row = %+v", got)
	}
}

// ------------------------------------------------------------ cancel and retry

// hookStore wraps the transfer store: before and after hooks on UpdateTransfer,
// and an error for SwitchTransfer.
type hookStore struct {
	*postgres.Store
	before    func(p cluster.TransferPatch) error
	after     func(p cluster.TransferPatch, t cluster.Transfer)
	switchErr error
}

func (h *hookStore) UpdateTransfer(ctx context.Context, id, owner string, p cluster.TransferPatch) (cluster.Transfer, error) {
	if h.before != nil {
		if err := h.before(p); err != nil {
			return cluster.Transfer{}, err
		}
	}

	t, err := h.Store.UpdateTransfer(ctx, id, owner, p)
	if err == nil && h.after != nil {
		h.after(p, t)
	}

	return t, err
}

func (h *hookStore) SwitchTransfer(ctx context.Context, id, owner string) error {
	if h.switchErr != nil {
		return h.switchErr
	}

	return h.Store.SwitchTransfer(ctx, id, owner)
}

func (r *xferRig) hooked() *hookStore {
	h := &hookStore{Store: r.store}
	r.transferStr = func(*postgres.Store) api.TransferStore { return h }
	r.serve()
	return h
}

func movesTo(p cluster.TransferPatch, st cluster.TransferState) bool {
	return p.State != nil && *p.State == st
}

// A cancel that was accepted just before `switching` ends as cancelled, not
// as "failed: the transfer is switching".
func TestTransferCancelBeforeSwitchingEndsCancelled(t *testing.T) {
	r := newXferRig(t)
	h := r.hooked()
	r.fake.ImportFn = r.importAndReport
	h.after = func(p cluster.TransferPatch, tr cluster.Transfer) {
		if movesTo(p, cluster.TransferComparing) {
			if _, err := r.store.RequestTransferCancel(context.Background(), tr.ID); err != nil {
				t.Error(err)
			}
		}
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	r.wantEnded(done, cluster.TransferCancelled, false)
	if r.fake.Count("prepare:"+r.inst(r.ga, 1)) != 1 {
		t.Fatalf("a cancelled transfer prepared again to switch: %v", r.fake.Calls())
	}
}

// The target leader changes AFTER the compare passed, while the transfer
// waits to switch: the copy runs again on the new leader.
func TestTransferTargetLeaderChangeWhileSwitching(t *testing.T) {
	r := newXferRig(t)
	h := r.hooked()
	r.fake.ImportFn = r.importAndReport
	var once atomic.Bool
	h.after = func(p cluster.TransferPatch, _ cluster.Transfer) {
		if movesTo(p, cluster.TransferSwitching) && once.CompareAndSwap(false, true) {
			if _, err := r.store.Promote(context.Background(), r.gb, r.inst(r.gb, 2), "test"); err != nil {
				t.Error(err)
			}
		}
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferDone || done.TargetLeader != r.inst(r.gb, 2) || r.fake.Count("import:"+r.inst(r.gb, 2)) != 1 {
		t.Fatalf("state %s leader %s (%s): %v", done.State, done.TargetLeader, done.Error, r.fake.Calls())
	}
}

// A 409 that says an import still runs on the member is transient.
func TestTransferImportRunningIsRetried(t *testing.T) {
	r := newXferRig(t)
	var calls atomic.Int32
	r.fake.ImportFn = func(m cluster.Instance, ns, src string, head int64) (cluster.TransferImported, error) {
		if calls.Add(1) == 1 {
			return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "node: an import of this namespace runs"}
		}

		return r.importAndReport(m, ns, src, head)
	}

	if done := r.drive(r.worker, r.start(r.gb).ID); done.State != cluster.TransferDone {
		t.Fatalf("state %s (%s)", done.State, done.Error)
	}
}

// A new target leader counts from its own disk: an answer below the count of
// the old leader is progress, not a stall.
func TestTransferNewTargetLeaderProgressIsNotAStall(t *testing.T) {
	r := newXferRig(t)
	r.fake.Head = 100
	var calls atomic.Int32
	r.fake.ImportFn = func(m cluster.Instance, ns, src string, head int64) (cluster.TransferImported, error) {
		switch calls.Add(1) {
		case 1:
			if _, err := r.store.Promote(context.Background(), r.gb, r.inst(r.gb, 2), "test"); err != nil {
				t.Error(err)
			}

			return cluster.TransferImported{Head: 50}, nil
		case 2, 3, 4:
			return cluster.TransferImported{Head: int64(calls.Load()) * 10}, nil // 20, 30, 40
		}

		return r.importAndReport(m, ns, src, head)
	}

	if done := r.drive(r.worker, r.start(r.gb).ID); done.State != cluster.TransferDone {
		t.Fatalf("state %s (%s)", done.State, done.Error)
	}
}

// An error of the directory's own store that never clears must not hold the
// queue: before `switching` the transfer fails after MaxAttempts tries.
func TestTransferStoreErrorThatNeverClearsFailsTheTransfer(t *testing.T) {
	r := newXferRig(t)
	h := r.hooked()
	h.before = func(p cluster.TransferPatch) error {
		if movesTo(p, cluster.TransferCopying) {
			return errors.New("the database is gone")
		}

		return nil
	}

	tr := r.start(r.gb)
	done := r.drive(r.worker, tr.ID)
	if done.State != cluster.TransferFailed || !strings.Contains(done.Error, "the database is gone") {
		t.Fatalf("state %s (%s)", done.State, done.Error)
	}

	if _, found, _ := r.store.ActiveTransferOf(context.Background(), r.ns); found {
		t.Fatal("the queue is still held")
	}

	r.sqlExec(`UPDATE statefs_cluster_namespace_pin SET cordoned = false WHERE namespace = $1`, r.ns)
}

// In `switching` the worker keeps trying, and the error stays in the row.
func TestTransferSwitchErrorIsExposedAndRetried(t *testing.T) {
	r := newXferRig(t)
	h := r.hooked()
	r.fake.ImportFn = r.importAndReport
	h.switchErr = errors.New("commit failed")
	tr := r.start(r.gb)
	for i := 0; i < 8; i++ {
		_, _ = r.worker.RunOnce(context.Background())
		time.Sleep(5 * time.Millisecond)
	}

	got := r.get(tr.ID)
	if got.State != cluster.TransferSwitching || !strings.Contains(got.Error, "commit failed") {
		t.Fatalf("row = %s error %q", got.State, got.Error)
	}

	h.switchErr = nil
	if done := r.drive(r.worker, tr.ID); done.State != cluster.TransferDone {
		t.Fatalf("state %s (%s)", done.State, done.Error)
	}
}

// ------------------------------------------------------- the check, the size

func TestTransferCheckSaysWhenTheSizeIsUnknown(t *testing.T) {
	r := newXferRig(t)
	type answer struct {
		Check struct {
			OK          bool     `json:"ok"`
			SizeKnown   bool     `json:"size_known"`
			SizeBytes   int64    `json:"size_bytes"`
			NeededBytes int64    `json:"needed_bytes"`
			Gaps        []string `json:"gaps"`
		}
	}
	ask := func() answer {
		var a answer
		decode(t, r.post("/api/v1/cluster/namespaces/"+r.ns+"/transfers", `{"target_group":"`+r.gb+`"}`), &a)
		return a
	}

	unknown := ask()
	if unknown.Check.SizeKnown || !unknown.Check.OK || !strings.Contains(strings.Join(unknown.Check.Gaps, " "), "no size") {
		t.Fatalf("no size reported: %+v", unknown.Check)
	}

	r.report(r.inst(r.ga, 1), 100) // 1000 bytes
	known := ask()
	if !known.Check.SizeKnown || known.Check.SizeBytes != 1000 || known.Check.NeededBytes != 1200 {
		t.Fatalf("size reported: %+v", known.Check)
	}
}

// -------------------------------------------- the store: leases and the switch

func (r *xferRig) switching(owner string, lease time.Duration) cluster.Transfer {
	r.t.Helper()
	ctx := context.Background()
	if _, err := r.store.CreateTransfer(ctx, cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb, TicketsWait: 0}); err != nil {
		r.t.Fatal(err)
	}

	tr, ok, err := r.store.ClaimTransfer(ctx, owner, lease)
	if err != nil || !ok {
		r.t.Fatalf("claim: %v %v", ok, err)
	}

	if err := r.store.SetCordon(ctx, r.ns, true); err != nil {
		r.t.Fatal(err)
	}

	sw := cluster.TransferSwitching
	tr, err = r.store.UpdateTransfer(ctx, tr.ID, owner, cluster.TransferPatch{State: &sw})
	if err != nil {
		r.t.Fatal(err)
	}

	return tr
}

func TestTransferStoreWritesNeedTheLease(t *testing.T) {
	ctx := context.Background()
	r := newXferRig(t)
	tr := r.switching("owner-a", time.Minute)
	copying := cluster.TransferCopying
	if _, err := r.store.UpdateTransfer(ctx, tr.ID, "owner-b", cluster.TransferPatch{State: &copying}); !errors.Is(err, cluster.ErrTransferLeaseLost) {
		t.Fatalf("update by another owner: %v, want the lease lost", err)
	}

	if err := r.store.SwitchTransfer(ctx, tr.ID, "owner-b"); !errors.Is(err, cluster.ErrTransferLeaseLost) {
		t.Fatalf("switch by another owner: %v, want the lease lost", err)
	}

	// After the lease ended, the owner has no right either.
	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET lease_until = now() - interval '1 second' WHERE id = $1`, tr.ID)
	if _, err := r.store.UpdateTransfer(ctx, tr.ID, "owner-a", cluster.TransferPatch{State: &copying}); !errors.Is(err, cluster.ErrTransferLeaseLost) {
		t.Fatalf("update after the lease ended: %v", err)
	}

	if err := r.store.SwitchTransfer(ctx, tr.ID, "owner-a"); !errors.Is(err, cluster.ErrTransferLeaseLost) {
		t.Fatalf("switch after the lease ended: %v", err)
	}

	if g, _ := r.pin(); g != r.ga {
		t.Fatalf("a switch without a lease moved the namespace to %s", g)
	}
}

// The switch refuses a transfer that has a cancel mark, and one that is not in
// `switching`.
func TestTransferSwitchRefusesACancelMark(t *testing.T) {
	ctx := context.Background()
	r := newXferRig(t)
	tr := r.switching("owner-a", time.Minute)
	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET cancel_requested = true WHERE id = $1`, tr.ID)
	if err := r.store.SwitchTransfer(ctx, tr.ID, "owner-a"); !errors.Is(err, cluster.ErrTransferSwitchRefused) {
		t.Fatalf("switch with a cancel mark: %v", err)
	}

	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET cancel_requested = false, state = 'comparing' WHERE id = $1`, tr.ID)
	if err := r.store.SwitchTransfer(ctx, tr.ID, "owner-a"); !errors.Is(err, cluster.ErrTransferSwitchRefused) {
		t.Fatalf("switch from comparing: %v", err)
	}

	if g, _ := r.pin(); g != r.ga {
		t.Fatalf("the namespace moved to %s", g)
	}
}

func TestTransferCreateRefusesATrashedNamespace(t *testing.T) {
	ctx := context.Background()
	r := newXferRig(t)
	if _, err := r.store.TrashNamespace(ctx, r.ns, nil); err != nil {
		t.Fatal(err)
	}

	_, err := r.store.CreateTransfer(ctx, cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb, TicketsWait: 0})
	if !errors.Is(err, postgres.ErrNamespaceAlreadyDeleted) {
		t.Fatalf("create on a trashed namespace: %v", err)
	}
}

// ------------------------------------------------ refusals not covered before

// With no trash store, DELETE tears the namespace down at once: it must be
// refused while a transfer runs too.
func TestTransferRefusesATeardownWithoutTrash(t *testing.T) {
	r := newXferRig(t)
	router := cluster.NewRouter(r.store, r.store, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, r.store, r.store, "op-token", discard())
	srv.Read = clustercredStatic("op-token")
	srv.WithInstances(r.store).WithScopes(r.store).WithTransfers(r.store).WithTransferMembers(r.fake)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	tr := r.start(r.gb)
	resp := opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/"+r.ns, ``)
	var out struct {
		Code       string `json:"code"`
		TransferID string `json:"transfer_id"`
	}
	decode(t, resp, &out)
	if resp.StatusCode != http.StatusConflict || out.Code != "transfer_running" || out.TransferID != tr.ID {
		t.Fatalf("delete without trash: %d %+v", resp.StatusCode, out)
	}

	if _, ok, _ := r.store.Lookup(context.Background(), r.ns); !ok {
		t.Fatal("the namespace was torn down")
	}
}

// A reversal of a change of organization is refused while a transfer runs.
func TestTransferRefusesAnOrgMoveReversal(t *testing.T) {
	ctx := context.Background()
	r := newXferRig(t)
	other, err := r.store.CreateTenant(ctx, "xfer-o-"+r.run, "other", nil)
	if err != nil {
		t.Fatal(err)
	}

	ident, err := r.store.CreateIdentity(ctx, "xfer-own-"+r.run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := r.store.AddMembership(ctx, ident.ID, other.ID, false, nil); err != nil {
		t.Fatal(err)
	}

	plan, err := r.store.MoveNamespaces(ctx, postgres.NamespaceMoveRequest{
		FromTenant: r.tenant.Slug, ToTenant: other.Slug, Namespaces: []string{r.ns},
		DefaultOwner: ident.Username, GrantsMode: "map", MovedBy: "console",
	})
	if err != nil || plan.Totals.Movable != 1 {
		t.Fatalf("setup move: %v %+v", err, plan)
	}

	r.start(r.gb)
	resp := r.post("/api/v1/cluster/namespaces/move/"+plan.BatchID+"/reverse", ``)
	var out postgres.NamespaceMoveReversal
	decode(t, resp, &out)
	if resp.StatusCode != http.StatusConflict || len(out.Namespaces) != 1 || out.Namespaces[0].Refusal != postgres.ReversalRefusalTransferRunning {
		t.Fatalf("reversal: %d %+v", resp.StatusCode, out)
	}
}
