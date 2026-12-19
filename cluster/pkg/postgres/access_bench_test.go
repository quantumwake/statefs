package postgres

import (
	"context"
	"testing"
)

// BenchmarkAccessViews reads one page of each access view on the set of
// BenchmarkGrantRead (1,000 teams of 100 seats, 10,000 namespaces), with
// every pin owned and another tenant of 300,000 pins. The seat in every
// team reaches all 10,000 namespaces through its teams: the seat view's
// worst case. The namespace view lists the 100 seats of ns-00000.
func BenchmarkAccessViews(b *testing.B) {
	s := benchPrivateStore(b)
	world := seedGrantBench(b, s)
	ctx := context.Background()
	var tenant string
	if err := s.db.QueryRowContext(ctx, `SELECT id::text FROM statefs_tenant WHERE slug = 'bench'`).Scan(&tenant); err != nil {
		b.Fatal(err)
	}

	// A directory as it is: each pin has an owner (not open to all, so the
	// grant and team clauses decide), and another tenant holds 300,000 pins
	// that a page of this tenant must not walk.
	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_cluster_namespace_pin SET owner_membership_id = '10000000-0000-4000-8000-000000000063' WHERE tenant_id = $1`, tenant); err != nil {
		b.Fatal(err)
	}

	var other string
	if err := s.db.QueryRowContext(ctx, `INSERT INTO statefs_tenant (slug, display_name) VALUES ('bench-other', 'other') RETURNING id::text`).Scan(&other); err != nil {
		b.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO statefs_cluster_namespace_pin (namespace, node_id, tenant_id)
		SELECT 'a-' || lpad(i::text, 6, '0'), 'bench-g', $1 FROM generate_series(0, 299999) AS i`, other); err != nil {
		b.Fatal(err)
	}

	// A seat with one direct grant and no team: the common case.
	one := "10000000-0000-4000-8000-000000000062"
	if _, err := s.db.ExecContext(ctx, `DELETE FROM statefs_team_member WHERE membership_id = $1`, one); err != nil {
		b.Fatal(err)
	}

	if _, err := s.db.ExecContext(ctx, `ANALYZE statefs_cluster_namespace_pin, statefs_team_member`); err != nil {
		b.Fatal(err)
	}

	for _, size := range []int{100, 500} {
		b.Run("seat view, page "+itoa(size), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				page, err := s.SeatAccess(ctx, tenant, world.seat, "", size)
				if err != nil || len(page.Facts) != size || page.Next == "" {
					b.Fatalf("%d facts, next %q, %v", len(page.Facts), page.Next, err)
				}
			}
		})
	}

	b.Run("seat view, last page", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			page, err := s.SeatAccess(ctx, tenant, world.seat, "ns-09899", 100)
			if err != nil || len(page.Facts) != 100 || page.Next != "" {
				b.Fatalf("%d facts, next %q, %v", len(page.Facts), page.Next, err)
			}
		}
	})

	b.Run("seat view, one direct grant", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			page, err := s.SeatAccess(ctx, tenant, one, "", 100)
			if err != nil || len(page.Facts) != 100 {
				b.Fatalf("%d facts, %v", len(page.Facts), err)
			}
		}
	})

	b.Run("namespace view, 100 seats", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			page, err := s.NamespaceAccess(ctx, tenant, world.namespace, "", "", 100)
			if err != nil || len(page.Facts) != 100 {
				b.Fatalf("%d facts, %v", len(page.Facts), err)
			}
		}
	})
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}

	var out []byte
	for ; n > 0; n /= 10 {
		out = append([]byte{byte('0' + n%10)}, out...)
	}

	return string(out)
}
