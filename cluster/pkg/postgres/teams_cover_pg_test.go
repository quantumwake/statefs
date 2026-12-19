package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestGrantStoreErrorPaths covers the error returns of the grant
// functions. A cancelled context fails the call. A membership id that
// is not a uuid fails the write. A kinds value that is not a list fails
// the decode. A missing pin fails KindsFor.
func TestGrantStoreErrorPaths(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	seat := f.seat("ada", tn.ID)
	f.pin(pinSpec{namespace: "orders", tenantID: tn.ID, owner: &seat.ID, displayName: "orders"})
	f.grant(seat.ID, "orders", cluster.GrantWrite)

	dead, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.store.EffectiveGrant(dead, seat.ID, "orders"); err == nil {
		t.Fatal("EffectiveGrant: cancelled context returned no error")
	}

	if _, err := f.store.GrantFor(dead, seat.ID, "orders"); err == nil {
		t.Fatal("GrantFor: cancelled context returned no error")
	}

	if _, err := f.store.ListGrants(dead, tn.ID); err == nil {
		t.Fatal("ListGrants: cancelled context returned no error")
	}

	if _, err := f.store.TenantGrantCounts(dead, tn.ID); err == nil {
		t.Fatal("TenantGrantCounts: cancelled context returned no error")
	}

	if _, err := f.store.DeleteGrant(dead, seat.ID, "orders"); err == nil {
		t.Fatal("DeleteGrant: cancelled context returned no error")
	}

	if err := f.store.UpsertGrant(dead, seat.ID, "orders", cluster.GrantRead, nil); err == nil {
		t.Fatal("UpsertGrant: cancelled context returned no error")
	}

	if err := f.store.UpsertGrantKinds(dead, seat.ID, "orders", cluster.GrantWrite, []string{"a"}, nil); err == nil {
		t.Fatal("UpsertGrantKinds: cancelled context returned no error")
	}

	if err := f.store.UpsertGrant(f.ctx, "not-a-uuid", "orders", cluster.GrantRead, nil); err == nil {
		t.Fatal("UpsertGrant: a membership id that is not a uuid returned no error")
	}

	if err := f.store.UpsertGrantKinds(f.ctx, "not-a-uuid", "orders", cluster.GrantWrite, []string{"a"}, nil); err == nil {
		t.Fatal("UpsertGrantKinds: a membership id that is not a uuid returned no error")
	}

	if _, err := f.store.DeleteGrant(f.ctx, "not-a-uuid", "orders"); err == nil {
		t.Fatal("DeleteGrant: a membership id that is not a uuid returned no error")
	}

	if _, _, err := f.store.KindsFor(dead, seat.ID, "orders"); err == nil {
		t.Fatal("KindsFor: cancelled context returned no error")
	}

	if _, _, err := f.store.KindsFor(f.ctx, seat.ID, "missing"); !errors.Is(err, ErrNamespaceNotPinned) {
		t.Fatalf("KindsFor missing pin: %v", err)
	}

	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_grant SET kinds = '{"not":"a list"}'::jsonb WHERE membership_id = $1 AND namespace = 'orders'`,
		seat.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := f.store.ListGrants(f.ctx, tn.ID); err == nil {
		t.Fatal("ListGrants accepted kinds that are not a list")
	}

	if _, _, err := f.store.KindsFor(f.ctx, seat.ID, "orders"); err == nil {
		t.Fatal("KindsFor accepted kinds that are not a list")
	}

	if _, err := f.store.EffectiveGrant(f.ctx, seat.ID, "orders"); err == nil {
		t.Fatal("EffectiveGrant accepted kinds that are not a list")
	}

	if _, err := f.store.db.ExecContext(f.ctx,
		`UPDATE statefs_cluster_namespace_pin SET allowed_kinds = '"no"'::jsonb WHERE namespace = 'orders'`); err != nil {
		t.Fatal(err)
	}

	if _, _, err := f.store.KindsFor(f.ctx, seat.ID, "orders"); err == nil || !strings.Contains(err.Error(), "decode allowed kinds") {
		t.Fatalf("KindsFor allowed kinds: %v", err)
	}
}

// TestEffectiveGrantRejectsABrokenView covers the row checks in
// EffectiveGrant. Each view is private to this test's schema.
func TestEffectiveGrantRejectsABrokenView(t *testing.T) {
	f := newFixture(t)
	tn := f.tenant("acme", "")
	seat := f.seat("ada", tn.ID)
	id := quoteUUID(t, seat.ID)
	if _, err := f.store.db.ExecContext(f.ctx,
		`CREATE OR REPLACE FUNCTION cov_boom() RETURNS text LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'cov boom'; END $$`); err != nil {
		t.Fatal(err)
	}

	views := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "two rows",
			sql: `CREATE OR REPLACE VIEW statefs_effective_grant AS
				SELECT '` + id + `'::uuid AS membership_id, 'orders'::text AS namespace, 'read'::text AS access, '[]'::jsonb AS kinds, '["direct"]'::jsonb AS source
				UNION ALL
				SELECT '` + id + `'::uuid, 'orders', 'write', '[]'::jsonb, '["direct"]'::jsonb`,
			want: "more than one row",
		},
		{
			name: "null access",
			sql: `CREATE OR REPLACE VIEW statefs_effective_grant AS
				SELECT '` + id + `'::uuid AS membership_id, 'orders'::text AS namespace, NULL::text AS access, '[]'::jsonb AS kinds, '["direct"]'::jsonb AS source`,
			want: "effective grant",
		},
		{
			name: "source is not a list",
			sql: `CREATE OR REPLACE VIEW statefs_effective_grant AS
				SELECT '` + id + `'::uuid AS membership_id, 'orders'::text AS namespace, 'read'::text AS access, '[]'::jsonb AS kinds, '{"a":1}'::jsonb AS source`,
			want: "decode grant kinds",
		},
		{
			name: "the first row raises",
			sql: `CREATE OR REPLACE VIEW statefs_effective_grant AS
				SELECT '` + id + `'::uuid AS membership_id, 'orders'::text AS namespace, cov_boom() AS access, '[]'::jsonb AS kinds, '["direct"]'::jsonb AS source`,
			want: "cov boom",
		},
		{
			name: "the second row raises",
			sql: `CREATE OR REPLACE VIEW statefs_effective_grant AS
				SELECT '` + id + `'::uuid AS membership_id, 'orders'::text AS namespace, 'read'::text AS access, '[]'::jsonb AS kinds, '["direct"]'::jsonb AS source
				UNION ALL
				SELECT '` + id + `'::uuid, 'orders', cov_boom(), '[]'::jsonb, '["direct"]'::jsonb`,
			want: "cov boom",
		},
	}

	for _, vc := range views {
		t.Run(vc.name, func(t *testing.T) {
			if _, err := f.store.db.ExecContext(f.ctx, vc.sql); err != nil {
				t.Fatal(err)
			}

			_, err := f.store.EffectiveGrant(f.ctx, seat.ID, "orders")
			if err == nil || !strings.Contains(err.Error(), vc.want) {
				t.Fatalf("got %v, want an error containing %q", err, vc.want)
			}
		})
	}
}

func quoteUUID(t *testing.T, id string) string {
	t.Helper()
	if len(id) != 36 {
		t.Fatalf("id %q", id)
	}

	for _, c := range id {
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c == '-':
		default:
			t.Fatalf("id %q", id)
		}
	}

	return id
}
