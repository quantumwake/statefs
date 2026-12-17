package api_test

// transfer_review2_pg_test.go — the second independent review of RFC-0036
// step 3. Each test names the rule it holds.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// A failed move must never leave the source frozen. prepare froze the source
// leader; the move fails; the one release call to that leader fails too (the
// same trouble that failed the move). The directory records the release as
// owed, shows it on the transfer, and repeats it until it works.
func TestFailedMoveLeavesSourceFrozenWhenReleaseFails(t *testing.T) {
	r := newXferRig(t)
	var mu sync.Mutex
	frozen := map[string]bool{}
	leaderCalls := 0
	r.fake.PrepareFn = func(m cluster.Instance, _, _ string) (cluster.TransferPrepared, error) {
		mu.Lock()
		frozen[m.ID] = true // Engine.SealTail(freeze=true)
		mu.Unlock()
		return cluster.TransferPrepared{Head: 100, Watermark: 100}, nil
	}
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "the target already holds other data"}
	}
	r.fake.ReleaseFn = func(m cluster.Instance, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		if m.ID == r.inst(r.ga, 1) {
			leaderCalls++
			if leaderCalls <= 2 { // the abort and the first sweep do not get through
				return errors.New("context deadline exceeded")
			}
		}

		delete(frozen, m.ID)
		return nil
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferFailed {
		t.Fatalf("state %s", done.State)
	}

	if len(done.ReleaseOwed) != 1 || done.ReleaseOwed[0] != r.inst(r.ga, 1) {
		t.Fatalf("the transfer must list the owed release of the source leader: %+v", done.ReleaseOwed)
	}

	for i := 0; i < 10; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	mu.Lock()
	still := frozen[r.inst(r.ga, 1)]
	mu.Unlock()
	if still {
		t.Fatalf("the transfer is %s, but the source leader is still frozen (release calls to it: %d)", done.State, leaderCalls)
	}

	if after := r.get(done.ID); len(after.ReleaseOwed) != 0 {
		t.Fatalf("a release that worked is still owed: %v", after.ReleaseOwed)
	}
}

// DEAD is heartbeat silence, not a restart: the debt stays while the member's
// row exists (the same process can come back with its freeze). The debt ends
// when the row is purged from the roster.
func TestOwedReleaseOfADeadMemberStaysUntilPurged(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "boom"}
	}
	r.fake.ReleaseFn = func(m cluster.Instance, _ string) error {
		if m.ID == r.inst(r.ga, 1) {
			return errors.New("connection refused")
		}

		return nil
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if len(done.ReleaseOwed) != 1 {
		t.Fatalf("owed = %v", done.ReleaseOwed)
	}

	r.sqlExec(`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, r.inst(r.ga, 1))
	for i := 0; i < 3; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	if after := r.get(done.ID); len(after.ReleaseOwed) != 1 {
		t.Fatalf("the debt of a DEAD member was dropped: %v", after.ReleaseOwed)
	}

	r.sqlExec(`DELETE FROM statefs_cluster_node_instance WHERE instance_id = $1`, r.inst(r.ga, 1)) // the purge
	for i := 0; i < 3; i++ {
		_, _ = r.worker.RunOnce(context.Background())
	}

	if after := r.get(done.ID); len(after.ReleaseOwed) != 0 {
		t.Fatalf("a purged member is still owed: %v", after.ReleaseOwed)
	}
}

// An old failed move must not release the frozen old copy of a LATER move that
// finished: a newer transfer of the name ends the old debt.
func TestOwedReleaseIsNotSweptAfterANewerTransfer(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	old, err := r.store.CreateTransfer(ctx, cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb})
	if err != nil {
		t.Fatal(err)
	}

	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET state = 'failed', release_owed = ARRAY[$2]::text[] WHERE id = $1`, old.ID, r.inst(r.ga, 1))
	owing, err := r.store.OwedReleases(ctx, 100)
	if err != nil || !containsTransfer(owing, old.ID) {
		t.Fatalf("the debt must be listed while it is the newest transfer: %v %v", owing, err)
	}

	if _, err := r.store.CreateTransfer(ctx, cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb}); err != nil {
		t.Fatal(err)
	}

	owing, err = r.store.OwedReleases(ctx, 100)
	if err != nil || containsTransfer(owing, old.ID) {
		t.Fatalf("the debt of an older transfer is swept after a newer one: %v %v", owing, err)
	}
}

func containsTransfer(list []cluster.Transfer, id string) bool {
	for _, t := range list {
		if t.ID == id {
			return true
		}
	}

	return false
}

// tickets_end_at is read from the DATABASE clock after the store holds the
// name and pin locks. A create that waits for a lock must not count the wait
// as ticket time: a ticket minted before the transfer existed ends before
// tickets_end_at.
func TestTicketsEndAtStartsAfterTheLocks(t *testing.T) {
	r := newXferRig(t)
	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`SELECT 1 FROM statefs_cluster_namespace_pin WHERE namespace = $1 FOR UPDATE`, r.ns); err != nil {
		t.Fatal(err)
	}

	type result struct {
		tr  cluster.Transfer
		err error
	}
	out := make(chan result, 1)
	go func() {
		tr, err := r.store.CreateTransfer(context.Background(), cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb, TicketsWait: 10 * time.Second})
		out <- result{tr, err}
	}()

	time.Sleep(1500 * time.Millisecond) // the create waits for the pin row
	freed := time.Now()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	res := <-out
	if res.err != nil {
		t.Fatal(res.err)
	}

	if min := freed.Add(10*time.Second - 500*time.Millisecond); res.tr.TicketsEndAt.Before(min) {
		t.Fatalf("tickets_end_at %s is before the lock was free (%s) + 10s: the wait was counted from before the locks", res.tr.TicketsEndAt, freed)
	}
}

// The ticket's end is measured from the instant BEFORE the transfer read, not
// after it: a slow read must not push a ticket's exp past tickets_end_at.
func TestTicketMintInstantIsBeforeTheTransferRead(t *testing.T) {
	r := newXferRig(t)
	h := r.hooked()
	slow := &slowActive{TransferStore: h, delay: 2 * time.Second}
	r.transferStr = func(*postgres.Store) api.TransferStore { return slow }
	r.serve()
	tok := r.adminToken("xfer-dave")
	start := time.Now()
	p, _ := mintKinds(t, r.ts, tok, r.ns, "write")
	if limit := start.Add(xferTicketTTL + time.Second).Unix(); p.Exp > limit {
		t.Fatalf("ticket exp %d is later than mint start + ttl (%d): the clock was read after the transfer read", p.Exp, limit)
	}
}

// slowActive makes the read of the active transfer slow.
type slowActive struct {
	api.TransferStore
	delay time.Duration
}

func (s *slowActive) ActiveTransferOf(ctx context.Context, ns string) (cluster.Transfer, bool, error) {
	t, ok, err := s.TransferStore.ActiveTransferOf(ctx, ns)
	time.Sleep(s.delay)
	return t, ok, err
}

// A move to the group that owns the name is refused inside the create
// transaction (the pin is read under its lock) and by the schema.
func TestCreateTransferRefusesSameGroup(t *testing.T) {
	r := newXferRig(t)
	_, err := r.store.CreateTransfer(context.Background(), cluster.TransferNew{Namespace: r.ns, TargetGroup: r.ga})
	if !errors.Is(err, postgres.ErrTransferSameGroup) {
		t.Fatalf("create to the owner group = %v", err)
	}

	tr, err := r.store.CreateTransfer(context.Background(), cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb})
	if err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("postgres", os.Getenv("TEST_PG_DSN"))
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	if _, err := db.Exec(`UPDATE statefs_cluster_namespace_transfer SET target_group = source_group WHERE id = $1`, tr.ID); err == nil {
		t.Fatal("the schema accepts a transfer with source_group = target_group")
	}
}

// A failed copy in the target group does not block a move there: the import
// resumes on a prefix of the same history, and refuses (and the transfer
// fails with the member's text) if it holds other data. A finished move's old
// copy still blocks (a full frozen copy). When the move works, the failed-copy
// row is cleared.
func TestFailedCopyLeftoverDoesNotBlockAndIsClearedOnSuccess(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	if err := r.store.RecordLeftover(ctx, r.ns, r.gb, "11111111-1111-1111-1111-111111111111", cluster.LeftoverFailedCopy); err != nil {
		t.Fatal(err)
	}

	r.fake.ImportFn = r.importAndReport
	tr := r.start(r.gb) // 202: the check did not refuse
	done := r.drive(r.worker, tr.ID)
	if done.State != cluster.TransferDone {
		t.Fatalf("state %s (%s)", done.State, done.Error)
	}

	for _, l := range r.leftovers() {
		if l.Group == r.gb {
			t.Fatalf("the failed copy of the target is still a leftover after the move: %+v", l)
		}
	}
}

// The member refuses a target with other data: the transfer fails with its
// text and the failed copy stays recorded.
func TestFailedCopyWithOtherDataFailsAndStaysRecorded(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	if err := r.store.RecordLeftover(ctx, r.ns, r.gb, "11111111-1111-1111-1111-111111111111", cluster.LeftoverFailedCopy); err != nil {
		t.Fatal(err)
	}

	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "the target already holds other data for this namespace"}
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferFailed {
		t.Fatalf("state %s", done.State)
	}

	l := r.leftovers()
	if len(l) != 1 || l[0].Group != r.gb || l[0].Reason != cluster.LeftoverFailedCopy || l[0].TransferID != done.ID {
		t.Fatalf("leftovers = %+v", l)
	}
}
