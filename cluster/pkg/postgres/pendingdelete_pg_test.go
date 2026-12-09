package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// RFC-0029 (SR-48) directory-side tests, against a real Postgres (compose,
// or TEST_PG_DSN / TEST_DATABASE_URL pointing at a throwaway one). Each
// test names its own group, instances and namespaces from one run suffix,
// so reruns and neighbours never collide.

type pdFixture struct {
	t     *testing.T
	s     *Store
	ctx   context.Context
	group string
	run   string
	now   time.Time
}

func newPDFixture(t *testing.T) *pdFixture {
	t.Helper()
	s := pgStore(t)
	f := &pdFixture{t: t, s: s, ctx: context.Background(), run: fmt.Sprintf("%d", time.Now().UnixNano())}
	f.group = "pd-g-" + f.run
	f.now = time.Now()
	s.clock = func() time.Time { return f.now }
	if err := s.Register(f.ctx, cluster.Node{ID: f.group, BaseURL: "http://" + f.group}); err != nil {
		t.Fatal(err)
	}

	return f
}

func (f *pdFixture) id(name string) string { return "pd-" + name + "-" + f.run }

func (f *pdFixture) instance(name string) string {
	f.t.Helper()
	id := f.id(name)
	if err := f.s.RegisterInstance(f.ctx, cluster.Instance{ID: id, NodeID: f.group, BaseURL: "http://" + id}); err != nil {
		f.t.Fatal(err)
	}

	return id
}

// rawPin writes a pin row directly, bypassing Pin's own I-6 guard, so a
// test can set up "pinned AND has rows" states the guard would prevent.
func (f *pdFixture) rawPin(ns string) {
	f.t.Helper()
	if _, err := f.s.db.ExecContext(f.ctx,
		`INSERT INTO statefs_cluster_namespace_pin (namespace, node_id) VALUES ($1, $2)`, ns, f.group); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pdFixture) pinned(ns string) bool {
	f.t.Helper()
	_, ok, err := f.s.Lookup(f.ctx, ns)
	if err != nil {
		f.t.Fatal(err)
	}

	return ok
}

func (f *pdFixture) version() int64 {
	f.t.Helper()
	v, _, err := f.s.NamespaceSettingsByNode(f.ctx, f.group)
	if err != nil {
		f.t.Fatal(err)
	}

	return v
}

func (f *pdFixture) rows() []cluster.PendingDeleteRow {
	f.t.Helper()
	rows, err := f.s.ListPendingDeletes(f.ctx, f.group)
	if err != nil {
		f.t.Fatal(err)
	}

	return rows
}

// teardown runs the I-2 call for ns in the fixture's group, the fan-out
// having reached contacted; it answers who still owes the delete.
func (f *pdFixture) teardown(ns string, contacted ...string) []string {
	f.t.Helper()
	owing, err := f.s.UnpinWithPendingDeletes(f.ctx, ns, f.group, contacted)
	if err != nil {
		f.t.Fatal(err)
	}

	return owing
}

func (f *pdFixture) markDead(instance string) {
	f.t.Helper()
	if _, err := f.s.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, instance); err != nil {
		f.t.Fatal(err)
	}
}

func idsOf(rows []cluster.PendingDeleteRow, instance string) []string {
	var out []string
	for _, r := range rows {
		if r.Instance == instance {
			out = append(out, r.ID)
		}
	}

	return out
}

// TestPendingDelete_SkippedMemberGetsRowInUnpinTransaction: I-2. One call
// writes the row, bumps the group's settings_version and unpins; a second
// delete of the same (member, namespace) is a no-op.
func TestPendingDelete_SkippedMemberGetsRowInUnpinTransaction(t *testing.T) {
	f := newPDFixture(t)
	m2 := f.instance("m2")
	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	before := f.version()

	if owing := f.teardown(ns); len(owing) != 1 || owing[0] != m2 {
		t.Fatalf("owing = %v, want [%s]", owing, m2)
	}

	if f.pinned(ns) {
		t.Fatal("the namespace is still pinned")
	}

	rows := f.rows()
	if len(rows) != 1 || rows[0].Instance != m2 || rows[0].Namespace != ns || rows[0].ID == "" {
		t.Fatalf("rows = %+v, want one row for %s/%s", rows, m2, ns)
	}

	if after := f.version(); after != before+1 {
		t.Fatalf("settings_version %d -> %d, want +1 (every member must pull)", before, after)
	}

	// Two racing deletes of one name: the second insert is a no-op.
	f.rawPin(ns)
	f.teardown(ns)

	if rows := f.rows(); len(rows) != 1 {
		t.Fatalf("a second delete wrote %d rows, want still 1", len(rows))
	}
}

// TestPendingDelete_FailedTransactionLeavesPinAndNoRows: the row insert,
// the bump and the unpin are one transaction. A trigger refuses the pin's
// DELETE — the LAST write, after the row was inserted and the version
// bumped — for this run's namespace only: the pin must survive, no row may
// remain, and the version must not move.
func TestPendingDelete_FailedTransactionLeavesPinAndNoRows(t *testing.T) {
	f := newPDFixture(t)
	f.instance("m2")
	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	before := f.version()

	fn, trg := "pd_refuse_unpin_"+f.run, "pd_refuse_unpin_"+f.run
	if _, err := f.s.db.ExecContext(f.ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		  IF OLD.namespace = '`+ns+`' THEN RAISE EXCEPTION 'test: unpin refused'; END IF;
		  RETURN OLD;
		END $$`); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.db.ExecContext(f.ctx,
		`CREATE TRIGGER `+trg+` BEFORE DELETE ON statefs_cluster_namespace_pin FOR EACH ROW EXECUTE FUNCTION `+fn+`()`); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_, _ = f.s.db.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS `+trg+` ON statefs_cluster_namespace_pin`)
		_, _ = f.s.db.ExecContext(context.Background(), `DROP FUNCTION IF EXISTS `+fn+`()`)
	})

	if _, err := f.s.UnpinWithPendingDeletes(f.ctx, ns, f.group, nil); err == nil || !strings.Contains(err.Error(), "test: unpin refused") {
		t.Fatalf("unpin = %v; the test needs the trigger's failure", err)
	}

	if !f.pinned(ns) {
		t.Fatal("the pin was removed by a failed transaction")
	}

	if rows := f.rows(); len(rows) != 0 {
		t.Fatalf("rows = %+v after a failed transaction, want none", rows)
	}

	if after := f.version(); after != before {
		t.Fatalf("settings_version moved %d -> %d on a failed transaction", before, after)
	}
}

// TestPendingDelete_ConfirmClearsOnlyThatInstancesRowsAndQuarantinesOnLast:
// a member can clear only its OWN rows; the quarantine is set only when
// the namespace's LAST row clears, to now + the named constant.
func TestPendingDelete_ConfirmClearsOnlyThatInstancesRowsAndQuarantinesOnLast(t *testing.T) {
	f := newPDFixture(t)
	m2, m3 := f.instance("m2"), f.instance("m3")
	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	f.teardown(ns)

	rows := f.rows()
	m2ids, m3ids := idsOf(rows, m2), idsOf(rows, m3)
	if len(m2ids) != 1 || len(m3ids) != 1 {
		t.Fatalf("rows = %+v, want one per member", rows)
	}

	// m2 confirms its own id and tries m3's: only its own goes.
	n, err := f.s.ClearPendingDeletes(f.ctx, m2, append(append([]string{}, m2ids...), m3ids...))
	if err != nil || n != 1 {
		t.Fatalf("clear = %d, %v; want exactly m2's own row", n, err)
	}

	if left := f.rows(); len(left) != 1 || left[0].Instance != m3 {
		t.Fatalf("rows left = %+v, want only m3's", left)
	}

	var quarantined int
	if err := f.s.db.QueryRowContext(f.ctx, `SELECT count(*) FROM statefs_namespace_quarantine WHERE namespace = $1`, ns).Scan(&quarantined); err != nil {
		t.Fatal(err)
	}

	if quarantined != 0 {
		t.Fatal("the namespace was quarantined while m3's row was still pending")
	}

	// The last row clears: quarantine = clock + PendingDeleteQuarantine.
	if n, err := f.s.ClearPendingDeletes(f.ctx, m3, m3ids); err != nil || n != 1 {
		t.Fatalf("clear last = %d, %v", n, err)
	}

	var until time.Time
	if err := f.s.db.QueryRowContext(f.ctx, `SELECT until FROM statefs_namespace_quarantine WHERE namespace = $1`, ns).Scan(&until); err != nil {
		t.Fatalf("no quarantine after the last row cleared: %v", err)
	}

	if want := f.now.Add(cluster.PendingDeleteQuarantine); until.Sub(want).Abs() > time.Second {
		t.Fatalf("quarantine until %v, want %v", until, want)
	}
}

// TestPendingDelete_ClearIsCapped: a heartbeat may carry at most
// MaxDeletesAppliedPerBeat ids; the rest wait for the next beat. Junk ids
// are ignored, not an error.
func TestPendingDelete_ClearIsCapped(t *testing.T) {
	f := newPDFixture(t)
	m2 := f.instance("m2")
	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	f.teardown(ns)

	real := idsOf(f.rows(), m2)[0]
	ids := make([]string, 0, cluster.MaxDeletesAppliedPerBeat+1)
	for len(ids) < cluster.MaxDeletesAppliedPerBeat {
		ids = append(ids, "not-a-uuid")
	}

	ids = append(ids, real) // index 1024: past the cap
	if n, err := f.s.ClearPendingDeletes(f.ctx, m2, ids); err != nil || n != 0 {
		t.Fatalf("clear past the cap = %d, %v; want 0 and no error", n, err)
	}

	if n, err := f.s.ClearPendingDeletes(f.ctx, m2, []string{real}); err != nil || n != 1 {
		t.Fatalf("clear within the cap = %d, %v; want 1", n, err)
	}
}

// TestPendingDelete_PinRefusedWhileRowsAndDuringQuarantine: I-6. The name
// cannot be pinned while a row exists, nor until the quarantine passes;
// after it, Pin works. The clock is a field, not a sleep.
func TestPendingDelete_PinRefusedWhileRowsAndDuringQuarantine(t *testing.T) {
	f := newPDFixture(t)
	m2 := f.instance("m2")
	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	f.teardown(ns)

	_, err := f.s.Pin(f.ctx, ns, f.group)
	var deleting *cluster.NamespaceDeletingError
	if !errors.Is(err, cluster.ErrNamespaceDeleting) || !errors.As(err, &deleting) || len(deleting.Instances) != 1 || deleting.Instances[0] != m2 {
		t.Fatalf("pin with a row: %v, want NamespaceDeletingError naming %s", err, m2)
	}

	if !strings.Contains(err.Error(), "(on "+m2+")") {
		t.Fatalf("message %q should say which member", err.Error())
	}

	if _, err := f.s.ClearPendingDeletes(f.ctx, m2, idsOf(f.rows(), m2)); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.Pin(f.ctx, ns, f.group); !errors.Is(err, cluster.ErrNamespaceDeleting) {
		t.Fatalf("pin right after the last row cleared: %v, want refused (quarantine)", err)
	}

	f.now = f.now.Add(cluster.PendingDeleteQuarantine - time.Second)
	if _, err := f.s.Pin(f.ctx, ns, f.group); !errors.Is(err, cluster.ErrNamespaceDeleting) {
		t.Fatalf("pin one second before the quarantine ends: %v, want refused", err)
	}

	f.now = f.now.Add(2 * time.Second)
	if winner, err := f.s.Pin(f.ctx, ns, f.group); err != nil || winner != f.group {
		t.Fatalf("pin after the quarantine: %q, %v; want allowed", winner, err)
	}
}

// TestPendingDelete_RepinRule: moving an EXISTING pin to another group is
// not a new name and is never refused; the insert path of Repin (no pin
// row) creates a name and is refused while it is being deleted.
func TestPendingDelete_RepinRule(t *testing.T) {
	f := newPDFixture(t)
	other := "pd-other-" + f.run
	if err := f.s.Register(f.ctx, cluster.Node{ID: other, BaseURL: "http://" + other}); err != nil {
		t.Fatal(err)
	}

	m2 := f.instance("m2")
	moved := "pd-moved-" + f.run
	f.rawPin(moved)
	if _, err := f.s.db.ExecContext(f.ctx,
		`INSERT INTO statefs_pending_delete (id, node_id, instance_id, namespace) VALUES (gen_random_uuid(), $1, $2, $3)`,
		f.group, m2, moved); err != nil {
		t.Fatal(err)
	}

	if err := f.s.Repin(f.ctx, moved, other); err != nil {
		t.Fatalf("repin of an existing pin: %v, want allowed", err)
	}

	gone := "pd-gone-" + f.run
	if _, err := f.s.db.ExecContext(f.ctx,
		`INSERT INTO statefs_pending_delete (id, node_id, instance_id, namespace) VALUES (gen_random_uuid(), $1, $2, $3)`,
		f.group, m2, gone); err != nil {
		t.Fatal(err)
	}

	if err := f.s.Repin(f.ctx, gone, other); !errors.Is(err, cluster.ErrNamespaceDeleting) {
		t.Fatalf("repin that would create a deleting name: %v, want refused", err)
	}
}

// TestPendingDelete_PromoteRefusedWhileRowsEveryPath: I-4, inside the
// promotion transaction, so every entry point is covered: Promote,
// PromoteWithFork and the reaper's PromoteIfLeaderless; and allowed after
// the member confirms.
func TestPendingDelete_PromoteRefusedWhileRowsEveryPath(t *testing.T) {
	f := newPDFixture(t)
	leader, m3 := f.instance("leader"), f.instance("m3")
	if _, err := f.s.Promote(f.ctx, f.group, leader, "test: install leader"); err != nil {
		t.Fatal(err)
	}

	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	f.teardown(ns, leader)

	if _, err := f.s.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, leader); err != nil {
		t.Fatal(err) // so PromoteIfLeaderless's own guard does not answer first
	}

	paths := map[string]func() error{
		"Promote": func() error { _, err := f.s.Promote(f.ctx, f.group, m3, "test"); return err },
		"PromoteWithFork": func() error {
			_, err := f.s.PromoteWithFork(f.ctx, f.group, m3, "test", map[string]cluster.Marks{})
			return err
		},
		"PromoteIfLeaderless": func() error { _, err := f.s.PromoteIfLeaderless(f.ctx, f.group, m3, "test"); return err },
	}
	for name, run := range paths {
		err := run()
		var unapplied *cluster.UnappliedDeletesError
		if !errors.Is(err, cluster.ErrUnappliedDeletes) || !errors.As(err, &unapplied) || len(unapplied.Namespaces) != 1 || unapplied.Namespaces[0] != ns {
			t.Fatalf("%s with a pending row: %v, want UnappliedDeletesError naming %s", name, err, ns)
		}
	}

	var role string
	if err := f.s.db.QueryRowContext(f.ctx, `SELECT role FROM statefs_cluster_node_instance WHERE instance_id = $1`, m3).Scan(&role); err != nil || role == string(cluster.RolePrimary) {
		t.Fatalf("m3 role = %q, %v; a refused promotion must change nothing", role, err)
	}

	if _, err := f.s.ClearPendingDeletes(f.ctx, m3, idsOf(f.rows(), m3)); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.PromoteIfLeaderless(f.ctx, f.group, m3, "test: after confirm"); err != nil {
		t.Fatalf("promote after confirm: %v, want allowed", err)
	}
}

// TestPendingDelete_ReaperSkipsCandidateWithRowsAndPromotesAnother: the
// reaper tries the most-caught-up candidate first; one that still owes a
// delete is skipped and the next qualifying one is promoted.
func TestPendingDelete_ReaperSkipsCandidateWithRowsAndPromotesAnother(t *testing.T) {
	f := newPDFixture(t)
	leader, owing, clean := f.instance("leader"), f.instance("owing"), f.instance("clean")
	if _, err := f.s.Promote(f.ctx, f.group, leader, "test: install leader"); err != nil {
		t.Fatal(err)
	}

	for id, written := range map[string]int{owing: 100, clean: 10} {
		if _, err := f.s.db.ExecContext(f.ctx,
			`UPDATE statefs_cluster_node_instance SET written_total = $2 WHERE instance_id = $1`, id, written); err != nil {
			t.Fatal(err)
		}
	}

	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	f.teardown(ns, leader, clean)

	if _, err := f.s.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, leader); err != nil {
		t.Fatal(err)
	}

	promoted, _, err := f.s.ReapInstances(f.ctx, time.Hour, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := promoted[f.group]; !ok {
		t.Fatalf("promoted = %v, want the group promoted to the clean candidate", promoted)
	}

	roleOf := func(id string) string {
		var r string
		if err := f.s.db.QueryRowContext(f.ctx, `SELECT role FROM statefs_cluster_node_instance WHERE instance_id = $1`, id).Scan(&r); err != nil {
			t.Fatal(err)
		}

		return r
	}

	if roleOf(clean) != string(cluster.RolePrimary) || roleOf(owing) == string(cluster.RolePrimary) {
		t.Fatalf("clean=%s owing=%s; want clean PRIMARY and owing not", roleOf(clean), roleOf(owing))
	}
}

// TestPendingDelete_ReleaseRemovesRowsQuarantinesAndRetires: §7. Release
// removes the member's rows (never another member's), quarantines each
// namespace whose last row went, and retires the instance id; a
// registration under it is then refused, another id's is not.
func TestPendingDelete_ReleaseRemovesRowsQuarantinesAndRetires(t *testing.T) {
	f := newPDFixture(t)
	m2, m3 := f.instance("m2"), f.instance("m3")
	solo, shared := "pd-solo-"+f.run, "pd-shared-"+f.run
	f.rawPin(solo)
	f.teardown(solo, m2)

	f.rawPin(shared)
	f.teardown(shared)
	f.markDead(m3) // release applies only to a member that is not live

	n, err := f.s.ReleasePendingDeletes(f.ctx, f.group, m3, "test")
	if err != nil || n != 2 {
		t.Fatalf("release = %d, %v; want 2 rows", n, err)
	}

	rows := f.rows()
	if len(rows) != 1 || rows[0].Instance != m2 || rows[0].Namespace != shared {
		t.Fatalf("rows left = %+v, want only m2's row for the shared namespace", rows)
	}

	// solo's last row went: quarantined. shared still has m2's row: pending.
	if _, deleting, err := f.s.NamespaceDeleting(f.ctx, solo); err != nil || !deleting {
		t.Fatalf("solo deleting = %v, %v; want true (quarantine)", deleting, err)
	}

	if instances, deleting, _ := f.s.NamespaceDeleting(f.ctx, shared); !deleting || len(instances) != 1 || instances[0] != m2 {
		t.Fatalf("shared deleting = %v %v; want pending on m2", deleting, instances)
	}

	err = f.s.RegisterInstance(f.ctx, cluster.Instance{ID: m3, NodeID: f.group, BaseURL: "http://" + m3})
	if !errors.Is(err, cluster.ErrInstanceRetired) {
		t.Fatalf("register of a retired id: %v, want ErrInstanceRetired", err)
	}

	if err := f.s.RegisterInstance(f.ctx, cluster.Instance{ID: m2, NodeID: f.group, BaseURL: "http://" + m2}); err != nil {
		t.Fatalf("register of an id that was not released: %v", err)
	}
}

// age makes an instance DEAD and silent for an hour, so PurgeInstances
// with a 15-minute TTL takes it.
func (f *pdFixture) age(instance string) {
	f.t.Helper()
	if _, err := f.s.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node_instance SET status = 'DEAD', last_heartbeat = now() - interval '1 hour'
		  WHERE instance_id = $1`, instance); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pdFixture) departed(instance string) bool {
	f.t.Helper()
	var ok bool
	if err := f.s.db.QueryRowContext(f.ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_departed_instance WHERE instance_id = $1)`, instance).Scan(&ok); err != nil {
		f.t.Fatal(err)
	}

	return ok
}

func (f *pdFixture) retired(instance string) bool {
	f.t.Helper()
	var ok bool
	if err := f.s.db.QueryRowContext(f.ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_retired_instance WHERE instance_id = $1)`, instance).Scan(&ok); err != nil {
		f.t.Fatal(err)
	}

	return ok
}

// TestPendingDelete_PurgedMemberStillOwesTheDelete is SR-48's central
// case: a member down longer than INSTANCE_PURGE_TTL is purged from the
// roster, so the fan-out cannot see it. A namespace deleted meanwhile must
// still be a pending row for it (I-1, I-2). When it registers again the
// departed record ends; it cannot be promoted (I-4) and the name cannot
// be pinned (I-6) until it confirms; after it confirms, both are allowed
// (the pin after the quarantine).
func TestPendingDelete_PurgedMemberStillOwesTheDelete(t *testing.T) {
	f := newPDFixture(t)
	leader, m3 := f.instance("leader"), f.instance("m3")
	if _, err := f.s.Promote(f.ctx, f.group, leader, "test: install leader"); err != nil {
		t.Fatal(err)
	}

	f.age(m3)
	purged, err := f.s.PurgeInstances(f.ctx, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(purged, m3) || !f.departed(m3) {
		t.Fatalf("purged = %v departed(m3) = %v; want m3 purged AND recorded as departed", purged, f.departed(m3))
	}

	// The fan-out walked the roster: only the leader, which took it.
	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	if owing := f.teardown(ns, leader); len(owing) != 1 || owing[0] != m3 {
		t.Fatalf("owing = %v, want [%s]: a purged member must still get its row", owing, m3)
	}

	if _, err := f.s.Pin(f.ctx, ns, f.group); !errors.Is(err, cluster.ErrNamespaceDeleting) {
		t.Fatalf("pin while the purged member owes the delete: %v, want refused (I-6)", err)
	}

	if err := f.s.Repin(f.ctx, ns, f.group); !errors.Is(err, cluster.ErrNamespaceDeleting) {
		t.Fatalf("repin-as-insert while the purged member owes the delete: %v, want refused (I-6)", err)
	}

	// It comes back: on the roster again, the departed record gone.
	f.instance("m3")
	if f.departed(m3) {
		t.Fatal("registering again must end the departed record")
	}

	if _, err := f.s.Promote(f.ctx, f.group, m3, "test"); !errors.Is(err, cluster.ErrUnappliedDeletes) {
		t.Fatalf("promote of the returned member before it confirms: %v, want ErrUnappliedDeletes (I-4)", err)
	}

	if n, err := f.s.ClearPendingDeletes(f.ctx, m3, idsOf(f.rows(), m3)); err != nil || n != 1 {
		t.Fatalf("confirm = %d, %v; want its one row cleared", n, err)
	}

	if _, err := f.s.Promote(f.ctx, f.group, m3, "test: after confirm"); err != nil {
		t.Fatalf("promote after it confirmed: %v, want allowed", err)
	}

	f.now = f.now.Add(cluster.PendingDeleteQuarantine + time.Second)
	if _, err := f.s.Pin(f.ctx, ns, f.group); err != nil {
		t.Fatalf("pin after the confirm and the quarantine: %v, want allowed", err)
	}
}

// TestPendingDelete_DeregisteredMemberKeepsOwing: an operator's deregister
// takes the roster row away exactly as a purge does, so the member becomes
// departed and a later delete is still a row for it. Deregistering never
// removes a row it already owes; only its confirmation or a release does.
func TestPendingDelete_DeregisteredMemberKeepsOwing(t *testing.T) {
	f := newPDFixture(t)
	m2 := f.instance("m2")
	first, second := "pd-first-"+f.run, "pd-second-"+f.run
	f.rawPin(first)
	f.teardown(first)

	if removed, err := f.s.DeregisterInstance(f.ctx, m2); err != nil || !removed {
		t.Fatalf("deregister = %v, %v", removed, err)
	}

	if !f.departed(m2) {
		t.Fatal("a deregistered member must be recorded as departed")
	}

	f.rawPin(second)
	if owing := f.teardown(second); len(owing) != 1 || owing[0] != m2 {
		t.Fatalf("owing = %v, want [%s]", owing, m2)
	}

	rows := f.rows()
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want the row it owed before deregistering AND the new one", rows)
	}

	// Unknown id: nothing removed, nothing recorded.
	if removed, err := f.s.DeregisterInstance(f.ctx, f.id("nobody")); err != nil || removed || f.departed(f.id("nobody")) {
		t.Fatalf("deregister of an unknown id = %v, %v; want false and no departed record", removed, err)
	}
}

// TestPendingDelete_ReleaseRefusesALiveMember: §7. Release retires an id,
// so it is refused for a member on the roster and not DEAD (it clears its
// own rows on its next pull), and changes nothing. It applies to a DEAD
// member, a departed one (ending its departed record), and an id the
// roster never knew. A retired id is never written a new row.
func TestPendingDelete_ReleaseRefusesALiveMember(t *testing.T) {
	f := newPDFixture(t)
	live, dead, gone := f.instance("live"), f.instance("dead"), f.instance("gone")
	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	f.teardown(ns)

	_, err := f.s.ReleasePendingDeletes(f.ctx, f.group, live, "test")
	var liveErr *cluster.InstanceLiveError
	if !errors.Is(err, cluster.ErrInstanceLive) || !errors.As(err, &liveErr) || liveErr.Instance != live {
		t.Fatalf("release of a live member: %v, want InstanceLiveError", err)
	}

	if want := live + " is live; it clears its own deletes on its next pull"; err.Error() != want {
		t.Fatalf("message %q, want %q", err.Error(), want)
	}

	if len(idsOf(f.rows(), live)) != 1 || f.retired(live) {
		t.Fatal("a refused release must change nothing")
	}

	f.markDead(dead)
	if n, err := f.s.ReleasePendingDeletes(f.ctx, f.group, dead, "test"); err != nil || n != 1 || !f.retired(dead) {
		t.Fatalf("release of a DEAD member = %d, %v; want its row released and the id retired", n, err)
	}

	if removed, err := f.s.DeregisterInstance(f.ctx, gone); err != nil || !removed {
		t.Fatal(err)
	}

	if n, err := f.s.ReleasePendingDeletes(f.ctx, f.group, gone, "test"); err != nil || n != 1 || f.departed(gone) {
		t.Fatalf("release of a departed member = %d, %v departed=%v; want released and the record ended", n, err, f.departed(gone))
	}

	if _, err := f.s.ReleasePendingDeletes(f.ctx, f.group, f.id("never"), "test"); err != nil {
		t.Fatalf("release of an id the roster never knew: %v, want allowed", err)
	}

	// The retired ids (dead: still on the roster as DEAD; gone: departed
	// before release ended it) owe nothing new.
	next := "pd-next-" + f.run
	f.rawPin(next)
	if owing := f.teardown(next); len(owing) != 1 || owing[0] != live {
		t.Fatalf("owing = %v, want only [%s]: a retired id never gets a new row", owing, live)
	}
}

// TestPendingDelete_TeardownRacedAGroupChange: the store decides who owes
// the delete from its own snapshot, so it notices a group that changed
// since the fan-out read it. A member the fan-out could not reach that is
// now the live PRIMARY (promoted meanwhile) must not get a row (I-4: a
// primary with an unconfirmed delete), and a pin that moved to another
// group was never fanned out to there; both answer ErrDeleteRaced and
// change nothing.
func TestPendingDelete_TeardownRacedAGroupChange(t *testing.T) {
	f := newPDFixture(t)
	old, m3 := f.instance("old"), f.instance("m3")
	if _, err := f.s.Promote(f.ctx, f.group, old, "test: install leader"); err != nil {
		t.Fatal(err)
	}

	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	before := f.version()

	// The fan-out saw m3 DEAD and reached only the old leader; m3 then
	// returned and was promoted before the unpin transaction.
	if _, err := f.s.Promote(f.ctx, f.group, m3, "test: promoted meanwhile"); err != nil {
		t.Fatal(err)
	}

	if _, err := f.s.UnpinWithPendingDeletes(f.ctx, ns, f.group, []string{old}); !errors.Is(err, cluster.ErrDeleteRaced) {
		t.Fatalf("teardown after the unreached member became primary: %v, want ErrDeleteRaced", err)
	}

	if !f.pinned(ns) || len(f.rows()) != 0 || f.version() != before {
		t.Fatal("a raced teardown must keep the pin, write no row and bump nothing")
	}

	// Every member took it, so only the pin-moved rule can answer this.
	if _, err := f.s.UnpinWithPendingDeletes(f.ctx, ns, "pd-elsewhere-"+f.run, []string{old, m3}); !errors.Is(err, cluster.ErrDeleteRaced) {
		t.Fatalf("teardown for a group the pin is not on: %v, want ErrDeleteRaced", err)
	}

	if !f.pinned(ns) {
		t.Fatal("the pin must survive")
	}

	// The retry, whose fan-out reached the new primary, goes through.
	if owing := f.teardown(ns, old, m3); len(owing) != 0 || f.pinned(ns) {
		t.Fatalf("retry owing = %v pinned = %v; want complete", owing, f.pinned(ns))
	}
}

// TestPendingDelete_PinCannotSlipPastATeardown: I-6's check-then-act
// window, for both paths that create a pin. A teardown is mid-transaction:
// it holds the name lock, has deleted the pin and written a row, and has
// not committed. A Pin or Repin that starts now must wait for it and then
// see a deleting name. Unguarded, each one reads the state from BEFORE
// the teardown (no row yet; or "pinned, so not a new name"), its insert
// then waits on the deleted pin row, and lands a fresh pin on top of the
// row once the teardown commits.
func TestPendingDelete_PinCannotSlipPastATeardown(t *testing.T) {
	for name, create := range map[string]func(f *pdFixture, ns string) error{
		"Pin":   func(f *pdFixture, ns string) error { _, err := f.s.Pin(f.ctx, ns, f.group); return err },
		"Repin": func(f *pdFixture, ns string) error { return f.s.Repin(f.ctx, ns, f.group) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPDFixture(t)
			m2 := f.instance("m2")
			ns := "pd-ns-" + f.run
			f.rawPin(ns)

			tx, err := f.s.db.BeginTx(f.ctx, nil)
			if err != nil {
				t.Fatal(err)
			}

			defer func() { _ = tx.Rollback() }()
			if err := lockName(f.ctx, tx, ns); err != nil {
				t.Fatal(err)
			}

			if _, err := tx.ExecContext(f.ctx, `DELETE FROM statefs_cluster_namespace_pin WHERE namespace = $1`, ns); err != nil {
				t.Fatal(err)
			}

			if _, err := tx.ExecContext(f.ctx,
				`INSERT INTO statefs_pending_delete (id, node_id, instance_id, namespace) VALUES (gen_random_uuid(), $1, $2, $3)`,
				f.group, m2, ns); err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() { done <- create(f, ns) }()

			time.Sleep(300 * time.Millisecond) // let it reach the lock (or, unguarded, its insert)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			if err := <-done; !errors.Is(err, cluster.ErrNamespaceDeleting) {
				t.Fatalf("%s racing a teardown: %v, want ErrNamespaceDeleting", name, err)
			}

			if f.pinned(ns) {
				t.Fatalf("%s created a pin on a name that is being deleted", name)
			}
		})
	}
}

// TestPendingDelete_ProductionTeardownHoldsTheNameLock drives the I-6 race
// through the REAL UnpinWithPendingDeletes (the test above builds its own
// transaction, so it cannot see whether the real path takes the
// lock). A run-scoped trigger makes the teardown block on a gate AFTER it
// took the name lock, inserted the rows and deleted the pin (uncommitted).
// A Pin or Repin that starts now sees the pin row still committed, so
// unguarded it would skip refuseIfDeleting and re-create the pin once the
// teardown commits. With the lock it waits, then finds no pin and a row,
// and is refused.
func TestPendingDelete_ProductionTeardownHoldsTheNameLock(t *testing.T) {
	for name, create := range map[string]func(f *pdFixture, ns string) error{
		"Pin":   func(f *pdFixture, ns string) error { _, err := f.s.Pin(f.ctx, ns, f.group); return err },
		"Repin": func(f *pdFixture, ns string) error { return f.s.Repin(f.ctx, ns, f.group) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPDFixture(t)
			f.instance("m2")
			ns := "pd-ns-" + f.run
			f.rawPin(ns)

			// The test holds the gate; the trigger waits for it.
			gate := "pd-gate-" + name + "-" + f.run
			conn, err := f.s.db.Conn(f.ctx)
			if err != nil {
				t.Fatal(err)
			}

			defer conn.Close()
			if _, err := conn.ExecContext(f.ctx, `SELECT pg_advisory_lock(hashtext($1))`, gate); err != nil {
				t.Fatal(err)
			}

			released := false
			release := func() {
				if released {
					return
				}

				released = true
				if _, err := conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock(hashtext($1))`, gate); err != nil {
					t.Error(err)
				}
			}

			defer release()

			fn := "pd_gate_unpin_" + name + "_" + f.run
			if _, err := f.s.db.ExecContext(f.ctx, `CREATE FUNCTION `+fn+`() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN
				  IF OLD.namespace = '`+ns+`' THEN PERFORM pg_advisory_xact_lock(hashtext('`+gate+`')); END IF;
				  RETURN OLD;
				END $$`); err != nil {
				t.Fatal(err)
			}

			if _, err := f.s.db.ExecContext(f.ctx,
				`CREATE TRIGGER `+fn+` BEFORE DELETE ON statefs_cluster_namespace_pin FOR EACH ROW EXECUTE FUNCTION `+fn+`()`); err != nil {
				t.Fatal(err)
			}

			t.Cleanup(func() {
				_, _ = f.s.db.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS `+fn+` ON statefs_cluster_namespace_pin`)
				_, _ = f.s.db.ExecContext(context.Background(), `DROP FUNCTION IF EXISTS `+fn+`()`)
			})

			teardown := make(chan error, 1)
			go func() {
				_, err := f.s.UnpinWithPendingDeletes(f.ctx, ns, f.group, nil)
				teardown <- err
			}()

			// Wait until the teardown is parked on the gate: it has then
			// taken the name lock, written its rows and deleted the pin.
			deadline := time.Now().Add(10 * time.Second)
			for {
				var parked bool
				if err := f.s.db.QueryRowContext(f.ctx,
					`SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
					                  AND objsubid = 1 AND objid = (hashtext($1)::bigint & 4294967295))`, gate).Scan(&parked); err != nil {
					t.Fatal(err)
				}

				if parked {
					break
				}

				if time.Now().After(deadline) {
					t.Fatal("the teardown never reached the gate")
				}

				time.Sleep(20 * time.Millisecond)
			}

			done := make(chan error, 1)
			go func() { done <- create(f, ns) }()

			time.Sleep(300 * time.Millisecond) // let it reach the lock (or, unguarded, its insert)
			release()

			if err := <-teardown; err != nil {
				t.Fatalf("teardown: %v", err)
			}

			if err := <-done; !errors.Is(err, cluster.ErrNamespaceDeleting) {
				t.Fatalf("%s racing the real teardown: %v, want ErrNamespaceDeleting", name, err)
			}

			if f.pinned(ns) {
				t.Fatalf("%s re-created the pin of a name that is being deleted", name)
			}
		})
	}
}

// TestPendingDelete_ReleaseChecksTheGroup: the release route names a group
// and an instance, and the instance must belong to that group: its roster
// row, its departed record, or a pending row under it. Known only under
// ANOTHER group answers InstanceGroupError and changes nothing (no row
// removed, no departed record ended, the id not retired). An id known
// nowhere is still retired, and a member that re-registered under another
// group is released from the group whose rows it holds.
func TestPendingDelete_ReleaseChecksTheGroup(t *testing.T) {
	f := newPDFixture(t)
	other := "pd-other-" + f.run
	if err := f.s.Register(f.ctx, cluster.Node{ID: other, BaseURL: "http://" + other}); err != nil {
		t.Fatal(err)
	}

	refused := func(instance string) {
		t.Helper()
		n, err := f.s.ReleasePendingDeletes(f.ctx, other, instance, "test")
		var groupErr *cluster.InstanceGroupError
		if !errors.Is(err, cluster.ErrInstanceOtherGroup) || !errors.As(err, &groupErr) || groupErr.Group != f.group || groupErr.Instance != instance {
			t.Fatalf("release of %s under the wrong group = %d, %v; want InstanceGroupError naming %s", instance, n, err, f.group)
		}

		if want := instance + " belongs to group " + f.group; err.Error() != want {
			t.Fatalf("message %q, want %q", err.Error(), want)
		}

		if f.retired(instance) {
			t.Fatalf("a refused release retired %s", instance)
		}
	}

	// On the roster (DEAD) of f.group, with a row.
	onRoster := f.instance("roster")
	// Departed from f.group, with a row.
	departed := f.instance("departed")
	// Known only by its pending row.
	rowOnly := f.instance("rowonly")

	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	f.teardown(ns)
	f.markDead(onRoster)
	if removed, err := f.s.DeregisterInstance(f.ctx, departed); err != nil || !removed {
		t.Fatal(err)
	}

	if _, err := f.s.db.ExecContext(f.ctx, `DELETE FROM statefs_cluster_node_instance WHERE instance_id = $1`, rowOnly); err != nil {
		t.Fatal(err)
	}

	before := len(f.rows())
	refused(onRoster)
	refused(departed)
	refused(rowOnly)

	if after := len(f.rows()); after != before || before != 3 {
		t.Fatalf("rows %d -> %d, want 3 and unchanged: a refused release removes nothing", before, after)
	}

	if !f.departed(departed) {
		t.Fatal("a refused release ended the departed record")
	}

	// The right group releases each of them.
	for _, id := range []string{onRoster, departed, rowOnly} {
		if n, err := f.s.ReleasePendingDeletes(f.ctx, f.group, id, "test"); err != nil || n != 1 || !f.retired(id) {
			t.Fatalf("release of %s under its own group = %d, %v retired=%v", id, n, err, f.retired(id))
		}
	}

	// Re-registered under another group: it keeps its old group's rows
	// (fail-safe), and the old group's release undoes them.
	moved := f.instance("moved")
	ns2 := "pd-ns2-" + f.run
	f.rawPin(ns2)
	f.teardown(ns2)
	if err := f.s.RegisterInstance(f.ctx, cluster.Instance{ID: moved, NodeID: other, BaseURL: "http://" + moved}); err != nil {
		t.Fatal(err)
	}

	if len(idsOf(f.rows(), moved)) != 1 {
		t.Fatal("a re-registration under another group dropped the old group's row")
	}

	f.markDead(moved)
	if n, err := f.s.ReleasePendingDeletes(f.ctx, f.group, moved, "test"); err != nil || n != 1 || !f.retired(moved) {
		t.Fatalf("release of a moved member under the group holding its rows = %d, %v", n, err)
	}
}

// TestPendingDelete_RegisterCannotSlipPastARelease: §7's check-then-act
// window. A release is mid-transaction: it holds the instance lock and has
// retired the id, not yet committed. A registration that starts now must
// wait and then be refused; it must never pass the retired check from
// before the release and come back with its rows gone.
func TestPendingDelete_RegisterCannotSlipPastARelease(t *testing.T) {
	f := newPDFixture(t)
	m3 := f.id("m3")

	tx, err := f.s.db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()
	if err := lockInstance(f.ctx, tx, m3); err != nil {
		t.Fatal(err)
	}

	if _, err := tx.ExecContext(f.ctx,
		`INSERT INTO statefs_retired_instance (instance_id, node_id) VALUES ($1, $2)`, m3, f.group); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- f.s.RegisterInstance(f.ctx, cluster.Instance{ID: m3, NodeID: f.group, BaseURL: "http://" + m3})
	}()

	time.Sleep(300 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := <-done; !errors.Is(err, cluster.ErrInstanceRetired) {
		t.Fatalf("register racing a release: %v, want ErrInstanceRetired", err)
	}
}

// TestPendingDelete_ConcurrentLastClearsStillQuarantine: two clears of a
// namespace's last two rows overlap (two members confirming in the same
// instant). Each sees the other's row still present, so without a lock
// NEITHER quarantines and the name is free the moment both commit, with
// signed entries for it still valid (I-6). One clear is mid-transaction:
// its row is deleted and its quarantine decision made (no quarantine, the
// other row is still there), not committed. The other clear must wait for
// it and then see the last row gone.
func TestPendingDelete_ConcurrentLastClearsStillQuarantine(t *testing.T) {
	f := newPDFixture(t)
	m2, m3 := f.instance("m2"), f.instance("m3")
	ns := "pd-ns-" + f.run
	f.rawPin(ns)
	f.teardown(ns)

	tx, err := f.s.db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(f.ctx,
		`DELETE FROM statefs_pending_delete WHERE instance_id = $1 AND namespace = $2`, m2, ns); err != nil {
		t.Fatal(err)
	}

	if err := f.s.quarantineIfLast(f.ctx, tx, []string{ns}); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := f.s.ClearPendingDeletes(f.ctx, m3, idsOf(f.rows(), m3))
		done <- err
	}()

	time.Sleep(300 * time.Millisecond) // let it reach the lock (or, unguarded, finish)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatal(err)
	}

	if rows := f.rows(); len(rows) != 0 {
		t.Fatalf("rows = %+v, want none", rows)
	}

	if _, deleting, err := f.s.NamespaceDeleting(f.ctx, ns); err != nil || !deleting {
		t.Fatalf("deleting = %v, %v after two overlapping last-row clears; want quarantined", deleting, err)
	}
}

// TestPendingDelete_TeardownDoesNotDeadlockACordon: an operator cordons
// the name while it is being deleted. bumpGroupAndSetPin locks the GROUP
// row first and the pin second in one statement; the teardown must take
// the two in the same order, or the two wait on each other and Postgres
// aborts one. The cordon's group bump is mid-statement (committed by the
// raw transaction below, which holds the group row the way the CTE does)
// when the teardown starts; both must finish without an error.
func TestPendingDelete_TeardownDoesNotDeadlockACordon(t *testing.T) {
	f := newPDFixture(t)
	f.instance("m2")
	ns := "pd-ns-" + f.run
	f.rawPin(ns)

	tx, err := f.s.db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(f.ctx,
		`UPDATE statefs_cluster_node SET settings_version = settings_version + 1 WHERE node_id = $1`, f.group); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := f.s.UnpinWithPendingDeletes(f.ctx, ns, f.group, nil)
		done <- err
	}()

	time.Sleep(300 * time.Millisecond) // the teardown is now waiting on the group row
	if _, err := tx.ExecContext(f.ctx,
		`UPDATE statefs_cluster_namespace_pin SET cordoned = true WHERE namespace = $1`, ns); err != nil {
		t.Fatalf("cordon's pin write: %v (a deadlock means the teardown locked the pin before the group)", err)
	}

	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	if err := <-done; err != nil {
		t.Fatalf("teardown: %v", err)
	}

	if f.pinned(ns) {
		t.Fatal("the teardown did not unpin")
	}
}
