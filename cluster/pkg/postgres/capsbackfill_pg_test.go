package postgres

// The own backfill of 2026-09-07 (schema.sql) must run for old rows only.
// schema.sql runs again on each schema change. Before the date bound, each
// run gave `own` to every enrolled key that did not have it, so a key
// enrolled with caps ["read"] gained lifecycle and sharing rights on the
// next release.

import (
	"context"
	"strings"
	"testing"
	"time"
)

func capsOf(t *testing.T, s *Store, id string) string {
	t.Helper()
	var caps string
	if err := s.db.QueryRowContext(context.Background(), `SELECT caps FROM statefs_authenticator WHERE id = $1`, id).Scan(&caps); err != nil {
		t.Fatalf("read caps: %v", err)
	}
	return caps
}

func TestSchemaReapplyKeepsANarrowKeyNarrow(t *testing.T) {
	s := pgOwnStore(t) // it re-applies the schema: see pgOwnStore
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	who, err := s.CreateIdentity(ctx, "caps-narrow-"+run, "agent", nil)
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}
	key, err := s.AddAuthenticator(ctx, who.ID, "public_key", "ed25519", "caps-narrow-key-"+run, "", "k", []string{"read"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("add key: %v", err)
	}
	pw, err := s.AddAuthenticator(ctx, who.ID, "password", "", "caps-narrow-pw-"+run, "", "p", []string{"read", "write"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("add password: %v", err)
	}

	for i := 0; i < 2; i++ {
		if err := s.applySchema(ctx, schemaSHA()); err != nil {
			t.Fatalf("re-apply the schema (%d): %v", i, err)
		}
	}

	if got := capsOf(t, s, key.ID); got != "read" {
		t.Fatalf("a read key after two schema runs has caps %q, want %q", got, "read")
	}
	if got := capsOf(t, s, pw.ID); strings.Contains(got, "own") {
		t.Fatalf("a credential made after the backfill gained own: %q", got)
	}
}

func TestOwnBackfillStillReachesOldRows(t *testing.T) {
	s := pgOwnStore(t) // it re-applies the schema: see pgOwnStore
	ctx := context.Background()
	run := time.Now().Format("150405.000000")

	who, err := s.CreateIdentity(ctx, "caps-old-"+run, "person", nil)
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}
	old, err := s.AddAuthenticator(ctx, who.ID, "public_key", "ed25519", "caps-old-key-"+run, "", "k", []string{"read", "write"}, nil, nil, nil)
	if err != nil {
		t.Fatalf("add key: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_authenticator SET created_at = TIMESTAMPTZ '2026-09-01 00:00:00+00' WHERE id = $1`, old.ID); err != nil {
		t.Fatalf("age the key: %v", err)
	}

	if err := s.applySchema(ctx, schemaSHA()); err != nil {
		t.Fatalf("re-apply the schema: %v", err)
	}

	if got := capsOf(t, s, old.ID); got != "read,write,own" {
		t.Fatalf("a key from before 2026-09-08 has caps %q, want read,write,own", got)
	}
}
