package cluster_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/cluster/clustertest"
)

// countingPlacement wraps a Placement and counts calls, so tests can assert that
// a pinned (already-known) state never invokes placement.
type countingPlacement struct {
	inner cluster.Placement
	calls int
}

func (c *countingPlacement) Place(namespace string, candidates []cluster.Node) (cluster.Node, error) {
	c.calls++
	return c.inner.Place(namespace, candidates)
}

func newRouter(t *testing.T, dir cluster.Directory, reg cluster.NodeRegistry, place cluster.Placement) *cluster.Router {
	t.Helper()
	return cluster.NewRouter(dir, reg, place, nil)
}

func TestRouter_FirstSightPlacesAndPins(t *testing.T) {
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry(
		clustertest.ActiveNode("n0", "http://n0"),
		clustertest.ActiveNode("n1", "http://n1"),
	)
	place := &countingPlacement{inner: cluster.NewConsistentHash(0)}
	r := newRouter(t, dir, reg, place)

	got, err := r.Resolve(context.Background(), "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "n0" && got.ID != "n1" {
		t.Fatalf("unexpected node %s", got.ID)
	}
	if place.calls != 1 {
		t.Fatalf("expected 1 placement call, got %d", place.calls)
	}
	// The pin must now exist and point at the chosen node.
	id, ok, _ := dir.Lookup(context.Background(), "alpha")
	if !ok || id != got.ID {
		t.Fatalf("pin not persisted correctly: ok=%v id=%s want=%s", ok, id, got.ID)
	}
}

func TestRouter_SecondSightUsesPinWithoutPlacement(t *testing.T) {
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry(
		clustertest.ActiveNode("n0", "http://n0"),
		clustertest.ActiveNode("n1", "http://n1"),
	)
	place := &countingPlacement{inner: cluster.NewConsistentHash(0)}
	r := newRouter(t, dir, reg, place)
	ctx := context.Background()

	first, err := r.Resolve(ctx, "beta")
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Resolve(ctx, "beta")
	if err != nil {
		t.Fatal(err)
	}
	if first.ID != second.ID {
		t.Fatalf("routing not sticky: %s then %s", first.ID, second.ID)
	}
	if place.calls != 1 {
		t.Fatalf("placement should run once (first sight only), ran %d times", place.calls)
	}
}

func TestRouter_StickyEvenIfPlacementWouldDiffer(t *testing.T) {
	// Pin "gamma" to n1 directly, then make placement always pick n0. Resolve must
	// still honor the pin (n1).
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry(
		clustertest.ActiveNode("n0", "http://n0"),
		clustertest.ActiveNode("n1", "http://n1"),
	)
	if _, err := dir.Pin(context.Background(), "gamma", "n1"); err != nil {
		t.Fatal(err)
	}
	r := newRouter(t, dir, reg, fixedPlacement{"n0"})

	got, err := r.Resolve(context.Background(), "gamma")
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "n1" {
		t.Fatalf("pin not honored: got %s want n1", got.ID)
	}
}

func TestRouter_PinnedNodeDownFailsClosed(t *testing.T) {
	dir := clustertest.NewDirectory()
	down := cluster.Node{ID: "n0", BaseURL: "http://n0", Status: cluster.NodeDown}
	reg := clustertest.NewRegistry(down, clustertest.ActiveNode("n1", "http://n1"))
	if _, err := dir.Pin(context.Background(), "delta", "n0"); err != nil {
		t.Fatal(err)
	}
	place := &countingPlacement{inner: cluster.NewConsistentHash(0)}
	r := newRouter(t, dir, reg, place)

	_, err := r.Resolve(context.Background(), "delta")
	if !errors.Is(err, cluster.ErrNodeUnavailable) {
		t.Fatalf("want ErrNodeUnavailable, got %v", err)
	}
	if place.calls != 0 {
		t.Fatalf("must not re-place a pinned-but-down state, placed %d times", place.calls)
	}
}

func TestRouter_PinnedNodeMissingFromRegistryFailsClosed(t *testing.T) {
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry(clustertest.ActiveNode("n1", "http://n1"))
	if _, err := dir.Pin(context.Background(), "eps", "ghost"); err != nil {
		t.Fatal(err)
	}
	r := newRouter(t, dir, reg, fixedPlacement{"n1"})

	_, err := r.Resolve(context.Background(), "eps")
	if !errors.Is(err, cluster.ErrNodeUnavailable) {
		t.Fatalf("want ErrNodeUnavailable for missing pinned node, got %v", err)
	}
}

func TestRouter_NoActiveNodes(t *testing.T) {
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry() // empty
	r := newRouter(t, dir, reg, cluster.NewConsistentHash(0))

	_, err := r.Resolve(context.Background(), "zeta")
	if !errors.Is(err, cluster.ErrNoNodes) {
		t.Fatalf("want ErrNoNodes, got %v", err)
	}
}

func TestRouter_OnlyDownNodesTreatedAsNoNodes(t *testing.T) {
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry(cluster.Node{ID: "n0", Status: cluster.NodeDown})
	r := newRouter(t, dir, reg, cluster.NewConsistentHash(0))

	_, err := r.Resolve(context.Background(), "eta")
	if !errors.Is(err, cluster.ErrNoNodes) {
		t.Fatalf("want ErrNoNodes when all nodes down, got %v", err)
	}
}

// TestRouter_ConcurrentFirstWriteConvergesOnOneNode exercises the placement race:
// many goroutines resolve the same brand-new state at once; all must agree on a
// single owning node (Directory.Pin models ON CONFLICT).
func TestRouter_ConcurrentFirstWriteConvergesOnOneNode(t *testing.T) {
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry(
		clustertest.ActiveNode("n0", "http://n0"),
		clustertest.ActiveNode("n1", "http://n1"),
		clustertest.ActiveNode("n2", "http://n2"),
	)
	r := newRouter(t, dir, reg, cluster.NewConsistentHash(0))

	const goroutines = 64
	var wg sync.WaitGroup
	results := make([]string, goroutines)
	errs := make([]error, goroutines)
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(i int) {
			defer wg.Done()
			n, err := r.Resolve(context.Background(), "hot-state")
			results[i] = n.ID
			errs[i] = err
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d errored: %v", i, err)
		}
	}
	first := results[0]
	for i, id := range results {
		if id != first {
			t.Fatalf("goroutine %d disagreed on owner: %s vs %s", i, id, first)
		}
	}
}

func TestRouter_DistinctStatesCanLandOnDistinctNodes(t *testing.T) {
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry(
		clustertest.ActiveNode("n0", "http://n0"),
		clustertest.ActiveNode("n1", "http://n1"),
		clustertest.ActiveNode("n2", "http://n2"),
	)
	r := newRouter(t, dir, reg, cluster.NewConsistentHash(0))

	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		n, err := r.Resolve(context.Background(), fmt.Sprintf("state-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		seen[n.ID] = true
	}
	if len(seen) < 2 {
		t.Fatalf("expected states to spread across multiple nodes, only used %d", len(seen))
	}
}

// fixedPlacement always returns a node with the given ID (from candidates if
// present, else a bare node). Used to force placement decisions in tests.
type fixedPlacement struct{ id string }

func (f fixedPlacement) Place(_ string, candidates []cluster.Node) (cluster.Node, error) {
	for _, n := range candidates {
		if n.ID == f.id {
			return n, nil
		}
	}
	return cluster.Node{ID: f.id, Status: cluster.NodeActive}, nil
}

type stubLeftovers struct {
	groups []string
	err    error
}

func (s stubLeftovers) Leftovers(_ context.Context, ns string) ([]cluster.Leftover, error) {
	var out []cluster.Leftover
	for _, g := range s.groups {
		out = append(out, cluster.Leftover{Namespace: ns, Group: g, Reason: cluster.LeftoverMoved})
	}

	return out, s.err
}

// RFC-0036 §4.2: a name that was moved away, deleted and created again must
// never be placed in a group that holds the old copy of that name.
func TestRouter_PlacementSkipsAGroupWithALeftover(t *testing.T) {
	nodes := func() *clustertest.Registry {
		return clustertest.NewRegistry(clustertest.ActiveNode("n0", "http://n0"), clustertest.ActiveNode("n1", "http://n1"))
	}

	// A name that the hash puts in n0 when nothing blocks it.
	var name, home, other string
	for i := 0; i < 100 && name == ""; i++ {
		cand := fmt.Sprintf("orders-%d", i)
		n, err := cluster.NewRouter(clustertest.NewDirectory(), nodes(), cluster.NewConsistentHash(0), nil).Resolve(context.Background(), cand)
		if err != nil {
			t.Fatal(err)
		}

		name, home = cand, n.ID
	}

	other = map[string]string{"n0": "n1", "n1": "n0"}[home]
	r := cluster.NewRouter(clustertest.NewDirectory(), nodes(), cluster.NewConsistentHash(0), nil).WithLeftovers(stubLeftovers{groups: []string{home}})
	got, err := r.Resolve(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}

	if got.ID != other {
		t.Fatalf("placed %s in %s, which holds an old copy; want %s", name, got.ID, other)
	}

	// Every group holds one: nothing to place on.
	all := cluster.NewRouter(clustertest.NewDirectory(), nodes(), cluster.NewConsistentHash(0), nil).WithLeftovers(stubLeftovers{groups: []string{"n0", "n1"}})
	if _, err := all.Resolve(context.Background(), name); !errors.Is(err, cluster.ErrNoNodes) {
		t.Fatalf("all groups hold a leftover: err = %v, want ErrNoNodes", err)
	}

	// A failing read fails the placement closed.
	bad := cluster.NewRouter(clustertest.NewDirectory(), nodes(), cluster.NewConsistentHash(0), nil).WithLeftovers(stubLeftovers{err: errors.New("db down")})
	if _, err := bad.Resolve(context.Background(), name); err == nil {
		t.Fatal("a failed leftover read must fail the placement")
	}
}
