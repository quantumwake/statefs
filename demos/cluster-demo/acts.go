// acts.go — the demo's moving parts: the writer publishing through the
// door, the reaper sweep, the scripted three acts, and the switchover lever.
package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/types"
)

func (demo *Demo) writer(ctx context.Context) {
	t := time.NewTicker(25 * time.Millisecond)
	defer t.Stop()
	perTick := max(1, *rate/40)

	cur := demo.members[0]
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		_, memberNode := cur.snapshot()
		if memberNode == nil {
			if leader := demo.leader(); leader != nil {
				cur = leader
			}

			continue
		}

		base := demo.published.Load()
		recs := make([]types.Record, perTick)
		for j := range recs {
			recs[j] = types.Record{"i": base + int64(j), "msg": fmt.Sprintf("m-%d", base+int64(j))}
		}

		_, err := memberNode.Append(ctx, ns, recs)
		if err == nil {
			demo.published.Add(int64(perTick))
			continue
		}

		// The door said no. Follow its redirect if it named someone.
		var refusal *node.RefusalError
		if errors.As(err, &refusal) && refusal.Refusal.Target != nil {
			for _, member := range demo.members {
				if member.id == refusal.Refusal.Target.Instance {
					cur = member
				}
			}

			continue
		}

		if leader := demo.leader(); leader != nil {
			cur = leader
		}
	}
}

// ---------- reaper + acts ----------

func (demo *Demo) reapLoop(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()

	// Same throttle the real directory uses (cluster/cmd/statefs-node-cluster
	// instanceReapLoop): one event per group per CAUSE, not one per sweep
	// while a blocked candidate's row count creeps up.
	blockedLast := map[string]cluster.PromotionBlock{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			promoted, blocked, err := demo.store.ReapInstances(ctx, suspectTTL, deadTTL)
			if err != nil {
				continue
			}

			for g, term := range promoted {
				demo.srv.RecordEvent("warn", g, "promote", fmt.Sprintf("failover: new primary at term %d", term))
			}

			for g, b := range blocked {
				if prev, ok := blockedLast[g]; ok && prev.SameCause(b) {
					continue
				}

				demo.srv.RecordEvent("warn", g, "promotion_blocked", fmt.Sprintf(
					"promotion blocked: %s is short on %s (primary=%d, candidate=%d)",
					b.BestCandidate, b.Namespace, b.PrimaryWritten, b.CandidateWritten))
			}

			blockedLast = blocked
		}
	}
}

func (demo *Demo) actsLoop(ctx context.Context) {
	sleep := func(until time.Duration) bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(until):
			return true
		}
	}

	if !sleep(*runFor / 4) {
		return
	}

	demo.actNote.Store("ACT 1: switchover — node.Switchover drains, then hands off")
	demo.switchover(ctx)

	if !sleep(*runFor / 4) {
		return
	}

	demo.actNote.Store("ACT 2: blackout — primary killed; reaper + survivors take it from here")
	var corpse *Member
	if leader := demo.leader(); leader != nil {
		corpse = leader
		demo.kill(leader)
	}

	if !sleep(*runFor / 4) {
		return
	}

	demo.actNote.Store("ACT 3: join from scratch — empty engine, bootstrap, catch up")
	if corpse != nil {
		demo.revive(corpse)
	}
}

// switchover asks the current leader's NODE to hand off — the demo has no
// drain logic of its own anymore; that is the point.
func (demo *Demo) switchover(ctx context.Context) {
	currentLeader := demo.leader()
	if currentLeader == nil {
		demo.srv.RecordEvent("error", demo.group, "promote", "switchover: no live leader")
		return
	}

	var candidate *Member
	for _, member := range demo.members {
		if _, memberNode := member.snapshot(); memberNode != nil && member != currentLeader {
			candidate = member
			break
		}
	}

	if candidate == nil {
		demo.srv.RecordEvent("error", demo.group, "promote", "switchover: no live candidate")
		return
	}

	_, leaderNode := currentLeader.snapshot()
	if leaderNode == nil {
		return
	}

	if err := leaderNode.Switchover(ctx, candidate.id); err != nil {
		demo.srv.RecordEvent("error", demo.group, "promote", "switchover refused: "+err.Error())
	}
}

// ---------- final verification ----------

// verify reads every LIVE member end to end: heads equal, rows in order,
// and the total reconciled against the publish log. More rows than were
// acked is always a failure; fewer is allowed only as failover loss.
