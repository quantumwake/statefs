// pendingdeletes.go — RFC-0029 (SR-48), the directory's HTTP side of "a
// delete that finishes": the store port, the signed list the settings pull
// carries, the heartbeat's confirmation, and the operator's release route.
// The write path itself (a skipped member becoming a row) is
// tearDownNamespace in namespaces.go.
//
// Every piece here is OFF unless the directory has BOTH the store and a
// ticket signer (pendingDeletesEnabled): unsigned rows could never clear,
// and would wedge promotion (I-4) and re-pinning (I-6).
package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// PendingDeleteStore is the pending-delete surface the API serves. The
// Postgres Store satisfies it; nil = the feature is off and a skipped
// member is skipped as before (see pendingDeletesEnabled).
type PendingDeleteStore interface {
	// UnpinWithPendingDeletes is I-2's one call: a row for every member of
	// group nodeID (roster or departed) not in contacted + the group's
	// settings_version bump + the unpin, in one transaction. Answers the
	// members that still owe the delete; cluster.ErrDeleteRaced when the
	// group changed since the fan-out.
	UnpinWithPendingDeletes(ctx context.Context, namespace, nodeID string, contacted []string) ([]string, error)
	// ListPendingDeletes lists a group's rows; read AFTER the settings
	// version (RFC-0029 §6.4).
	ListPendingDeletes(ctx context.Context, nodeID string) ([]cluster.PendingDeleteRow, error)
	// ClearPendingDeletes removes the named rows of that instance only.
	ClearPendingDeletes(ctx context.Context, instanceID string, ids []string) (int, error)
	// PendingDeleteNamespaces names what an instance still owes.
	PendingDeleteNamespaces(ctx context.Context, instanceID string) ([]string, error)
	// ReleasePendingDeletes removes a member's rows and departed record,
	// quarantines, retires the instance id; *cluster.InstanceLiveError for
	// a member on the roster and not DEAD.
	ReleasePendingDeletes(ctx context.Context, nodeID, instanceID, reason string) (int, error)
}

// WithPendingDeletes enables pending deletes (RFC-0029). It takes effect
// only together with a ticket signer (WithIdentity).
func (s *Server) WithPendingDeletes(store PendingDeleteStore) *Server {
	s.pending = store
	return s
}

// signedPendingDeletes builds the settings answer's `deleted` list for a
// group (RFC-0029 §6.1 C3 step 2). It lists every row of the group, for
// any member (§12.2), and:
//   - drops, logs at Error and records an alarm event for any row whose
//     namespace currently has a live pin (I-8): a bug that wrote a row for
//     the wrong namespace then fails safe instead of deleting live data;
//   - signs each remaining entry FRESH on every answer, expiring
//     cluster.PendingDeleteTTL from now, bound to this group id (I-10).
//
// nil, nil when the feature is off or the group has no rows.
func (s *Server) signedPendingDeletes(ctx context.Context, group string) ([]cluster.PendingDelete, error) {
	if !s.pendingDeletesEnabled() {
		return nil, nil
	}

	rows, err := s.pending.ListPendingDeletes(ctx, group)
	if err != nil {
		return nil, err
	}

	expires := time.Now().Add(cluster.PendingDeleteTTL).Unix()
	pinned := map[string]bool{}
	var out []cluster.PendingDelete
	for _, row := range rows {
		live, known := pinned[row.Namespace]
		if !known {
			_, live, err = s.dir.Lookup(ctx, row.Namespace)
			if err != nil {
				return nil, err
			}

			pinned[row.Namespace] = live
		}

		if live {
			s.log.Error("pending delete for a pinned namespace left out of the settings answer (I-8)",
				"group", group, "namespace", row.Namespace, "instance", row.Instance, "pending_id", row.ID)
			s.RecordEvent("error", group, "pending-delete-alarm",
				"pending delete row for pinned namespace "+row.Namespace+" (member "+row.Instance+") was NOT served; investigate and release it")
			continue
		}

		sig, err := ticket.SignPendingDelete(ctx, s.ticketSigner, group, row.Namespace, row.ID, expires)
		if err != nil {
			return nil, err
		}

		out = append(out, cluster.PendingDelete{
			Namespace: row.Namespace, PendingID: row.ID, ExpiresAt: expires, Sig: sig,
		})
	}

	return out, nil
}

// clearConfirmedDeletes applies a heartbeat's deletes_applied (I-3/C3
// step 4): the rows (id, this instance) go. A failure is logged and never
// fails the heartbeat; the member re-sends the ids on its next beat
// (node.deletesApplied lists every id it still holds).
func (s *Server) clearConfirmedDeletes(ctx context.Context, group, instanceID string, ids []string) {
	if s.pending == nil || len(ids) == 0 {
		return
	}

	if _, err := s.pending.ClearPendingDeletes(ctx, instanceID, ids); err != nil {
		s.log.Error("clearing confirmed pending deletes failed — member will re-send",
			"node_id", group, "instance_id", instanceID, "error", err)
	}
}

// refuseUnappliedDeletes answers 409 when the candidate still owes a
// delete (I-4), reporting whether it did. handlePromote asks it BEFORE
// invoking a leader's switchover so a drain is never started for a
// promotion the store would refuse; the store's own in-transaction check
// stays the authority.
func (s *Server) refuseUnappliedDeletes(w http.ResponseWriter, r *http.Request, candidate string) bool {
	if s.pending == nil {
		return false
	}

	owed, err := s.pending.PendingDeleteNamespaces(r.Context(), candidate)
	if err != nil {
		s.log.Warn("pending delete pre-check failed; the store's own check decides", "candidate", candidate, "error", err)
		return false
	}

	if len(owed) == 0 {
		return false
	}

	writeError(w, http.StatusConflict, (&cluster.UnappliedDeletesError{Instance: candidate, Namespaces: owed}).Error())
	return true
}

// handleReleasePendingDeletes: DELETE
// /api/v1/cluster/groups/{id}/members/{instance}/pending-deletes — the
// operator's release for a member that is gone for good (RFC-0029 §7). It
// removes that member's rows ONLY, never data, ends its departed record,
// quarantines each namespace whose last row went, and RETIRES the instance
// id: a later registration under it is refused, so a disk that was not
// really lost cannot return without its rows and be promoted. A member on
// the roster and not DEAD is refused 409: it clears its own rows on its
// next pull, and retiring it would lock out a running id. An instance
// known only under ANOTHER group is refused 409 ("m3 belongs to group g2")
// and nothing changes. Gated like the
// other owner-plane destructive group routes' strongest door, the cluster
// credential or a seat holding manage (authorizeClusterScope with
// CapManage), never the write-or-manage floor.
func (s *Server) handleReleasePendingDeletes(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.authorizeClusterScope(w, r, auth.CapManage); !ok {
		return
	}

	if s.pending == nil {
		writeError(w, http.StatusServiceUnavailable, "pending deletes not enabled")
		return
	}

	group, instance := r.PathValue("id"), r.PathValue("instance")
	released, err := s.pending.ReleasePendingDeletes(r.Context(), group, instance, "operator release")
	if errors.Is(err, cluster.ErrInstanceLive) || errors.Is(err, cluster.ErrInstanceOtherGroup) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.RecordEvent("warn", group, "pending-delete-release",
		"released "+strconv.Itoa(released)+" pending delete(s) of "+instance+" and retired its instance id; no data was touched")
	s.log.Warn("pending deletes released, instance retired", "group", group, "instance", instance, "released", released)
	writeJSON(w, http.StatusOK, map[string]any{"released": released, "retired": instance})
}

// writeRegisterRefusal answers a registration the store refused as a
// released instance id, reporting whether it was that case.
func writeRegisterRefusal(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, cluster.ErrInstanceRetired) {
		return false
	}

	writeError(w, http.StatusForbidden, "this instance id was released by the operator and may not register again; use a new instance id")
	return true
}
