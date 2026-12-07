package access

import (
	"fmt"
	"hash/fnv"
	"sort"
)

// ReplicaHash is the v1 ReadPlacement: hash the namespace over the
// group's CAUGHT-UP read replicas — analytics leaves the write path, and
// the block/tier cache for a namespace warms on ONE member. The leader
// serves only when no follower qualifies (mirroring the drain rules'
// spirit: followers first, honesty over cleverness).
type ReplicaHash struct {
	// MaxLag disqualifies followers further behind than this (rows).
	// 0 ⇒ 10_000.
	MaxLag int64
}

// Pick implements ReadPlacement.
func (r ReplicaHash) Pick(ns string, members []Member) (Member, error) {
	maxLag := r.MaxLag
	if maxLag <= 0 {
		maxLag = 10_000
	}

	// Deterministic candidate order — the same namespace always lands on
	// the same member while the eligible set is stable.
	candidates := make([]Member, 0, len(members))
	var leader *Member
	for i, m := range members {
		if m.Status != "ACTIVE" {
			continue
		}

		if m.Role == "PRIMARY" {
			leader = &members[i]
			continue
		}

		if m.Lag <= maxLag {
			candidates = append(candidates, m)
		}
	}

	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })

	if len(candidates) > 0 {
		h := fnv.New32a()
		_, _ = h.Write([]byte(ns))
		return candidates[int(h.Sum32())%len(candidates)], nil
	}

	if leader != nil {
		return *leader, nil // fallback: better the leader than a stall
	}

	return Member{}, fmt.Errorf("no live member can serve reads")
}
