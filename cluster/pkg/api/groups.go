package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// InstanceStore is the replication-group surface the API serves (P4): the
// group view, manual promotion (D4-11 entry point), and instance
// register/heartbeat for group members. The Postgres Store satisfies it;
// nil = deployment without group support (endpoints answer 503).
type InstanceStore interface {
	cluster.InstanceDirectory // PrimaryOf + CurrentTerm (the routing half)

	RegisterInstance(ctx context.Context, in cluster.Instance) error
	// HeartbeatInstance's second return is the DIRECTORY's own observation,
	// never sent to the member (RFC-0020 amendment §14): the instance's
	// group, which a console event a report earns is filed under, and the
	// instance's PREVIOUS resources_json from the SAME atomic statement
	// that stores the new one (finding 6) -- nil on the instance's
	// first-ever heartbeat, or when the previous report carried no
	// resources block. handleInstanceHeartbeat compares it against this
	// report to detect a memory_oom_kills / memory_oom_events RISE,
	// against the shared row rather than an in-memory baseline, so two
	// directory replicas comparing the same instance never each detect
	// their own independent "first" rise for the same increase.
	HeartbeatInstance(ctx context.Context, instanceID string, hb cluster.Heartbeat) (cluster.HeartbeatAck, cluster.HeartbeatObservation, error)
	// RecordAppends stamps delta 14's activity signal (RFC-0018 §11) on
	// the pins nodeID owns: head and last_append_at, monotone, idempotent,
	// never touched by a rejected or stale heartbeat (handleInstanceHeartbeat
	// calls it only after HeartbeatInstance itself succeeds). role is the
	// reporting instance's OWN role (review finding 4, 2026-09-14): only a
	// report from the group's PRIMARY may lower a stale stored head (a
	// repin or a fork-truncating failover); a replica's lower report is
	// always ignored. handleInstanceHeartbeat already has this from the
	// same HeartbeatInstance call's ack — no extra plumbing needed.
	RecordAppends(ctx context.Context, nodeID string, role cluster.Role, appended map[string]int64, at time.Time) error
	// UpsertNamespaceMemberState applies one heartbeat's Updates batch
	// (RFC-0024, the generalization of the MarksCap-64 detail cap): one
	// set-based upsert into statefs_cluster_namespace_member_state. Its
	// error decides HeartbeatAck.UpdatesApplied, which is what a member
	// advances its own baseline on — so an apply that failed makes the
	// member re-send, rather than going quiet about namespaces the
	// directory never stored (see handleInstanceHeartbeat).
	UpsertNamespaceMemberState(ctx context.Context, instanceID string, updates []cluster.NamespaceUpdate, at time.Time) error
	InstancesByGroup(ctx context.Context, nodeID string) ([]cluster.Instance, error)

	// InstancesByGroupLite is InstancesByGroup without the per-namespace
	// overlay (Marks/Sizes/Indexes nil): for readers that keep only the
	// rows' scalars — the console's two-second group view when a live
	// primary exists (PERF-2).
	InstancesByGroupLite(ctx context.Context, nodeID string) ([]cluster.Instance, error)

	// PrimaryOfLite is PrimaryOf without the per-namespace overlay: for
	// the route/resolve answer and the switchover verb, which keep only
	// the primary's scalars (PERF-1). Readers of the primary's Sizes or
	// Marks keep PrimaryOf.
	PrimaryOfLite(ctx context.Context, nodeID string) (cluster.Instance, bool, error)
	// InstancesForNamespace lists a group's members with their progress on
	// ONE namespace and nothing about any other. The route answer's
	// replica list is built from it rather than from InstancesByGroup: a
	// route is resolved by every session, and InstancesByGroup merges the
	// whole group's per-namespace state onto every member. See the store's
	// own doc comment.
	InstancesForNamespace(ctx context.Context, nodeID, namespace string) ([]cluster.Instance, error)
	Promote(ctx context.Context, nodeID, candidateID, reason string) (int64, error)
	PromoteWithFork(ctx context.Context, nodeID, candidateID, reason string, forkPositions map[string]cluster.Marks) (int64, error)
	TermRecordOf(ctx context.Context, nodeID string, term int64) (cluster.TermRecord, error)
	TermRecords(ctx context.Context, nodeID string, limit int) ([]cluster.TermRecord, error)
	DeregisterInstance(ctx context.Context, instanceID string) (bool, error)
}

// WithInstances enables the replication-group endpoints.
func (s *Server) WithInstances(store InstanceStore) *Server {
	s.instances = store
	return s
}

// groupsEnabled answers 503 when the deployment has no instance store.
func (s *Server) groupsEnabled(w http.ResponseWriter) bool {
	if s.instances == nil {
		writeError(w, http.StatusServiceUnavailable, "replication groups not enabled")
		return false
	}

	return true
}

// GroupView is the UI's picture of one replication group.
type GroupView struct {
	NodeID    string             `json:"node_id"`
	Term      int64              `json:"term"`
	Instances []cluster.Instance `json:"instances"`
	// PromotionBlocked is set when the group has no live primary and no
	// candidate clears D4-13's promotion freshness floor (RFC-0005 §14) —
	// nil whenever the group has a live primary, has no viable candidate at
	// all, or a candidate qualifies (the reaper will promote it on its next
	// sweep). Computed fresh from Instances above, the same
	// cluster.ReferencePrimary + cluster.FloorShortfall check
	// postgres.ReapInstances' promotion pass runs, so this can never go
	// stale between the reaper's last sweep and this request, and never
	// needed a second route.
	PromotionBlocked *cluster.PromotionBlock `json:"promotion_blocked,omitempty"`
}

// handleGroupInstances: GET /api/v1/cluster/groups/{id}/instances
func (s *Server) handleGroupInstances(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) || !s.groupsEnabled(w) {
		return
	}

	nodeID := r.PathValue("id")
	// LITE first: the console polls this every two seconds and reads only
	// the rows' scalars, and the member's own Group() reads only role,
	// status and addresses. The per-namespace overlay is O(namespaces)
	// (PERF-2). It is needed by exactly one reader here —
	// promotionBlockedReason's D4-13 floor facts — and only when the group
	// has NO live primary, so that is the one case that pays for it.
	members, err := s.instances.InstancesByGroupLite(r.Context(), nodeID)
	if err == nil && !hasLivePrimary(members) {
		members, err = s.instances.InstancesByGroup(r.Context(), nodeID)
	}
	if err != nil {
		s.log.Error("group instances failed", "node_id", nodeID, "error", err)
		writeError(w, http.StatusInternalServerError, "group instances failed")
		return
	}

	term, err := s.instances.CurrentTerm(r.Context(), nodeID)
	if err != nil {
		writeError(w, http.StatusNotFound, "unknown group")
		return
	}

	if members == nil {
		members = []cluster.Instance{}
	}

	writeJSON(w, http.StatusOK, GroupView{
		NodeID: nodeID, Term: term, Instances: members,
		PromotionBlocked: s.promotionBlockedReason(r.Context(), nodeID, members),
	})
}

// hasLivePrimary reports whether a group listing names a non-DEAD PRIMARY
// — the case in which the group view needs no per-namespace detail.
func hasLivePrimary(members []cluster.Instance) bool {
	for _, m := range members {
		if m.Role == cluster.RolePrimary && m.Status != cluster.InstanceDead {
			return true
		}
	}

	return false
}

// promotionBlockedReason reports D4-13's floor facts when nodeID's members
// (as InstancesByGroup returned them, written_total DESC) show no live
// primary and no ACTIVE replica candidate clears the freshness floor
// against the group's reference primary — nil in every other case (a live
// primary, no candidate at all, or a candidate that qualifies).
//
// It costs nothing on a healthy group, and nothing on a group with no
// candidate: both return on the members already in hand. ONLY a leaderless
// group that has a candidate and no PRIMARY-role row on file reads the
// term ledger, and only its last row — the same fallback
// postgres.ReapInstances' promotion pass uses, so the console and the
// sweep name the same reference primary (a restarted ex-primary
// re-registers as a REPLICA, erasing the role but not the evidence;
// without the ledger the console would call a group unblocked while the
// reaper still refuses to promote it).
func (s *Server) promotionBlockedReason(ctx context.Context, nodeID string, members []cluster.Instance) *cluster.PromotionBlock {
	candidates := make([]cluster.Instance, 0, len(members))
	for _, m := range members {
		if m.Role == cluster.RolePrimary && m.Status != cluster.InstanceDead {
			return nil // live primary: not leaderless
		}

		// Unconfirmed rows are skipped exactly as the reaper's
		// promotion pass skips them: the member re-registered without a
		// position and has not heartbeated since, so it is neither
		// promotable nor a floor shortfall — naming it here would badge a
		// block the sweep is not enforcing.
		if m.Role == cluster.RoleReplica && m.Status == cluster.InstanceActive && !m.PositionUnconfirmed() {
			candidates = append(candidates, m)
		}
	}

	if len(candidates) == 0 {
		return nil // nothing to promote: leaderless, but not floor-blocked
	}

	primary, primaryFound := cluster.ReferencePrimary(members, "")
	if !primaryFound {
		primary, primaryFound = cluster.ReferencePrimary(members, s.lastPromotedInstance(ctx, nodeID))
	}

	if !primaryFound {
		return nil // vacuous floor: the reaper promotes the best candidate outright
	}

	// members is written_total DESC, so the first candidate that falls
	// short is the best one available — the same one the reaper reports.
	var best *cluster.PromotionBlock
	for _, m := range candidates {
		ns, primaryWritten, candidateWritten, ok := cluster.FloorShortfall(primary.Marks, m.Marks)
		if ok {
			return nil // a qualifying candidate exists
		}

		if best == nil {
			best = &cluster.PromotionBlock{
				BestCandidate: m.ID, Namespace: ns,
				PrimaryWritten: primaryWritten, CandidateWritten: candidateWritten,
			}
		}
	}

	return best
}

// lastPromotedInstance names the instance this group's term ledger last
// promoted — the reference primary's identity when no PRIMARY-role row
// survives (see cluster.ReferencePrimary). "" on any error or empty
// ledger: the group view is a READ, and a ledger hiccup must degrade to
// "no floor facts to show", never fail the whole request.
func (s *Server) lastPromotedInstance(ctx context.Context, nodeID string) string {
	records, err := s.instances.TermRecords(ctx, nodeID, 1)
	if err != nil || len(records) == 0 {
		return ""
	}

	return records[0].PromotedInstance
}

// handleDeregisterInstance: DELETE /api/v1/cluster/groups/{id}/instances/{iid}
// — the DELIBERATE leave. Removing a member from the roster is what
// releases its WAL-retention pin on the group leader (the leader's roster
// prune evicts its marks on the next cycle); merely DYING never does —
// a dead-then-alive replica replays the retained WAL tail instead of
// re-bootstrapping. A live PRIMARY is refused (409): switch over first.
func (s *Server) handleDeregisterInstance(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeCluster(w, r) || !s.groupsEnabled(w) {
		return
	}

	instanceID := r.PathValue("iid")
	removed, err := s.instances.DeregisterInstance(r.Context(), instanceID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !removed {
		writeError(w, http.StatusConflict, "unknown instance, or a live primary (switch over first)")
		return
	}

	// RFC-0020 amendment §14: the member's OOM/limit-hit baseline goes with
	// it. A re-registered instance id is a fresh container with a fresh
	// cgroup, so keeping the old counts would compare across the boundary.
	s.resourceEvents.forget(instanceID)

	s.log.Info("instance deregistered — retention pin released on next leader prune",
		"group", r.PathValue("id"), "instance", instanceID)
	writeJSON(w, http.StatusOK, map[string]any{"removed": instanceID})
}

// handlePromote: POST /api/v1/cluster/groups/{id}/promote — the MANUAL
// promotion entry point (D4-11).
//
// Order matters here, because it is the difference between a SWITCHOVER
// (zero loss) and a FAILOVER (loss possible): when the group has a live,
// reachable leader, the directory asks THE LEADER to hand off — the
// leader drains in-flight writes and waits until the candidate holds
// every row before the term changes. Only when no leader can do the
// polite dance (dead, unreachable, or it refuses) does this fall back to
// the raw CAS — which is exactly the failover semantics, and the answer
// says which mode ran.
func (s *Server) handlePromote(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeCluster(w, r) || !s.groupsEnabled(w) {
		return
	}

	var req struct {
		InstanceID string `json:"instance_id"`
		Reason     string `json:"reason"`
		// Drained is the LEADER's attestation: it already closed its door
		// and verified the candidate holds every row — run the CAS
		// directly instead of calling the leader back (re-entrancy guard).
		Drained bool `json:"drained"`
		// ForkPositions are the TRUE per-namespace heads at drain
		// completion, supplied with the attestation. Without them the
		// ledger records the candidate's heartbeat marks — up to a
		// heartbeat stale, which makes rejoin gates see phantom forks.
		ForkPositions map[string]cluster.Marks `json:"fork_positions,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil || req.InstanceID == "" {
		writeError(w, http.StatusBadRequest, "instance_id is required")
		return
	}

	if req.Reason == "" {
		req.Reason = "manual promotion"
	}

	nodeID := r.PathValue("id")

	// RFC-0029 I-4, early: do not start a drain for a promotion the store
	// will refuse. The store's in-transaction check below is the authority.
	if s.refuseUnappliedDeletes(w, r, req.InstanceID) {
		return
	}

	// Leader-driven first: zero loss by construction. Skipped when the
	// LEADER itself is calling (drained attestation) — it already did the
	// dance; calling it back would recurse.
	if leader, ok, _ := s.instances.PrimaryOfLite(r.Context(), nodeID); !req.Drained && ok && leader.ControlURL != "" {
		reached, err := s.askLeaderToSwitchover(r.Context(), leader.ControlURL, req.InstanceID)
		if err == nil {
			term, _ := s.instances.CurrentTerm(r.Context(), nodeID)
			s.log.Info("switchover via leader", "node_id", nodeID, "candidate", req.InstanceID, "term", term)
			s.RecordEvent("warn", nodeID, "promote",
				"switchover: "+leader.ID+" drained and handed off to "+req.InstanceID+" at term "+strconv.FormatInt(term, 10)+" ("+req.Reason+")")
			writeJSON(w, http.StatusOK, map[string]any{
				"node_id": nodeID, "promoted": req.InstanceID, "term": term,
				"mode": "switchover", "at": time.Now().UTC(),
			})
			return
		}

		// A LIVE leader's refusal is FINAL. Forcing the CAS past a leader
		// that answered (drain timed out, candidate too far behind, ...)
		// is exactly the silent lossy failover that caused the divergence
		// incident — the operator gets the reason and decides, the system
		// never downgrades safety by itself. Only an UNREACHABLE leader
		// (presumed dead — its lease is dying with it) falls through to
		// the failover CAS.
		if reached && errors.Is(err, errSwitchoverAborted) {
			s.log.Warn("switchover aborted by leader (drain overran)", "node_id", nodeID, "leader", leader.ID, "error", err)
			s.RecordEvent("warn", nodeID, "promote",
				"switchover to "+req.InstanceID+" aborted: the drain did not finish in budget; "+leader.ID+" still leads — retry when the candidate has caught up")
			writeError(w, http.StatusConflict, err.Error())
			return
		}

		if reached {
			s.log.Warn("switchover refused by live leader", "node_id", nodeID, "leader", leader.ID, "error", err)
			s.RecordEvent("error", nodeID, "promote",
				"switchover refused by leader "+leader.ID+": "+err.Error()+" — nothing changed (retry when the candidate is caught up)")
			writeError(w, http.StatusConflict, "switchover refused by the live leader: "+err.Error())
			return
		}

		s.log.Warn("leader unreachable; falling back to failover CAS",
			"node_id", nodeID, "leader", leader.ID, "error", err)
	}

	// Failover fallback: the raw CAS. Loss is possible (the old leader, if
	// alive somewhere, was not drained) — the mode says so.
	mode, suffix := "failover", " (failover CAS)"
	if req.Drained {
		mode, suffix = "switchover", " (leader-drained)"
	}

	term, err := s.instances.PromoteWithFork(r.Context(), nodeID, req.InstanceID, req.Reason+suffix, req.ForkPositions)
	if errors.Is(err, cluster.ErrUnappliedDeletes) {
		s.log.Warn("manual promotion refused: unapplied deletes", "node_id", nodeID, "candidate", req.InstanceID, "error", err)
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	if err != nil {
		s.log.Warn("manual promotion refused", "node_id", nodeID, "candidate", req.InstanceID, "error", err)
		writeError(w, http.StatusConflict, "promotion refused: candidate not a live replica, or a live primary exists")
		return
	}

	s.log.Info("manual promotion", "node_id", nodeID, "candidate", req.InstanceID, "term", term, "mode", mode)
	label := "FAILOVER promotion (no drain): "
	if req.Drained {
		label = "switchover (leader drained): "
	}

	s.RecordEvent("warn", nodeID, "promote",
		label+req.InstanceID+" leads at term "+strconv.FormatInt(term, 10)+" ("+req.Reason+")")
	writeJSON(w, http.StatusOK, map[string]any{
		"node_id": nodeID, "promoted": req.InstanceID, "term": term,
		"mode": mode, "at": time.Now().UTC(),
	})
}

// askLeaderToSwitchover posts the handover request to the leader's
// in-cluster control endpoint and waits for the drain to complete.
// reached reports whether the leader ANSWERED at all — an answered
// refusal is final (the leader is alive and said no); only transport
// failure justifies the failover fallback.
func (s *Server) askLeaderToSwitchover(ctx context.Context, controlURL, candidate string) (reached bool, err error) {
	body, _ := json.Marshal(map[string]string{"candidate": candidate})
	// Above the member's own 120s switchover budget: the LEADER is the
	// one who gives up first, and its answer (drained / aborted) reaches
	// us — a directory-side timeout would look like transport failure and
	// wrongly open the failover path against a live leader.
	ctx, cancel := context.WithTimeout(ctx, 150*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(controlURL, "/")+"/admin/switchover", bytes.NewReader(body))
	if err != nil {
		return false, err
	}

	req.Header.Set("Content-Type", "application/json")
	s.cluster.Attach(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}

	defer resp.Body.Close()
	if resp.StatusCode == http.StatusServiceUnavailable {
		// The leader ABORTED (drain deadline) and resumed leading — an
		// operational retry-later, not a refusal.
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return true, fmt.Errorf("%w: %s", errSwitchoverAborted, msg)
	}

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return true, fmt.Errorf("leader answered HTTP %d: %s", resp.StatusCode, msg)
	}

	return true, nil
}

// errSwitchoverAborted marks a leader that ANSWERED but could not finish
// the drain in budget (candidate too far behind). Distinct from refusal
// so the operator reads "retry later", not "the leader said no".
var errSwitchoverAborted = errors.New("switchover aborted by the leader")

// handleTermRecord: GET /api/v1/cluster/groups/{id}/terms/{term} — one
// promotion event from the ledger: the fork point for the transition INTO
// that term. Rejoiners (SCENARIOS S7) fetch the record for the term that
// deposed them and reconcile their head against its positions.
func (s *Server) handleTermRecord(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) || !s.groupsEnabled(w) {
		return
	}

	term, err := strconv.ParseInt(r.PathValue("term"), 10, 64)
	if err != nil || term < 1 {
		writeError(w, http.StatusBadRequest, "term must be a positive integer")
		return
	}

	rec, err := s.instances.TermRecordOf(r.Context(), r.PathValue("id"), term)
	if errors.Is(err, cluster.ErrNodeNotFound) {
		writeError(w, http.StatusNotFound, "no ledger record at that term")
		return
	}

	if err != nil {
		s.log.Error("term record failed", "node_id", r.PathValue("id"), "term", term, "error", err)
		writeError(w, http.StatusInternalServerError, "term record failed")
		return
	}

	writeJSON(w, http.StatusOK, rec)
}

// handleTermRecords: GET /api/v1/cluster/groups/{id}/terms — the group's
// leadership history, newest first: every promotion with its reason (the
// console's timeline; 'switchover (leader drained)' vs 'FAILOVER').
func (s *Server) handleTermRecords(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) || !s.groupsEnabled(w) {
		return
	}

	recs, err := s.instances.TermRecords(r.Context(), r.PathValue("id"), 50)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "term history failed")
		return
	}

	if recs == nil {
		recs = []cluster.TermRecord{}
	}

	writeJSON(w, http.StatusOK, recs)
}

// nsIdentity is what a namespace is called and whose it is.
type nsIdentity struct {
	DisplayName, Description, Tenant string
	Tags                             []string
}

// namespaceIdentities maps a node's pins to their names, tags,
// descriptions (scope.description), and tenant slugs. Empty when the
// scope store is off; tenant slugs need the identity store too.
func (s *Server) namespaceIdentities(r *http.Request, nodeID string) map[string]nsIdentity {
	if s.scopes == nil {
		return nil
	}

	metas, err := s.scopes.NamespaceMetaByNode(r.Context(), nodeID)
	if err != nil {
		s.log.Warn("namespace identities", "node_id", nodeID, "error", err)
		return nil
	}

	slugs := map[string]string{}
	if s.identity != nil {
		if tenants, err := s.identity.ListTenants(r.Context()); err == nil {
			for _, t := range tenants {
				slugs[t.ID] = t.Slug
			}
		}
	}

	out := make(map[string]nsIdentity, len(metas))
	for _, m := range metas {
		id := nsIdentity{DisplayName: m.DisplayName, Tenant: slugs[m.TenantID]}
		if d, ok := m.Scope["description"].(string); ok {
			id.Description = d
		}

		if tags, ok := m.Scope["tags"].([]any); ok {
			for _, t := range tags {
				if str, ok := t.(string); ok {
					id.Tags = append(id.Tags, str)
				}
			}
		}

		out[m.Namespace] = id
	}

	return out
}

// handleGroupNamespaces: GET /api/v1/cluster/groups/{id}/namespaces — the
// FULL namespace list for a group (from the pin ledger), merged with the
// sizes the primary last reported. Tens of thousands is fine as one
// response; pagination can come later.
func (s *Server) handleGroupNamespaces(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) || !s.groupsEnabled(w) {
		return
	}

	nodeID := r.PathValue("id")
	names, err := s.dir.NamespacesByNode(r.Context(), nodeID)
	if err != nil {
		s.log.Error("group namespaces failed", "node_id", nodeID, "error", err)
		writeError(w, http.StatusInternalServerError, "group namespaces failed")
		return
	}

	// Sizes come from the primary's last heartbeat (capped list — absent
	// entries just have no size yet, which the console shows honestly).
	sizes := map[string]cluster.NamespaceSize{}
	if primary, ok, _ := s.instances.PrimaryOf(r.Context(), nodeID); ok {
		sizes = primary.Sizes
	}

	type nsRow struct {
		Namespace   string   `json:"namespace"`
		Sized       bool     `json:"sized"`
		DisplayName string   `json:"display_name,omitempty"`
		Description string   `json:"description,omitempty"`
		Tags        []string `json:"tags,omitempty"`
		Tenant      string   `json:"tenant,omitempty"`
		cluster.NamespaceSize
	}

	// Identity per pin (name, tags, description, tenant) when the scope
	// store is on — the console shows the id alone otherwise.
	identity := s.namespaceIdentities(r, nodeID)
	out := make([]nsRow, 0, len(names)+len(sizes))
	seen := make(map[string]bool, len(names))
	for _, ns := range names {
		row := nsRow{Namespace: ns}
		if id, ok := identity[ns]; ok {
			row.DisplayName, row.Description, row.Tags, row.Tenant = id.DisplayName, id.Description, id.Tags, id.Tenant
		}

		seen[ns] = true
		if sz, ok := sizes[ns]; ok {
			row.Sized, row.NamespaceSize = true, sz
		}

		out = append(out, row)
	}

	// Union in namespaces the primary reports but nobody pinned (writers
	// that bypassed resolve): the group still HOLDS them, so list them.
	for ns, sz := range sizes {
		if !seen[ns] {
			out = append(out, nsRow{Namespace: ns, Sized: true, NamespaceSize: sz})
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"node_id": nodeID, "count": len(out), "namespaces": out})
}

// handleInstanceRegister: POST /api/v1/cluster/instances/register
func (s *Server) handleInstanceRegister(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeMachine(w, r) || !s.groupsEnabled(w) {
		return
	}

	var in cluster.Instance
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&in); err != nil || in.ID == "" || in.NodeID == "" {
		writeError(w, http.StatusBadRequest, "instance_id and node_id are required")
		return
	}

	// SR-33: the directory will dial these with the cluster token; they
	// are a member's own addresses, or nothing.
	for _, u := range []string{in.BaseURL, in.ControlURL} {
		if u == "" {
			continue
		}

		if err := validateMemberURL(u); err != nil {
			writeError(w, http.StatusBadRequest, "base_url / control_url: "+err.Error())
			return
		}
	}

	if err := s.instances.RegisterInstance(r.Context(), in); err != nil {
		if writeRegisterRefusal(w, err) {
			return
		}

		s.log.Error("instance register failed", "instance_id", in.ID, "error", err)
		writeError(w, http.StatusInternalServerError, "instance register failed")
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "registered"})
}

// handleInstanceHeartbeat: POST /api/v1/cluster/instances/{id}/heartbeat
//
// The 200 body is the D4-12 lease-renewal receipt {role, term} — the
// member's authority to keep exercising its role extends from this ack, and
// a deposed-while-invisible primary reads its demotion here. A 409 means
// the report was stale (seq regression): drop it, never retry it.
func (s *Server) handleInstanceHeartbeat(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeMachine(w, r) || !s.groupsEnabled(w) {
		return
	}

	var hb cluster.Heartbeat
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&hb); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	instanceID := r.PathValue("id")
	ack, observed, err := s.instances.HeartbeatInstance(r.Context(), instanceID, hb)
	if errors.Is(err, cluster.ErrStaleHeartbeat) {
		writeError(w, http.StatusConflict, "stale heartbeat (seq regression) — a fresher report already landed")
		return
	}

	// Only "the directory does not know you" is a 404. The member answers a
	// 404 by demoting itself and re-registering as a REPLICA, so mapping a
	// transient database error here deposed every healthy primary in the
	// fleet at once on one managed-Postgres blip (STAB-REP-1, code review
	// 2026-09-21). A store failure is 503: the member keeps its role and its
	// lease keeps measuring the silence, exactly as for a dropped request.
	if errors.Is(err, cluster.ErrNodeNotFound) {
		writeError(w, http.StatusNotFound, "unknown or dead instance — re-register")
		return
	}

	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "directory store unavailable — retry the heartbeat")
		return
	}

	// RFC-0029 I-3/C3 step 4: the pending deletes this member confirmed.
	// Best effort against the heartbeat: it re-sends them next beat.
	s.clearConfirmedDeletes(r.Context(), observed.NodeID, instanceID, hb.DeletesApplied)

	// RFC-0020 amendment §14 (finding 6): a rise in memory_oom_kills /
	// memory_oom_events between the PREVIOUS stored heartbeat (the row,
	// not an in-memory baseline) and this one earns an events-feed entry.
	// Filed under the member's GROUP, with the instance named in the
	// message: Event.Node is the feed's group axis -- the console's node
	// filter offers group ids and `?node=` matches on them, so an event
	// filed under an instance id is reachable from no filter at all. Best
	// effort against the heartbeat itself -- the ack must land either way.
	for _, ev := range s.resourceEvents.observe(instanceID, observed.PreviousResources, hb.Resources, time.Now().UTC()) {
		s.events.add(ev.level, observed.NodeID, ev.kind, ev.message)
	}

	// delta 14 / RFC-0018 §11: stamp the activity signal on the pins this
	// heartbeat's group owns, using the SAME receive-time stamp
	// HeartbeatInstance already wrote to last_heartbeat (observed.ReceivedAt),
	// never a fresh time.Now() here. Only reached once the heartbeat is
	// itself accepted (the two error returns above already left) — a
	// rejected or stale heartbeat must never advance head. Best effort:
	// telemetry, not the durability path, so an error is logged and the
	// ack still goes out. ack.Role is this SAME heartbeat's own directory
	// view of the reporting instance's role (review finding 4) — no
	// second lookup needed to let only a primary's report lower a stale
	// stored head.
	if err := s.instances.RecordAppends(r.Context(), observed.NodeID, ack.Role, hb.Appended, observed.ReceivedAt); err != nil {
		s.log.Error("record appends failed", "node_id", observed.NodeID, "error", err)
	}

	// RFC-0024: apply this beat's per-namespace batch, and tell the member
	// in the ack whether it landed. This is NOT best effort the way
	// RecordAppends above is: a member advances its acknowledged baseline
	// only on ack.UpdatesApplied, so a failure here has to be reported or
	// those namespaces would be reported-but-unstored and never asked for
	// again until they changed — the silent loss the two-phase baseline
	// exists to prevent. The heartbeat itself still succeeds: the lease is
	// what a heartbeat is for, and the member simply re-sends next beat.
	// A beat carrying no Updates is trivially applied.
	ack.UpdatesApplied = true
	if len(hb.Updates) > 0 {
		if err := s.instances.UpsertNamespaceMemberState(r.Context(), instanceID, hb.Updates, observed.ReceivedAt); err != nil {
			s.log.Error("namespace member state upsert failed — member will re-send",
				"node_id", observed.NodeID, "instance_id", instanceID, "error", err)
			ack.UpdatesApplied = false
		}
	}

	// UpdatesOverflow is this member's own backlog signal (RFC-0024:
	// no dashboard surface yet) — logged at INFO so it is at least
	// greppable in the directory's own logs until a proper telemetry field
	// lands. Never a warning: a backlog of dirty namespaces drains over
	// following beats by design (the moved-first/drain-reserve tiering)
	// and is not itself a fault.
	if hb.UpdatesOverflow > 0 {
		s.log.Info("namespace updates backlog", "node_id", observed.NodeID, "instance_id", instanceID, "overflow", hb.UpdatesOverflow)
	}

	// RFC-0019 §15.5/§15.10 (D-A9, amended): the group's own
	// settings_version plus the LIVE settings epoch, read the same way
	// handleGroupSettings reads it (currentSettingsEpoch) — an
	// application changing its own origin list, or being revoked or
	// purged, still moves this ack's version, so a member whose group is
	// otherwise quiet still kicks its settings pull within one heartbeat.
	epoch, err := s.currentSettingsEpoch(r.Context())
	if err != nil {
		s.log.Error("heartbeat settings epoch failed", "error", err)
		writeError(w, http.StatusInternalServerError, "heartbeat failed")
		return
	}

	ack.SettingsVersion += epoch

	// I-10: the directory's clock on EVERY successful ack, so a member can
	// hold new pending deletes while its own clock is outside the skew.
	ack.DirectoryUnix = time.Now().Unix()
	writeJSON(w, http.StatusOK, ack)
}
