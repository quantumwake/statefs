// Package inmem is an in-memory implementation of the cluster Directory and
// NodeRegistry ports. It is the zero-dependency default (used when no DSN is
// configured) and the substrate for fast tests. Postgres is the persistent
// alternative (pkg/postgres) behind the same ports.
package inmem

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// Directory is an in-memory cluster.Directory.
type Directory struct {
	mu   sync.RWMutex
	pins map[string]string
}

// NewDirectory returns an empty in-memory directory.
func NewDirectory() *Directory { return &Directory{pins: make(map[string]string)} }

func (d *Directory) Lookup(_ context.Context, namespace string) (string, bool, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	id, ok := d.pins[namespace]
	return id, ok, nil
}

func (d *Directory) Pin(_ context.Context, namespace, nodeID string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing, ok := d.pins[namespace]; ok {
		return existing, nil
	}
	d.pins[namespace] = nodeID
	return nodeID, nil
}

func (d *Directory) Unpin(_ context.Context, namespace string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.pins, namespace)
	return nil
}

func (d *Directory) NamespacesByNode(_ context.Context, nodeID string) ([]string, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	var out []string
	for s, n := range d.pins {
		if n == nodeID {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (d *Directory) Repin(_ context.Context, namespace, nodeID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pins[namespace] = nodeID
	return nil
}

func (d *Directory) CountPins(_ context.Context) (int64, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return int64(len(d.pins)), nil
}

func (d *Directory) CountPinsByNode(_ context.Context) (map[string]int64, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	out := make(map[string]int64)
	for _, n := range d.pins {
		out[n]++
	}
	return out, nil
}

var _ cluster.Directory = (*Directory)(nil)

// Registry is an in-memory cluster.NodeRegistry.
type Registry struct {
	mu    sync.RWMutex
	nodes map[string]cluster.Node
}

// NewRegistry returns an empty in-memory registry.
func NewRegistry() *Registry { return &Registry{nodes: make(map[string]cluster.Node)} }

// Register upserts a node. A stored DRAINING (operator cordon) survives a
// re-registration; only SetStatus clears it (see postgres.Store.Register).
func (r *Registry) Register(_ context.Context, n cluster.Node) error {
	if n.Status == "" {
		n.Status = cluster.NodeActive
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if old, ok := r.nodes[n.ID]; ok && old.Status == cluster.NodeDraining {
		n.Status = cluster.NodeDraining
	}
	r.nodes[n.ID] = n
	return nil
}

func (r *Registry) Heartbeat(_ context.Context, nodeID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.nodes[nodeID]
	if !ok {
		return cluster.ErrNodeNotFound
	}
	n.LastHeartbeat = time.Now().UTC()
	// A heartbeat from a previously-DOWN node revives it.
	if n.Status == cluster.NodeDown {
		n.Status = cluster.NodeActive
	}
	r.nodes[nodeID] = n
	return nil
}

func (r *Registry) Get(_ context.Context, nodeID string) (cluster.Node, bool, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	n, ok := r.nodes[nodeID]
	return n, ok, nil
}

func (r *Registry) ListActive(_ context.Context) ([]cluster.Node, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []cluster.Node
	for _, n := range r.nodes {
		if n.IsActive() {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func (r *Registry) Reap(_ context.Context, ttl time.Duration) ([]cluster.Node, error) {
	cutoff := time.Now().UTC().Add(-ttl)
	r.mu.Lock()
	defer r.mu.Unlock()
	var reaped []cluster.Node
	for id, n := range r.nodes {
		if n.IsActive() && n.LastHeartbeat.Before(cutoff) {
			n.Status = cluster.NodeDown
			r.nodes[id] = n
			reaped = append(reaped, n)
		}
	}
	sort.Slice(reaped, func(i, j int) bool { return reaped[i].ID < reaped[j].ID })
	return reaped, nil
}

func (r *Registry) SetStatus(_ context.Context, nodeID string, status cluster.NodeStatus) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.nodes[nodeID]
	if !ok {
		return cluster.ErrNodeNotFound
	}
	n.Status = status
	r.nodes[nodeID] = n
	return nil
}

func (r *Registry) Remove(_ context.Context, nodeID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.nodes, nodeID)
	return nil
}

var _ cluster.NodeRegistry = (*Registry)(nil)
