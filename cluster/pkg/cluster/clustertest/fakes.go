// Package clustertest provides in-memory fakes of the cluster domain ports for
// unit tests. They model the same contracts the Postgres adapters must satisfy —
// notably Directory.Pin's INSERT ... ON CONFLICT idempotency.
package clustertest

import (
	"context"
	"sort"
	"sync"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// Directory is an in-memory cluster.Directory.
type Directory struct {
	mu   sync.Mutex
	pins map[string]string // namespace -> nodeID

	// PinCalls counts Pin invocations (to assert placement happens at most once
	// per new namespace under the happy path).
	PinCalls int
}

// NewDirectory returns an empty in-memory directory.
func NewDirectory() *Directory { return &Directory{pins: make(map[string]string)} }

func (d *Directory) Lookup(_ context.Context, namespace string) (string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	id, ok := d.pins[namespace]
	return id, ok, nil
}

// Pin models INSERT ... ON CONFLICT DO NOTHING + re-read: the first writer wins
// and every caller gets the winner.
func (d *Directory) Pin(_ context.Context, namespace, nodeID string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.PinCalls++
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
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for s, n := range d.pins {
		if n == nodeID {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (d *Directory) CountPins(_ context.Context) (int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return int64(len(d.pins)), nil
}

func (d *Directory) CountPinsByNode(_ context.Context) (map[string]int64, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make(map[string]int64)
	for _, n := range d.pins {
		out[n]++
	}
	return out, nil
}

func (d *Directory) Repin(_ context.Context, namespace, nodeID string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.pins[namespace] = nodeID
	return nil
}

var _ cluster.Directory = (*Directory)(nil)

// Registry is an in-memory cluster.NodeRegistry.
type Registry struct {
	mu    sync.Mutex
	nodes map[string]cluster.Node
}

// NewRegistry returns a registry seeded with the given nodes (as-is, honoring
// their Status).
func NewRegistry(nodes ...cluster.Node) *Registry {
	r := &Registry{nodes: make(map[string]cluster.Node, len(nodes))}
	for _, n := range nodes {
		r.nodes[n.ID] = n
	}
	return r
}

// ActiveNode is a convenience constructor for an ACTIVE node.
func ActiveNode(id, baseURL string) cluster.Node {
	return cluster.Node{ID: id, BaseURL: baseURL, Status: cluster.NodeActive, LastHeartbeat: time.Now()}
}

func (r *Registry) Register(_ context.Context, n cluster.Node) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n.Status == "" {
		n.Status = cluster.NodeActive
	}
	if old, ok := r.nodes[n.ID]; ok && old.Status == cluster.NodeDraining {
		n.Status = cluster.NodeDraining // the operator's cordon survives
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
	n.LastHeartbeat = time.Now()
	r.nodes[nodeID] = n
	return nil
}

func (r *Registry) Get(_ context.Context, nodeID string) (cluster.Node, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.nodes[nodeID]
	return n, ok, nil
}

func (r *Registry) ListActive(_ context.Context) ([]cluster.Node, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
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
	r.mu.Lock()
	defer r.mu.Unlock()
	cutoff := time.Now().Add(-ttl)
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
