package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
)

// grantBench is one seat and one namespace on a loaded directory.
// The seat is in every team. One team grants the namespace. The seat
// has no direct grant, which is the ticket path the view adds.
type grantBench struct {
	store     *Store
	seat      string
	namespace string
}

// seedGrantBench loads 1,000 teams of 100 seats and 10,000 namespaces.
// Each team grants 10 namespaces. The measured read is one seat and
// one namespace.
func seedGrantBench(tb testing.TB, s *Store) grantBench {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_cluster_node (node_id, base_url, last_heartbeat)
		VALUES ('bench-g', 'http://member', now())
	`); err != nil {
		tb.Fatal(err)
	}

	var tenant string
	if err := s.db.QueryRowContext(ctx, `
		INSERT INTO statefs_tenant (slug, display_name) VALUES ('bench', 'bench') RETURNING id::text
	`).Scan(&tenant); err != nil {
		tb.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_identity (id, username)
		SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid,
		       'seat-' || i
		  FROM generate_series(0, 99) AS i
	`); err != nil {
		tb.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_membership (id, identity_id, tenant_id)
		SELECT ('10000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid,
		       ('00000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid,
		       $1
		  FROM generate_series(0, 99) AS i
	`, tenant); err != nil {
		tb.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_team (id, tenant_id, name)
		SELECT ('20000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid,
		       $1,
		       't' || lpad(i::text, 4, '0')
		  FROM generate_series(0, 999) AS i
	`, tenant); err != nil {
		tb.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_team_member (team_id, membership_id, tenant_id)
		SELECT ('20000000-0000-4000-8000-' || lpad(to_hex(t), 12, '0'))::uuid,
		       ('10000000-0000-4000-8000-' || lpad(to_hex(s), 12, '0'))::uuid,
		       $1
		  FROM generate_series(0, 999) AS t
		  CROSS JOIN generate_series(0, 99) AS s
	`, tenant); err != nil {
		tb.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_cluster_namespace_pin (namespace, node_id, tenant_id, incarnation)
		SELECT 'ns-' || lpad(i::text, 5, '0'),
		       'bench-g',
		       $1,
		       ('30000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid
		  FROM generate_series(0, 9999) AS i
	`, tenant); err != nil {
		tb.Fatal(err)
	}

	// Team t grants the ten namespaces that start at t*10. Namespace
	// ns-00000 is granted by team 0 only.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		SELECT ('20000000-0000-4000-8000-' || lpad(to_hex(t), 12, '0'))::uuid,
		       'ns-' || lpad(((t * 10 + g) % 10000)::text, 5, '0'),
		       'write',
		       '["post.decision"]'::jsonb,
		       ('30000000-0000-4000-8000-' || lpad(to_hex((t * 10 + g) % 10000), 12, '0'))::uuid
		  FROM generate_series(0, 999) AS t
		  CROSS JOIN generate_series(0, 9) AS g
	`); err != nil {
		tb.Fatal(err)
	}

	// Other seats hold direct grants. The measured seat does not, so the
	// view takes the team branch. The grant table is not empty.
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_grant (membership_id, namespace, access, incarnation)
		SELECT ('10000000-0000-4000-8000-' || lpad(to_hex(s), 12, '0'))::uuid,
		       'ns-' || lpad(n::text, 5, '0'),
		       'read',
		       ('30000000-0000-4000-8000-' || lpad(to_hex(n), 12, '0'))::uuid
		  FROM generate_series(1, 99) AS s
		  CROSS JOIN generate_series(0, 99) AS n
	`); err != nil {
		tb.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `
		ANALYZE statefs_team_member, statefs_team_grant, statefs_team,
		        statefs_grant, statefs_cluster_namespace_pin, statefs_membership
	`); err != nil {
		tb.Fatal(err)
	}

	return grantBench{
		store:     s,
		seat:      "10000000-0000-4000-8000-000000000000",
		namespace: "ns-00000",
	}
}

// benchPrivateStore migrates a private schema. The benchmark must not
// write the rows into the database's public schema.
func benchPrivateStore(b *testing.B) *Store {
	b.Helper()
	dsn := moveTestDSN()
	if dsn == "" {
		b.Skip("set TEST_DATABASE_URL")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root, err := New(ctx, dsn, Options{})
	if err != nil || root.Ping(ctx) != nil {
		b.Skipf("no Postgres reachable: %v", err)
	}

	schema := "bn_" + strings.ReplaceAll(mustUUID(b), "-", "")[:24]
	if _, err := root.db.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dropCancel()
		_, _ = root.db.ExecContext(dropCtx, `DROP SCHEMA `+schema+` CASCADE`)
		_ = root.Close()
	})

	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}

	s, err := New(ctx, dsn+separator+"options=-csearch_path%3D"+schema, Options{})
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() { _ = s.Close() })
	if err := s.Migrate(ctx); err != nil {
		b.Fatal(err)
	}

	return s
}

func mustUUID(tb testing.TB) string {
	tb.Helper()
	id, err := newRandomUUID()
	if err != nil {
		tb.Fatal(err)
	}

	return id
}

// directGrantRead is the query GrantFor ran before the view: one row
// in statefs_grant, or none.
func directGrantRead(ctx context.Context, s *Store, seat, namespace string) error {
	var access string
	err := s.db.QueryRowContext(ctx,
		`SELECT access FROM statefs_grant WHERE membership_id = $1 AND namespace = $2`,
		seat, namespace).Scan(&access)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	return nil
}

func BenchmarkGrantRead(b *testing.B) {
	s := benchPrivateStore(b)
	world := seedGrantBench(b, s)
	ctx := context.Background()
	if err := directGrantRead(ctx, world.store, world.seat, world.namespace); err != nil {
		b.Fatal(err)
	}

	got, err := world.store.EffectiveGrant(ctx, world.seat, world.namespace)
	if err != nil || got.Access != "write" {
		b.Fatalf("seed check: %+v %v", got, err)
	}

	b.Run("before, direct grant", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := directGrantRead(ctx, world.store, world.seat, world.namespace); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("after, effective grant", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			got, err := world.store.EffectiveGrant(ctx, world.seat, world.namespace)
			if err != nil || got.Access != "write" {
				b.Fatalf("%+v %v", got, err)
			}
		}
	})
}

// TestEffectiveGrantPlan is the plan of the ticket's grant read on the
// loaded set. A team-member index and the team-grant key must be used.
// A sequential scan of those two tables is a defect.
func TestEffectiveGrantPlan(t *testing.T) {
	f := newFixture(t)
	world := seedGrantBench(t, f.store)
	ctx := context.Background()
	rows, err := world.store.db.QueryContext(ctx, `
		EXPLAIN (ANALYZE, BUFFERS)
		SELECT access, kinds::text, source::text
		  FROM statefs_effective_grant
		 WHERE membership_id = $1 AND namespace = $2`,
		world.seat, world.namespace)
	if err != nil {
		t.Fatal(err)
	}

	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}

		plan.WriteString(line)
		plan.WriteByte('\n')
	}

	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}

	text := plan.String()
	t.Logf("\n%s", text)
	// The planner may start from the namespace, then the member primary
	// key, or from the seat index. Either is an index. A full scan of
	// either team table is not.
	memberIndex := strings.Contains(text, "statefs_team_member_seat") || strings.Contains(text, "statefs_team_member_pkey")
	grantIndex := strings.Contains(text, "statefs_team_grant_pkey") || strings.Contains(text, "statefs_team_grant_ns")
	if !memberIndex || !grantIndex {
		t.Fatal("plan does not use a team-member index and the team-grant key")
	}

	if strings.Contains(text, "Seq Scan on statefs_team_member") || strings.Contains(text, "Seq Scan on statefs_team_grant") {
		t.Fatal("plan scans a team table in full")
	}
}

// oldGrantListQuery is the namespace list from before team grants.
// It joins statefs_grant on the seat as text. The new list stays
// within twice this query.
func oldGrantListQuery() string {
	return `
		SELECT p.namespace
		  FROM statefs_cluster_namespace_pin p
		  LEFT JOIN statefs_grant g
		    ON g.membership_id::text = $1 AND g.namespace = p.namespace
		  LEFT JOIN statefs_membership owner_m ON owner_m.id = p.owner_membership_id
		 WHERE p.tenant_id = $2
		   AND p.deleted_at IS NULL
		   AND ($1 = '' OR p.owner_membership_id::text = $1
		        OR (p.owner_membership_id IS NULL AND p.created_by_membership_id IS NULL)
		        OR g.access IN ('read', 'write')
		        OR owner_m.sponsor_id::text = $1)
		 ORDER BY p.pinned_at DESC
		 LIMIT 100`
}

func newGrantListQuery(tenant, seat string) (string, []any) {
	from, where, args := tenantNamespaceBase(TenantNamespaceFilter{
		TenantID: tenant, Viewer: seat,
	})
	return `SELECT p.namespace ` + from + where + `
		 ORDER BY p.pinned_at DESC
		 LIMIT 100`, args
}

func explainOnce(tb testing.TB, db *sql.DB, query string, args ...any) (string, float64) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rows, err := db.QueryContext(ctx, "EXPLAIN (ANALYZE, BUFFERS) "+query, args...)
	if err != nil {
		tb.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			tb.Fatal(err)
		}
		plan.WriteString(line)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		tb.Fatal(err)
	}
	text := plan.String()
	const mark = "Execution Time: "
	i := strings.LastIndex(text, mark)
	if i < 0 {
		tb.Fatalf("no execution time\n%s", text)
	}
	var ms float64
	if _, err := fmt.Sscanf(text[i+len(mark):], "%f", &ms); err != nil {
		tb.Fatal(err)
	}
	return text, ms
}

// warmListTime runs the plan three times and returns the median time.
// The first run pays for cache. The plan text is the last run.
func warmListTime(tb testing.TB, db *sql.DB, query string, args ...any) (string, float64) {
	tb.Helper()
	var plan string
	times := make([]float64, 0, 3)
	for i := 0; i < 3; i++ {
		var ms float64
		plan, ms = explainOnce(tb, db, query, args...)
		times = append(times, ms)
	}
	sort.Float64s(times)
	return plan, times[1]
}

func withinTwice(t *testing.T, label string, got, old float64) {
	t.Helper()
	t.Logf("%s %.3f ms, old join %.3f ms", label, got, old)
	if got > old*2 {
		t.Fatalf("%s took %.3f ms, old join %.3f ms", label, got, old)
	}
}

// TestNamespaceListPlan is the namespace list on the loaded set from
// RFC-0039 §8 (1,000 teams of 100 seats). The list stays within twice
// the old grant join. When the pin is not operator-made, the plan reads
// the team grant by namespace and the member by key. It does not read
// either team table from the first row to the last.
func TestNamespaceListPlan(t *testing.T) {
	f := newFixture(t)
	world := seedGrantBench(t, f.store)
	ctx := context.Background()
	var tenant string
	if err := world.store.db.QueryRowContext(ctx, `SELECT id::text FROM statefs_tenant WHERE slug = 'bench'`).Scan(&tenant); err != nil {
		t.Fatal(err)
	}

	listed, err := world.store.FindByName(ctx, tenant, "", "", world.seat, 100, 0, "")
	if err != nil || len(listed) != 100 {
		t.Fatalf("operator-made list: %d rows, %v", len(listed), err)
	}

	newSQL, newArgs := newGrantListQuery(tenant, world.seat)
	_, newMS := warmListTime(t, world.store.db, newSQL, newArgs...)
	_, oldMS := warmListTime(t, world.store.db, oldGrantListQuery(), world.seat, tenant)
	withinTwice(t, "operator-made list", newMS, oldMS)

	// A creator makes the pin application-made. The seat is not the
	// owner and not a sponsor, so the list stands on the team grant.
	if _, err := world.store.db.ExecContext(ctx, `
		UPDATE statefs_cluster_namespace_pin
		   SET created_by_membership_id = '10000000-0000-4000-8000-000000000001'
	`); err != nil {
		t.Fatal(err)
	}
	if _, err := world.store.db.ExecContext(ctx, `ANALYZE statefs_cluster_namespace_pin, statefs_team_grant, statefs_team_member, statefs_grant`); err != nil {
		t.Fatal(err)
	}

	listed, err = world.store.FindByName(ctx, tenant, "", "", world.seat, 100, 0, "")
	if err != nil || len(listed) != 100 {
		t.Fatalf("team-grant list: %d rows, %v", len(listed), err)
	}

	// The old join does not read team grants, so this seat now sees no
	// pin through it. The time of that empty read is not the baseline.
	// The baseline above is the operator-made list. Here the plan must
	// use the team indexes and must not read either team table in full.
	var oldRows int
	if err := world.store.db.QueryRowContext(ctx, `SELECT count(*) FROM (`+oldGrantListQuery()+`) old_list`, world.seat, tenant).Scan(&oldRows); err != nil {
		t.Fatal(err)
	}
	if oldRows != 0 {
		t.Fatalf("old join returned %d rows after a creator was set", oldRows)
	}

	plan, grantMS := warmListTime(t, world.store.db, newSQL, newArgs...)
	t.Logf("team-grant list %.3f ms\n%s", grantMS, plan)
	if strings.Contains(plan, "Seq Scan on statefs_team_member") || strings.Contains(plan, "Seq Scan on statefs_team_grant") {
		t.Fatal("plan scans a team table in full")
	}
	grantIndex := strings.Contains(plan, "statefs_team_grant_ns") || strings.Contains(plan, "statefs_team_grant_pkey")
	memberIndex := strings.Contains(plan, "statefs_team_member_pkey") || strings.Contains(plan, "statefs_team_member_seat")
	if !grantIndex || !memberIndex {
		t.Fatal("plan does not use a team-grant index and a team-member index")
	}
}

// BenchmarkNamespaceList is the list half of the RFC-0039 §8 rig.
// "before" is the direct-grant join. "after" is the team-aware list
// on operator-made pins. "application-made" is that list once a
// creator is set, so the seat sees the pins through team grants.
func BenchmarkNamespaceList(b *testing.B) {
	s := benchPrivateStore(b)
	world := seedGrantBench(b, s)
	ctx := context.Background()
	var tenant string
	if err := world.store.db.QueryRowContext(ctx, `SELECT id::text FROM statefs_tenant WHERE slug = 'bench'`).Scan(&tenant); err != nil {
		b.Fatal(err)
	}
	oldSQL := oldGrantListQuery()
	if err := queryNamespaces(ctx, world.store.db, oldSQL, world.seat, tenant); err != nil {
		b.Fatal(err)
	}
	got, err := world.store.FindByName(ctx, tenant, "", "", world.seat, 100, 0, "")
	if err != nil || len(got) != 100 {
		b.Fatalf("seed check: %d %v", len(got), err)
	}

	b.Run("before, direct grant", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := queryNamespaces(ctx, world.store.db, oldSQL, world.seat, tenant); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("after, team grant", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rows, err := world.store.FindByName(ctx, tenant, "", "", world.seat, 100, 0, "")
			if err != nil || len(rows) != 100 {
				b.Fatalf("%d %v", len(rows), err)
			}
		}
	})
	b.Run("application-made", func(b *testing.B) {
		// Seat 1 is not the measured seat. With a creator set, the
		// operator-made short-circuit is false and the team set runs.
		if _, err := world.store.db.ExecContext(ctx, `
			UPDATE statefs_cluster_namespace_pin
			   SET created_by_membership_id = '10000000-0000-4000-8000-000000000001'
		`); err != nil {
			b.Fatal(err)
		}

		if _, err := world.store.db.ExecContext(ctx, `ANALYZE statefs_cluster_namespace_pin, statefs_team_grant, statefs_team_member, statefs_grant`); err != nil {
			b.Fatal(err)
		}

		rows, err := world.store.FindByName(ctx, tenant, "", "", world.seat, 100, 0, "")
		if err != nil || len(rows) != 100 {
			b.Fatalf("seed check: %d %v", len(rows), err)
		}

		b.ResetTimer()
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			rows, err := world.store.FindByName(ctx, tenant, "", "", world.seat, 100, 0, "")
			if err != nil || len(rows) != 100 {
				b.Fatalf("%d %v", len(rows), err)
			}
		}
	})
}

func queryNamespaces(ctx context.Context, db *sql.DB, query string, args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
	}
	return rows.Err()
}
