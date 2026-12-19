// migrate_concurrent_test.go — the regression test for the intermittent
// `pq: deadlock detected` that used to come out of a plain
// `go test ./cluster/... ./node/...`: parallel test packages migrate the
// same database on setup while other packages' tests hold multi-table
// transactions, and DDL that is individually idempotent still takes
// ACCESS EXCLUSIVE on every table it names. See Store.Migrate.
package postgres

import (
	"context"
	"sync"
	"testing"
	"time"
)

// TestMigrateTakesNoLocksWhenTheSchemaIsCurrent is the property that
// removes the deadlock at its source: against a database already
// carrying this exact schema, Migrate must do NOTHING — not "the same
// DDL again, harmlessly", which is what used to queue behind (and
// deadlock with) live traffic. Proven by holding ROW EXCLUSIVE on a
// table schema.sql ALTERs and showing Migrate still returns at once; a
// Migrate that ran its DDL would block on that lock until the
// transaction below ended, and fail on the deadline.
func TestMigrateTakesNoLocksWhenTheSchemaIsCurrent(t *testing.T) {
	s := pgStore(t) // migrates once, so the schema is current afterwards
	ctx := context.Background()

	blocker, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin blocking transaction: %v", err)
	}

	defer func() { _ = blocker.Rollback() }()

	// ROW EXCLUSIVE is what an ordinary INSERT/UPDATE holds, and it
	// conflicts with the ACCESS EXCLUSIVE every ALTER TABLE takes.
	if _, err := blocker.ExecContext(ctx,
		`LOCK TABLE statefs_cluster_namespace_pin IN ROW EXCLUSIVE MODE`); err != nil {
		t.Fatalf("lock table: %v", err)
	}

	quick, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.Migrate(quick); err != nil {
		t.Fatalf("migrate against a current schema, with live traffic holding a table: %v "+
			"(it must skip the DDL entirely, not queue behind ordinary DML)", err)
	}
}

// TestMigrateIsSafeAgainstAConcurrentMigrator: several migrators racing
// the same database all succeed. schema.sql's own advisory lock is what
// makes this true when the schema really does change; the SHA fast path
// is what makes it cheap when it does not.
func TestMigrateIsSafeAgainstAConcurrentMigrator(t *testing.T) {
	// An empty database of its own: every migrator then races to apply the
	// whole script, which is the case under test, and no other package's
	// tests share its tables (see pgOwnStore).
	dsn := pgOwnDSN(t)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const migrators = 8
	stores := make([]*Store, 0, migrators)
	for range migrators {
		s, err := New(ctx, dsn, Options{})
		if err != nil || s.Ping(ctx) != nil {
			t.Skip("no test Postgres reachable (docker compose up postgres, or TEST_PG_DSN)")
		}

		t.Cleanup(func() { _ = s.Close() })
		stores = append(stores, s)
	}

	start := make(chan struct{})
	errs := make(chan error, migrators)
	var wg sync.WaitGroup
	for _, s := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs <- s.Migrate(ctx)
		}()
	}

	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent migrate: %v", err)
		}
	}
}
