// The member side of pending deletes (RFC-0029, security ledger SR-48):
// verify the directory's signed list of namespaces the owner deleted while
// this member was away, delete them, confirm them on the next heartbeat,
// and keep them from being installed again from a leader's digest. The
// settings pull (settings.go) is the ONE caller; applyPendingDeletes is
// the single writer of this state, the same way applySettings is for
// cordon and durability.
package node

import (
	"context"
	"crypto/ed25519"
	"sort"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// DefaultPendingDeleteMax is the most pending deletes one settings answer
// may carry before the member holds them for an operator (I-9).
const DefaultPendingDeleteMax = 25

// Why an answer applies no new pending delete, as Status reports it.
const (
	holdNoKey   = "no key"   // no ticket verify key to check signatures with
	holdClock   = "clock"    // no directory clock, or ours is beyond skew of it
	holdOverCap = "over cap" // more verified entries than PendingDeleteMax (I-9)
)

// pendingDeleteState is what the member keeps between pulls, under
// settingsMu. The install guard is NOT here: it lives in Node.deleteGuard,
// an atomic snapshot, because the follow loop reads it on every digest
// pass and every applied batch, and must never wait on a pull.
//
//	applied  pending_id -> namespace for each DeleteNamespace that returned
//	         nil and that the last answer still lists; the next heartbeat
//	         confirms them (I-3). Keyed with its namespace so an id that
//	         ever came back naming another namespace is deleted, not
//	         confirmed on the strength of the first one.
//	held     entries in the last answer applied to nothing new.
//	reason   why they were held (holdNoKey, holdClock, holdOverCap), or
//	         empty; a change of reason is logged once.
//	refused  entries in the last answer whose signature failed or whose
//	         expiry had passed.
type pendingDeleteState struct {
	applied map[string]string
	held    int
	reason  string
	refused int
}

// applyPendingDeletes handles settings.Deleted before anything else in the
// answer. It deletes only entries whose signature verifies under the
// directory's ticket key and whose expiry has not passed (I-10). It
// applies none new without a key, while the member's clock is not known
// to be within skew of the directory's (I-10), or when more
// than PendingDeleteMax distinct namespaces are listed (I-9). It records a
// pending_id only after DeleteNamespace returned nil for it (I-3). A
// failed delete is logged and left out, so the next pull retries it.
// applied is rebuilt from this answer alone: an id the directory has
// cleared drops out of the heartbeat on the next pull, while one applied
// earlier and still listed keeps being confirmed even when this answer
// applies nothing new — that delete really happened, so its row should
// clear rather than wait for an operator.
func (n *Node) applyPendingDeletes(ctx context.Context, entries []cluster.PendingDelete) {
	valid, refused := n.verifyPendingDeletes(entries)

	// Guard BEFORE deleting (I-5): a bootstrap pass or follow stream that
	// checks after this line cannot reinstall what the loop below removes.
	n.setDeleteGuard(valid)

	reason, held := n.pendingDeleteHold(entries, valid)
	n.heldForClock.Store(reason == holdClock)

	toApply := valid
	if reason != "" {
		toApply = nil
	}

	n.settingsMu.Lock()
	known, lastReason := n.deletes.applied, n.deletes.reason
	n.settingsMu.Unlock()

	if reason != "" && reason != lastReason {
		n.log.Warn("settings pull: pending deletes held — applying none new, waiting for an operator or the clock",
			"reason", reason, "listed", len(entries), "verified", len(valid), "max", n.cfg.PendingDeleteMax)
	}

	// Previously applied ∩ listed: confirmed whatever this answer applies.
	applied := make(map[string]string, len(entries))
	for _, entry := range entries {
		if ns, done := known[entry.PendingID]; done && ns == entry.Namespace {
			applied[entry.PendingID] = entry.Namespace
		}
	}

	// No lock is held across DeleteNamespace: a slow delete stalls only
	// this pull, never Status, CORS or the heartbeat.
	for _, entry := range toApply {
		if ns, done := applied[entry.PendingID]; done && ns == entry.Namespace {
			continue
		}

		if err := n.eng.DeleteNamespace(ctx, entry.Namespace); err != nil {
			n.log.Warn("settings pull: pending delete failed — will retry on the next pull",
				"namespace", entry.Namespace, "pending_id", entry.PendingID, "error", err)
			continue
		}

		n.log.Info("settings pull: pending delete applied", "namespace", entry.Namespace, "pending_id", entry.PendingID)
		applied[entry.PendingID] = entry.Namespace
	}

	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()
	n.deletes = pendingDeleteState{applied: applied, held: held, reason: reason, refused: refused}
}

// pendingDeleteHold answers why this answer applies nothing new, and how
// many entries that holds; empty and 0 when it may apply. No key holds
// every listed entry; the clock and the cap hold the verified ones.
func (n *Node) pendingDeleteHold(entries, valid []cluster.PendingDelete) (reason string, held int) {
	switch {
	case len(entries) > 0 && len(n.cfg.PendingDeleteKey) != ed25519.PublicKeySize:
		return holdNoKey, len(entries)
	case len(valid) > 0 && !n.directoryClockInBound():
		return holdClock, len(valid)
	case distinctNamespaces(valid) > n.cfg.PendingDeleteMax:
		return holdOverCap, len(valid)
	}

	return "", 0
}

// distinctNamespaces counts the namespaces entries name. The answer lists
// one row per (namespace, member still owing it), so three members down
// during a 9-namespace delete is 27 entries but 9 namespaces; the cap
// (I-9) bounds how many namespaces one pull may remove, not how many
// members are behind.
func distinctNamespaces(entries []cluster.PendingDelete) int {
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		seen[entry.Namespace] = struct{}{}
	}

	return len(seen)
}

// recordDirectoryClock keeps the clock offset the latest heartbeat ack
// carries (local minus directory, seconds; nil when the ack has no clock,
// an older directory). The member's first settings pull runs before its
// first ack, so a pull held on the clock is kicked again by the ack that
// brings the clock into bound.
func (n *Node) recordDirectoryClock(ack cluster.HeartbeatAck) {
	if ack.DirectoryUnix == 0 {
		n.directoryOffset.Store(nil)
		return
	}

	offset := n.now().Unix() - ack.DirectoryUnix
	n.directoryOffset.Store(&offset)

	if n.directoryClockInBound() && n.heldForClock.CompareAndSwap(true, false) {
		n.kickSettings()
	}
}

// directoryClockInBound reports whether the latest ack put this member's
// clock within ticket.DefaultSkew of the directory's, either way.
func (n *Node) directoryClockInBound() bool {
	offset := n.directoryOffset.Load()
	if offset == nil {
		return false
	}

	// Two comparisons, not an abs: -math.MinInt64 is MinInt64 again, which
	// a lying ack could use to read as "in bound".
	skew := int64(ticket.DefaultSkew / time.Second)
	return *offset >= -skew && *offset <= skew
}

// verifyPendingDeletes splits entries into those whose signature verifies
// under the directory's ticket key and whose expiry has not passed, and a
// count of those that fail either check. An expiry is honoured up to
// ticket.DefaultSkew late, the clock drift tickets already allow. With no
// key every entry is unverifiable; the caller reports those as held, not
// refused, since nothing was wrong with them.
func (n *Node) verifyPendingDeletes(entries []cluster.PendingDelete) (valid []cluster.PendingDelete, refused int) {
	key := n.cfg.PendingDeleteKey
	if len(key) != ed25519.PublicKeySize {
		return nil, 0
	}

	oldest := n.now().Add(-ticket.DefaultSkew).Unix()
	for _, entry := range entries {
		if !ticket.VerifyPendingDelete(key, n.cfg.GroupID, entry.Namespace, entry.PendingID, entry.ExpiresAt, entry.Sig) {
			n.log.Warn("settings pull: pending delete refused — signature does not verify",
				"namespace", entry.Namespace, "pending_id", entry.PendingID)
			refused++
			continue
		}

		if entry.ExpiresAt < oldest {
			n.log.Warn("settings pull: pending delete refused — expired (a replayed answer?)",
				"namespace", entry.Namespace, "pending_id", entry.PendingID,
				"expires_at", time.Unix(entry.ExpiresAt, 0).UTC())
			refused++
			continue
		}

		valid = append(valid, entry)
	}

	return valid, refused
}

// setDeleteGuard publishes the install guard (I-5): every namespace in the
// last VERIFIED answer, applied or held. A namespace that left the guard
// forgets its skip log line, so a later delete of the same name logs again.
func (n *Node) setDeleteGuard(valid []cluster.PendingDelete) {
	guard := make(map[string]struct{}, len(valid))
	for _, entry := range valid {
		guard[entry.Namespace] = struct{}{}
	}

	n.deleteGuard.Store(&guard)

	n.guardLogged.Range(func(namespace, _ any) bool {
		if _, still := guard[namespace.(string)]; !still {
			n.guardLogged.Delete(namespace)
		}

		return true
	})
}

// deletesApplied answers the pending_ids to confirm on the next heartbeat,
// sorted so the beat is deterministic.
func (n *Node) deletesApplied() []string {
	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()

	if len(n.deletes.applied) == 0 {
		return nil
	}

	ids := make([]string, 0, len(n.deletes.applied))
	for id := range n.deletes.applied {
		ids = append(ids, id)
	}

	sort.Strings(ids)
	return ids
}

// skipDeleted is the install guard (RFC-0029 C3 step 6, I-5): true for a
// namespace listed in the last verified answer, so Bootstrap and the
// follow loop do not install it from a digest. Lock-free (one atomic
// load), and false before the first pull. It logs once per namespace,
// not on every pass.
func (n *Node) skipDeleted(namespace string) bool {
	guard := n.deleteGuard.Load()
	if guard == nil {
		return false
	}

	if _, guarded := (*guard)[namespace]; !guarded {
		return false
	}

	if _, logged := n.guardLogged.LoadOrStore(namespace, struct{}{}); !logged {
		n.log.Warn("skipping namespace listed as a pending delete — not installing it from the leader", "namespace", namespace)
	}

	return true
}

// pendingDeleteHoldReason answers why the last answer was held, or empty.
func (n *Node) pendingDeleteHoldReason() string {
	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()
	return n.deletes.reason
}

// pendingDeleteStatus answers the counts Status reports.
func (n *Node) pendingDeleteStatus() (applied, held, refused int) {
	n.settingsMu.Lock()
	defer n.settingsMu.Unlock()
	return len(n.deletes.applied), n.deletes.held, n.deletes.refused
}
