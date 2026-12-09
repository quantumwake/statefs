package cluster_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/cluster/clustertest"
)

// instances is a scripted InstanceDirectory: one primary per group (or
// none), one term per group, and optional errors.
type instances struct {
	primaries  map[string]cluster.Instance
	terms      map[string]int64
	primaryErr error
	termErr    error
	fullCalls  int
}

func (s *instances) PrimaryOf(ctx context.Context, nodeID string) (cluster.Instance, bool, error) {
	s.fullCalls++
	return s.PrimaryOfLite(ctx, nodeID)
}

func (s *instances) PrimaryOfLite(_ context.Context, nodeID string) (cluster.Instance, bool, error) {
	if s.primaryErr != nil {
		return cluster.Instance{}, false, s.primaryErr
	}

	p, ok := s.primaries[nodeID]
	return p, ok, nil
}

func (s *instances) CurrentTerm(_ context.Context, nodeID string) (int64, error) {
	if s.termErr != nil {
		return 0, s.termErr
	}

	return s.terms[nodeID], nil
}

// TestResolveRoute_GroupPrimaryAndTerm: the routing answer a client caches
// is the namespace's group, that group's primary and its term. It reads the
// primary through the lite port only (PERF-1: never the per-namespace
// overlay).
func TestResolveRoute_GroupPrimaryAndTerm(t *testing.T) {
	ctx := context.Background()
	dir := clustertest.NewDirectory()
	reg := clustertest.NewRegistry(clustertest.ActiveNode("g1", "http://g1"))
	r := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), nil)
	inst := &instances{
		primaries: map[string]cluster.Instance{"g1": {ID: "g1-0", Role: cluster.RolePrimary}},
		terms:     map[string]int64{"g1": 7},
	}

	route, err := r.ResolveRoute(ctx, inst, "orders")
	if err != nil {
		t.Fatal(err)
	}

	if route.Group.ID != "g1" || route.Primary.ID != "g1-0" || route.Term != 7 {
		t.Fatalf("route = %+v; want group g1, primary g1-0, term 7", route)
	}

	if inst.fullCalls != 0 {
		t.Fatalf("ResolveRoute paid for the full PrimaryOf %d times", inst.fullCalls)
	}

	// Routing placed and pinned the namespace on first sight.
	if id, ok, _ := dir.Lookup(ctx, "orders"); !ok || id != "g1" {
		t.Fatalf("namespace pinned to %q (%v), want g1", id, ok)
	}
}

// TestResolveRoute_FailsClosed: with no live primary (promotion pending)
// the answer is ErrNodeUnavailable, which a client retries; it never names
// another group's member. Store errors surface wrapped with the group.
func TestResolveRoute_FailsClosed(t *testing.T) {
	ctx := context.Background()
	newRouter := func() *cluster.Router {
		reg := clustertest.NewRegistry(clustertest.ActiveNode("g1", "http://g1"))
		return cluster.NewRouter(clustertest.NewDirectory(), reg, cluster.NewConsistentHash(0), nil)
	}

	_, err := newRouter().ResolveRoute(ctx, &instances{}, "orders")
	if !errors.Is(err, cluster.ErrNodeUnavailable) || !strings.Contains(err.Error(), "promotion pending") {
		t.Fatalf("no primary: %v, want ErrNodeUnavailable (promotion pending)", err)
	}

	_, err = newRouter().ResolveRoute(ctx, &instances{primaryErr: errors.New("db down")}, "orders")
	if err == nil || !strings.Contains(err.Error(), `primary of "g1"`) {
		t.Fatalf("primary lookup error: %v", err)
	}

	inst := &instances{primaries: map[string]cluster.Instance{"g1": {ID: "g1-0"}}, termErr: errors.New("db down")}
	_, err = newRouter().ResolveRoute(ctx, inst, "orders")
	if err == nil || !strings.Contains(err.Error(), `term of "g1"`) {
		t.Fatalf("term lookup error: %v", err)
	}

	// No group at all: the group step's refusal is the route's refusal.
	empty := cluster.NewRouter(clustertest.NewDirectory(), clustertest.NewRegistry(), cluster.NewConsistentHash(0), nil)
	if _, err := empty.ResolveRoute(ctx, inst, "orders"); !errors.Is(err, cluster.ErrNoNodes) {
		t.Fatalf("no groups: %v, want ErrNoNodes", err)
	}
}

// failingDirectory wraps the in-memory directory with scripted errors and a
// scripted race winner.
type failingDirectory struct {
	*clustertest.Directory
	lookupErr error
	pinErr    error
	winner    string // non-empty: Pin answers this node (another writer won)
}

func (f *failingDirectory) Lookup(ctx context.Context, ns string) (string, bool, error) {
	if f.lookupErr != nil {
		return "", false, f.lookupErr
	}

	return f.Directory.Lookup(ctx, ns)
}

func (f *failingDirectory) Pin(ctx context.Context, ns, nodeID string) (string, error) {
	if f.pinErr != nil {
		return "", f.pinErr
	}

	if f.winner != "" {
		return f.winner, nil
	}

	return f.Directory.Pin(ctx, ns, nodeID)
}

type failingRegistry struct {
	*clustertest.Registry
	listErr, getErr error
}

func (f *failingRegistry) ListActive(ctx context.Context) ([]cluster.Node, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}

	return f.Registry.ListActive(ctx)
}

func (f *failingRegistry) Get(ctx context.Context, id string) (cluster.Node, bool, error) {
	if f.getErr != nil {
		return cluster.Node{}, false, f.getErr
	}

	return f.Registry.Get(ctx, id)
}

type refusingPlacement struct{}

func (refusingPlacement) Place(string, []cluster.Node) (cluster.Node, error) {
	return cluster.Node{}, cluster.ErrNoCandidates
}

// TestRouter_StoreErrorsAndRefusals: every port failure answers an error
// that says which step failed, and no node. A pin refused because the
// name is still being deleted reaches the caller as the typed error,
// unwrapped (RFC-0029 I-6).
func TestRouter_StoreErrorsAndRefusals(t *testing.T) {
	ctx := context.Background()
	nodes := []cluster.Node{clustertest.ActiveNode("n0", "http://n0")}
	deleting := &cluster.NamespaceDeletingError{Namespace: "orders", Instances: []string{"g1-1"}}

	cases := []struct {
		name  string
		dir   *failingDirectory
		reg   *failingRegistry
		place cluster.Placement
		check func(error) bool
	}{
		{"lookup", &failingDirectory{lookupErr: errors.New("db down")}, nil, nil,
			func(err error) bool { return strings.HasPrefix(err.Error(), "lookup pin:") }},
		{"list active", nil, &failingRegistry{listErr: errors.New("db down")}, nil,
			func(err error) bool { return strings.HasPrefix(err.Error(), "list active nodes:") }},
		{"placement", nil, nil, refusingPlacement{},
			func(err error) bool { return errors.Is(err, cluster.ErrNoCandidates) }},
		{"pin", &failingDirectory{pinErr: errors.New("db down")}, nil, nil,
			func(err error) bool { return strings.HasPrefix(err.Error(), "pin:") }},
		{"pin of a deleting name", &failingDirectory{pinErr: deleting}, nil, nil,
			func(err error) bool { return err == error(deleting) && errors.Is(err, cluster.ErrNamespaceDeleting) }},
		{"race lost to a node that is gone", &failingDirectory{winner: "n9"}, nil, nil,
			func(err error) bool { return errors.Is(err, cluster.ErrNodeUnavailable) }},
		{"registry get after a lost race", &failingDirectory{winner: "n9"}, &failingRegistry{getErr: errors.New("db down")}, nil,
			func(err error) bool { return strings.Contains(err.Error(), `get node "n9"`) }},
	}
	for _, c := range cases {
		if c.dir == nil {
			c.dir = &failingDirectory{}
		}

		if c.reg == nil {
			c.reg = &failingRegistry{}
		}

		c.dir.Directory = clustertest.NewDirectory()
		c.reg.Registry = clustertest.NewRegistry(nodes...)
		if c.place == nil {
			c.place = cluster.NewConsistentHash(0)
		}

		n, err := cluster.NewRouter(c.dir, c.reg, c.place, nil).Resolve(ctx, "orders")
		if err == nil || n.ID != "" {
			t.Fatalf("%s: answered node %q, err %v", c.name, n.ID, err)
		}

		if !c.check(err) {
			t.Fatalf("%s: unexpected error %v", c.name, err)
		}
	}
}

// TestTypedErrors_MatchTheirSentinels: callers branch with errors.Is on the
// sentinel, and the typed form names what an operator needs.
func TestTypedErrors_MatchTheirSentinels(t *testing.T) {
	cases := []struct {
		err      error
		sentinel error
		says     string
	}{
		{&cluster.UnappliedDeletesError{Instance: "g1-1", Namespaces: []string{"a"}}, cluster.ErrUnappliedDeletes, "g1-1 has 1 unapplied delete (a)"},
		{&cluster.UnappliedDeletesError{Instance: "g1-1", Namespaces: []string{"a", "b"}}, cluster.ErrUnappliedDeletes, "2 unapplied deletes (a, b)"},
		{&cluster.NamespaceDeletingError{Namespace: "a", Instances: []string{"g1-0", "g1-1"}}, cluster.ErrNamespaceDeleting, "on g1-0, g1-1"},
		{&cluster.NamespaceDeletingError{Namespace: "a"}, cluster.ErrNamespaceDeleting, "quarantined"},
		{&cluster.InstanceLiveError{Instance: "g1-2"}, cluster.ErrInstanceLive, "g1-2 is live"},
		{&cluster.InstanceGroupError{Instance: "g1-2", Group: "g2"}, cluster.ErrInstanceOtherGroup, "belongs to group g2"},
	}
	for _, c := range cases {
		if !errors.Is(c.err, c.sentinel) {
			t.Fatalf("%T does not match %v", c.err, c.sentinel)
		}

		if !strings.Contains(c.err.Error(), c.says) {
			t.Fatalf("%q does not say %q", c.err.Error(), c.says)
		}

		// Wrapped, it still matches; and it matches no other sentinel.
		wrapped := errors.Join(errors.New("promote"), c.err)
		if !errors.Is(wrapped, c.sentinel) {
			t.Fatalf("wrapped %T lost its sentinel", c.err)
		}

		if c.sentinel != cluster.ErrNamespaceDeleting && errors.Is(c.err, cluster.ErrNamespaceDeleting) {
			t.Fatalf("%T matches ErrNamespaceDeleting", c.err)
		}
	}
}

// TestInstance_AliveAndPositionUnconfirmed: a DEAD row is not alive; a row
// whose position was kept across re-registration is unconfirmed until its
// next heartbeat clears the kept role.
func TestInstance_AliveAndPositionUnconfirmed(t *testing.T) {
	if (cluster.Instance{Status: cluster.InstanceDead}).Alive() {
		t.Fatal("a DEAD instance is alive")
	}

	if !(cluster.Instance{}).Alive() {
		t.Fatal("a fresh instance is not alive")
	}

	if (cluster.Instance{}).PositionUnconfirmed() {
		t.Fatal("a steady-state row is unconfirmed")
	}

	if !(cluster.Instance{PositionKeptRole: cluster.RolePrimary}).PositionUnconfirmed() {
		t.Fatal("a kept position is confirmed")
	}
}
