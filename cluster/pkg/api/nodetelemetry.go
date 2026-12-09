package api

import (
	"sync"
	"time"
)

// NodeTelemetry holds the latest self-reported telemetry pushed by each node
// (resource health, its own request load, state count, …) — signals the cluster
// cannot observe from the proxy path alone. Latest-wins per node_id.
type NodeTelemetry struct {
	mu sync.RWMutex
	m  map[string]telEntry
}

type telEntry struct {
	data map[string]any
	at   time.Time
}

func NewNodeTelemetry() *NodeTelemetry { return &NodeTelemetry{m: map[string]telEntry{}} }

// Put stores the latest telemetry for a node.
func (n *NodeTelemetry) Put(nodeID string, data map[string]any) {
	n.mu.Lock()
	n.m[nodeID] = telEntry{data: data, at: time.Now().UTC()}
	n.mu.Unlock()
}

// get returns the latest reported telemetry for a node.
func (n *NodeTelemetry) get(nodeID string) (map[string]any, bool) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	e, ok := n.m[nodeID]
	if !ok {
		return nil, false
	}
	return e.data, true
}

// delete drops a node's telemetry (called on eviction).
func (n *NodeTelemetry) delete(nodeID string) {
	n.mu.Lock()
	delete(n.m, nodeID)
	n.mu.Unlock()
}

// merge folds reported telemetry into a per-node metrics map (keyed by node_id),
// adding "reported" + "reported_age_s" to each entry.
func (n *NodeTelemetry) merge(perNode map[string]any) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for id, e := range n.m {
		m, ok := perNode[id].(map[string]any)
		if !ok {
			m = map[string]any{}
			perNode[id] = m
		}
		m["reported"] = e.data
		m["reported_age_s"] = int64(time.Since(e.at).Seconds())
	}
}
