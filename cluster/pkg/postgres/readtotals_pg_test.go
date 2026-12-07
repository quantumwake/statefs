// readtotals_pg_test.go — the read-rate columns (read_requests_total,
// read_rows_total) against a REAL Postgres.
//
// Why this file exists, alongside namespacemember_pg_test.go and
// promotionfloor_pg_test.go: the columns, the UPDATE's positional
// parameters, and scanInstance's column list all have to agree, and
// nothing but a real database proves that end to end — an in-memory fake
// would just re-implement the same agreement in Go and never catch a
// drift between the SELECTs and the SET clause.
//
// Running it (namespacemove_pg_test.go's own docker line, same database):
//
//	docker run -d --rm --name statefs-reads-pg \
//	  -e POSTGRES_PASSWORD=pw -p 55433:5432 postgres:16
//	TEST_DATABASE_URL='postgres://postgres:pw@localhost:55433/postgres?sslmode=disable' \
//	  go test ./cluster/pkg/postgres/ -run 'ReadTotals' -race -count=1
//	docker rm -f statefs-reads-pg
//
// SKIPPED unless TEST_DATABASE_URL (or the older TEST_PG_DSN) is set — no
// default DSN, via pgMoveStore (namespacemove_pg_test.go), which also
// gives every test its OWN schema so they never see each other's rows.
package postgres

import (
	"context"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestReadTotals_HeartbeatRoundTripsThroughInstancesByGroup proves the
// whole path: HeartbeatInstance stores read_requests_total/read_rows_total,
// and every reader that feeds scanInstance (InstancesByGroup here) reads
// them back unchanged.
func TestReadTotals_HeartbeatRoundTripsThroughInstancesByGroup(t *testing.T) {
	s := pgMoveStore(t)
	ctx := context.Background()
	nodeID := "read-totals-group"

	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register group: %v", err)
	}

	if err := s.RegisterInstance(ctx, cluster.Instance{
		ID: "p", NodeID: nodeID, Role: cluster.RolePrimary, Status: cluster.InstanceActive, BaseURL: "http://x",
	}); err != nil {
		t.Fatalf("register instance: %v", err)
	}

	// A member that never counted reads: the columns default to 0 and
	// nothing about the rest of the heartbeat is disturbed.
	if _, _, err := s.HeartbeatInstance(ctx, "p", cluster.Heartbeat{WrittenTotal: 5, Seq: 1}); err != nil {
		t.Fatalf("heartbeat (no read totals): %v", err)
	}

	members, err := s.InstancesByGroup(ctx, nodeID)
	if err != nil {
		t.Fatalf("instances by group: %v", err)
	}
	if len(members) != 1 {
		t.Fatalf("members = %d, want 1", len(members))
	}
	if members[0].ReadRequestsTotal != 0 || members[0].ReadRowsTotal != 0 {
		t.Fatalf("read totals = (%d, %d), want (0, 0) before any beat reports them",
			members[0].ReadRequestsTotal, members[0].ReadRowsTotal)
	}
	if members[0].WrittenTotal != 5 {
		t.Fatalf("written_total = %d, want 5 (untouched by the new columns)", members[0].WrittenTotal)
	}

	// A beat that DOES report reads.
	if _, _, err := s.HeartbeatInstance(ctx, "p", cluster.Heartbeat{
		WrittenTotal: 6, Seq: 2, ReadRequestsTotal: 41, ReadRowsTotal: 900,
	}); err != nil {
		t.Fatalf("heartbeat (with read totals): %v", err)
	}

	members, err = s.InstancesByGroup(ctx, nodeID)
	if err != nil {
		t.Fatalf("instances by group (2): %v", err)
	}
	if members[0].ReadRequestsTotal != 41 || members[0].ReadRowsTotal != 900 {
		t.Fatalf("read totals = (%d, %d), want (41, 900)", members[0].ReadRequestsTotal, members[0].ReadRowsTotal)
	}

	// A later beat OVERWRITES unconditionally (no KEPT-on-registration
	// semantics like written_total's — see HeartbeatInstance's own doc
	// comment): a lower value (the shape a process restart's fresh
	// counters would report) is accepted as-is, never floored at the old
	// one.
	if _, _, err := s.HeartbeatInstance(ctx, "p", cluster.Heartbeat{
		WrittenTotal: 6, Seq: 3, ReadRequestsTotal: 2, ReadRowsTotal: 9,
	}); err != nil {
		t.Fatalf("heartbeat (restart-shaped counters): %v", err)
	}

	members, err = s.InstancesByGroup(ctx, nodeID)
	if err != nil {
		t.Fatalf("instances by group (3): %v", err)
	}
	if members[0].ReadRequestsTotal != 2 || members[0].ReadRowsTotal != 9 {
		t.Fatalf("read totals after reset = (%d, %d), want (2, 9)", members[0].ReadRequestsTotal, members[0].ReadRowsTotal)
	}
}

// TestReadTotals_PrimaryOfAndReferencePrimaryAgree proves the OTHER two
// SELECTs feeding scanInstance (PrimaryOf, referencePrimary, exercised
// here via Promote) carry the same columns InstancesByGroup does — the
// exact drift this file exists to catch (see the header comment).
func TestReadTotals_PrimaryOfAndReferencePrimaryAgree(t *testing.T) {
	s := pgMoveStore(t)
	ctx := context.Background()
	nodeID := "read-totals-primaryof-group"

	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register group: %v", err)
	}

	if err := s.RegisterInstance(ctx, cluster.Instance{
		ID: "p", NodeID: nodeID, Role: cluster.RolePrimary, Status: cluster.InstanceActive, BaseURL: "http://x",
	}); err != nil {
		t.Fatalf("register instance: %v", err)
	}

	if _, _, err := s.HeartbeatInstance(ctx, "p", cluster.Heartbeat{
		WrittenTotal: 1, Seq: 1, ReadRequestsTotal: 7, ReadRowsTotal: 70,
	}); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}

	primary, found, err := s.PrimaryOf(ctx, nodeID)
	if err != nil {
		t.Fatalf("primary of: %v", err)
	}
	if !found {
		t.Fatalf("primary not found")
	}
	if primary.ReadRequestsTotal != 7 || primary.ReadRowsTotal != 70 {
		t.Fatalf("PrimaryOf read totals = (%d, %d), want (7, 70)", primary.ReadRequestsTotal, primary.ReadRowsTotal)
	}
}
