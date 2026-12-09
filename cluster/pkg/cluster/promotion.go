package cluster

import "sort"

// ─── D4-13: the promotion freshness floor (RFC-0005 §14, 2026-09-19) ───────
//
// The reaper's promotion pass (postgres.ReapInstances) used to rank a
// leaderless group's ACTIVE replicas only against EACH OTHER
// (written_total DESC) and never against what the dead primary itself had
// last reported. On a kind drill an EMPTY replica was promoted this way
// and answered `200 total_rows: 0` for a 72,000-row namespace. The two
// pure functions below are the fix's core: given the group's instances,
// find the primary to compare against (ReferencePrimary) and decide
// whether a candidate holds enough to be trusted with the role
// (FloorShortfall). Both are DB-free so the decision is unit-testable
// without Postgres; postgres.ReapInstances and the group-view API handler
// both call them against the SAME InstancesByGroup result, so the
// background sweep's decision and what an operator sees on the console
// can never disagree.

// ReferencePrimary finds, among a group's instances, the row that most
// recently held PRIMARY role — the promotion floor's reference point.
// "Most recent" matters because the schema's unique live-primary index
// (uq_instance_primary, cluster/pkg/postgres/schema.sql) only forbids two
// LIVE primaries; nothing stops two DEAD role=PRIMARY rows coexisting for
// one group (an operator's recovery tool re-seeding the group's first
// primary directly through the register-instance route, bypassing
// Promote, while an earlier primary's dead row is still on file). Ties are
// broken by LastHeartbeat DESC, then ID ascending for determinism: the
// row that was heartbeating more recently was the one actually leading
// more recently, and last_heartbeat is the one clock every such row is
// guaranteed to carry.
//
// lastPromoted is the FALLBACK, and it is not cosmetic: a member's own
// re-registration REWRITES its role to REPLICA (node/node.go's register,
// via RegisterInstance's upsert), so a crashed primary whose process
// restarts erases the group's only PRIMARY-role row — the floor would go
// vacuous at exactly the moment it is protecting a group. The group's
// term ledger still names the instance it last promoted, and that name
// survives any role churn, so when no PRIMARY-role row is on file the
// instance with that ID is the reference (postgres.lastPromotedInstance
// reads it; "" means no ledger row, e.g. a group whose first primary was
// raw-registered). A PRIMARY-role row always WINS over it: a promotion
// demotes every other primary row in the group in the same transaction,
// so a row still holding the role is by construction at least as recent
// as anything the ledger names.
//
// found=false means the roster remembers no primary at all — no
// PRIMARY-role row, no registered row for the last-promoted instance, and
// no row holding a primary's kept position (deregistered, or the group
// genuinely never had a primary). Callers
// must not treat this the same as "primary registered but never
// heartbeated" (Marks nil/empty, handled by FloorShortfall below): both
// leave the floor vacuous, but found=false can mean information was
// LOST, not merely never produced, and should be surfaced distinctly.
func ReferencePrimary(instances []Instance, lastPromoted string) (primary Instance, found bool) {
	for _, in := range instances {
		if in.Role != RolePrimary {
			continue
		}

		switch {
		case !found:
			primary, found = in, true
		case in.LastHeartbeat.After(primary.LastHeartbeat):
			primary = in
		case in.LastHeartbeat.Equal(primary.LastHeartbeat) && in.ID < primary.ID:
			primary = in
		}
	}

	if found {
		return primary, true
	}

	for _, in := range instances {
		if lastPromoted != "" && in.ID == lastPromoted {
			return in, true
		}
	}

	// Last source: a row carrying a KEPT position that it reported while
	// it held PRIMARY role (Instance.PositionKeptRole). That is the same
	// member the two sources above look for, reached without either — the
	// group's first primary may have been seeded through the
	// register-instance route and so was never installed by Promote,
	// leaving no ledger row to name it once its own re-registration
	// rewrote its role. Most recent by LastHeartbeat, ID ascending to
	// break a tie, exactly as the PRIMARY-role scan above.
	for _, in := range instances {
		if in.PositionKeptRole != RolePrimary {
			continue
		}

		switch {
		case !found:
			primary, found = in, true
		case in.LastHeartbeat.After(primary.LastHeartbeat):
			primary = in
		case in.LastHeartbeat.Equal(primary.LastHeartbeat) && in.ID < primary.ID:
			primary = in
		}
	}

	return primary, found
}

// HeldMarks folds the positions a DRAINED leader verified the candidate
// holds (Promote's forkPositions — node/loops.go's Switchover captures
// them from its own engine heads after drainTo/candidateHolds proved the
// candidate reached every one of them) into the candidate's last REPORTED
// heartbeat marks, taking the higher WRITTEN per namespace.
//
// Without this, a graceful switchover trips the floor for a reason that is
// not real: both sides' marks_json are up to one heartbeat old, so under
// any write load the candidate's LAST REPORTED position is behind the
// live leader's LAST REPORTED position at the instant of the promotion —
// even though the drain has just proven the candidate holds every row the
// leader holds. Comparing against the proven positions instead makes the
// floor say what the drain proved. proven == nil (the failover path,
// where nobody drained anything) returns reported unchanged.
func HeldMarks(reported, proven map[string]Marks) map[string]Marks {
	if len(proven) == 0 {
		return reported
	}

	held := make(map[string]Marks, len(reported)+len(proven))
	for ns, m := range reported {
		held[ns] = m
	}

	for ns, m := range proven {
		if cur, ok := held[ns]; ok && cur.Written >= m.Written {
			continue
		}

		held[ns] = m
	}

	return held
}

// FloorShortfall reports the first namespace (in the primary's marks,
// sorted by name for a deterministic answer) where candidateMarks falls
// short of primaryMarks — the promotion freshness floor. ok=true means
// the candidate QUALIFIES: for every namespace the primary reported, the
// candidate's WRITTEN mark is at least as far along.
//
// Compares WRITTEN, never HEARD: coord.Marks's doc comment is explicit
// that WRITTEN is the durable position that "anchors floors, retention,
// and promotion choice," while HEARD is observability only. This is the
// same signal node/loops.go's candidateHolds already checks for a
// graceful switchover (there via feed marks / digest heads instead of
// heartbeat marks, because the drain runs against live state) — this
// function is the failover-path counterpart.
//
// A namespace present on the candidate but absent from the primary is
// IGNORED (extra data the candidate holds cannot cause loss). A namespace
// absent from the candidate but present on the primary reads as WRITTEN 0
// (the zero value), so it correctly disqualifies the candidate unless the
// primary itself reported 0 there. primaryMarks == nil or empty is
// vacuously satisfied by every candidate (ok=true, ns="") — the "fresh
// group, primary never heartbeated marks" edge case: there is nothing on
// file to protect against losing.
func FloorShortfall(primaryMarks, candidateMarks map[string]Marks) (ns string, primaryWritten, candidateWritten int64, ok bool) {
	namespaces := make([]string, 0, len(primaryMarks))
	for name := range primaryMarks {
		namespaces = append(namespaces, name)
	}

	sort.Strings(namespaces)

	for _, name := range namespaces {
		pm := primaryMarks[name]
		cm := candidateMarks[name] // zero value (Written 0) when absent
		if cm.Written < pm.Written {
			return name, pm.Written, cm.Written, false
		}
	}

	return "", 0, 0, true
}

// PromotionBlock is why a leaderless group's promotion pass found no
// qualifying candidate — the same facts postgres.ReapInstances' promotion
// pass computes for its own throttled log line and the group-view API
// handler computes fresh, per request, for the console (D4-13). It only
// applies when a reference primary with real marks exists and at least
// one ACTIVE REPLICA candidate exists but none clears FloorShortfall; a
// vacuous floor or an outright absence of any candidate is never
// represented by this type (nil is "not blocked").
type PromotionBlock struct {
	BestCandidate    string `json:"best_candidate"`
	Namespace        string `json:"namespace"`
	PrimaryWritten   int64  `json:"primary_written"`
	CandidateWritten int64  `json:"candidate_written"`
}

// SameCause reports whether two blocks are the same standing situation —
// the same candidate short on the same namespace — REGARDLESS of the row
// counts. The counts are what MOVES: a blocked replica that is catching
// up reports a higher written mark on every heartbeat, so a log throttle
// keyed on the whole struct would emit a line and a console event on
// EVERY sweep for as long as the catch-up takes (a replica an hour behind
// at a 10s sweep: ~360 warnings for one incident), which is the flood the
// throttle exists to prevent. The numbers still ride the line that is
// emitted, and the console reads them live from the group view.
func (b PromotionBlock) SameCause(other PromotionBlock) bool {
	return b.BestCandidate == other.BestCandidate && b.Namespace == other.Namespace
}
