package api

import (
	"context"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// countingStore counts seat reads. Any other store call fails the test.
type countingStore struct {
	IdentityStore
	reads int
}

func (c *countingStore) MembershipByID(context.Context, string) (postgres.Membership, error) {
	c.reads++
	return postgres.Membership{}, nil
}

// TestSeatNowSkips: a directory with no identity store, and a cluster
// seat, are not read.
func TestSeatNowSkips(t *testing.T) {
	s := &Server{}
	id := auth.Identity{MembershipID: "m"}
	if d := s.seatNow(context.Background(), id); d != nil {
		t.Fatal("a directory with no identity store refuses a seat")
	}

	if s.seatClosed(context.Background(), id) {
		t.Fatal("a directory with no identity store closes a seat")
	}

	store := &countingStore{}
	s.identity = store
	cluster := auth.Identity{TenantSlug: postgres.ClusterTenantSlug, MembershipID: "app"}
	if d := s.seatNow(context.Background(), cluster); d != nil || store.reads != 0 {
		t.Fatalf("a cluster seat was read or refused: reads=%d", store.reads)
	}

	if s.seatClosed(context.Background(), cluster) || store.reads != 0 {
		t.Fatal("a cluster seat was closed")
	}
}
