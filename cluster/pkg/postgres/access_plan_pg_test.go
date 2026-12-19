// access_plan_pg_test.go — a guard on the cost of the two access views.
//
// The reach of a page names the seat or the namespace by parameter, so
// each subquery over statefs_grant (and the team tables) runs once a
// statement, and the facts read one pair at a time through the indexes.
// A subquery that reads a column of the outer row runs once a seat
// instead. That slipped in once (the pin's incarnation read from the
// outer pin in namespaceReach): a page took 20 s at 5,000 seats and
// 200,000 grant rows, against 29 ms.
//
// Time is a poor guard under load; the pages a query reads are not. The
// test runs each page query of SeatAccess and NamespaceAccess through
// EXPLAIN (ANALYZE, BUFFERS) and bounds the pages read: a few passes over
// the guarded tables, plus a fixed number for each row of the page. A
// subquery that scans once a seat reads hundreds of passes. A reach query
// also reads statefs_grant through an index only, never a whole scan
// (idx_grant_namespace serves the namespace view).
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// planQuerier runs each query twice: once under EXPLAIN, to count the
// pages it reads, then for real, so the page goes on as in production.
// A reach query (the one that picks the page's rows: it has the LIMIT)
// gets the strict bound; the facts and team queries look up each pair of
// the page through the indexes and get the per-row bound.
type planQuerier struct {
	t                *testing.T
	db               *sql.DB
	reach, perPage   int64
	plans, reachSeen int
}

func (q *planQuerier) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	q.t.Helper()
	var raw string
	if err := q.db.QueryRowContext(ctx, `EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) `+query, args...).Scan(&raw); err != nil {
		q.t.Fatalf("explain: %v", err)
	}
	var doc []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		q.t.Fatalf("plan json: %v", err)
	}
	for _, d := range doc {
		read := pages(d.Plan, "Shared Hit Blocks") + pages(d.Plan, "Shared Read Blocks")
		bound, kind := q.perPage, "lookup"
		if strings.Contains(query, "LIMIT $4") {
			bound, kind = q.reach, "reach"
			q.reachSeen++
		}
		q.t.Logf("%s query: %d pages (bound %d)", kind, read, bound)
		if kind == "reach" {
			if scan := seqScanOf(d.Plan, "statefs_grant"); scan != "" {
				q.t.Errorf("a reach query scans statefs_grant whole (%s): it must read it through an index (idx_grant_namespace or the primary key)\n%s", scan, query)
			}
		}
		if read > bound {
			q.t.Errorf("a %s query read %d pages, over the bound %d: a subquery may run once a row\n%s", kind, read, bound, query)
		}
	}
	q.plans++

	return q.db.QueryContext(ctx, query, args...)
}

// seqScanOf names a sequential scan of table anywhere in the plan, or "".
func seqScanOf(node map[string]any, table string) string {
	if t, _ := node["Node Type"].(string); t == "Seq Scan" {
		if rel, _ := node["Relation Name"].(string); rel == table {
			return fmt.Sprintf("Seq Scan, loops %v", node["Actual Loops"])
		}
	}
	children, _ := node["Plans"].([]any)
	for _, c := range children {
		if child, ok := c.(map[string]any); ok {
			if found := seqScanOf(child, table); found != "" {
				return found
			}
		}
	}

	return ""
}

// pages reads a buffer count of the top plan node (it includes its
// children and its subplans).
func pages(node map[string]any, key string) int64 {
	v, _ := node[key].(float64)

	return int64(v)
}

func TestAccessViewPagesReadABoundedAmount(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := f.store.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	acme := f.tenant("acme", "")
	// Enough rows that the planner chooses as it would in production:
	// 600 seats, 200 namespaces, 12,000 direct grant rows (a sixth of
	// them stale), 20 teams with grants on every namespace.
	const seats = 600
	exec(`INSERT INTO statefs_identity (id, username)
	      SELECT ('00000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid, 'seat-' || lpad(i::text, 4, '0')
	        FROM generate_series(0, $1::int - 1) i`, seats)
	exec(`INSERT INTO statefs_membership (id, identity_id, tenant_id)
	      SELECT ('10000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid, ('00000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid, $2
	        FROM generate_series(0, $1::int - 1) i`, seats, acme.ID)
	exec(`INSERT INTO statefs_cluster_namespace_pin (namespace, node_id, tenant_id, owner_membership_id)
	      SELECT 'ns-' || lpad(i::text, 3, '0'), 'group-a', $1, '10000000-0000-4000-8000-000000000000'
	        FROM generate_series(0, 199) i`, acme.ID)
	exec(`INSERT INTO statefs_grant (membership_id, namespace, access, incarnation)
	      SELECT ('10000000-0000-4000-8000-' || lpad(to_hex((n * 7 + k * 13) % $1::int), 12, '0'))::uuid, p.namespace,
	             CASE WHEN k % 3 = 0 THEN 'write' ELSE 'read' END,
	             CASE WHEN k % 6 = 5 THEN gen_random_uuid() ELSE p.incarnation END
	        FROM generate_series(0, 199) n
	        JOIN statefs_cluster_namespace_pin p ON p.namespace = 'ns-' || lpad(n::text, 3, '0')
	       CROSS JOIN generate_series(0, 59) k
	      ON CONFLICT DO NOTHING`, seats)
	for i := 0; i < 20; i++ {
		var team string
		if err := f.store.db.QueryRowContext(ctx, `INSERT INTO statefs_team (tenant_id, name) VALUES ($1, $2) RETURNING id::text`,
			acme.ID, "team-"+string(rune('a'+i))).Scan(&team); err != nil {
			t.Fatal(err)
		}
		exec(`INSERT INTO statefs_team_member (team_id, membership_id, tenant_id)
		      SELECT $1, ('10000000-0000-4000-8000-' || lpad(to_hex(s), 12, '0'))::uuid, $3
		        FROM generate_series($2::int, $2::int + 29) s ON CONFLICT DO NOTHING`, team, i*30, acme.ID)
		exec(`INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		      SELECT $1, p.namespace, 'read', '[]', p.incarnation FROM statefs_cluster_namespace_pin p WHERE p.tenant_id = $2
		      ON CONFLICT DO NOTHING`, team, acme.ID)
	}
	// Another tenant holds most of the directory's grant rows (200 seats on
	// 300 namespaces: 60,000). A healthy page never reads them; a subquery
	// that scans statefs_grant once a seat reads them once a seat.
	other := f.tenant("other", "")
	exec(`INSERT INTO statefs_identity (id, username)
	      SELECT ('20000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid, 'other-' || lpad(i::text, 4, '0')
	        FROM generate_series(0, 199) i`)
	exec(`INSERT INTO statefs_membership (id, identity_id, tenant_id)
	      SELECT ('30000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid, ('20000000-0000-4000-8000-' || lpad(to_hex(i), 12, '0'))::uuid, $1
	        FROM generate_series(0, 199) i`, other.ID)
	exec(`INSERT INTO statefs_cluster_namespace_pin (namespace, node_id, tenant_id)
	      SELECT 'other-ns-' || lpad(i::text, 3, '0'), 'group-a', $1 FROM generate_series(0, 299) i`, other.ID)
	exec(`INSERT INTO statefs_grant (membership_id, namespace, access, incarnation)
	      SELECT ('30000000-0000-4000-8000-' || lpad(to_hex(s), 12, '0'))::uuid, p.namespace, 'read', p.incarnation
	        FROM generate_series(0, 199) s CROSS JOIN statefs_cluster_namespace_pin p WHERE p.tenant_id = $1`, other.ID)
	exec(`ANALYZE`)

	// The bounds. A reach query: the pin and membership tables of the
	// tenant, and 15 index pages for each seat of the tenant (the reach
	// probes the indexes once a seat). A lookup query: 100 pages for each
	// row of a page (101 rows at most). A subquery that scans statefs_grant
	// once a seat reads the whole table once a seat: far over both.
	var guardedPages int64
	if err := f.store.db.QueryRowContext(ctx,
		`SELECT (sum(pg_relation_size(c)) / current_setting('block_size')::int)::bigint
		   FROM unnest(ARRAY['statefs_grant', 'statefs_team_grant', 'statefs_team_member', 'statefs_cluster_namespace_pin', 'statefs_membership']::regclass[]) c`).Scan(&guardedPages); err != nil {
		t.Fatal(err)
	}
	q := &planQuerier{t: t, db: f.store.db, reach: 3*guardedPages/10 + 15*seats, perPage: 100 * 101}
	t.Logf("guarded tables: %d pages; reach bound %d, lookup bound %d", guardedPages, q.reach, q.perPage)
	if _, err := seatPage(ctx, q, acme.ID, "10000000-0000-4000-8000-000000000007", "", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := namespacePage(ctx, q, acme.ID, "ns-000", "", "", 100); err != nil {
		t.Fatal(err)
	}
	if _, err := namespacePage(ctx, q, acme.ID, "ns-000", "seat-0007", "", 100); err != nil {
		t.Fatal(err)
	}
	if q.reachSeen < 3 {
		t.Fatalf("only %d reach queries were explained: the pages must go through the querier", q.reachSeen)
	}
}
