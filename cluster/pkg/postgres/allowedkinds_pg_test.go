// allowedkinds_pg_test.go — the stored half of RFC-0035 against a REAL
// Postgres. namespacemove_pg_test.go has the harness and the docker line;
// these tests skip without TEST_DATABASE_URL in the same way.
package postgres

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

type kindsFixture struct {
	*fixture
	tenant       Tenant
	owner, other Membership
}

// newKindsFixture has one namespace, "chat", that owner owns.
func newKindsFixture(t *testing.T) *kindsFixture {
	t.Helper()
	f := newFixture(t)
	k := &kindsFixture{fixture: f, tenant: f.tenant("acme", "")}
	k.owner, k.other = f.seat("bob", k.tenant.ID), f.seat("dave", k.tenant.ID)
	f.pin(pinSpec{namespace: "chat", tenantID: k.tenant.ID, owner: &k.owner.ID, displayName: "chat", scope: map[string]any{"team": "x"}})
	return k
}

func (k *kindsFixture) setRules(rules *cluster.AllowedKinds) {
	k.t.Helper()
	if err := k.store.SetAllowedKinds(k.ctx, "chat", "", rules); err != nil {
		k.t.Fatalf("set rules: %v", err)
	}
}

func (k *kindsFixture) grantKinds(membershipID, access string, kinds ...string) {
	k.t.Helper()
	if err := k.store.UpsertGrantKinds(k.ctx, membershipID, "chat", access, kinds, nil); err != nil {
		k.t.Fatalf("grant kinds: %v", err)
	}
}

func (k *kindsFixture) wantKindsFor(what, membershipID string, rules *cluster.AllowedKinds, granted []string) {
	k.t.Helper()
	gotRules, gotKinds, err := k.store.KindsFor(k.ctx, membershipID, "chat")
	if err != nil || !reflect.DeepEqual(gotRules, rules) || !reflect.DeepEqual(gotKinds, granted) {
		k.t.Fatalf("%s: KindsFor = %+v, %#v, %v; want %+v, %#v", what, gotRules, gotKinds, err, rules, granted)
	}
}

// wantAway: the namespace is not in the tenant of this seat, so there is no
// answer that a ticket could use.
func (k *kindsFixture) wantAway(what, membershipID string) {
	k.t.Helper()
	if _, _, err := k.store.KindsFor(k.ctx, membershipID, "chat"); !errors.Is(err, ErrNamespaceNotPinned) {
		k.t.Fatalf("%s: KindsFor = %v, want ErrNamespaceNotPinned", what, err)
	}
}

// wantStaleWritesRefused: "chat" is in another tenant now. A change that the
// API permitted before the move must not land on it.
func (k *kindsFixture) wantStaleWritesRefused() {
	k.t.Helper()
	for what, err := range map[string]error{
		"rules of the old tenant":    k.store.SetAllowedKinds(k.ctx, "chat", k.tenant.ID, nil),
		"a grant to the old seat":    k.store.UpsertGrant(k.ctx, k.other.ID, "chat", "write", nil),
		"kinds for the old seat":     k.store.UpsertGrantKinds(k.ctx, k.other.ID, "chat", "write", []string{"post.decision"}, nil),
		"kinds for the former owner": k.store.UpsertGrantKinds(k.ctx, k.owner.ID, "chat", "write", []string{"post.decision"}, nil),
	} {
		if !errors.Is(err, ErrNamespaceNotPinned) {
			k.t.Errorf("%s: %v, want ErrNamespaceNotPinned", what, err)
		}
	}
}

func someRules() *cluster.AllowedKinds {
	return &cluster.AllowedKinds{Everyone: []string{"post.comment"}, ByGrant: []string{"post.decision"}}
}

// Each reader that fills a NamespaceMeta must show the same rules.
func TestPGAllowedKindsOnEveryReader(t *testing.T) {
	k := newKindsFixture(t)
	readers := map[string]func() ([]NamespaceMeta, error){
		"NamespaceMetaOf": func() ([]NamespaceMeta, error) {
			meta, _, err := k.store.NamespaceMetaOf(k.ctx, "chat")
			return []NamespaceMeta{meta}, err
		},
		"FindByScope": func() ([]NamespaceMeta, error) {
			return k.store.FindByScope(k.ctx, map[string]any{"team": "x"}, 10, "", "", k.tenant.ID)
		},
		"FindByName": func() ([]NamespaceMeta, error) {
			return k.store.FindByName(k.ctx, k.tenant.ID, "chat", "", "", 10, 0, "")
		},
		"FindTenantNamespaces": func() ([]NamespaceMeta, error) {
			return k.store.FindTenantNamespaces(k.ctx, TenantNamespaceFilter{TenantID: k.tenant.ID, Query: "chat", Limit: 10})
		},
		"FindNamespaces": func() ([]NamespaceMeta, error) {
			rows, _, err := k.store.FindNamespaces(k.ctx, NamespaceListFilter{TenantID: k.tenant.ID, Limit: 10})
			var metas []NamespaceMeta
			for _, row := range rows {
				metas = append(metas, row.NamespaceMeta)
			}

			return metas, err
		},
	}

	for _, rules := range []*cluster.AllowedKinds{nil, someRules(), {Everyone: []string{}, ByGrant: []string{}}, nil} {
		k.setRules(rules)
		for name, read := range readers {
			metas, err := read()
			if err != nil || len(metas) != 1 || !reflect.DeepEqual(metas[0].AllowedKinds, rules) {
				t.Errorf("%s: %+v, %v; want the rules %+v", name, metas, err, rules)
			}
		}
	}

	if err := k.store.SetAllowedKinds(k.ctx, "nope", "", someRules()); !errors.Is(err, ErrNamespaceNotPinned) {
		t.Errorf("rules on a name with no pin: %v", err)
	}
}

func TestPGKindsFor(t *testing.T) {
	k := newKindsFixture(t)
	k.wantKindsFor("no rules, no grant", k.owner.ID, nil, nil)
	k.setRules(someRules())
	k.wantKindsFor("an owner with no grant", k.owner.ID, someRules(), nil)

	k.grant(k.other.ID, "chat", "write")
	k.wantKindsFor("a grant with no kinds", k.other.ID, someRules(), []string{})
	k.grantKinds(k.other.ID, "write", "post.decision")
	k.wantKindsFor("a grant with a kind", k.other.ID, someRules(), []string{"post.decision"})
	k.wantKindsFor("the grant of another seat", k.owner.ID, someRules(), nil)

	// UpsertGrant is the owner's path. Write keeps the kinds. Read clears
	// them, so a later write does not bring them back.
	k.grant(k.other.ID, "chat", "write")
	k.wantKindsFor("write again", k.other.ID, someRules(), []string{"post.decision"})
	k.grant(k.other.ID, "chat", "read")
	k.wantKindsFor("a read grant", k.other.ID, someRules(), nil)
	k.grant(k.other.ID, "chat", "write")
	k.wantKindsFor("write after read", k.other.ID, someRules(), []string{})

	k.grantKinds(k.other.ID, "write", "post.decision")
	k.grantKinds(k.other.ID, "write")
	grants, err := k.store.ListGrants(k.ctx, k.tenant.ID)
	if err != nil || len(grants) != 1 || !reflect.DeepEqual(grants[0].Kinds, []string{}) {
		t.Fatalf("after the kinds were removed: %+v, %v", grants, err)
	}

	if _, _, err := k.store.KindsFor(k.ctx, k.owner.ID, "nope"); !errors.Is(err, ErrNamespaceNotPinned) {
		t.Fatalf("a name with no pin must be an error, got %v", err)
	}
}

// The rules are on the pin row: they stay through the trash and through a
// move to another group, and they go away when the pin goes away.
func TestPGAllowedKindsLiveOnThePin(t *testing.T) {
	k := newKindsFixture(t)
	k.setRules(someRules())
	if _, err := k.store.TrashNamespace(k.ctx, "chat", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := k.store.RestoreNamespace(k.ctx, "chat"); err != nil {
		t.Fatal(err)
	}

	k.wantKindsFor("after the trash", k.owner.ID, someRules(), nil)
	if err := k.store.Register(k.ctx, cluster.Node{ID: "group-b", BaseURL: "http://member-b"}); err != nil {
		t.Fatal(err)
	}

	if err := k.store.Repin(k.ctx, "chat", "group-b"); err != nil {
		t.Fatal(err)
	}

	k.wantKindsFor("in another group", k.owner.ID, someRules(), nil)
	if err := k.store.Unpin(k.ctx, "chat"); err != nil {
		t.Fatal(err)
	}

	k.pin(pinSpec{namespace: "chat", tenantID: k.tenant.ID, owner: &k.owner.ID, displayName: "chat"})

	k.wantKindsFor("a new namespace with the same name", k.owner.ID, nil, nil)
}

// A move to another tenant keeps the rules and the kinds of each grant, and
// the reversal restores the source grants with their kinds.
func TestPGKindsMoveAndReverse(t *testing.T) {
	k := newKindsFixture(t)
	k.setRules(someRules())
	k.grantKinds(k.other.ID, "write", "post.decision")
	target := k.fixture.tenant("globex", "")
	newOwner, newOther := k.seat("bob", target.ID), k.seat("dave", target.ID)

	plan, err := k.store.MoveNamespaces(k.ctx, NamespaceMoveRequest{FromTenant: "acme", ToTenant: "globex", Namespaces: []string{"chat"}, DefaultOwner: "bob"})
	if err != nil {
		t.Fatal(err)
	}

	k.wantKindsFor("the grantee after the move", newOther.ID, someRules(), []string{"post.decision"})
	k.wantKindsFor("the new owner", newOwner.ID, someRules(), nil)
	k.wantAway("the old seat", k.other.ID)
	k.wantStaleWritesRefused()

	if _, err := k.store.ReverseNamespaceMove(k.ctx, plan.BatchID, "console", ""); err != nil {
		t.Fatal(err)
	}

	k.wantKindsFor("the grantee after the reversal", k.other.ID, someRules(), []string{"post.decision"})
	k.wantAway("the target seat after the reversal", newOther.ID)
}

// The same race, with the clock stopped: the pin is locked as a move locks
// it, a change starts and must wait, and the namespace then goes to another
// tenant. The change must not land, also when it was permitted at its start.
func TestPGKindWritesWaitForATenantMove(t *testing.T) {
	for name, write := range map[string]func(k *kindsFixture) error{
		"rules": func(k *kindsFixture) error { return k.store.SetAllowedKinds(k.ctx, "chat", k.tenant.ID, nil) },
		"grant": func(k *kindsFixture) error { return k.store.UpsertGrant(k.ctx, k.other.ID, "chat", "write", nil) },
		"grant kinds": func(k *kindsFixture) error {
			return k.store.UpsertGrantKinds(k.ctx, k.other.ID, "chat", "write", []string{"post.decision"}, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			k := newKindsFixture(t)
			k.setRules(someRules())
			globex := k.fixture.tenant("globex", "")
			err := k.whileMoving(func() error { return write(k) }, `UPDATE statefs_cluster_namespace_pin
			    SET tenant_id = '`+globex.ID+`', owner_membership_id = NULL WHERE namespace = 'chat'`)
			if !errors.Is(err, ErrNamespaceNotPinned) {
				t.Fatalf("the change landed after the move: %v", err)
			}

			var kept int
			if err := k.store.db.QueryRowContext(k.ctx, `SELECT count(*) FROM statefs_cluster_namespace_pin
			    WHERE namespace = 'chat' AND allowed_kinds IS NOT NULL
			      AND NOT EXISTS (SELECT 1 FROM statefs_grant WHERE namespace = 'chat')`).Scan(&kept); err != nil || kept != 1 {
				t.Fatalf("the rules changed or a grant is there: %d, %v", kept, err)
			}
		})
	}
}

// A revoke waits for the move too, and it must not say "removed" for a
// grant that the move has already taken to the other tenant.
func TestPGRevokeWaitsForATenantMove(t *testing.T) {
	k := newKindsFixture(t)
	k.grantKinds(k.other.ID, "write", "post.decision")
	var removed bool
	err := k.whileMoving(func() (err error) {
		removed, err = k.store.DeleteGrant(k.ctx, k.other.ID, "chat")
		return err
	}, `DELETE FROM statefs_grant WHERE namespace = 'chat'`)
	if err != nil || removed {
		t.Fatalf("removed = %v, %v; want false with no error", removed, err)
	}
}

// whileMoving locks the pin as a tenant move does, starts write, checks that
// it waits, runs move and commits. It answers what write answered.
func (k *kindsFixture) whileMoving(write func() error, move string) error {
	k.t.Helper()
	tx, err := k.store.db.BeginTx(k.ctx, nil)
	if err != nil {
		k.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(k.ctx, `SELECT 1 FROM statefs_cluster_namespace_pin WHERE namespace = 'chat' FOR UPDATE`); err != nil {
		k.t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { done <- write() }()
	select {
	case err := <-done:
		k.t.Fatalf("the change did not wait for the move: %v", err)
	case <-time.After(400 * time.Millisecond):
	}

	if _, err := tx.ExecContext(k.ctx, move); err != nil {
		k.t.Fatal(err)
	}

	if err := tx.Commit(); err != nil {
		k.t.Fatal(err)
	}

	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		k.t.Fatal("the change never came back after the move")
		return nil
	}
}
