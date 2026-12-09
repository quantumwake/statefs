package cluster

import (
	"hash/crc32"
	"sort"
	"strconv"
)

// defaultReplicas is the number of virtual nodes placed on the ring per real
// node. More replicas → smoother key distribution at a small build cost.
const defaultReplicas = 100

// ConsistentHash places namespaces on nodes using a hash ring. It is used only as
// the placement policy for NEW, unpinned namespaces: the directory remains the
// authoritative owner once a namespace is pinned. The hash ring's value here is that
// a newly added node attracts only ~1/(N+1) of *new* placements (no full
// reshuffle) and distribution stays even.
//
// Place is pure and deterministic: it rebuilds the ring from the candidate set
// each call, sorted by node id, so the result is independent of candidate order
// and stable across processes. (The per-call build is O(N·replicas·log); if it
// ever matters, cache the ring keyed by a membership version — but keep Place's
// observable behavior identical.)
type ConsistentHash struct {
	replicas int
	hash     func([]byte) uint32
}

// NewConsistentHash returns a ConsistentHash with the given virtual-node count
// (<= 0 uses the default).
func NewConsistentHash(replicas int) *ConsistentHash {
	if replicas <= 0 {
		replicas = defaultReplicas
	}
	return &ConsistentHash{replicas: replicas, hash: crc32.ChecksumIEEE}
}

// vnode is one point on the ring belonging to a real node.
type vnode struct {
	point  uint32
	nodeIx int
}

// Place returns the node that owns namespace on the ring built from candidates.
func (c *ConsistentHash) Place(namespace string, candidates []Node) (Node, error) {
	if len(candidates) == 0 {
		return Node{}, ErrNoCandidates
	}

	// Sort a copy of candidates by id so the ring (and tie-breaks) are
	// independent of the caller's ordering.
	sorted := make([]Node, len(candidates))
	copy(sorted, candidates)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	ring := make([]vnode, 0, len(sorted)*c.replicas)
	for ix, n := range sorted {
		for r := 0; r < c.replicas; r++ {
			p := c.hash([]byte(n.ID + "#" + strconv.Itoa(r)))
			ring = append(ring, vnode{point: p, nodeIx: ix})
		}
	}
	sort.Slice(ring, func(i, j int) bool {
		if ring[i].point == ring[j].point {
			return ring[i].nodeIx < ring[j].nodeIx // stable tie-break (sorted by id)
		}
		return ring[i].point < ring[j].point
	})

	h := c.hash([]byte(namespace))
	i := sort.Search(len(ring), func(i int) bool { return ring[i].point >= h })
	if i == len(ring) {
		i = 0 // wrap around the ring
	}
	return sorted[ring[i].nodeIx], nil
}

// compile-time assurance ConsistentHash satisfies Placement.
var _ Placement = (*ConsistentHash)(nil)
