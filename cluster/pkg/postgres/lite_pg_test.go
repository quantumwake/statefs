package postgres

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// seedPrimaryWithNamespaces registers a PRIMARY (and one replica) on the
// fixture's group and gives the primary n pinned namespaces with a
// member-state row each — the O(namespaces) work the full readers pay for.
func seedPrimaryWithNamespaces(tb testing.TB, f *memberStateFixture, primaryID string, n int) {
	tb.Helper()
	if err := f.store.RegisterInstance(f.ctx, cluster.Instance{
		ID: primaryID, NodeID: f.nodeID, Role: cluster.RolePrimary, Status: cluster.InstanceActive,
		BaseURL: "http://p", ControlURL: "http://p.internal", GRPCAddr: "p:7000", WrittenTotal: 12345,
	}); err != nil {
		tb.Fatalf("register primary: %v", err)
	}
	f.registerInstance(primaryID + "-r")

	const batch = 500
	for start := 0; start < n; start += batch {
		var updates []cluster.NamespaceUpdate
		for i := start; i < n && i < start+batch; i++ {
			ns := fmt.Sprintf("ns-%05d", i)
			f.pin(ns)
			updates = append(updates, cluster.NamespaceUpdate{Namespace: ns, Head: int64(i + 1), HasSizes: true, Sizes: cluster.NamespaceSize{Rows: int64(i + 1), TotalBytes: 100}})
		}
		f.upsert(primaryID, updates...)
	}
}

// TestPrimaryOfLiteIsThePrimaryRowWithoutTheOverlay pins PERF-1/2's
// contract: the lite readers answer exactly the full readers' rows — same
// scalars, same members, same order — with the per-namespace maps nil,
// never a stale or partial picture of them.
func TestPrimaryOfLiteIsThePrimaryRowWithoutTheOverlay(t *testing.T) {
	f := newMemberStateFixture(t)
	seedPrimaryWithNamespaces(t, f, "lite-p", 3)
	ctx := context.Background()

	full, ok, err := f.store.PrimaryOf(ctx, f.nodeID)
	if err != nil || !ok {
		t.Fatalf("PrimaryOf: ok=%v err=%v", ok, err)
	}
	lite, ok, err := f.store.PrimaryOfLite(ctx, f.nodeID)
	if err != nil || !ok {
		t.Fatalf("PrimaryOfLite: ok=%v err=%v", ok, err)
	}

	if len(full.Marks) != 3 || len(full.Sizes) != 3 {
		t.Fatalf("the full read carries the overlay: marks=%d sizes=%d, want 3 each", len(full.Marks), len(full.Sizes))
	}
	if lite.Marks != nil || lite.Sizes != nil || lite.Indexes != nil {
		t.Fatalf("the lite read must carry NO per-namespace detail: marks=%v sizes=%v indexes=%v", lite.Marks, lite.Sizes, lite.Indexes)
	}

	full.Marks, full.Sizes, full.Indexes = nil, nil, nil
	if fmt.Sprintf("%+v", full) != fmt.Sprintf("%+v", lite) {
		t.Fatalf("lite differs from full on a scalar:\n full=%+v\n lite=%+v", full, lite)
	}

	// The group listings agree the same way.
	fullAll, err := f.store.InstancesByGroup(ctx, f.nodeID)
	if err != nil {
		t.Fatal(err)
	}
	liteAll, err := f.store.InstancesByGroupLite(ctx, f.nodeID)
	if err != nil {
		t.Fatal(err)
	}
	if len(fullAll) != 2 || len(liteAll) != 2 {
		t.Fatalf("listings: full=%d lite=%d members, want 2", len(fullAll), len(liteAll))
	}
	for i := range fullAll {
		if liteAll[i].Marks != nil || liteAll[i].Sizes != nil || liteAll[i].Indexes != nil {
			t.Fatalf("lite listing member %s carries per-namespace detail", liteAll[i].ID)
		}
		fullAll[i].Marks, fullAll[i].Sizes, fullAll[i].Indexes = nil, nil, nil
		if fmt.Sprintf("%+v", fullAll[i]) != fmt.Sprintf("%+v", liteAll[i]) {
			t.Fatalf("lite listing differs from full at %d:\n full=%+v\n lite=%+v", i, fullAll[i], liteAll[i])
		}
	}
}

// benchStore opens the test Postgres for a benchmark (the *testing.T
// fixtures cannot), skipping when none is reachable.
func benchStore(b *testing.B) *Store {
	b.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := New(ctx, dsn, Options{})
	if err != nil || s.Ping(ctx) != nil {
		b.Skip("no test Postgres reachable (TEST_PG_DSN)")
	}
	if err := s.Migrate(ctx); err != nil {
		b.Fatalf("migrate: %v", err)
	}
	b.Cleanup(func() { _ = s.Close() })
	return s
}

// benchPrimary runs read b.N times against a primary holding n pinned
// namespaces with a member-state row each. Ids are unique per run.
func benchPrimary(b *testing.B, n int, read func(ctx context.Context, s *Store, nodeID string) error) {
	s := benchStore(b)
	ctx := context.Background()
	run := fmt.Sprintf("bench-%d", time.Now().UnixNano())
	nodeID := run + "-group"
	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		b.Fatal(err)
	}
	if err := s.RegisterInstance(ctx, cluster.Instance{ID: run + "-p", NodeID: nodeID, Role: cluster.RolePrimary, Status: cluster.InstanceActive, BaseURL: "http://p"}); err != nil {
		b.Fatal(err)
	}
	if err := s.RegisterInstance(ctx, cluster.Instance{ID: run + "-r", NodeID: nodeID, Role: cluster.RoleReplica, Status: cluster.InstanceActive, BaseURL: "http://r"}); err != nil {
		b.Fatal(err)
	}
	const batch = 500
	for start := 0; start < n; start += batch {
		var updates []cluster.NamespaceUpdate
		for i := start; i < n && i < start+batch; i++ {
			ns := fmt.Sprintf("%s-ns-%05d", run, i)
			if _, err := s.Pin(ctx, ns, nodeID); err != nil {
				b.Fatal(err)
			}
			updates = append(updates, cluster.NamespaceUpdate{Namespace: ns, Head: int64(i + 1), HasSizes: true, Sizes: cluster.NamespaceSize{Rows: int64(i + 1), TotalBytes: 100}})
		}
		if err := s.UpsertNamespaceMemberState(ctx, run+"-p", updates, time.Now().UTC()); err != nil {
			b.Fatal(err)
		}
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := read(ctx, s, nodeID); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
}

func BenchmarkPrimaryOf_5kNamespaces(b *testing.B) {
	benchPrimary(b, 5000, func(ctx context.Context, s *Store, nodeID string) error {
		_, _, err := s.PrimaryOf(ctx, nodeID)
		return err
	})
}

func BenchmarkPrimaryOfLite_5kNamespaces(b *testing.B) {
	benchPrimary(b, 5000, func(ctx context.Context, s *Store, nodeID string) error {
		_, _, err := s.PrimaryOfLite(ctx, nodeID)
		return err
	})
}
