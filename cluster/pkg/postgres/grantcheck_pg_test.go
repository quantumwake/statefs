package postgres

// statefs_grant_access_values is added NOT VALID: a stored row with an
// unexpected access value must never stop the schema run (the directory's
// start), and a new row with such a value is still refused.

import (
	"context"
	"testing"
)

func TestGrantAccessCheckDoesNotBlockStartAndRefusesNewRows(t *testing.T) {
	s := pgOwnStore(t) // it drops a check and re-applies the schema: see pgOwnStore
	ctx := context.Background()

	// An old row with a value the check refuses, as a database from before
	// the check could hold. Drop the check, plant the row, then run the
	// schema again as a start does.
	if _, err := s.db.ExecContext(ctx, `ALTER TABLE statefs_grant DROP CONSTRAINT IF EXISTS statefs_grant_access_values`); err != nil {
		t.Fatalf("drop check: %v", err)
	}
	// A seat of its own to hang the old row on: the database is new.
	tn, err := s.CreateTenant(ctx, "grantcheck", "grantcheck", nil)
	if err != nil {
		t.Fatalf("create tenant: %v", err)
	}
	who, err := s.CreateIdentity(ctx, "grantcheck-seat", "person", nil)
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}
	m, err := s.AddMembership(ctx, who.ID, tn.ID, false, nil)
	if err != nil {
		t.Fatalf("add membership: %v", err)
	}
	mid := m.ID
	if _, err := s.db.ExecContext(ctx, `INSERT INTO statefs_grant (membership_id, namespace, access, incarnation) VALUES ($1, 'grantcheck-old-row', 'admin', gen_random_uuid()) ON CONFLICT DO NOTHING`, mid); err != nil {
		t.Fatalf("plant an old row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM statefs_grant WHERE namespace = 'grantcheck-old-row'`)
	})

	if err := s.applySchema(ctx, schemaSHA()); err != nil {
		t.Fatalf("the schema run failed on an old row: %v", err)
	}

	var valid bool
	if err := s.db.QueryRowContext(ctx, `SELECT convalidated FROM pg_constraint WHERE conname = 'statefs_grant_access_values'`).Scan(&valid); err != nil {
		t.Fatalf("read the check: %v", err)
	}
	if valid {
		t.Fatalf("the check is validated; it must be added NOT VALID")
	}

	if _, err := s.db.ExecContext(ctx, `INSERT INTO statefs_grant (membership_id, namespace, access, incarnation) VALUES ($1, 'grantcheck-new-row', 'admin', gen_random_uuid())`, mid); err == nil {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM statefs_grant WHERE namespace = 'grantcheck-new-row'`)
		t.Fatalf("a new row with access 'admin' was stored; the check must refuse it")
	}
}
