package postgres

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestMigrateFailsFastWhenATableIsLocked pins DB-5: with another
// transaction holding a lock on a table the script alters, the migration
// errors within the lock timeout instead of stalling the directory's
// start for as long as that transaction lives. Runs against the compose
// Postgres (or TEST_PG_DSN).
func TestMigrateFailsFastWhenATableIsLocked(t *testing.T) {
	s := pgOwnStore(t) // it re-applies the schema: see pgOwnStore
	ctx := context.Background()

	saved := migrateLockTimeout
	migrateLockTimeout = time.Second
	defer func() { migrateLockTimeout = saved }()

	holder, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	// ACCESS SHARE from a read in an open transaction is enough: it
	// conflicts with the ACCESS EXCLUSIVE every ALTER TABLE in the script needs.
	if _, err := holder.ExecContext(ctx, `SELECT 1 FROM statefs_enrollment_token LIMIT 1`); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	err = s.applySchema(ctx, schemaSHA())
	took := time.Since(start)
	if err == nil {
		t.Fatal("the migration succeeded through a held table lock")
	}
	if !strings.Contains(err.Error(), "lock timeout") {
		t.Fatalf("migration error = %v, want a lock timeout", err)
	}
	if took > 5*time.Second {
		t.Fatalf("the migration took %v to fail with a 1 s lock timeout", took)
	}

	// Once the holder is gone the same migration goes through.
	_ = holder.Rollback()
	if err := s.applySchema(ctx, schemaSHA()); err != nil {
		t.Fatalf("migration after the lock was released: %v", err)
	}
}

// TestWithLockTimeoutSitsAfterTheAdvisoryLock: the timeout must not bound
// the migrator queue itself, only the table locks that follow.
func TestWithLockTimeoutSitsAfterTheAdvisoryLock(t *testing.T) {
	out := withLockTimeout(schemaSQL)
	lock := strings.Index(out, "pg_advisory_xact_lock")
	timeout := strings.Index(out, "SET LOCAL lock_timeout")
	if lock < 0 || timeout < 0 || timeout < lock {
		t.Fatalf("lock at %d, timeout at %d: the timeout must follow the advisory lock", lock, timeout)
	}
	if strings.Count(out, "SET LOCAL lock_timeout") != 1 {
		t.Fatal("the timeout must be set exactly once")
	}
}
