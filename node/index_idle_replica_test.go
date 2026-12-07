package node

// index_idle_replica_test.go is the replica-side check RFC-0018 §12 asks
// for: an indexed namespace replicated to a follower, both members' index
// stores idle-closed, and a new append reaching the follower whose index
// still answers correctly once it reopens. The follower's own tap runs
// the replicated rows through the same appendWALLocked path a direct
// Append does (AppendAt → appendWALLocked → indexValidate/indexOnAppend,
// pkg/engine/replica_apply.go), so this is a faithful exercise of the
// mechanism, not a special case of it. Needs TEST_PG_DSN like every other
// rig test.

import (
	"context"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

func TestReplicaIndexIdleCloseAndReopen(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	// A TTL short enough to close within the test, applied to BOTH
	// members: an idle close is a per-engine decision, so a primary and a
	// follower each run their own janitor over their own store.
	shortIdle := []func(*engine.Config){func(c *engine.Config) { c.IndexIdleClose = 300 * time.Millisecond }}
	a := r.memberWithEngineConfig("a", shortIdle)
	b := r.memberWithEngineConfig("b", shortIdle)

	if _, _, err := r.store.ReapInstances(ctx, time.Minute, 2*time.Minute); err != nil {
		t.Fatalf("reap: %v", err)
	}

	var p, f *Node
	await(t, "a primary via ack", 5*time.Second, func() bool {
		switch {
		case a.Role() == RolePrimary:
			p, f = a, b
			return true
		case b.Role() == RolePrimary:
			p, f = b, a
			return true
		default:
			return false
		}
	})

	// Declared on both engines directly: in production this is what the
	// settings pull (RFC-0018 §10) converges to on the follower before
	// any row of ns arrives; the rig exercises the idle-close mechanism
	// itself here, not that convergence path.
	defs := []index.Definition{{Name: "by_name", Type: "hash", Column: "name"}}
	if err := p.eng.SetIndexes(ctx, ns, defs); err != nil {
		t.Fatalf("primary set indexes: %v", err)
	}
	if err := f.eng.SetIndexes(ctx, ns, defs); err != nil {
		t.Fatalf("follower set indexes: %v", err)
	}

	if _, err := p.Append(ctx, ns, []types.Record{{"name": "alice"}}); err != nil {
		t.Fatalf("append alice: %v", err)
	}

	await(t, "follower convergence", 5*time.Second, func() bool {
		h, _ := f.eng.Head(ctx, ns)
		return h == 1
	})

	if open := p.eng.IndexStoresOpen(); open != 1 {
		t.Fatalf("primary index_stores_open = %d before idle-close, want 1", open)
	}
	if open := f.eng.IndexStoresOpen(); open != 1 {
		t.Fatalf("follower index_stores_open = %d before idle-close, want 1", open)
	}

	// The janitor's period is a quarter of the TTL, floored at one
	// second (startIndexJanitor); two seconds of no activity on ns is
	// comfortably past its next wake on both engines.
	time.Sleep(2 * time.Second)

	if open := p.eng.IndexStoresOpen(); open != 0 {
		t.Fatalf("primary index_stores_open = %d after the janitor ran, want 0", open)
	}
	if open := f.eng.IndexStoresOpen(); open != 0 {
		t.Fatalf("follower index_stores_open = %d after the janitor ran, want 0", open)
	}

	// A new append reaches the follower over the feed exactly as before —
	// idle-closing a store never touches the namespace handle, the
	// replication floor, or the WAL retention it depends on.
	if _, err := p.Append(ctx, ns, []types.Record{{"name": "bob"}}); err != nil {
		t.Fatalf("append bob: %v", err)
	}

	await(t, "follower convergence after reopen", 5*time.Second, func() bool {
		h, _ := f.eng.Head(ctx, ns)
		return h == 2
	})

	found, release, err := f.eng.IndexOf(ctx, ns, "by_name")
	if err != nil {
		t.Fatalf("follower index of: %v", err)
	}
	defer release()

	alice, err := found.(index.PointIndex).Lookup(ctx, "alice")
	if err != nil || len(alice) != 1 || alice[0] != 0 {
		t.Fatalf("follower lookup alice = %v (%v), want [0]", alice, err)
	}

	bob, err := found.(index.PointIndex).Lookup(ctx, "bob")
	if err != nil || len(bob) != 1 || bob[0] != 1 {
		t.Fatalf("follower lookup bob = %v (%v), want [1]", bob, err)
	}

	if open := f.eng.IndexStoresOpen(); open != 1 {
		t.Fatalf("follower index_stores_open = %d after the reopening touch, want 1", open)
	}
}
