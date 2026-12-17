package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
)

// Router resolves a namespace to the node that owns it, placing and pinning the
// namespace on first sight. It depends only on the ports (Directory, NodeRegistry,
// Placement) — never on concrete infrastructure — so it is fully unit-testable.
type Router struct {
	dir   Directory
	reg   NodeRegistry
	place Placement
	log   *slog.Logger

	// left, when set, lists the groups that hold an old copy of a name
	// (RFC-0036 §4.2). Placement never picks one of them.
	left LeftoverSource
}

// LeftoverSource answers where the old copies of a namespace name are.
type LeftoverSource interface {
	Leftovers(ctx context.Context, namespace string) ([]Leftover, error)
}

// WithLeftovers makes placement skip every group that holds a leftover of the
// name being placed. Why: a name that was moved away and deleted, then created
// again, must not land in the group that still holds the old frozen copy:
// that group would serve the old rows as the new namespace (§4.2).
func (r *Router) WithLeftovers(src LeftoverSource) *Router {
	r.left = src
	return r
}

// NewRouter wires a Router from its ports.
//
//	dir    the namespace -> node pin store: where existing pins are looked
//	       up and first-sight pins are written (idempotent, race-safe).
//	reg    node membership + liveness — only ACTIVE nodes are candidates
//	       for placement, and a pinned-but-down node fails closed.
//	place  the placement strategy for BRAND-NEW namespaces (pure function;
//	       e.g. NewConsistentHash). Runs once per namespace, at birth.
//	logger may be nil (falls back to slog.Default).
func NewRouter(
	dir Directory,
	reg NodeRegistry,
	place Placement,
	// --
	logger *slog.Logger) *Router {
	if logger == nil {
		logger = slog.Default()
	}
	return &Router{dir: dir, reg: reg, place: place, log: logger}
}

// Resolve returns the node that owns namespace.
//
//   - If the namespace is already pinned, it returns the pinned node — but only
//     if that node is currently ACTIVE; otherwise it returns ErrNodeUnavailable
//     (fail-closed: we never re-route a node-bound namespace to a node lacking
//     its manifest).
//   - If the namespace is unpinned, it places the namespace on an active node
//     via the Placement policy, pins it, and returns the (race-safe) winning node.
func (r *Router) Resolve(ctx context.Context, namespace string) (Node, error) {
	nodeID, pinned, err := r.dir.Lookup(ctx, namespace)
	if err != nil {
		return Node{}, fmt.Errorf("lookup pin: %w", err)
	}
	if pinned {
		return r.activeNode(ctx, nodeID, namespace)
	}
	return r.placeAndPin(ctx, namespace)
}

// activeNode returns the node iff it exists and is ACTIVE, else ErrNodeUnavailable.
func (r *Router) activeNode(ctx context.Context, nodeID, namespace string) (Node, error) {
	n, ok, err := r.reg.Get(ctx, nodeID)
	if err != nil {
		return Node{}, fmt.Errorf("get node %q: %w", nodeID, err)
	}
	// A pinned namespace is served by its owner while ACTIVE or DRAINING; only a
	// DOWN/missing owner fails closed.
	if !ok || !n.CanServe() {
		return Node{}, fmt.Errorf("%w: namespace %q pinned to node %q", ErrNodeUnavailable, namespace, nodeID)
	}
	return n, nil
}

// placeAndPin selects an active node for a new namespace, pins it, and returns
// the winner (which may differ from the chosen node if a concurrent writer won).
func (r *Router) placeAndPin(ctx context.Context, namespace string) (Node, error) {
	candidates, err := r.reg.ListActive(ctx)
	if err != nil {
		return Node{}, fmt.Errorf("list active nodes: %w", err)
	}
	candidates, err = r.withoutLeftovers(ctx, namespace, candidates)
	if err != nil {
		return Node{}, err
	}

	if len(candidates) == 0 {
		return Node{}, ErrNoNodes
	}

	chosen, err := r.place.Place(namespace, candidates)
	if err != nil {
		return Node{}, fmt.Errorf("place: %w", err)
	}

	winner, err := r.dir.Pin(ctx, namespace, chosen.ID)
	if errors.Is(err, ErrNamespaceDeleting) {
		return Node{}, err // RFC-0029 I-6: the typed refusal reaches the caller unwrapped
	}

	if err != nil {
		return Node{}, fmt.Errorf("pin: %w", err)
	}
	if winner == chosen.ID {
		r.log.Debug("placed namespace", "namespace", namespace, "node_id", chosen.ID)
		return chosen, nil
	}

	// Lost the placement race; honor the pin that won.
	r.log.Debug("placement race lost, honoring existing pin",
		"namespace", namespace, "chosen", chosen.ID, "winner", winner)
	return r.activeNode(ctx, winner, namespace)
}

// withoutLeftovers drops the candidates that hold an old copy of the name.
func (r *Router) withoutLeftovers(ctx context.Context, namespace string, candidates []Node) ([]Node, error) {
	if r.left == nil {
		return candidates, nil
	}

	old, err := r.left.Leftovers(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("leftovers: %w", err)
	}

	if len(old) == 0 {
		return candidates, nil
	}

	held := make(map[string]bool, len(old))
	for _, l := range old {
		held[l.Group] = true
	}

	kept := make([]Node, 0, len(candidates))
	for _, n := range candidates {
		if !held[n.ID] {
			kept = append(kept, n)
		}
	}

	return kept, nil
}

// InstanceDirectory is the instance-level port ResolveRoute needs on top of
// the group-level ports — the P4 replication-group view.
type InstanceDirectory interface {
	// PrimaryOf returns the group's current PRIMARY role-holder. Roles change
	// only via Promote (D4-10 corollary): a SUSPECT primary is still the
	// primary — liveness belief never re-routes; ok=false only when the
	// group has no live role-holder (dead, promotion pending).
	PrimaryOf(ctx context.Context, nodeID string) (Instance, bool, error)

	// PrimaryOfLite is PrimaryOf without the per-namespace overlay —
	// the primary's row only, Marks/Sizes/Indexes nil. ResolveRoute keeps
	// five scalar fields of the primary, so it must never pay for the
	// O(namespaces) merge (PERF-1).
	PrimaryOfLite(ctx context.Context, nodeID string) (Instance, bool, error)

	// CurrentTerm returns the group's leadership term.
	CurrentTerm(ctx context.Context, nodeID string) (int64, error)
}

// ResolveRoute answers at INSTANCE level: group + primary direct path + term.
// Group resolution (pin lookup / placement-at-birth) is exactly Resolve;
// the instance layer rides on top.
func (r *Router) ResolveRoute(ctx context.Context, inst InstanceDirectory, namespace string) (Route, error) {
	group, err := r.Resolve(ctx, namespace)
	if err != nil {
		return Route{}, err
	}

	primary, ok, err := inst.PrimaryOfLite(ctx, group.ID)
	if err != nil {
		return Route{}, fmt.Errorf("primary of %q: %w", group.ID, err)
	}

	// No live role-holder: fail closed and retryable — the reaper's
	// promotion (or a manual one) installs the next primary.
	if !ok {
		return Route{}, fmt.Errorf("%w: group %q has no primary (promotion pending)", ErrNodeUnavailable, group.ID)
	}

	term, err := inst.CurrentTerm(ctx, group.ID)
	if err != nil {
		return Route{}, fmt.Errorf("term of %q: %w", group.ID, err)
	}

	return Route{Group: group, Primary: primary, Term: term}, nil
}
