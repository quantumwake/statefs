// allowedkinds_pg_test.go — the stored half of RFC-0035 against a REAL
// Postgres. namespacemove_pg_test.go has the harness and the docker line;
// these tests skip without TEST_DATABASE_URL in the same way.
package postgres

import (
	"errors"
	"reflect"
	"testing"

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
	if err := k.store.SetAllowedKinds(k.ctx, "chat", rules); err != nil {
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

	if err := k.store.SetAllowedKinds(k.ctx, "nope", someRules()); !errors.Is(err, ErrNamespaceNotPinned) {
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

	if _, err := k.store.Pin(k.ctx, "chat", k.node); err != nil {
		t.Fatal(err)
	}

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

	plan, err := k.store.MoveNamespaces(k.ctx, NamespaceMoveRequest{FromTenant: "acme", ToTenant: "globex", Namespaces: []string{"chat"}})
	if err != nil {
		t.Fatal(err)
	}

	k.wantKindsFor("the grantee after the move", newOther.ID, someRules(), []string{"post.decision"})
	k.wantKindsFor("the new owner", newOwner.ID, someRules(), nil)
	k.wantKindsFor("the old seat", k.other.ID, someRules(), nil)

	if _, err := k.store.ReverseNamespaceMove(k.ctx, plan.BatchID, "console", ""); err != nil {
		t.Fatal(err)
	}

	k.wantKindsFor("the grantee after the reversal", k.other.ID, someRules(), []string{"post.decision"})
	k.wantKindsFor("the target seat after the reversal", newOther.ID, someRules(), nil)
}
