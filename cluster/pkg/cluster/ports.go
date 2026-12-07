package cluster

import (
	"context"
	"time"
)

// Directory is the authoritative namespace -> node mapping. It tracks ONLY
// pinnings, never blocks. Backed by Postgres (see pkg/postgres),
// faked in memory for tests (see clustertest).
type Directory interface {
	// Lookup returns the node a namespace is pinned to, and whether a pin exists.
	Lookup(ctx context.Context, namespace string) (nodeID string, ok bool, err error)

	// Pin records namespace -> node and returns the winning node id. It MUST be
	// idempotent and race-safe: if a pin already exists it returns the existing
	// node unchanged (INSERT ... ON CONFLICT DO NOTHING, then re-read), so
	// concurrent first-writers to the same new namespace converge on a single node.
	Pin(ctx context.Context, namespace, nodeID string) (winner string, err error)

	// Unpin removes a namespace's pin (e.g. after the namespace is deleted). It is
	// a no-op if no pin exists.
	Unpin(ctx context.Context, namespace string) error

	// Repin moves a namespace to a different node (operator recovery / migration).
	// This is the only sanctioned way a pin changes after first placement.
	Repin(ctx context.Context, namespace, nodeID string) error

	// NamespacesByNode lists the namespaces pinned to a node. Used to find the
	// namespaces affected when a node goes down (for future migration/failover).
	// NOTE: a node may own a very large number of namespaces — this is an
	// ops/migration path, not a UI path.
	NamespacesByNode(ctx context.Context, nodeID string) ([]string, error)

	// CountPins returns the total number of pinned namespaces. Namespaces are
	// never enumerated for the UI (there can be millions); only counts are
	// surfaced.
	CountPins(ctx context.Context) (int64, error)

	// CountPinsByNode returns the number of namespaces pinned to each node.
	CountPinsByNode(ctx context.Context) (map[string]int64, error)
}

// NodeRegistry tracks node membership and liveness.
type NodeRegistry interface {
	// Register upserts a node as ACTIVE (called on node startup and on
	// re-register). A stored DRAINING is the operator's cordon and is kept:
	// a member restart never uncordons its group. A DOWN node is revived.
	Register(ctx context.Context, n Node) error

	// Heartbeat refreshes a node's last-heartbeat timestamp.
	Heartbeat(ctx context.Context, nodeID string) error

	// Get returns a node by id and whether it exists.
	Get(ctx context.Context, nodeID string) (Node, bool, error)

	// ListActive returns all nodes currently eligible to own/serve namespaces.
	ListActive(ctx context.Context) ([]Node, error)

	// Reap marks ACTIVE nodes whose last heartbeat is older than ttl as DOWN and
	// returns the nodes it changed.
	Reap(ctx context.Context, ttl time.Duration) ([]Node, error)

	// SetStatus changes a node's status (operator cordon/uncordon). Returns
	// ErrNodeNotFound if the node is unknown.
	SetStatus(ctx context.Context, nodeID string, status NodeStatus) error

	// Remove deletes a node from the registry (operator evict). No-op if absent.
	Remove(ctx context.Context, nodeID string) error
}

// Placement chooses a node for a NEW, unpinned namespace from the candidate set.
// It is PURE: no I/O, no DB, no clock — given the same (namespace, candidates)
// it must return the same node. Implementations: ConsistentHash (default), and
// future RoundRobin / LeastLoaded.
type Placement interface {
	Place(namespace string, candidates []Node) (Node, error)
}
