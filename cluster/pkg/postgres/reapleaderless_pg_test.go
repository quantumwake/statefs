package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TestPromoteIfLeaderlessKeepsAPrimaryInstalledAfterTheSnapshot pins
// DB-3: the reaper's promotion refuses when a live PRIMARY exists at
// promote time and deposes nothing; once that primary is DEAD the same
// call goes through. Compose Postgres (or TEST_PG_DSN).
func TestPromoteIfLeaderlessKeepsAPrimaryInstalledAfterTheSnapshot(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	run := fmt.Sprintf("%d", time.Now().UnixNano())
	group, a, b := "db3-"+run, "db3-a-"+run, "db3-b-"+run
	if err := s.Register(ctx, cluster.Node{ID: group, BaseURL: "http://" + group}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a, b} {
		if err := s.RegisterInstance(ctx, cluster.Instance{ID: id, NodeID: group, BaseURL: "http://" + id}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Promote(ctx, group, a, "test: install a"); err != nil { // a switchover-style promotion
		t.Fatal(err)
	}
	role := func(id string) string {
		t.Helper()
		var r string
		if err := s.db.QueryRowContext(ctx, `SELECT role FROM statefs_cluster_node_instance WHERE instance_id = $1`, id).Scan(&r); err != nil {
			t.Fatal(err)
		}
		return r
	}

	_, err := s.PromoteIfLeaderless(ctx, group, b, "reaper: primary dead")
	if !errors.Is(err, cluster.ErrGroupHasPrimary) {
		t.Fatalf("reaper promotion with a live primary: err = %v, want ErrGroupHasPrimary", err)
	}
	if role(a) != string(cluster.RolePrimary) || role(b) == string(cluster.RolePrimary) {
		t.Fatalf("after the refused promotion: a=%s b=%s; want a still PRIMARY, b not", role(a), role(b))
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE statefs_cluster_node_instance SET status = 'DEAD' WHERE instance_id = $1`, a); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PromoteIfLeaderless(ctx, group, b, "reaper: primary dead"); err != nil {
		t.Fatalf("reaper promotion once the primary is dead: %v", err)
	}
	if role(b) != string(cluster.RolePrimary) {
		t.Fatalf("b = %s after the primary died, want PRIMARY", role(b))
	}
}
