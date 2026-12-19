package postgres

import (
	"context"
	"strings"
	"testing"
)

// TestTenantScopedPinReadsHaveAnIndex pins PERF-8: tenant_id and
// owner_membership_id are indexed, and the tenant's namespace list can be
// served by an index scan (checked with seqscan disabled, since the
// planner rightly prefers a sequential scan on a tiny test table).
func TestTenantScopedPinReadsHaveAnIndex(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	for _, idx := range []string{"idx_pin_tenant", "idx_pin_owner"} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = 'statefs_cluster_namespace_pin' AND indexname = $1`, idx).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("index %s is missing: tenant-scoped pin reads scan the whole table", idx)
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.QueryContext(ctx, `EXPLAIN SELECT namespace FROM statefs_cluster_namespace_pin WHERE tenant_id = '00000000-0000-0000-0000-000000000001' ORDER BY pinned_at DESC LIMIT 50`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if joined := strings.Join(plan, "\n"); !strings.Contains(joined, "idx_pin_tenant") {
		t.Fatalf("the tenant list is not served by idx_pin_tenant:\n%s", joined)
	}
}
