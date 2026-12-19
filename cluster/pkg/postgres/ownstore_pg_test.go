package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// pgOwnStore gives a test a database of its own on the test server, with
// the schema applied, and drops it when the test ends.
//
// A test that runs the whole schema script again (applySchema), or that
// changes the schema itself (drops a check, plants an old row), must not
// share a database with tests of other packages. The script's ALTER TABLE
// statements take ACCESS EXCLUSIVE locks one table after another, while
// the other packages' tests hold row locks on those tables in their own
// order. The script's advisory lock only orders migrators, not those
// transactions, so the two can wait on each other: Postgres then answers
// "deadlock detected" (seen with `go test -race ./...` in cluster, every
// package on one database: TestSchemaReapplyKeepsANarrowKeyNarrow). In
// production the script runs only when its hash changes, at a start, with
// a lock timeout; the tests run it on purpose while others work.
func pgOwnStore(t *testing.T) *Store {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	s, err := New(ctx, pgOwnDSN(t), Options{})
	if err != nil {
		t.Fatalf("connect to an own database: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate an own database: %v", err)
	}

	return s
}

// pgOwnDSN makes an empty database of the test's own (no schema yet) and
// returns its DSN. The database is dropped when the test ends, after the
// test's own cleanups have closed their connections (FORCE ends any left).
func pgOwnDSN(t *testing.T) string {
	t.Helper()

	base := os.Getenv("TEST_PG_DSN")
	if base == "" {
		base = "postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable"
	}

	u, err := url.Parse(base)
	if err != nil {
		t.Fatalf("parse TEST_PG_DSN: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	admin, err := sql.Open("postgres", withDatabase(u, "postgres"))
	if err != nil || admin.PingContext(ctx) != nil {
		noTestPostgres(t)
	}

	name := "statefs_t_" + randomHex(t, 8)
	// The name is made here from hex digits only, so it needs no quoting.
	if _, err := admin.ExecContext(ctx, `CREATE DATABASE `+name); err != nil {
		_ = admin.Close()
		t.Fatalf("create database %s: %v", name, err)
	}

	// Registered first, so it runs last (cleanups run in reverse order).
	t.Cleanup(func() {
		drop, cancelDrop := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelDrop()
		_, _ = admin.ExecContext(drop, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`)
		_ = admin.Close()
	})

	return withDatabase(u, name)
}

// noTestPostgres answers a test that cannot reach the test database. With
// TEST_PG_DSN unset (no database asked for) the test skips. With it set,
// the database was asked for, so not reaching it is a failure: a skip
// there let the package pass with its Postgres tests not run (303 of them
// skipped against a wrong port, and the package still "ok"). A connect
// slower than the timeout on a busy machine can do the same, so the
// timeout is 30 s.
func noTestPostgres(t *testing.T) {
	t.Helper()
	if os.Getenv("TEST_PG_DSN") == "" {
		t.Skip("no test Postgres reachable (docker compose up postgres, or TEST_PG_DSN)")
	}
	t.Fatal("TEST_PG_DSN is set, but the database does not answer")
}

// withDatabase is the DSN u with its database replaced by name.
func withDatabase(u *url.URL, name string) string {
	c := *u
	c.Path = "/" + name
	return c.String()
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}

	return strings.ToLower(hex.EncodeToString(b))
}
