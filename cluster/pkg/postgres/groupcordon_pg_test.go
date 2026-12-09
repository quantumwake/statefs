package postgres

import (
	"context"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// Group cordon vs. member restart. Every member of a group calls
// RegisterGroup on start (node/node.go), and the API hands the store a
// Node with Status ACTIVE (api/server.go handleRegister). The operator's
// cordon (SetStatus DRAINING) must survive that: a restart is not an
// operator decision.

// groupID builds a unique group id per test run.
func groupID(t *testing.T) string {
	t.Helper()

	return t.Name() + time.Now().Format("150405.000000")
}

// registerAsMember registers the group exactly as handleRegister does
// when a member starts.
func registerAsMember(t *testing.T, s *Store, nodeID string) {
	t.Helper()

	now := time.Now().UTC()
	n := cluster.Node{ID: nodeID, BaseURL: "http://x", Status: cluster.NodeActive, LastHeartbeat: now, RegisteredAt: now}
	if err := s.Register(context.Background(), n); err != nil {
		t.Fatalf("register group: %v", err)
	}
}

// groupStatus reads the stored status of one group.
func groupStatus(t *testing.T, s *Store, nodeID string) cluster.NodeStatus {
	t.Helper()

	n, ok, err := s.Get(context.Background(), nodeID)
	if err != nil || !ok {
		t.Fatalf("get group %s: ok=%v err=%v", nodeID, ok, err)
	}

	return n.Status
}

// TestRegister_KeepsOperatorCordon: a cordoned group stays DRAINING when a
// member restarts and re-registers it, and stays out of placement.
func TestRegister_KeepsOperatorCordon(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := groupID(t)

	registerAsMember(t, s, nodeID)
	if err := s.SetStatus(ctx, nodeID, cluster.NodeDraining); err != nil {
		t.Fatalf("cordon: %v", err)
	}

	registerAsMember(t, s, nodeID) // a member restarts

	if got := groupStatus(t, s, nodeID); got != cluster.NodeDraining {
		t.Fatalf("status after member restart = %s, want DRAINING (cordon lost)", got)
	}

	active, err := s.ListActive(ctx)
	if err != nil {
		t.Fatalf("list active: %v", err)
	}

	for _, n := range active {
		if n.ID == nodeID {
			t.Fatalf("cordoned group %s is a placement candidate after a member restart", nodeID)
		}
	}
}

// TestRegister_FirstRegistrationIsActive: a group's first registration
// creates it ACTIVE.
func TestRegister_FirstRegistrationIsActive(t *testing.T) {
	s := pgStore(t)
	nodeID := groupID(t)

	if err := s.Register(context.Background(), cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register group: %v", err)
	}

	if got := groupStatus(t, s, nodeID); got != cluster.NodeActive {
		t.Fatalf("status after first registration = %s, want ACTIVE", got)
	}
}

// TestRegister_RevivesDownGroup: DOWN is the reaper's state, not the
// operator's. A re-registration still brings a DOWN group back to ACTIVE.
func TestRegister_RevivesDownGroup(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := groupID(t)

	registerAsMember(t, s, nodeID)
	if err := s.SetStatus(ctx, nodeID, cluster.NodeDown); err != nil {
		t.Fatalf("mark down: %v", err)
	}

	registerAsMember(t, s, nodeID)

	if got := groupStatus(t, s, nodeID); got != cluster.NodeActive {
		t.Fatalf("status after re-registering a DOWN group = %s, want ACTIVE", got)
	}
}

// TestRegister_UncordonAfterRestart: the operator's uncordon still works
// after a restart kept the cordon.
func TestRegister_UncordonAfterRestart(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := groupID(t)

	registerAsMember(t, s, nodeID)
	if err := s.SetStatus(ctx, nodeID, cluster.NodeDraining); err != nil {
		t.Fatalf("cordon: %v", err)
	}

	registerAsMember(t, s, nodeID)
	if err := s.SetStatus(ctx, nodeID, cluster.NodeActive); err != nil {
		t.Fatalf("uncordon: %v", err)
	}

	if got := groupStatus(t, s, nodeID); got != cluster.NodeActive {
		t.Fatalf("status after uncordon = %s, want ACTIVE", got)
	}
}
