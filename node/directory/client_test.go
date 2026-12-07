package directory

import (
	"context"
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// realDirectory embeds the REAL directory — postgres store + HTTP shell over
// httptest (the library-first pattern from cluster-demo and the P5 map's
// test plan). Skips when no compose postgres is reachable.
func realDirectory(t *testing.T) *Client {
	t.Helper()

	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		dsn = "postgres://postgres:postgres@127.0.0.1:5566/statefs_cluster?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Skip("no test Postgres reachable (docker compose up postgres, or TEST_PG_DSN)")
	}

	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	// Build the directory piece by piece, then inject (style: no nesting).
	placement := cluster.NewConsistentHash(10)                  // birth placement
	router := cluster.NewRouter(store, store, placement, quiet) // ns -> group

	srv := api.New(router, store, store, "", quiet)
	srv = srv.WithInstances(store)
	srv.AllowPrivateNodes = true

	web := httptest.NewServer(srv.Handler())

	t.Cleanup(func() { web.Close(); _ = store.Close() })
	return New(web.URL, "", nil)
}

// TestClientLifecycle walks the full member conversation against the real
// directory: register group + instances, heartbeat acks tracking a
// promotion, seq rejection, the rejoin ladder's 404, the fork record, and
// the promote refusal — every typed answer the conductor switches on.
func TestClientLifecycle(t *testing.T) {
	c := realDirectory(t)
	ctx := context.Background()
	g := "cli-" + time.Now().Format("150405.000000") + "-group"

	if err := c.RegisterGroup(ctx, g, "http://10.9.9.1:9000"); err != nil {
		t.Fatalf("register group: %v", err)
	}

	for i, id := range []string{g + "-p", g + "-r1", g + "-r2"} {
		role := cluster.RoleReplica
		if i == 0 {
			role = cluster.RolePrimary
		}

		in := cluster.Instance{ID: id, NodeID: g, Role: role, BaseURL: "http://10.9.9.1:9000",
			WrittenTotal: int64(900 - 100*i),
			Marks:        map[string]cluster.Marks{"ns": {Heard: 900, Written: int64(900 - 100*i)}}}
		if err := c.RegisterInstance(ctx, in); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
	}

	// Heartbeat: the ack is the lease receipt.
	ack, err := c.Heartbeat(ctx, g+"-p", cluster.Heartbeat{WrittenTotal: 910, Seq: 3, SentAt: time.Now().UTC()})
	if err != nil || ack.Role != cluster.RolePrimary || ack.Term != 1 {
		t.Fatalf("heartbeat ack = %+v (%v), want {PRIMARY 1}", ack, err)
	}

	// A replayed seq maps to the typed stale sentinel — drop, never retry.
	if _, err := c.Heartbeat(ctx, g+"-p", cluster.Heartbeat{Seq: 3}); !errors.Is(err, cluster.ErrStaleHeartbeat) {
		t.Fatalf("stale seq: err = %v, want ErrStaleHeartbeat", err)
	}

	// An unknown instance must demand re-registration (the rejoin ladder).
	if _, err := c.Heartbeat(ctx, g+"-ghost", cluster.Heartbeat{Seq: 1}); !errors.Is(err, ErrMustReregister) {
		t.Fatalf("ghost heartbeat: err = %v, want ErrMustReregister", err)
	}

	// Group view: term + members + the Primary() helper.
	v, err := c.Group(ctx, g)
	if err != nil || v.Term != 1 || len(v.Instances) != 3 {
		t.Fatalf("group view = %+v (%v), want term 1 with 3 members", v, err)
	}

	if p, ok := v.Primary(); !ok || p.ID != g+"-p" {
		t.Fatalf("primary = %+v ok=%v, want %s-p", p, ok, g)
	}

	// Manual promotion: term advances; the deposed primary's next ack says so.
	term, err := c.Promote(ctx, g, g+"-r1", "switchover test", nil)
	if err != nil || term != 2 {
		t.Fatalf("promote = %d (%v), want term 2", term, err)
	}

	ack, err = c.Heartbeat(ctx, g+"-p", cluster.Heartbeat{Seq: 4})
	if err != nil || ack.Role != cluster.RoleReplica || ack.Term != 2 {
		t.Fatalf("post-promotion ack = %+v (%v), want {REPLICA 2}", ack, err)
	}

	// The fork record for the transition INTO term 2 (what a rejoiner
	// deposed out of term 1 reconciles against).
	rec, err := c.TermRecord(ctx, g, 2)
	if err != nil || rec.PromotedInstance != g+"-r1" {
		t.Fatalf("term record = %+v (%v), want promoted %s-r1", rec, err, g)
	}

	if rec.PromotionMarks["ns"].Written != 800 {
		t.Fatalf("fork position = %+v, want ns written 800 (r1's mark at promotion)", rec.PromotionMarks)
	}

	// No ledger row -> typed not-found.
	if _, err := c.TermRecord(ctx, g, 99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing term record: err = %v, want ErrNotFound", err)
	}

	// Promoting a non-candidate -> typed refusal ("nothing happened").
	if _, err := c.Promote(ctx, g, g+"-ghost", "bogus", nil); !errors.Is(err, ErrPromotionRefused) {
		t.Fatalf("bogus promote: err = %v, want ErrPromotionRefused", err)
	}
}
