package postgres

import (
	"context"
	"testing"
)

// BenchmarkAccessViews reads one page of each access view on the set of
// BenchmarkGrantRead: 1,000 teams of 100 seats and 10,000 namespaces.
// The seat is in every team, so it reaches all 10,000 namespaces: the
// seat view's worst case. The namespace view lists the 100 seats of
// ns-00000.
func BenchmarkAccessViews(b *testing.B) {
	s := benchPrivateStore(b)
	world := seedGrantBench(b, s)
	ctx := context.Background()
	var tenant string
	if err := s.db.QueryRowContext(ctx, `SELECT id::text FROM statefs_tenant WHERE slug = 'bench'`).Scan(&tenant); err != nil {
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

	b.Run("namespace view, 100 seats", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			page, err := s.NamespaceAccess(ctx, tenant, world.namespace, "", 100)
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
