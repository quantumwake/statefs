// The node's moving parts: the CONDUCTOR (sole owner of role/door/term
// transitions), the heartbeat loop (lease renewal + ack forwarding), the
// follower supervisor (bounded-redial feed following), and the switchover
// orchestration (D4-11 as a method).
package node

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/coord"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/resources"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// event is the conductor's inbox vocabulary.
type event struct {
	kind   evKind
	ack    cluster.HeartbeatAck
	term   int64
	target *door.Target
}

type evKind int

const (
	evAck        evKind = iota // heartbeat succeeded; ack carries {role, term}
	evReregister               // heartbeat got 404: unknown/dead — re-register
	evDeposed                  // switchover completed: we handed leadership off
)

// conduct is the single conductor: the ONLY goroutine that enacts
// transitions. It starts the follower supervisor (birth state) and watches
// the lease on a ticker faster than any TTL in play.
func (n *Node) conduct(ctx context.Context) {
	defer close(n.done)
	n.startFollower(ctx)

	watch := n.cfg.HeartbeatInterval / 2
	if watch > 500*time.Millisecond {
		watch = 500 * time.Millisecond
	}

	tick := time.NewTicker(watch)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			n.stopFollower()
			return

		case ev := <-n.events:
			switch ev.kind {
			case evAck:
				n.onAck(ctx, ev.ack)
			case evReregister:
				n.onReregister(ctx)
			case evDeposed:
				// A term WE produced by draining: our head IS its fork
				// point, so adoption is gateless — without this, the next
				// ack arms the gate and our own post-handoff feed applies
				// read as a forked suffix (false-fork discard, 2026-07-28).
				n.observeCleanHandoff(ev.term)
				n.enactDemotion(ctx, ev.term, ev.target)
			}

		case <-tick.C:
			// S9: lease expiry self-fences an OPEN primary. DRAINING is left
			// alone (switchover owns it); a fenced door waits for the ack.
			if n.Role() == RolePrimary && n.door.State() == door.Open && n.auth.Expired() {
				n.log.Warn("lease expired — self-fencing the write door (D4-12)",
					"instance", n.cfg.InstanceID, "term", n.Term())
				n.door.SelfFence()
			}
		}
	}
}

// onAck reacts to the directory's lease receipt — the node's only source of
// role truth (D4-12: the first ack after an outage tells a zombie its fate).
func (n *Node) onAck(ctx context.Context, ack cluster.HeartbeatAck) {
	n.term.Store(ack.Term)
	n.observeTerm(ack.Term, ack.Role)

	switch {
	case ack.Role == cluster.RolePrimary && n.Role() == RoleFollower:
		n.enactPromotion(ctx, ack.Term)

	case ack.Role == cluster.RolePrimary && n.door.State() == door.SelfFenced:
		// The blip resolved in our favor: still primary at our term. The
		// lease was already renewed by the successful heartbeat itself.
		n.log.Info("self-fence lifted — still primary (blip)", "term", ack.Term)
		n.feed.SetTerm(uint64(ack.Term))
		n.door.Open()

	case ack.Role != cluster.RolePrimary && n.Role() == RolePrimary:
		// Deposed — whether we knew it (switchover already enacted) or not
		// (deposed while self-fenced / while draining lost the race).
		n.enactDemotion(ctx, ack.Term, nil)
	}
}

// onReregister answers a heartbeat 404: the directory does not know us (or
// knows us DEAD). Re-register as a REPLICA; if we believed we led, that
// belief is over.
func (n *Node) onReregister(ctx context.Context) {
	if n.Role() == RolePrimary {
		n.enactDemotion(ctx, n.Term(), nil)
	}

	if err := n.register(ctx); err != nil {
		n.log.Warn("re-register failed; will retry on next heartbeat", "error", err)
	}
}

// observeTerm runs the rejoin-gate bookkeeping (S7, D4-12 corollary: fork
// reconciliation is UNIVERSAL — any follower can be ahead of a new term's
// fork point, not just a deposed primary). A term adoption witnessed as a
// non-primary arms the gate; the follower must pass it before following.
// Cold start (adopted == 0) adopts without a gate — see the field comment.
// Becoming primary clears any gate: the directory chose OUR head as the
// fork point; our timeline IS the truth now.
func (n *Node) observeTerm(term int64, role cluster.Role) {
	prev := n.adopted.Load()
	if term <= prev {
		return
	}

	n.adopted.Store(term)
	if role == cluster.RolePrimary {
		n.pendingGate.Store(0)
		return
	}

	if prev > 0 {
		n.pendingGate.Store(term)
	}
}

// observeCleanHandoff adopts a term this member itself produced by a
// completed drain (Switchover): the ledger's fork positions for it ARE
// our own drained heads, so there is nothing to verify — and a gate armed
// for it (an ack racing ahead) is disarmed.
func (n *Node) observeCleanHandoff(term int64) {
	for {
		prev := n.adopted.Load()
		if term <= prev {
			break
		}

		if n.adopted.CompareAndSwap(prev, term) {
			break
		}
	}

	n.pendingGate.CompareAndSwap(term, 0)
}

// enactPromotion is flush-and-lead: stop consuming, WAIT for the follower
// to fully exit (a straggling replica-apply after the door opens would
// interleave with writer appends), then serve the feed at the directory's
// term and open the door.
func (n *Node) enactPromotion(ctx context.Context, term int64) {
	n.stopFollower()
	n.pendingGate.Store(0) // the directory made our head the fork point
	n.feed.SetTerm(uint64(term))
	n.role.Store(int32(RolePrimary))
	n.door.Open()
	n.log.Info("promotion enacted — leading", "instance", n.cfg.InstanceID, "term", term)
	n.logLeadsWith(term, n.eng.NamespacesMissingRows(),
		"this member leads and its blocks do not have every row of some namespaces; another member of the group can have them")
	n.logLeadsWith(term, n.eng.NamespacesDisplacedRows(),
		"this member leads and has rows of some namespaces at other positions, so a read can answer other rows; give the lead to a member without this fault (docs/guides/missing-rows.md)")
}

// logLeadsWith logs an error that names the first namespaces with a fault, and
// nothing when there is none.
func (n *Node) logLeadsWith(term int64, names []string, fault string) {
	if len(names) == 0 {
		return
	}

	n.log.Error(fault, "term", term, "count", len(names), "first", names[:min(len(names), 20)])
}

// enactDemotion fences our own feed at the new term (established streams
// die; stragglers still attached to us get the kick), points the door at
// the successor when known (nil = honest ReResolve until the follower
// learns who leads), and starts following.
func (n *Node) enactDemotion(ctx context.Context, term int64, target *door.Target) {
	n.feed.SetTerm(uint64(term))
	n.role.Store(int32(RoleFollower))
	n.door.Follow(target)
	n.startFollower(ctx)
	n.log.Info("demotion enacted — following", "instance", n.cfg.InstanceID, "term", term)
}

// ─── heartbeat loop ─────────────────────────────────────────────────────────

// heartbeatLoop reports real engine heads every interval, renews the lease
// from SEND time on success, and forwards the ack to the conductor. It also
// compares the ack's settings_version against what this member has applied
// and kicks the settings pull on a mismatch (RFC-0018 §10) — it never waits
// on the pull itself (I-6). Stale (409) reports are dropped by contract;
// transport errors say nothing — the lease does the talking.
func (n *Node) heartbeatLoop(ctx context.Context) {
	tick := time.NewTicker(n.cfg.HeartbeatInterval)
	defer tick.Stop()

	pruneBeat := 0 // roster prune cadence (every 5th primary beat)

	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}

		hb, err := n.buildHeartbeat(ctx)
		if err != nil {
			n.log.Warn("heartbeat build failed", "error", err)
			continue
		}

		sentAt := time.Now()
		hb.Seq = n.seq.Add(1)
		hb.SentAt = sentAt.UTC()

		ack, err := n.dir.Heartbeat(ctx, n.cfg.InstanceID, hb)
		switch {
		case err == nil:
			n.auth.Renew(sentAt)
			n.settleUpdates(ack)
			n.recordDirectoryClock(ack)

			// RFC-0018 §10: the ack's settings_version is this member's cue
			// that a cordon, durability, or index change may be waiting —
			// kick the settings loop; never pull here (I-6). Kicked BEFORE
			// the ack reaches the conductor, because send blocks while the
			// conductor is enacting and the kick must not wait behind it.
			n.settingsSeen.Store(ack.SettingsVersion)
			if ack.SettingsVersion != n.settingsApplied.Load() {
				n.kickSettings()
			}

			n.send(ctx, event{kind: evAck, ack: ack})

			// The LEADER also keeps the GROUP-level row alive (the console
			// lists groups from the node registry; a group is alive exactly
			// when it has a live leader). Best effort — never load-bearing.
			if ack.Role == cluster.RolePrimary {
				_ = n.dir.HeartbeatGroup(ctx, n.cfg.GroupID)

				// And prunes the feed boards against the directory's roster
				// (every 5th beat): a departed or DEAD follower's last mark
				// must not pin WAL retention forever.
				if pruneBeat++; pruneBeat%5 == 0 {
					n.pruneBoards(ctx)
				}
			}
		case errors.Is(err, cluster.ErrStaleHeartbeat):
			// A fresher report already landed. Drop, never retry.
		case errors.Is(err, directory.ErrMustReregister):
			// The directory does not know us any more: whatever it held
			// for this instance went with the row (ON DELETE CASCADE on
			// statefs_cluster_namespace_member_state), so the
			// acknowledged baseline — and every tombstone owed against
			// rows that no longer exist — is a memory of a directory that
			// is gone. Dropped HERE rather than in register(), which the
			// CONDUCTOR goroutine runs — these maps belong to this loop's
			// goroutine alone (see Node's own doc comment).
			n.forgetReportedState()
			n.send(ctx, event{kind: evReregister})
		default:
			// Transport silence: the lease measures it; nothing to enact.
		}
	}
}

// pruneBoards reconciles the feed's retention boards with the directory's
// roster while this member LEADS: only a member the directory NO LONGER
// LISTS is evicted, releasing the WAL floor past it. Dying is not leaving
// (2026-07-28, user): SUSPECT and even DEAD members keep their marks —
// retention holds so a bounced pod resumes from the WAL tail instead of
// re-bootstrapping on every death. Roster removal is deliberate: the
// deregister API (operator/console) or the directory's DEAD-purge TTL —
// and once removed, a returning member re-seeds from blocks (P10), which
// is exactly the honest cost of having been gone that long.
// Best effort — a failed roster read prunes nothing and tries next round.
func (n *Node) pruneBoards(ctx context.Context) {
	held := n.feed.BoardMembers()
	if len(held) == 0 {
		return
	}

	view, err := n.dir.Group(ctx, n.cfg.GroupID)
	if err != nil {
		return
	}

	// Every LISTED instance holds retention, whatever its status.
	listed := map[string]bool{}
	for _, in := range view.Instances {
		listed[in.ID] = true
	}

	for _, m := range held {
		if listed[string(m)] || string(m) == n.cfg.InstanceID {
			continue
		}

		if evicted := n.feed.EvictMember(m); evicted > 0 {
			n.log.Info("evicted departed follower from retention boards — floor released",
				"member", string(m), "namespaces", evicted)
		}
	}
}

// resourceStaleIntervals is how many sample intervals a resource sample
// may age before a heartbeat refuses to carry it (RFC-0020 Q2): long
// enough that one missed tick does not blank the console, short enough
// that a wedged collector shows as an ENDING line within ten seconds.
const resourceStaleIntervals = 3

// freshResources is the heartbeat's whole relationship with the collector
// (RFC-0020 §6.3): one non-blocking read of the last published sample,
// dropped when it is stale. It never waits and never samples — a
// heartbeat that would be late is a heartbeat that goes out without the
// block, because the lease is what a heartbeat is for (I-2, D4-12).
func (n *Node) freshResources() *resources.Resources {
	if n.resources == nil {
		return nil
	}

	sample, ok := n.resources.Latest()
	if !ok {
		return nil
	}

	if time.Since(sample.SampledAt) >= resourceStaleIntervals*n.cfg.ResourceSampleInterval {
		return nil
	}

	return &sample
}

// buildHeartbeat snapshots real engine heads (capped per D4-1) into the
// report: per-namespace {heard, written} = own head, written_total = sum.
func (n *Node) buildHeartbeat(ctx context.Context) (cluster.Heartbeat, error) {
	namespaces, err := n.eng.ListNamespaces(ctx)
	if err != nil {
		return cluster.Heartbeat{}, err
	}

	hb := cluster.Heartbeat{Marks: map[string]cluster.Marks{}, Sizes: map[string]cluster.NamespaceSize{}, Indexes: map[string]map[string]cluster.IndexState{}}

	// Confirm the pending deletes this member applied (RFC-0029 C3 step 4).
	hb.DeletesApplied = n.deletesApplied()

	// One metering pass over ALL namespaces (running counters — cheap).
	// The AGGREGATE rides the heartbeat uncapped: group totals must never
	// depend on the capped detail list (with >MarksCap namespaces the
	// console's totals silently collapsed to whatever subset fit).
	sizes := map[string]cluster.NamespaceSize{}
	total := cluster.NamespaceSize{}
	for _, ns := range namespaces {
		sz, err := n.eng.NamespaceSize(ctx, ns)
		if err != nil {
			continue
		}

		sizes[ns] = cluster.NamespaceSize{
			Rows: sz.Rows, Blocks: sz.Blocks, BlockBytes: sz.BlockBytes, WALBytes: sz.WALBytes,
			TotalBytes: sz.TotalBytes, AvgRowBytes: sz.AvgRowBytes,
		}

		hb.WrittenTotal += sz.Rows // Rows == Head: the same number
		total.Rows += sz.Rows
		total.Blocks += sz.Blocks
		total.BlockBytes += sz.BlockBytes
		total.WALBytes += sz.WALBytes
		total.TotalBytes += sz.TotalBytes
	}

	if total.Rows > 0 {
		total.AvgRowBytes = total.TotalBytes / total.Rows
	}

	hb.SizesTotal = &total
	hb.NamespaceCount = int64(len(sizes))
	if n.cfg.Maintenance != nil {
		m := n.cfg.Maintenance()
		hb.Maintenance = &m
	}

	hb.Resources = n.freshResources()

	// the read rate (reads per second, not only writes):
	// the read-rate mirror of WrittenTotal above. ReadMeter.Totals is
	// nil-safe, so a member with Config.Reads unset sends zero here, and
	// the wire field's omitempty (cluster.Heartbeat) drops it from the beat
	// entirely rather than reporting a false "zero reads served".
	hb.ReadRequestsTotal, hb.ReadRowsTotal = n.cfg.Reads.Totals()

	// This PROCESS's identity, on every beat whatever the directory
	// understands: it is the directory that acts on it, by dropping rows a
	// previous life of this same instance id left behind (see
	// cluster.Heartbeat.UpdatesEpoch).
	hb.UpdatesEpoch = n.updatesEpoch

	// The capped DETAIL list carries the top namespaces BY FOOTPRINT —
	// lexical-first-N let junk names displace the namespaces that matter.
	//
	// Filled on EVERY beat, whether or not the directory reads Updates.
	// Omitting it once Updates were accepted looked like a saving and was
	// a trap: two directory pods sit behind one Service during a rollout,
	// so an OLD pod answering the next beat would rewrite the stored blob
	// columns to {} from these empty maps, and a rollback would leave them
	// that way. Rewriting them every beat is what keeps them fresh
	// evidence for the top MarksCap namespaces rather than a snapshot that
	// can freeze — which is precisely what the merge rule in
	// cluster/pkg/postgres/namespacemember.go then relies on.
	names := make([]string, 0, len(sizes))
	for ns := range sizes {
		names = append(names, ns)
	}

	sort.Slice(names, func(i, j int) bool { return sizes[names[i]].TotalBytes > sizes[names[j]].TotalBytes })
	for i, ns := range names {
		if i >= n.cfg.MarksCap {
			break
		}

		hb.Marks[ns] = cluster.Marks{Heard: sizes[ns].Rows, Written: sizes[ns].Rows}
		hb.Sizes[ns] = sizes[ns]

		if states := n.indexStatesFor(ctx, ns); len(states) > 0 {
			hb.Indexes[ns] = states
		}
	}

	// delta 14 / RFC-0018 §11: the activity signal. It rides the UNCAPPED
	// sizing pass above, not the footprint-capped detail loop, precisely
	// because a small, busy namespace could sort outside MarksCap forever
	// (node/loops.go:381-395) and so never appear in Marks/Sizes at all.
	// `namespaces` — not `sizes` — is the held set: a namespace whose
	// NamespaceSize read failed above was SKIPPED, not dropped, and must
	// keep its baseline (see appendedSince).
	//
	// Populated on every beat, whether or not the directory understands
	// Updates: an old directory during a rolling update still stamps
	// last_append_at through this path, and a new one simply ignores it in
	// favor of the richer Updates batch.
	hb.Appended, hb.AppendedOverflow = n.appendedSince(namespaces, sizes)

	// The generalized batch (see updatesSince's own doc comment): head,
	// footprint and index state for every DIRTY namespace, capped and
	// tiered the same way Appended is, riding this SAME beat.
	//
	// Built only while a directory has said it reads them. Against an old
	// one the batch would be decoded and thrown away, and — since nothing
	// would ever acknowledge it — every namespace would stay dirty and be
	// re-sent on every beat for as long as the rollout lasted. So the old
	// directory gets exactly the heartbeat it got before this change, and
	// the first beat against a NEW one is the same shape too: the ack it
	// earns is what switches this member over, one beat later.
	if n.updatesAccepted {
		hb.Updates, hb.UpdatesOverflow = n.updatesSince(namespaces, sizes,
			func(ns string) map[string]cluster.IndexState { return n.indexStatesFor(ctx, ns) })
	}

	return hb, nil
}

// namespaceRise is one namespace's head movement in a single beat:
// appendedSince builds these, orders them, and hands the top AppendedCap
// of them to takeRises.
type namespaceRise struct {
	namespace string
	head      int64 // the new head — what goes on the wire
	delta     int64 // how far it rose; the last ordering key WITHIN a tier
	// moved is whether this namespace's head rose since the PREVIOUS
	// LOCAL SAMPLE — activity this member observed with its own eyes,
	// one beat ago (n.sampledHeads), not "activity the directory has not
	// heard about yet" (n.reportedHeads). The two differ exactly where it
	// matters: after a restart nothing has been reported, so a
	// reported-state tier says every namespace is equally new and ranks
	// the backlog by size again. A
	// namespace sampled for the FIRST time is never moved: on the first
	// beat of a process there is no previous sample to have moved from.
	moved bool
	// waited is how many beats this rise has gone unreported
	// (n.roseAtBeat). It ages a rise within its tier so that nothing
	// starves: a small new namespace waiting behind hundreds of busy ones
	// climbs past them beat by beat instead of losing the size comparison
	// forever.
	waited uint64
}

// appendedSince is Appended's whole build (delta 14 / RFC-0018 §11):
// compare this beat's head for every namespace CURRENTLY held against the
// head this member last SENT for it (n.reportedHeads), and answer the
// rise-ordered, capped detail plus how many more rose than fit.
//
// A namespace whose head fell below its stored baseline (recreated
// smaller) resets the baseline SILENTLY — it is not an append, but the
// next genuine rise must still be seen as one, not swallowed by a stale
// high-water mark.
//
// `held` is the engine's own namespace list, and it — NOT `sizes` — is
// what decides forgetting, because the two differ: buildHeartbeat's
// sizing pass skips a namespace whose NamespaceSize read fails, and a
// transient read failure is not a deletion. Forgetting on `sizes` would
// drop a live namespace's baseline and make its whole head re-report as a
// rise on the next beat — harmless at the directory (RecordAppends's
// `a.head > p.head` guard refuses it) but it would burn cap slots and
// inflate appended_overflow, the one number §11.6 tells operators to
// watch. A namespace genuinely gone from `held` IS forgotten, so the map
// holds one entry per namespace this member holds and never more, and a
// namespace recreated under the same name starts from a clean baseline.
//
// review finding 2 (2026-09-14, and its round-two correction): a fresh
// reportedHeads (boot, or any restart) starts EMPTY on purpose — seeding
// it from the directory's stored heads at boot would lose whatever a
// member appended between its last report and the restart (the
// directory's stored head is already stale by then). But an empty
// baseline means every held namespace's FULL head looks like a "rise" on
// the first beat, and rise-size-only ordering then hands the cap to
// whichever namespaces happen to be LARGEST, not to whichever are
// actually live right now — measured: 5,000 idle namespaces plus one
// small, continuously busy session, the busy one first reported on beat
// 10 (~20s), worse with more idle namespaces.
//
// The first fix tiered by "has this process reported it before"
// (reportedHeads, comma-ok) and did not work, because after a REAL
// restart that map is empty: everything is a first sighting, the tier
// says nothing, and the backlog ranks by size exactly as before. It also
// starved the opposite case — while more than AppendedCap already-known
// namespaces rise every beat, a namespace never reported before never
// won a slot at all (measured: a new session unreported after 60 beats
// behind 600 busy ones).
//
// What this member can actually observe is its OWN previous sample, so
// that is what ranks:
//
//	tier 1  moved — head rose since the previous local sample
//	        (n.sampledHeads): activity happening NOW, restart or not.
//	tier 0  a rise that is only unreported backlog: the head stands
//	        above what was last SENT, but it did not move this beat.
//	within a tier: longest-waiting first (n.roseAtBeat, the beat this
//	        rise first went unreported), then largest rise, then name.
//
// So after a restart beat 1 is all first sightings (no previous sample
// to have moved from) and ranks by size as a backlog drain should; from
// beat 2 the busy namespace is tier 1 and is reported ~4s after boot.
//
// Ageing alone is NOT enough, because it only reorders within a tier: a
// namespace appended once and then quiet is tier 0 from its second
// sample on, and while tier 1 stays saturated it would never be reported
// at all. takeRises therefore reserves a share of the cap for the oldest
// WAITING rises, so both tiers always make progress and no append is
// lost — see its own comment for the measurement.
//
// Nothing is lost either way: an unreported rise keeps its old baseline
// and competes again next beat (I-6).
//
// SINGLE-GOROUTINE INVARIANT: called only from buildHeartbeat, which the
// heartbeat loop alone calls (node/loops.go heartbeatLoop) — see
// reportedHeads's own doc comment on Node.
func (n *Node) appendedSince(held []string, sizes map[string]cluster.NamespaceSize) (map[string]int64, int64) {
	if n.reportedHeads == nil {
		n.reportedHeads = map[string]int64{}
	}

	if n.sampledHeads == nil {
		n.sampledHeads = map[string]int64{}
	}

	if n.roseAtBeat == nil {
		n.roseAtBeat = map[string]uint64{}
	}

	n.appendBeat++

	var rises []namespaceRise
	for namespace, size := range sizes {
		previousSample, sampled := n.sampledHeads[namespace]
		n.sampledHeads[namespace] = size.Rows
		previous := n.reportedHeads[namespace]
		if size.Rows < previous {
			// Recreated smaller: reset the baseline silently (not an
			// append), and drop any rise it was waiting on — that rise
			// belonged to the previous incarnation.
			n.reportedHeads[namespace] = size.Rows
			delete(n.roseAtBeat, namespace)
			continue
		}

		if size.Rows == previous {
			delete(n.roseAtBeat, namespace)
			continue
		}

		// A head BELOW the previous sample is a new incarnation (deleted
		// and recreated between beats, or a truncation), even when it is
		// still above what was last SENT. Its rise is this incarnation's,
		// so it must not inherit the age the previous one had banked.
		if sampled && size.Rows < previousSample {
			delete(n.roseAtBeat, namespace)
		}

		if _, waiting := n.roseAtBeat[namespace]; !waiting {
			n.roseAtBeat[namespace] = n.appendBeat
		}

		rises = append(rises, namespaceRise{
			namespace: namespace,
			head:      size.Rows,
			delta:     size.Rows - previous,
			moved:     sampled && size.Rows > previousSample,
			waited:    n.appendBeat - n.roseAtBeat[namespace],
		})
	}

	n.forgetUnheld(held)
	if len(rises) == 0 {
		return nil, 0
	}

	// Observed activity outranks unreported backlog; within a tier the
	// longest-waiting rise goes first (the anti-starvation rule), then the
	// largest rise, then the name — the name tie-break is what makes one
	// beat's Appended reproducible, since without it map iteration order
	// would decide which of two equal rises wins the last cap slot.
	sort.Slice(rises, func(i, j int) bool {
		if rises[i].moved != rises[j].moved {
			return rises[i].moved
		}

		if rises[i].waited != rises[j].waited {
			return rises[i].waited > rises[j].waited
		}

		if rises[i].delta != rises[j].delta {
			return rises[i].delta > rises[j].delta
		}

		return rises[i].namespace < rises[j].namespace
	})

	return n.takeRises(rises)
}

// forgetUnheld drops every reportedHeads entry for a namespace this
// member no longer holds — the bound on the map's size (one entry per
// held namespace, never more) and the reason a namespace recreated under
// the same name starts from zero rather than a prior incarnation's
// high-water mark.
func (n *Node) forgetUnheld(held []string) {
	stillHeld := make(map[string]struct{}, len(held))
	for _, namespace := range held {
		stillHeld[namespace] = struct{}{}
	}

	for namespace := range n.reportedHeads {
		if _, ok := stillHeld[namespace]; !ok {
			delete(n.reportedHeads, namespace)
		}
	}

	// The sample and the waiting clock are bounded by the same rule: one
	// entry per held namespace and never more, so a namespace recreated
	// under the same name starts from a clean baseline in all three maps
	// rather than inheriting a prior incarnation's head or its age.
	for namespace := range n.sampledHeads {
		if _, ok := stillHeld[namespace]; !ok {
			delete(n.sampledHeads, namespace)
		}
	}

	for namespace := range n.roseAtBeat {
		if _, ok := stillHeld[namespace]; !ok {
			delete(n.roseAtBeat, namespace)
		}
	}
}

// drainReserveDivisor sets the share of AppendedCap held back for rises
// that did NOT move this beat — see takeRises. One eighth: large enough
// that a backlog drains in a bounded number of beats (512/8 = 64 per
// beat, so even 5,000 namespaces clear in well under two minutes at a
// 2s interval), small enough that live activity keeps 7/8 of every beat.
const drainReserveDivisor = 8

// takeRises turns an ordered rise list into the wire pair: up to
// AppendedCap of them as Appended, the rest counted as AppendedOverflow.
//
// The baseline advances ONLY for a namespace actually placed in the
// returned map — an overflowed namespace keeps comparing against its OLD
// baseline next beat, so its full rise (not just the increment since this
// beat) competes for a slot again: the rest land on the next beat, since
// their heads stay raised relative to what was reported.
//
// A correction: taking the first
// AppendedCap of the sorted list starves the second tier OUTRIGHT while
// the first is saturated, because `moved` is the sort's primary key and
// ageing only ever reorders WITHIN a tier. Measured in a scratch test —
// 600 namespaces moving every beat against a cap of 512 — a namespace
// appended ONCE and then quiet was never reported at all: it is tier 0
// from its second sample onwards (nothing moved since) and never wins a
// slot. That is a genuine append the directory would never learn about,
// not merely a delayed one, and it is exactly the shape §11's restart
// note promises is never lost.
//
// So the cap is split: at most `AppendedCap - reserve` slots go to moved
// rises, and the reserve goes to the oldest waiting ones. The reserve is
// only as large as there are waiting rises to fill it, so a beat with
// nothing stale still spends the whole cap on activity. Both halves are
// already ordered (longest-waiting first within each tier), so this is a
// split of one sorted list, not a re-sort.
func (n *Node) takeRises(rises []namespaceRise) (map[string]int64, int64) {
	appendedCap := n.cfg.AppendedCap
	appended := make(map[string]int64, min(len(rises), appendedCap))
	send := func(rise namespaceRise) {
		appended[rise.namespace] = rise.head
		n.reportedHeads[rise.namespace] = rise.head
		delete(n.roseAtBeat, rise.namespace)
	}

	if len(rises) <= appendedCap {
		for _, rise := range rises {
			send(rise)
		}

		return appended, 0
	}

	moved, waiting := splitByTier(rises)
	reserve := min(len(waiting), max(1, appendedCap/drainReserveDivisor))
	movedSlots := min(len(moved), appendedCap-reserve)
	for _, rise := range moved[:movedSlots] {
		send(rise)
	}

	for _, rise := range waiting[:min(len(waiting), appendedCap-movedSlots)] {
		send(rise)
	}

	return appended, int64(len(rises) - len(appended))
}

// splitByTier cuts an already-sorted rise list at the tier boundary: the
// moved rises come first (the sort's primary key), so this is one index
// search, and both halves keep the within-tier order the sort gave them.
func splitByTier(rises []namespaceRise) (moved, waiting []namespaceRise) {
	for i, rise := range rises {
		if !rise.moved {
			return rises[:i], rises[i:]
		}
	}

	return rises, nil
}

// ─── per-namespace updates (D4-14 / RFC-0024) ──────────────────────────────
//
// updatesSince/takeUpdates/forgetDirty are appendedSince/takeRises/
// forgetUnheld's shape, generalized from "namespace -> new head" to the
// full per-namespace report MarksCap used to cap: head, footprint, and
// index state. The tiering (moved-first, longest-waiting within a tier,
// name as the final tie-break) and the drain reserve are copied verbatim
// — see appendedSince's and takeRises's own comments for the starvation
// analysis, which holds unchanged here. What is new is DIRTY: a namespace
// belongs in this beat's candidate set when its head OR its footprint OR
// its index state differs from what this member's ACKNOWLEDGED baseline
// says (ackedUpdates) — any one of the three is enough.
//
// Two things ride alongside the dirty set. TOMBSTONES (owedTombstones)
// are the other half of the same bookkeeping: what a namespace this
// member has STOPPED holding owes the directory, so that the directory's
// row count and the acknowledged set stay the same set and the drift
// check in settleUpdates means something. And the batch is bounded by
// BYTES as well as by entries, because the directory refuses a heartbeat
// body over 1 MiB and this batch is only part of one.

// namespaceDirty is one namespace's dirty report this beat.
type namespaceDirty struct {
	namespace string
	update    cluster.NamespaceUpdate
	baseline  updateBaseline // what becomes ACKNOWLEDGED if this is actually sent
	moved     bool           // head rose since the previous LOCAL sample (namespaceRise.moved's twin)
	waited    uint64
}

// indexStatesEqual answers whether two members' index-state maps agree —
// a plain value comparison (cluster.IndexState is a comparable struct),
// used to decide whether a namespace's index detail is dirty relative to
// its acknowledged baseline.
func indexStatesEqual(a, b map[string]cluster.IndexState) bool {
	if len(a) != len(b) {
		return false
	}

	for name, sa := range a {
		if sb, ok := b[name]; !ok || sa != sb {
			return false
		}
	}

	return true
}

// updatesSince is Updates' whole build: for every namespace in `sizes`
// (buildHeartbeat's own uncapped metering pass — the same held set
// appendedSince reads, for the same reason: a namespace whose sizing read
// failed this beat is SKIPPED, not forgotten), compare this beat's head,
// footprint and index state against the ACKNOWLEDGED baseline
// (n.ackedUpdates — advanced only by settleUpdates, after a heartbeat
// POST succeeds and its ack confirms the batch was applied) and answer
// the dirty, tier-ordered, capped batch plus how many more were dirty
// than fit.
//
// indexStatesFor is called for every namespace in `sizes`, not only the
// ones already dirty by head or footprint — pkg/engine's IndexStates is a
// single sync.Map lookup that returns nil immediately for a namespace
// with nothing open (pkg/engine/index.go IndexStates's own doc comment:
// "it never opens them"), so this stays cheap at ten thousand namespaces
// (see BenchmarkBuildHeartbeat in loops_bench_test.go) and it is the only
// way a namespace whose ONLY change is its index state (a redeclare's
// epoch bump with no new rows, say) is ever noticed at all.
//
// `held` decides forgetting (forgetDirty), exactly as `held` (not
// `sizes`) decides it for appendedSince, and for the identical reason.
//
// indexesFor is injected (buildHeartbeat passes a closure over
// n.indexStatesFor) rather than called directly, so unit tests can drive
// thousands of synthetic namespaces through the real dirty/tier/cap logic
// without a real engine underneath — the same reason appendedSince's own
// large-scale tests (node/appended_test.go) use a bare *Node with no
// engine at all.
func (n *Node) updatesSince(
	held []string,
	sizes map[string]cluster.NamespaceSize,
	// --
	indexesFor func(namespace string) map[string]cluster.IndexState,
) ([]cluster.NamespaceUpdate, int64) {
	if n.ackedUpdates == nil {
		n.ackedUpdates = map[string]updateBaseline{}
	}

	if n.pendingUpdates == nil {
		n.pendingUpdates = map[string]updateBaseline{}
	}

	if n.sampledUpdateHeads == nil {
		n.sampledUpdateHeads = map[string]int64{}
	}

	if n.updateWaitSince == nil {
		n.updateWaitSince = map[string]uint64{}
	}

	if n.owedTombstones == nil {
		n.owedTombstones = map[string]struct{}{}
	}

	if n.pendingTombstones == nil {
		n.pendingTombstones = map[string]struct{}{}
	}

	n.updateBeat++

	var dirty []namespaceDirty
	for namespace, sz := range sizes {
		acked, hadBaseline := n.ackedUpdates[namespace]
		previousSample, sampled := n.sampledUpdateHeads[namespace]
		n.sampledUpdateHeads[namespace] = sz.Rows

		indexes := indexesFor(namespace)
		headDirty := sz.Rows != acked.head
		sizesDirty := !hadBaseline || acked.sizes != sz
		indexesDirty := !hadBaseline || !indexStatesEqual(acked.indexes, indexes)
		if !headDirty && !sizesDirty && !indexesDirty {
			delete(n.updateWaitSince, namespace)
			continue
		}

		// A head below the previous LOCAL sample is a new incarnation
		// (deleted/recreated, or truncated) — its wait does not inherit
		// the age a previous incarnation banked (appendedSince's own
		// round-two correction, applied here verbatim).
		if sampled && sz.Rows < previousSample {
			delete(n.updateWaitSince, namespace)
		}

		if _, waiting := n.updateWaitSince[namespace]; !waiting {
			n.updateWaitSince[namespace] = n.updateBeat
		}

		update := cluster.NamespaceUpdate{Namespace: namespace, Head: sz.Rows}
		if sizesDirty {
			update.HasSizes, update.Sizes = true, sz
		}

		if indexesDirty {
			update.HasIndexes, update.Indexes = true, indexes
		}

		dirty = append(dirty, namespaceDirty{
			namespace: namespace,
			update:    update,
			baseline:  updateBaseline{head: sz.Rows, sizes: sz, indexes: indexes},
			moved:     sampled && sz.Rows > previousSample,
			waited:    n.updateBeat - n.updateWaitSince[namespace],
		})
	}

	// forgetDirty runs BEFORE this beat's pending proposal replaces the
	// previous one, because the previous one is evidence: a beat whose
	// POST never came back may well have been applied, so a namespace
	// dropped now still owes the directory a tombstone.
	n.forgetDirty(held)
	n.pendingUpdates = map[string]updateBaseline{}
	n.pendingTombstones = map[string]struct{}{}

	// Status's own backlog telemetry (the status fields `updates_pending` /
	// `updates_oldest_age_seconds`) — the WHOLE backlog found this beat,
	// before capping: dirty namespaces plus the tombstones still owed.
	// Set here rather than after takeUpdates below so it is accurate even
	// on the nothing-to-send fast path.
	n.updatesPending.Store(int64(len(dirty) + len(n.owedTombstones)))
	var oldest uint64
	for _, d := range dirty {
		if d.waited > oldest {
			oldest = d.waited
		}
	}

	n.updatesOldestWaitBeat.Store(oldest)

	if len(dirty) == 0 && len(n.owedTombstones) == 0 {
		return nil, 0
	}

	sort.Slice(dirty, func(i, j int) bool {
		if dirty[i].moved != dirty[j].moved {
			return dirty[i].moved
		}

		if dirty[i].waited != dirty[j].waited {
			return dirty[i].waited > dirty[j].waited
		}

		return dirty[i].namespace < dirty[j].namespace
	})

	return n.takeUpdates(dirty)
}

// forgetDirty drops every ackedUpdates/sampledUpdateHeads/updateWaitSince
// entry for a namespace this member no longer holds — updatesSince's
// counterpart to forgetUnheld, for the same reason: a namespace recreated
// under the same name must start from a clean baseline in all three maps.
//
// It also books the DEBT such a namespace leaves on the directory's side.
// A namespace the directory was told about has a row there, and nothing
// else will ever mention it again: left alone it is a ghost, counted by
// HeartbeatAck.UpdatesKnown for the rest of the process's life, quietly
// widening the gap between that count and the acknowledged set until the
// gap is big enough to hide a genuinely lost row. So a dropped namespace
// that was ACKNOWLEDGED, or that was PROPOSED in a beat whose outcome is
// still unknown (the previous beat's pendingUpdates — a POST that never
// came back may have been applied all the same), owes a tombstone.
//
// A namespace that is still held cancels any tombstone owed for it: the
// ordinary update it earns overwrites the row anyway, and sending both
// would be a delete racing an upsert within one batch.
func (n *Node) forgetDirty(held []string) {
	stillHeld := make(map[string]struct{}, len(held))
	for _, namespace := range held {
		stillHeld[namespace] = struct{}{}
		delete(n.owedTombstones, namespace)
	}

	for namespace := range n.ackedUpdates {
		if _, ok := stillHeld[namespace]; !ok {
			delete(n.ackedUpdates, namespace)
			n.owedTombstones[namespace] = struct{}{}
		}
	}

	for namespace := range n.pendingUpdates {
		if _, ok := stillHeld[namespace]; !ok {
			n.owedTombstones[namespace] = struct{}{}
		}
	}

	for namespace := range n.sampledUpdateHeads {
		if _, ok := stillHeld[namespace]; !ok {
			delete(n.sampledUpdateHeads, namespace)
		}
	}

	for namespace := range n.updateWaitSince {
		if _, ok := stillHeld[namespace]; !ok {
			delete(n.updateWaitSince, namespace)
		}
	}
}

// The batch's second bound, beside UpdatesCap. The directory refuses a
// heartbeat body over defaultMaxBodyBytes (1 MiB, cluster/pkg/api's
// server.go, applied by the heartbeat handler), and the body carries the
// capped Marks/Sizes/Indexes detail, the resource sample and Appended
// besides this batch. 512 entries with long names and several index
// states each can pass a quarter of a megabyte on their own, so the batch
// keeps itself to a quarter of the body limit and lets the rest overflow
// exactly as a count overflow does.
//
// updateEntryBytes/updateIndexBytes are a deliberate over-estimate of the
// JSON scaffolding around the variable-length parts (the field names, the
// six size numbers, the head, the punctuation), which is what makes the
// estimate cheap: one integer add per entry, no marshalling, so the beat's
// cost stays flat at ten thousand namespaces.
const (
	updatesByteBudget = 256 << 10
	updateEntryBytes  = 192
	updateIndexBytes  = 96
)

// updateSizeEstimate is an upper bound on one entry's encoded size — see
// updatesByteBudget for why it is estimated rather than measured.
func updateSizeEstimate(u cluster.NamespaceUpdate) int {
	size := updateEntryBytes + len(u.Namespace)
	for name := range u.Indexes {
		size += updateIndexBytes + len(name)
	}

	return size
}

// updateBatch accumulates one beat's wire batch under BOTH bounds: the
// entry cap and the byte budget. Once either is reached the batch is
// full and stays full, so the ordering takeUpdates chose is honoured
// rather than quietly re-ordered by whichever later entry happens to fit
// in the gap. At least one entry always goes out, however large it is: a
// namespace that cannot fit an empty batch would otherwise never be
// reported at all.
type updateBatch struct {
	updates []cluster.NamespaceUpdate
	room    int
	budget  int
	full    bool
}

func (b *updateBatch) add(u cluster.NamespaceUpdate) bool {
	if b.full {
		return false
	}

	if b.room == 0 {
		b.full = true
		return false
	}

	size := updateSizeEstimate(u)
	if len(b.updates) > 0 && size > b.budget {
		b.full = true
		return false
	}

	b.updates = append(b.updates, u)
	b.room--
	b.budget -= size
	return true
}

// takeUpdates turns the owed tombstones and an ordered dirty list into the
// wire pair: up to UpdatesCap entries (and at most updatesByteBudget of
// estimated JSON) as Updates, the rest counted as UpdatesOverflow.
//
// Tombstones go FIRST and count toward the cap. They are the smallest
// entries on the wire and the ones that keep the directory's row count
// equal to the acknowledged set, which is what makes the drift check work
// at all — a backlog of dirty namespaces must never push them out
// indefinitely.
//
// The dirty half mirrors takeRises exactly (same reserve split, same
// reasoning) except that "sending" a candidate here means staging its
// baseline into pendingUpdates — NOT ackedUpdates — because a beat's
// Updates report is only PENDING until the heartbeat POST it rides on
// succeeds and its ack confirms the batch was applied (see settleUpdates).
// An overflowed namespace's baseline never moves either way, so its full
// dirtiness competes again next beat.
//
// The wait clock is cleared for a namespace placed in the batch, so a
// send that is never acknowledged puts it back at the tail of its tier
// next beat rather than at the head. That is deliberate: it keeps one
// unlucky namespace from monopolising the reserve across a run of failed
// beats, and it costs nothing, since a beat that failed left EVERYTHING
// in it dirty anyway.
func (n *Node) takeUpdates(dirty []namespaceDirty) ([]cluster.NamespaceUpdate, int64) {
	owed := len(n.owedTombstones)
	updatesCap := n.cfg.UpdatesCap
	if updatesCap <= 0 {
		// Config.withDefaults never leaves this at zero (see AppendedCap's
		// twin) — this guards a Node built by hand outside New (tests) so
		// it degrades to "nothing fits this beat" rather than a negative
		// slice bound.
		return nil, int64(len(dirty) + owed)
	}

	batch := &updateBatch{
		updates: make([]cluster.NamespaceUpdate, 0, min(len(dirty)+owed, updatesCap)),
		room:    updatesCap,
		budget:  updatesByteBudget,
	}

	for _, namespace := range sortedNames(n.owedTombstones) {
		if !batch.add(cluster.NamespaceUpdate{Namespace: namespace, Gone: true}) {
			break
		}

		n.pendingTombstones[namespace] = struct{}{}
	}

	for _, d := range dirtyInTierOrder(dirty, batch.room) {
		if !batch.add(d.update) {
			break
		}

		n.pendingUpdates[d.namespace] = d.baseline
		delete(n.updateWaitSince, d.namespace)
	}

	return batch.updates, int64(len(dirty) + owed - len(batch.updates))
}

// dirtyInTierOrder answers which dirty namespaces compete for `room`
// entries this beat: all of them when they fit, otherwise the moved tier
// first with a reserve share held back for the longest-waiting quiet ones
// (takeRises' own split — see its comment for the starvation analysis).
// The byte budget is applied by the caller, walking this list in order.
func dirtyInTierOrder(dirty []namespaceDirty, room int) []namespaceDirty {
	if room <= 0 {
		return nil
	}

	if len(dirty) <= room {
		return dirty
	}

	moved, waiting := splitDirtyByTier(dirty)
	reserve := min(len(waiting), max(1, room/drainReserveDivisor))
	movedSlots := min(len(moved), room-reserve)
	selected := make([]namespaceDirty, 0, room)
	selected = append(selected, moved[:movedSlots]...)
	return append(selected, waiting[:min(len(waiting), room-movedSlots)]...)
}

// sortedNames orders a name set, so a batch's tombstones are the same
// ones in the same order on every beat that carries them.
func sortedNames(set map[string]struct{}) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}

	sort.Strings(names)
	return names
}

// splitDirtyByTier is splitByTier's twin for the dirty list.
func splitDirtyByTier(dirty []namespaceDirty) (moved, waiting []namespaceDirty) {
	for i, d := range dirty {
		if !d.moved {
			return dirty[:i], dirty[i:]
		}
	}

	return dirty, nil
}

// settleUpdates is everything a SUCCESSFUL heartbeat POST does to the
// Updates baseline, in the order it has to happen. heartbeatLoop is its
// only caller; a failed or stale heartbeat never reaches it.
//
//  1. Drift. ack.UpdatesKnown is how many namespace rows the directory
//     holds for this instance, counted before this beat's batch. Fewer
//     than this member believes it has reported means rows went missing
//     behind its back (a repin dropped them, a restored directory
//     database is older than this member's memory of it) — and a member
//     whose baseline still says "all reported" would stay silent about
//     them until they happened to change, leaving the promotion floor,
//     the term ledger's fork positions and the index surface stale with
//     nobody noticing. Dropping the baseline re-reports everything under
//     the normal per-beat cap, so the repair costs a bounded number of
//     beats and nothing else. It is measured BEFORE the commit below, so
//     both numbers describe the same instant.
//  2. Commit, but only if this beat's batch was actually applied
//     (ack.UpdatesApplied). This is the two-phase baseline's second
//     phase, and the difference from reportedHeads, which advances at
//     BUILD time and so loses a report whose POST or apply failed.
//  3. Adopt the ack's AcceptsUpdates. Not latched: a rolling directory
//     deploy that regresses (this beat happens to land on an old replica
//     after a new one) stops building batches nothing will acknowledge,
//     within one beat.
//
// The comparison in step 1 is only meaningful because the two sets are
// the SAME set: the process-life epoch clears rows a previous life left
// behind, and tombstones remove rows for namespaces this member has
// stopped holding, so in steady state UpdatesKnown == len(ackedUpdates)
// exactly. The other direction — the directory holding MORE than this
// member can account for — is not repaired, only logged: it is normal for
// a beat or two (a batch applied whose ack was lost is re-sent, and the
// count is taken before the batch), and a repair for it would mean
// deleting rows on a guess.
func (n *Node) settleUpdates(ack cluster.HeartbeatAck) {
	if ack.AcceptsUpdates && ack.UpdatesKnown < int64(len(n.ackedUpdates)) {
		n.log.Warn("directory holds fewer namespace rows than reported — re-reporting all of them",
			"instance", n.cfg.InstanceID, "directory_rows", ack.UpdatesKnown, "acknowledged", len(n.ackedUpdates))
		n.forgetAckedUpdates()
	}

	n.noteExcessRows(ack)
	if ack.UpdatesApplied {
		n.commitPendingUpdates()
	}

	n.pendingUpdates = map[string]updateBaseline{}
	n.pendingTombstones = map[string]struct{}{}
	n.updatesAccepted = ack.AcceptsUpdates
}

// excessRowBeats is how many CONSECUTIVE beats the directory may report
// more rows than this member can account for before it is worth a line in
// the log. One or two beats is ordinary (a batch that landed whose ack was
// lost is re-sent, and UpdatesKnown is counted before the batch); a run of
// them means rows nobody owns — see noteExcessRows.
const excessRowBeats = 3

// noteExcessRows logs, and only logs, the direction of drift that is not
// repaired: the directory holding rows this member has neither
// acknowledged nor proposed. With the process-life epoch and tombstones in
// place this should not happen, so it is worth saying when it does; but it
// is not worth machinery, and deleting rows on the strength of a count
// would be exactly the kind of guess this design refuses to make.
//
// It counts only beats on which this member believed it had NOTHING left
// to report. Mid-drain the comparison means nothing — after a restart, or
// a drift repair, the directory legitimately holds rows for namespaces
// this member has not re-reported yet — so counting those beats would
// turn a working repair into a warning about itself.
func (n *Node) noteExcessRows(ack cluster.HeartbeatAck) {
	accounted := int64(len(n.ackedUpdates) + len(n.pendingUpdates))
	drained := n.updatesPending.Load() == 0
	if !ack.AcceptsUpdates || !drained || ack.UpdatesKnown <= accounted {
		n.updatesExcessBeats = 0
		return
	}

	n.updatesExcessBeats++
	if n.updatesExcessBeats != excessRowBeats {
		return
	}

	n.log.Info("directory holds more namespace rows than this member can account for",
		"instance", n.cfg.InstanceID, "directory_rows", ack.UpdatesKnown,
		"acknowledged", len(n.ackedUpdates), "pending", len(n.pendingUpdates), "beats", n.updatesExcessBeats)
}

// commitPendingUpdates promotes this beat's PENDING proposal — both the
// namespace reports and the tombstones — into the ACKNOWLEDGED state: the
// second phase of settleUpdates, the only place ackedUpdates ever grows,
// and the only place a tombstone debt is ever discharged.
func (n *Node) commitPendingUpdates() {
	for namespace, baseline := range n.pendingUpdates {
		n.ackedUpdates[namespace] = baseline
	}

	for namespace := range n.pendingTombstones {
		delete(n.owedTombstones, namespace)
	}

	n.pendingUpdates = map[string]updateBaseline{}
	n.pendingTombstones = map[string]struct{}{}
}

// forgetAckedUpdates drops the whole acknowledged baseline, so the next
// beat finds every held namespace dirty and re-drains it under the normal
// cap and tiering. The wait clock goes with it — the ages it holds are
// relative to reports the directory no longer has.
//
// Owed TOMBSTONES deliberately survive it. This is the drift repair's own
// helper, and drift means the directory's rows and this member's memory
// have already diverged; the re-drain rebuilds a row for every namespace
// still held, but nothing in it would ever remove a row for one that is
// not — so forgetting the debt here is exactly how a ghost row becomes
// permanent, and the count the drift check reads stops meaning anything.
// The re-register path, where the directory's rows are gone outright, has
// its own helper (forgetReportedState).
//
// SINGLE-GOROUTINE INVARIANT: like every other map here, the heartbeat
// loop's goroutine alone touches these (see Node's own doc comment), so
// this must never be called from the conductor's re-register path.
func (n *Node) forgetAckedUpdates() {
	n.ackedUpdates = map[string]updateBaseline{}
	n.pendingUpdates = map[string]updateBaseline{}
	n.updateWaitSince = map[string]uint64{}
}

// forgetReportedState is forgetAckedUpdates plus the tombstone debt, for
// the one case where the directory holds NO rows for this instance at all:
// it has forgotten the instance itself, and the rows went with it
// (ON DELETE CASCADE). There is nothing left for a tombstone to delete.
func (n *Node) forgetReportedState() {
	n.forgetAckedUpdates()
	n.owedTombstones = map[string]struct{}{}
	n.pendingTombstones = map[string]struct{}{}
	n.updatesExcessBeats = 0
}

// indexStatesFor answers one namespace's index state in wire form (P15 §1).
// It reports only indexes already open on this member — IndexStates never
// opens one — so a namespace with no indexes touched yet, or none
// declared, answers nil. A lookup failure is logged and treated as
// "nothing to report": a heartbeat must go out even when index
// bookkeeping is having trouble. Used both by the capped legacy detail
// loop above and, via updatesSince's injected indexesFor, by Updates.
func (n *Node) indexStatesFor(ctx context.Context, namespace string) map[string]cluster.IndexState {
	open, err := n.eng.IndexStates(ctx, namespace)
	if err != nil {
		n.log.Warn("index state lookup failed; omitted from heartbeat", "namespace", namespace, "error", err)
		return nil
	}

	if len(open) == 0 {
		return nil
	}

	states := make(map[string]cluster.IndexState, len(open))
	for name, state := range open {
		states[name] = cluster.IndexState{State: state.State, BuiltThrough: state.BuiltThrough, Epoch: state.Epoch, Error: state.Error}
	}

	return states
}

// send delivers an event unless the node is shutting down.
func (n *Node) send(ctx context.Context, ev event) {
	select {
	case n.events <- ev:
	case <-ctx.Done():
	}
}

// ─── follower supervisor ────────────────────────────────────────────────────

// startFollower launches the supervisor for this followership (idempotent:
// an existing one is stopped first). Conductor-only.
func (n *Node) startFollower(ctx context.Context) {
	n.stopFollower()

	n.followMu.Lock()
	fctx, cancel := context.WithCancel(ctx)
	n.followCancel = cancel
	n.followWG.Add(1)
	n.followMu.Unlock()

	go func() {
		defer n.followWG.Done()
		n.followLoop(fctx)
	}()
}

// stopFollower cancels the supervisor and WAITS for it to exit — the
// promotion path depends on "no straggling replica-apply" (flush-and-lead).
func (n *Node) stopFollower() {
	n.followMu.Lock()
	cancel := n.followCancel
	n.followCancel = nil
	n.followMu.Unlock()

	if cancel != nil {
		cancel()
	}

	n.followWG.Wait()
}

// followLoop keeps this node consuming the current primary's feed:
// resolve via the directory, refresh the door's redirect target, follow;
// re-resolve on fences and rotations. FollowAll treats transport errors as
// transient by design, so each run is BOUNDED by a watchdog that re-checks
// the directory — a follower that only trusts its socket would redial a
// corpse forever (the cluster-demo lesson, formalized).
func (n *Node) followLoop(ctx context.Context) {
	backoff := 200 * time.Millisecond

	// Nothing-to-follow pacing (STAB-REP-7): a failing directory or a
	// headless group backs off from 200 ms to 5 s instead of taking five
	// group-view requests a second from every follower for as long as the
	// outage lasts. A resolved primary resets it, so re-follow after a
	// healthy rotation is as quick as it ever was.
	var idle followBackoff

	for ctx.Err() == nil {
		v, err := n.dir.Group(ctx, n.cfg.GroupID)
		if err != nil {
			n.sleep(ctx, idle.next())
			continue
		}

		primary, ok := v.Primary()
		if !ok || primary.ID == n.cfg.InstanceID {
			n.sleep(ctx, idle.next()) // headless (reaper will fix it) or about-to-be-promoted
			continue
		}

		idle.reset()

		target := &door.Target{Instance: primary.ID, BaseURL: primary.BaseURL, GRPCAddr: primary.GRPCAddr, Term: v.Term}
		if n.door.State() == door.Follower {
			n.door.Follow(target) // keep writer redirects pointing at the live leader
		}

		// Adopt the VIEW's term here — BEFORE consuming a single row of it
		// — not on the next heartbeat ack. The ack lags the stream by up
		// to a heartbeat, and rows legitimately applied from the new
		// leader inside that window would read as a forked suffix at
		// gate time and be discarded for nothing: the false-fork race
		// behind "replica resets to zero on every switchover"
		// (2026-07-28). Cold start (adopted 0) still skips the gate.
		if prev := n.adopted.Load(); v.Term > prev {
			if prev > 0 {
				n.pendingGate.Store(v.Term)
			}

			n.adopted.CompareAndSwap(prev, v.Term) // conductor may race; terms only grow
		}

		// The rejoin gate: an armed term adoption must be verified against
		// the ledger's fork point before a single row is consumed.
		if gate := n.pendingGate.Load(); gate > 0 {
			if err := n.runGate(ctx, gate); err != nil {
				n.log.Warn("rejoin gate failed; will retry", "term", gate, "error", err)
				n.sleep(ctx, backoff)
				continue
			}

			n.pendingGate.CompareAndSwap(gate, 0)
		}

		n.repairMissingRows(ctx, primary)
		err = n.followOnce(ctx, primary)
		switch {
		case errors.Is(err, replication.ErrFenced):
			continue // rotation: re-resolve immediately
		case errors.Is(err, replication.ErrBootstrapRequired):
			if n.cfg.Bootstrap == nil {
				n.log.Warn("below the leader's retained WAL and no Bootstrapper configured (P10)", "primary", primary.ID)
				n.sleep(ctx, 2*backoff)
				continue
			}

			n.log.Info("below the leader's retained WAL — bootstrapping from blocks", "primary", primary.ID)
			start := time.Now()
			if berr := n.cfg.Bootstrap.Bootstrap(ctx, primary); berr != nil {
				n.log.Warn("bootstrap failed; will retry", "primary", primary.ID, "error", berr)
				n.sleep(ctx, 2*backoff)
				continue
			}

			n.log.Info("bootstrap complete — resuming follow", "primary", primary.ID, "took", time.Since(start).Round(time.Millisecond))
			// A pass that installed nothing means the leader named no block
			// this member lacks, and the next handshake will say "bootstrap
			// required" again: without a wait here that is ~1,500 manifest
			// requests a minute against the leader (HANDOFF-2026-09-20 item
			// 3, the S3-tier bootstrap defect's second half). Progress
			// resumes at once; no progress waits.
			if bb, ok := n.cfg.Bootstrap.(*BlockBootstrap); ok && bb.LastInstalled() == 0 {
				n.log.Warn("bootstrap installed nothing; waiting before the next handshake", "primary", primary.ID)
				n.sleep(ctx, 2*backoff)
			}
		case err != nil && ctx.Err() == nil:
			n.sleep(ctx, backoff)
		}
	}
}

// repairMissingRows asks the leader for rows that this member's blocks lack
// below their end (Engine.CheckRows). The follow loop would never ask: the
// heads of the two members are equal, or this one is only behind at the end.
// It asks each leader once in a term, and it never stops the follow loop.
func (n *Node) repairMissingRows(ctx context.Context, primary cluster.Instance) {
	boot, ok := n.cfg.Bootstrap.(*BlockBootstrap)
	names := n.eng.NamespacesMissingRows()
	if !ok || len(names) == 0 {
		n.repairedFrom = ""
		return
	}

	source := fmt.Sprintf("%s term %d", primary.ID, n.Term())
	if n.repairedFrom == source {
		return
	}

	installed, err := boot.Repair(ctx, primary)
	if err != nil {
		n.log.Warn("repair of missing rows failed; will retry", "primary", primary.ID, "error", err)
		return
	}

	n.repairedFrom = source
	n.log.Info("repair of missing rows done", "primary", primary.ID,
		"namespaces", len(names), "blocks_installed", installed, "namespaces_still_missing_rows", len(n.eng.NamespacesMissingRows()))
}

// runGate verifies this member's history against the fork point recorded
// for the term it is adopting: for every namespace in the ledger record,
// a head beyond the promoted candidate's written position is a FORKED
// SUFFIX — rows the new timeline never adopted — and must be reconciled
// before following (positional dedupe would otherwise preserve the garbage
// forever). Namespaces absent from the record are skipped: absence means
// either "candidate had nothing" or "capped marks" (D4-1), and truncating
// on ambiguity would destroy good data. A missing ledger row clears the
// gate — nothing recorded, nothing to verify against (v1).
func (n *Node) runGate(ctx context.Context, term int64) error {
	rec, err := n.dir.TermRecord(ctx, n.cfg.GroupID, term)
	if errors.Is(err, directory.ErrNotFound) {
		n.log.Warn("rejoin gate: no ledger record; adopting without verification", "term", term)
		return nil
	}

	if err != nil {
		return err
	}

	for ns, fork := range rec.PromotionMarks {
		head, err := n.eng.Head(ctx, ns)
		if err != nil {
			return fmt.Errorf("gate head %s: %w", ns, err)
		}

		if head <= fork.Written {
			continue
		}

		if n.cfg.Reconcile == nil {
			return fmt.Errorf("%w: %s holds [%d, %d) beyond fork %d (term %d)",
				ErrForkedNoReconciler, ns, fork.Written, head, fork.Written, term)
		}

		n.log.Warn("rejoin gate: forked suffix — reconciling",
			"namespace", ns, "fork", fork.Written, "head", head, "term", term)
		if err := n.cfg.Reconcile.Reconcile(ctx, ns, term, fork.Written, head); err != nil {
			return fmt.Errorf("gate reconcile %s: %w", ns, err)
		}
	}

	return nil
}

// followOnce dials the primary and follows ALL namespaces until fence,
// cancellation, or the watchdog notices the directory moved on.
func (n *Node) followOnce(ctx context.Context, primary cluster.Instance) error {
	dialOpts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, replication.DialOptions()...)
	conn, err := grpc.NewClient(primary.GRPCAddr, dialOpts...)
	if err != nil {
		return err
	}

	defer conn.Close()

	// Watchdog: bound FollowAll's transport patience with the directory's
	// answer. Cancel when primary.ID stops being the leader.
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		tick := time.NewTicker(n.cfg.HeartbeatInterval)
		defer tick.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-tick.C:
				v, err := n.dir.Group(wctx, n.cfg.GroupID)
				if err != nil {
					continue
				}

				if p, ok := v.Primary(); !ok || p.ID != primary.ID {
					cancel()
					return
				}
			}
		}
	}()

	// AHEAD-OF-LEADER check (cold-start fork detection without term
	// stamps): a follower can never legitimately be ahead of its live
	// leader — its extra rows are a forked suffix by definition (e.g. a
	// deposed leader that restarted, so the term-adoption gate never saw
	// the rotation). Compare our heads against the leader's digest and
	// reconcile any namespace where we are ahead, BEFORE consuming.
	if err := n.reconcileAheadOfLeader(wctx, conn); err != nil {
		return err
	}

	cli := replication.NewFeedClient(conn, n.eng, n.cfg.InstanceID, replication.ClientOptions{Skip: n.skipDeleted}, n.log)
	return cli.FollowAll(wctx, n.cfg.FollowPoll)
}

// reconcileAheadOfLeader fetches the leader's namespace digest and hands
// every namespace where OUR head exceeds the leader's to the Reconciler
// (fork = the leader's head). Without a Reconciler it logs loudly and
// leaves the namespace alone — divergence must never be silent.
func (n *Node) reconcileAheadOfLeader(ctx context.Context, conn grpc.ClientConnInterface) error {
	digest, err := replicafeedpb.NewReplicaFeedClient(conn).Namespaces(ctx, &replicafeedpb.NamespacesRequest{})
	if err != nil {
		return err
	}

	for _, nh := range digest.Namespaces {
		if n.skipDeleted(nh.Namespace) {
			continue
		}

		own, err := n.eng.Head(ctx, nh.Namespace)
		if err != nil || own <= nh.Head {
			continue
		}

		if n.cfg.Reconcile == nil {
			n.log.Error("AHEAD OF LEADER and no Reconciler — namespace diverged and will not converge",
				"namespace", nh.Namespace, "own", own, "leader", nh.Head)
			continue
		}

		n.log.Warn("ahead of leader — reconciling forked suffix",
			"namespace", nh.Namespace, "own", own, "leader", nh.Head)
		if err := n.cfg.Reconcile.Reconcile(ctx, nh.Namespace, n.Term(), nh.Head, own); err != nil {
			return err
		}
	}

	return nil
}

// sleep waits without outliving the context.
func (n *Node) sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// ─── switchover (D4-11 as a method) ─────────────────────────────────────────

// ErrNotPrimary rejects a switchover on a node that is not leading.
var ErrNotPrimary = errors.New("node: switchover requires an OPEN primary")

// Switchover hands leadership to candidateID with ZERO loss, by
// construction: close the door and wait out in-flight (DRAINING precision),
// drain the feed to mark-equality for the candidate, then ask the directory
// to promote. A refused promotion reopens the door — a failed switchover
// degrades to "nothing happened", never to "no primary". On success the
// demotion is enacted immediately (not on the next heartbeat).
func (n *Node) Switchover(ctx context.Context, candidateID string) error {
	if n.Role() != RolePrimary || n.door.State() != door.Open {
		return ErrNotPrimary
	}

	v, err := n.dir.Group(ctx, n.cfg.GroupID)
	if err != nil {
		return fmt.Errorf("node: switchover resolve: %w", err)
	}

	var cand *cluster.Instance
	for i := range v.Instances {
		if v.Instances[i].ID == candidateID {
			cand = &v.Instances[i]
		}
	}

	if cand == nil || cand.Role != cluster.RoleReplica || cand.Status != cluster.InstanceActive {
		return fmt.Errorf("node: switchover candidate %s is not a live replica: %w", candidateID, directory.ErrPromotionRefused)
	}

	target := &door.Target{Instance: cand.ID, BaseURL: cand.BaseURL, GRPCAddr: cand.GRPCAddr, Term: v.Term + 1}

	// 1+2. Door closes; in-flight writes are WAITED OUT (P4 DRAINING
	// precision) — after this returns nothing new lands on our log.
	if err := n.door.CloseAndDrain(ctx, *target); err != nil {
		n.endAbortedSwitchover(ctx, target, false) // drain never completed: abort
		return fmt.Errorf("node: switchover drain: %w", err)
	}

	// 3. Feed-drain: the candidate must provably hold EVERY row. Proof
	// comes from either of two sources per namespace — the live feed mark
	// (namespaces the candidate is actively streaming) or the candidate's
	// own head from ITS feed digest (namespaces it was already caught up
	// on, where no stream — and so no mark — exists).
	if err := n.drainTo(ctx, coord.Member(candidateID), cand.GRPCAddr); err != nil {
		n.endAbortedSwitchover(ctx, target, false)
		return fmt.Errorf("node: switchover feed-drain: %w", err)
	}

	// 4. Capture the TRUE fork positions — the exact heads the drain just
	// verified. These go into the ledger so followers' rejoin gates
	// compare against reality; the default (the candidate's heartbeat
	// marks) lags by up to a heartbeat and produces PHANTOM forks that
	// discard-rebuild entire namespaces for nothing.
	forkPositions := map[string]cluster.Marks{}
	if namespaces, err := n.eng.ListNamespaces(ctx); err == nil {
		for _, ns := range namespaces {
			if head, err := n.eng.Head(ctx, ns); err == nil {
				forkPositions[ns] = cluster.Marks{Heard: head, Written: head}
			}
		}
	}

	// 5. The directory CAS. Refusal = nothing happened.
	term, err := n.dir.Promote(ctx, n.cfg.GroupID, candidateID, "switchover from "+n.cfg.InstanceID, forkPositions)
	if err != nil {
		// Not "nothing happened": the CAS may have committed and only its
		// response been lost (STAB-REP-3). The directory, not this error,
		// says whether we still lead.
		n.endAbortedSwitchover(ctx, target, true)
		return err
	}

	// 5. Enact our own demotion NOW (the ack would also get there, later).
	target.Term = term
	n.send(ctx, event{kind: evDeposed, term: term, target: target})
	return nil
}

// endAbortedSwitchover decides how an aborted switchover leaves the door.
// Every abort path used to call door.Open() unconditionally, and that is
// wrong twice over: leadership may have moved while we drained (the
// directory promoted someone else — reopening makes a FOLLOWER with an open
// write door, split brain, STAB-REP-2), and a failed Promote may have
// COMMITTED with only its response lost (the old leader keeps acking rows
// that the next beat's demotion archives, STAB-REP-3). So the directory
// decides, never the error:
//
//   - it still shows this instance PRIMARY at our term, and the lease is
//     valid: resume — reopen;
//   - we ISSUED the CAS (casIssued) and it shows our candidate PRIMARY at
//     the term we asked for: the CAS committed — take the same clean,
//     gateless handoff the success path takes (our head is its fork
//     point). A move seen on a DRAIN abort is not ours, whoever it names:
//     its fork point is not our head, so it goes through the ack and the
//     rejoin gate like any other deposal;
//   - anything else (someone else leads, no primary, a term we don't know,
//     the directory unreadable, the lease expired): SELF-FENCE. Writers are
//     refused with ReResolve and the next heartbeat ack resolves blip vs
//     deposal, exactly as D4-12 does for a silent directory. A closed door
//     for one heartbeat is the price; an open one on a follower is the
//     defect.
func (n *Node) endAbortedSwitchover(ctx context.Context, target *door.Target, casIssued bool) {
	// The abort is often the CONTEXT ending (a drain deadline), so the
	// directory is read under a fresh bound, not the dead one.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	v, err := n.dir.Group(readCtx, n.cfg.GroupID)
	if err != nil {
		n.log.Warn("switchover aborted with the directory unreadable — self-fencing until the next ack",
			"instance", n.cfg.InstanceID, "term", n.Term(), "error", err)
		n.door.SelfFence()
		return
	}

	var leader *cluster.Instance
	for i := range v.Instances {
		if v.Instances[i].Role == cluster.RolePrimary && v.Instances[i].Status == cluster.InstanceActive {
			leader = &v.Instances[i]
		}
	}

	switch {
	case leader != nil && leader.ID == n.cfg.InstanceID && v.Term == n.Term() && n.auth.Valid():
		n.log.Info("switchover aborted — still leading, resuming", "instance", n.cfg.InstanceID, "term", v.Term)
		n.door.Open()

	case casIssued && leader != nil && leader.ID == target.Instance && v.Term == target.Term:
		n.log.Warn("switchover promote answered an error but the directory shows the candidate leading — handing off",
			"instance", n.cfg.InstanceID, "successor", leader.ID, "term", v.Term)
		// Under the same bound as the read: the abort's own ctx is often
		// already dead, and send selects on ctx.Done — a dropped deposal
		// here would leave the door closed until the next ack turns this
		// clean handoff into a gated rejoin.
		n.send(readCtx, event{kind: evDeposed, term: v.Term, target: target})

	default:
		who := "nobody"
		if leader != nil {
			who = leader.ID
		}
		n.log.Warn("switchover aborted and the directory no longer shows us leading — self-fencing until the next ack",
			"instance", n.cfg.InstanceID, "our_term", n.Term(), "directory_term", v.Term, "leader", who, "lease_valid", n.auth.Valid())
		n.door.SelfFence()
	}
}

// drainTo waits until the candidate provably holds every row we hold, on
// every namespace (bounded by ctx). candidateFeed is the candidate's own
// feed address — its digest supplies heads for namespaces with no active
// stream (already caught up => no mark to wait for).
func (n *Node) drainTo(ctx context.Context, member coord.Member, candidateFeed string) error {
	dialOpts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, replication.DialOptions()...)
	conn, err := grpc.NewClient(candidateFeed, dialOpts...)
	if err != nil {
		return err
	}

	defer conn.Close()
	digest := replicafeedpb.NewReplicaFeedClient(conn)

	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		equal, err := n.candidateHolds(ctx, member, digest)
		if err != nil {
			return err
		}

		if equal {
			return nil
		}

		n.sleep(ctx, 10*time.Millisecond)
	}
}

// candidateHolds reports whether the candidate has confirmed every row we
// hold: per namespace, EITHER its live feed mark reaches our head, OR its
// own digest head does (caught-up namespaces carry no stream, so no mark).
func (n *Node) candidateHolds(ctx context.Context, member coord.Member, digest replicafeedpb.ReplicaFeedClient) (bool, error) {
	namespaces, err := n.eng.ListNamespaces(ctx)
	if err != nil {
		return false, err
	}

	// One digest fetch per pass: the candidate's actual heads.
	candidateHeads := map[string]int64{}
	if resp, err := digest.Namespaces(ctx, &replicafeedpb.NamespacesRequest{}); err == nil {
		for _, nh := range resp.Namespaces {
			candidateHeads[nh.Namespace] = nh.Head
		}
	}

	for _, ns := range namespaces {
		head, err := n.eng.Head(ctx, ns)
		if err != nil {
			return false, err
		}

		if head == 0 {
			continue
		}

		if mark, ok := n.feed.Mark(ns, member); ok && mark >= head {
			continue
		}

		if candidateHeads[ns] >= head {
			continue
		}

		return false, nil
	}

	return true, nil
}
