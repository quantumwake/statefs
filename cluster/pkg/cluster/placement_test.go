package cluster_test

import (
	"fmt"
	"math"
	"math/rand"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

func nodes(ids ...string) []cluster.Node {
	out := make([]cluster.Node, len(ids))
	for i, id := range ids {
		out[i] = cluster.Node{ID: id, Status: cluster.NodeActive}
	}
	return out
}

func TestConsistentHash_NoCandidates(t *testing.T) {
	ch := cluster.NewConsistentHash(0)
	if _, err := ch.Place("s1", nil); err != cluster.ErrNoCandidates {
		t.Fatalf("want ErrNoCandidates, got %v", err)
	}
}

func TestConsistentHash_SingleCandidateAlwaysChosen(t *testing.T) {
	ch := cluster.NewConsistentHash(0)
	only := nodes("only")
	for i := 0; i < 1000; i++ {
		got, err := ch.Place(fmt.Sprintf("state-%d", i), only)
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != "only" {
			t.Fatalf("want only, got %s", got.ID)
		}
	}
}

func TestConsistentHash_Deterministic(t *testing.T) {
	a := cluster.NewConsistentHash(0)
	b := cluster.NewConsistentHash(0)
	ns := nodes("n1", "n2", "n3", "n4")
	for i := 0; i < 500; i++ {
		key := fmt.Sprintf("state-%d", i)
		ra, _ := a.Place(key, ns)
		rb, _ := b.Place(key, ns)
		if ra.ID != rb.ID {
			t.Fatalf("nondeterministic for %s: %s vs %s", key, ra.ID, rb.ID)
		}
	}
}

func TestConsistentHash_OrderIndependent(t *testing.T) {
	ch := cluster.NewConsistentHash(0)
	ns := nodes("alpha", "bravo", "charlie", "delta", "echo")
	shuffled := make([]cluster.Node, len(ns))
	copy(shuffled, ns)
	rng := rand.New(rand.NewSource(42))
	rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })

	for i := 0; i < 1000; i++ {
		key := fmt.Sprintf("k-%d", i)
		got1, _ := ch.Place(key, ns)
		got2, _ := ch.Place(key, shuffled)
		if got1.ID != got2.ID {
			t.Fatalf("order-dependent for %s: %s vs %s", key, got1.ID, got2.ID)
		}
	}
}

func TestConsistentHash_DistributionRoughlyEven(t *testing.T) {
	ch := cluster.NewConsistentHash(0)
	ns := nodes("n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7")
	const keys = 20000
	counts := map[string]int{}
	for i := 0; i < keys; i++ {
		got, _ := ch.Place(fmt.Sprintf("state-%d", i), ns)
		counts[got.ID]++
	}
	if len(counts) != len(ns) {
		t.Fatalf("expected all %d nodes to receive keys, got %d", len(ns), len(counts))
	}
	avg := float64(keys) / float64(len(ns))
	for id, c := range counts {
		ratio := float64(c) / avg
		if ratio < 0.5 || ratio > 1.5 {
			t.Errorf("node %s skewed: %d keys (ratio %.2f, want 0.5..1.5)", id, c, ratio)
		}
	}
}

// TestConsistentHash_MinimalMovementOnAdd is the property that justifies keeping
// consistent hashing for placement: adding a node reassigns only ~1/(N+1) of
// keys, not (naive mod-N) almost all of them.
func TestConsistentHash_MinimalMovementOnAdd(t *testing.T) {
	ch := cluster.NewConsistentHash(0)
	before := nodes("n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7", "n8") // N=9
	after := append(nodes("n0", "n1", "n2", "n3", "n4", "n5", "n6", "n7", "n8"), cluster.Node{ID: "n9", Status: cluster.NodeActive})

	const keys = 20000
	moved := 0
	for i := 0; i < keys; i++ {
		key := fmt.Sprintf("state-%d", i)
		b, _ := ch.Place(key, before)
		a, _ := ch.Place(key, after)
		if b.ID != a.ID {
			moved++
			// When a key moves on add, it must move TO the new node, never between
			// two pre-existing nodes.
			if a.ID != "n9" {
				t.Fatalf("key %s moved between existing nodes %s -> %s (should only move to n9)", key, b.ID, a.ID)
			}
		}
	}

	expected := float64(keys) / 10.0 // 1/(N+1)
	ratio := float64(moved) / expected
	if ratio < 0.4 || ratio > 2.2 {
		t.Errorf("moved %d keys (%.1f%%), expected ~%.0f (1/(N+1)); ratio %.2f out of [0.4,2.2]",
			moved, 100*float64(moved)/keys, expected, ratio)
	}
	// Sanity: naive mod-N would move ~90%; we must be far below that.
	if float64(moved)/keys > 0.5 {
		t.Errorf("moved fraction %.2f too high; consistent hashing not minimizing movement", float64(moved)/keys)
	}
}

func TestConsistentHash_RemoveOnlyRemapsThatNodesKeys(t *testing.T) {
	ch := cluster.NewConsistentHash(0)
	full := nodes("n0", "n1", "n2", "n3", "n4")
	reduced := nodes("n0", "n1", "n2", "n3") // n4 removed

	const keys = 12000
	for i := 0; i < keys; i++ {
		key := fmt.Sprintf("k-%d", i)
		b, _ := ch.Place(key, full)
		a, _ := ch.Place(key, reduced)
		if b.ID != a.ID && b.ID != "n4" {
			t.Fatalf("key %s remapped %s -> %s but its owner (%s) was not the removed node", key, b.ID, a.ID, b.ID)
		}
	}
}

// Guards against accidental change to defaultReplicas making distribution worse.
func TestConsistentHash_HigherReplicasSmootherOrEqual(t *testing.T) {
	measureSkew := func(replicas int) float64 {
		ch := cluster.NewConsistentHash(replicas)
		ns := nodes("a", "b", "c", "d")
		const keys = 12000
		counts := map[string]int{}
		for i := 0; i < keys; i++ {
			got, _ := ch.Place(fmt.Sprintf("s-%d", i), ns)
			counts[got.ID]++
		}
		avg := float64(keys) / float64(len(ns))
		var maxDev float64
		for _, c := range counts {
			maxDev = math.Max(maxDev, math.Abs(float64(c)-avg)/avg)
		}
		return maxDev
	}
	low := measureSkew(5)
	high := measureSkew(200)
	if high > low+0.15 {
		t.Errorf("more replicas should not be much worse: skew(5)=%.3f skew(200)=%.3f", low, high)
	}
}
