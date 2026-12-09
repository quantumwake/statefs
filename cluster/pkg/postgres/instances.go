package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/resources"
)

// ─── P4: replication-group instances, terms, promotion (PG-arbiter) ────────

// RegisterInstance upserts one member of a replication group. The group row
// (statefs_cluster_node) must exist — Register it first.
//
// A registration ANNOUNCES address, role and liveness; it is not a data
// report. So a re-registration that carries no position of its own
// (written_total 0 and no marks — which is EVERY registration a node
// sends: node/node.go's register builds the instance from config alone)
// KEEPS the position the member last reported instead of zeroing it.
// Zeroing it made a restarting member look EMPTY to everything that reads
// the roster until its first heartbeat landed (up to one heartbeat
// interval, default 2s): the reaper's candidate ordering (written_total
// DESC), the console, and — since D4-13 — the promotion floor itself,
// whose whole evidence for a crashed primary is that row's marks. A
// restarting ex-primary could therefore hand leadership to an empty
// replica in the window between its re-registration and its first
// heartbeat, which is precisely the failure D4-13 exists to prevent
// (TestPromotionFloor_RejoinedExPrimaryKeepsItsEvidence).
//
// A KEPT position is EVIDENCE about the past, never the member's own
// current claim — the member may have come back on a fresh disk holding
// nothing, and nothing on the row can tell the two apart until it
// heartbeats. So keeping one also stamps `position_kept_role` with the
// role the member held when it reported that position: non-empty means
// the promotion pass will not PROMOTE on it (it still judges other
// candidates against it), and 'PRIMARY' additionally keeps the row
// findable as the group's reference primary once re-registration has
// rewritten its role. Every accepted heartbeat clears it. Without that
// stamp, keeping the position merely traded one wrong promotion for
// another: an emptied ex-primary would rank first by written_total, be
// its own reference primary, clear the floor against itself, and be
// promoted over a replica that really holds the rows
// (TestPromotionFloor_WipedExPrimaryNotPromotedBeforeItsFirstHeartbeat).
//
// RFC-0029: a member that re-registers under ANOTHER group keeps the
// pending rows its old group wrote (it still owes those deletes, which is
// the fail-safe side); the operator's release, issued under the old
// group, undoes them.
func (s *Store) RegisterInstance(ctx context.Context, in cluster.Instance) error {
	marks, err := json.Marshal(in.Marks)
	if err != nil {
		return fmt.Errorf("marshal marks: %w", err)
	}

	if in.Role == "" {
		in.Role = cluster.RoleReplica
	}

	if in.Status == "" {
		in.Status = cluster.InstanceActive
	}

	if in.LastHeartbeat.IsZero() {
		in.LastHeartbeat = time.Now().UTC()
	}

	// RFC-0029: the retired check, the roster write and the end of the
	// departed record are one transaction under lockInstance. §7: an id
	// the operator released is refused, so a disk that was not really
	// lost cannot return without its rows, and a release cannot retire
	// the id between the check and the write. I-2: the member moves from
	// departed to the roster atomically, so a teardown's snapshot always
	// finds it in one of the two.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("register instance begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if err := lockInstance(ctx, tx, in.ID); err != nil {
		return err
	}

	if err := refuseIfRetired(ctx, tx, in.ID); err != nil {
		return err
	}

	// True when this registration reports no position of its own, and the
	// stored one must therefore survive it (see the doc comment).
	silentOnPosition := in.WrittenTotal == 0 && len(in.Marks) == 0

	_, err = tx.ExecContext(ctx,
		`INSERT INTO statefs_cluster_node_instance
		   (instance_id, node_id, role, status, base_url, control_url, grpc_addr, last_heartbeat, written_total, marks_json)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb)
		 ON CONFLICT (instance_id) DO UPDATE SET
		   node_id = EXCLUDED.node_id,
		   role = EXCLUDED.role,
		   status = EXCLUDED.status,
		   base_url = EXCLUDED.base_url,
		   control_url = EXCLUDED.control_url,
		   grpc_addr = EXCLUDED.grpc_addr,
		   last_heartbeat = EXCLUDED.last_heartbeat,
		   written_total = CASE WHEN $11 THEN statefs_cluster_node_instance.written_total
		                        ELSE EXCLUDED.written_total END,
		   marks_json = CASE WHEN $11 THEN statefs_cluster_node_instance.marks_json
		                     ELSE EXCLUDED.marks_json END,
		   position_kept_role = CASE WHEN $11 AND (
		       statefs_cluster_node_instance.written_total > 0
		       OR (statefs_cluster_node_instance.marks_json <> '{}'::jsonb
		           AND statefs_cluster_node_instance.marks_json <> 'null'::jsonb))
		     THEN COALESCE(NULLIF(statefs_cluster_node_instance.position_kept_role, ''),
		                   statefs_cluster_node_instance.role)
		     ELSE '' END,
		   heartbeat_seq = 0`,
		in.ID, in.NodeID, string(in.Role), string(in.Status), in.BaseURL, in.ControlURL, in.GRPCAddr,
		in.LastHeartbeat.UTC(), in.WrittenTotal, string(marks), silentOnPosition)
	if err != nil {
		return fmt.Errorf("register instance: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_departed_instance WHERE instance_id = $1`, in.ID); err != nil {
		return fmt.Errorf("register instance departed record: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("register instance commit: %w", err)
	}

	return nil
}

// HeartbeatInstance refreshes liveness and folds in the latest replication
// marks (D4-1: per-namespace map + aggregate sort key). A heartbeat revives a
// SUSPECT instance; a DEAD one must re-register (its role may have changed).
//
// D4-12: the report carries a member-monotonic seq — a heartbeat whose seq is
// not newer than the stored one is REJECTED (ErrStaleHeartbeat) so delayed or
// retried reports can never regress marks (marks feed candidate choice at
// promotion). Seq 0 skips the guard (client without seq support); register
// resets the stored seq, making registration the seq epoch boundary. SentAt
// is stored for delay/skew telemetry only — liveness (last_heartbeat) is
// stamped on the directory's own clock, never the member's.
//
// The ack is the lease-renewal receipt: the instance's current role, its
// group's term, and its group's settings_version, so a deposed-while-
// invisible primary learns its fate, and a member that missed a cordon,
// durability, or index push learns to pull (RFC-0018 §10), both from the
// first heartbeat that gets through.
//
// The second return is the directory's own observation, never sent to the
// member: the instance's GROUP (the identity a console event a report
// earns is filed under) and its PREVIOUS resources_json — read back from
// the SAME statement that stores the new one, via a CTE that SELECTs the
// old row FOR UPDATE before the UPDATE applies (RFC-0020 amendment §14,
// finding 6): a deployment runs two directory replicas behind this one
// store, and a resource-event baseline kept in either replica's own
// memory would let each independently see the SAME counter rise as a
// fresh "first" observation. Reading the previous block back from the row
// itself, inside the same atomic statement, gives both replicas the same
// answer regardless of which one a member's heartbeat happens to land on.
// PreviousResources is nil on the instance's first-ever heartbeat, or when
// the previous report carried no resources block at all.
//
// resources_json itself is written as COALESCE($12, t.resources_json): a
// heartbeat whose own resources block is stale (node/loops.go's
// freshResources, RFC-0020 Q2) carries none, and NULLing the stored column
// on that heartbeat would blank the baseline for the NEXT one — the store
// would then compare the next heartbeat's counters against nothing, and a
// counter rise spanning the gap (an OOM kill that happened while the block
// was stale) would go unreported. A heartbeat with no resources block
// simply leaves the stored one exactly as the previous heartbeat left it.
//
//	instanceID the reporting member (must be registered and not DEAD —
//	           DEAD instances get ErrNodeNotFound and must re-register).
//	hb         the report: per-namespace marks + written_total (candidate
//	           choice), seq (ordering guard), sent_at (telemetry only),
//	           read_requests_total/read_rows_total (the read rate, telemetry only —
//	           overwritten every beat, never KEPT across a re-registration
//	           the way written_total is).
func (s *Store) HeartbeatInstance(
	ctx context.Context,
	instanceID string,
	hb cluster.Heartbeat) (cluster.HeartbeatAck, cluster.HeartbeatObservation, error) {
	detail, err := encodeHeartbeatDetail(hb)
	if err != nil {
		return cluster.HeartbeatAck{}, cluster.HeartbeatObservation{}, err
	}

	// Receive time is stamped HERE (the directory process, at handler
	// receipt) — never Postgres now(): that is the transaction's start
	// time, so DB stalls and pool waits would masquerade as control-path
	// delay in received−sent telemetry (seen live: 10-30s "heartbeat
	// delay" spikes that were really managed-PG contention).
	receivedAt := time.Now().UTC()

	// The previous block is read back through a JOIN against the "previous"
	// CTE (`FROM previous p ... RETURNING p.resources_json`), never a
	// scalar subquery in RETURNING (`(SELECT ... FROM previous)`) — the
	// latter answers SQL NULL here despite the CTE's own FOR UPDATE lock
	// correctly seeing the pre-update row (verified directly against
	// Postgres 16: a scalar-subquery reference to a FOR UPDATE CTE from
	// RETURNING silently loses the row, while the same CTE joined into the
	// UPDATE's FROM clause returns it intact).
	//
	// PROCESS LIFE (RFC-0024 §6.7). Instance ids are stable, so the
	// namespace rows a previous life of this pod wrote outlive its
	// restart. hb.UpdatesEpoch names the life; the `cleared` CTE compares
	// it against the stored one and, on a difference, deletes every
	// namespace row of this instance. A data-modifying CTE always runs to
	// completion whether or not the outer query reads it, so this happens
	// exactly once per heartbeat, in the SAME statement and the same
	// transaction as the heartbeat itself — the compare-and-set has to be
	// in SQL, not in a directory pod's memory, because two pods share one
	// Postgres and a member's beats alternate between them. It fires on a
	// beat with epoch 0 against a stored non-zero epoch too: that is a
	// member ROLLED BACK to a build that reports no namespaces, whose rows
	// would otherwise outrank the nothing it now says. The clear repeats
	// the UPDATE's own acceptance test (not DEAD, seq not stale), so a
	// heartbeat the directory REFUSES can never take rows with it.
	//
	// updates_known must describe the state this beat's batch will land
	// on, i.e. AFTER any such clear — the member compares it against its
	// own acknowledged set. The CTEs all see one snapshot, so a plain
	// count would answer the PRE-delete number; the clear removes every
	// row of the instance or none, so the answer is 0 exactly when it
	// fired, and the pre-delete count otherwise.
	var role, nodeID string
	var previousResourcesJSON sql.NullString
	var updatesKnown int64
	err = s.db.QueryRowContext(ctx,
		`WITH previous AS (
		   SELECT instance_id, resources_json, updates_epoch, status, heartbeat_seq
		     FROM statefs_cluster_node_instance
		    WHERE instance_id = $1
		      FOR UPDATE
		 ),
		 cleared AS (
		   DELETE FROM statefs_cluster_namespace_member_state ms
		    USING previous p
		    WHERE ms.instance_id = p.instance_id
		      AND p.updates_epoch IS DISTINCT FROM $13
		      AND p.status <> 'DEAD'
		      AND (p.heartbeat_seq < $4 OR $4 = 0)
		 )
		 UPDATE statefs_cluster_node_instance AS t
		    SET last_heartbeat = $9,
		        written_total = $2,
		        marks_json = $3::jsonb,
		        heartbeat_seq = GREATEST(t.heartbeat_seq, $4),
		        heartbeat_sent_at = $5,
		        sizes_json = $6::jsonb,
		        sizes_total_json = $7::jsonb,
		        namespace_count = $8,
		        maintenance_json = $10::jsonb,
		        indexes_json = $11::jsonb,
		        resources_json = COALESCE($12::jsonb, t.resources_json),
		        updates_epoch = $13,
		        read_requests_total = $14,
		        read_rows_total = $15,
		        status = CASE WHEN t.status = 'SUSPECT' THEN 'ACTIVE' ELSE t.status END,
		        position_kept_role = ''
		   FROM previous AS p
		  WHERE t.instance_id = p.instance_id AND t.instance_id = $1
		    AND t.status <> 'DEAD'
		    AND (t.heartbeat_seq < $4 OR $4 = 0)
		 RETURNING t.role, t.node_id, p.resources_json::text,
		           CASE WHEN p.updates_epoch IS DISTINCT FROM $13 THEN 0
		                ELSE (SELECT count(*) FROM statefs_cluster_namespace_member_state ms
		                       WHERE ms.instance_id = $1) END`,
		instanceID, hb.WrittenTotal, detail.Marks, hb.Seq, detail.SentAt, detail.Sizes,
		detail.SizesTotal, hb.NamespaceCount, receivedAt, detail.Maintenance, detail.Indexes,
		detail.Resources, hb.UpdatesEpoch, hb.ReadRequestsTotal, hb.ReadRowsTotal).
		Scan(&role, &nodeID, &previousResourcesJSON, &updatesKnown)
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.HeartbeatAck{}, cluster.HeartbeatObservation{}, s.classifyHeartbeatMiss(ctx, instanceID)
	}

	if err != nil {
		return cluster.HeartbeatAck{}, cluster.HeartbeatObservation{}, fmt.Errorf("heartbeat instance: %w", err)
	}

	previousResources, err := decodePreviousResources(previousResourcesJSON)
	if err != nil {
		// Malformed stored JSON must not fail the heartbeat itself — the
		// ack has already been earned; the resource-event baseline is
		// best effort (I-6: telemetry, never on the durability path).
		previousResources = nil
	}

	var term, settingsVersion int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT current_term, settings_version FROM statefs_cluster_node WHERE node_id = $1`, nodeID).
		Scan(&term, &settingsVersion); err != nil {
		return cluster.HeartbeatAck{}, cluster.HeartbeatObservation{}, fmt.Errorf("heartbeat term lookup: %w", err)
	}

	// AcceptsUpdates is unconditionally true: any directory running this
	// code reads Heartbeat.Updates, so every accepted heartbeat tells the
	// member it may fill Updates. An older directory never sets this field
	// at all (the member decodes the JSON's absence as false), which is
	// exactly what keeps a member talking to one from building batches
	// nothing would ever acknowledge. Either way the capped
	// Marks/Sizes/Indexes detail keeps arriving and keeps being stored.
	//
	// UpdatesKnown is the anti-entropy count read in the SAME statement as
	// the heartbeat itself (a count over this instance's primary-key
	// prefix — see HeartbeatAck.UpdatesKnown for what the member does with
	// it). UpdatesApplied is NOT set here: only the
	// caller that actually applies the batch knows whether it landed
	// (cluster/pkg/api's handleInstanceHeartbeat).
	ack := cluster.HeartbeatAck{
		Role: cluster.Role(role), Term: term, SettingsVersion: settingsVersion,
		AcceptsUpdates: true, UpdatesKnown: updatesKnown,
	}
	return ack, cluster.HeartbeatObservation{NodeID: nodeID, PreviousResources: previousResources, ReceivedAt: receivedAt}, nil
}

// decodePreviousResources unmarshals HeartbeatInstance's read-back of the
// PREVIOUS resources_json — SQL NULL (no previous row, or a previous
// heartbeat that reported no resources block) decodes to nil, never a
// zero-valued Resources, which would read as a legitimate all-absent
// reading rather than "nothing to compare against."
func decodePreviousResources(raw sql.NullString) (*resources.Resources, error) {
	if !raw.Valid {
		return nil, nil
	}

	var r resources.Resources
	if err := json.Unmarshal([]byte(raw.String), &r); err != nil {
		return nil, fmt.Errorf("decode previous resources_json: %w", err)
	}

	return &r, nil
}

// heartbeatDetail is one heartbeat's reported detail, encoded for the
// columns it lands in. Marks, Sizes and Indexes are the per-namespace maps
// and always carry a valid JSON document (`null` when the member reported
// nothing, which REPLACES whatever the previous heartbeat said — a report
// is the whole truth as of that moment, never a delta). SizesTotal,
// Maintenance and SentAt are optional and stay SQL NULL when unreported.
type heartbeatDetail struct {
	Marks       string
	Sizes       string
	Indexes     string
	SizesTotal  any
	Maintenance any
	SentAt      any
	Resources   any
}

// encodeHeartbeatDetail marshals a heartbeat's JSON-valued fields. The
// three required maps are a hard failure if they will not encode, because
// dropping one would silently persist the PREVIOUS report as current. The
// two optional documents are best effort: unencodable means unreported,
// which is a state the column already has a representation for.
func encodeHeartbeatDetail(hb cluster.Heartbeat) (heartbeatDetail, error) {
	marks, err := json.Marshal(hb.Marks)
	if err != nil {
		return heartbeatDetail{}, fmt.Errorf("marshal marks: %w", err)
	}

	sizes, err := json.Marshal(hb.Sizes)
	if err != nil {
		return heartbeatDetail{}, fmt.Errorf("marshal sizes: %w", err)
	}

	indexes, err := json.Marshal(hb.Indexes)
	if err != nil {
		return heartbeatDetail{}, fmt.Errorf("marshal indexes: %w", err)
	}

	detail := heartbeatDetail{Marks: string(marks), Sizes: string(sizes), Indexes: string(indexes)}
	if !hb.SentAt.IsZero() {
		detail.SentAt = hb.SentAt.UTC()
	}

	// Aggregate footprint (uncapped) — nullable JSON when unreported.
	if hb.SizesTotal != nil {
		if b, err := json.Marshal(hb.SizesTotal); err == nil {
			detail.SizesTotal = string(b)
		}
	}

	if hb.Maintenance != nil {
		if b, err := json.Marshal(hb.Maintenance); err == nil {
			detail.Maintenance = string(b)
		}
	}

	// Resources is telemetry (RFC-0020, I-6): best effort, like Maintenance
	// — an unencodable block is dropped rather than failing the whole
	// heartbeat, and a heartbeat that reports none writes SQL NULL,
	// replacing whatever the previous report said.
	if hb.Resources != nil {
		if b, err := json.Marshal(hb.Resources); err == nil {
			detail.Resources = string(b)
		}
	}

	return detail, nil
}

// classifyHeartbeatMiss tells a rejected heartbeat's two causes apart: the
// instance is unknown/DEAD (must re-register) vs alive but seq-stale (a
// delayed duplicate — drop it, a fresher report already landed).
func (s *Store) classifyHeartbeatMiss(ctx context.Context, instanceID string) error {
	var status string
	err := s.db.QueryRowContext(ctx,
		`SELECT status FROM statefs_cluster_node_instance WHERE instance_id = $1`, instanceID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status == "DEAD") {
		return cluster.ErrNodeNotFound
	}

	if err != nil {
		return fmt.Errorf("heartbeat classify: %w", err)
	}

	return cluster.ErrStaleHeartbeat
}

// InstancesByGroup lists a replication group's members, most-caught-up first.
func (s *Store) InstancesByGroup(ctx context.Context, nodeID string) ([]cluster.Instance, error) {
	return instancesForGroup(ctx, s.db, nodeID)
}

// InstancesByGroupLite is InstancesByGroup WITHOUT the per-namespace
// overlay: the instance rows only, most-caught-up first, with Marks, Sizes
// and Indexes nil. The overlay (mergedInstances) decodes one
// statefs_cluster_namespace_member_state row per namespace on the group —
// O(namespaces), 64 ms at 10k — and two readers ride it every two seconds
// on every directory pod without ever reading those maps: the telemetry
// sampler and the console's group view (PERF-2).
// Nil, not empty, so a reader that does want per-namespace detail cannot
// mistake this listing for the merged one.
func (s *Store) InstancesByGroupLite(ctx context.Context, nodeID string) ([]cluster.Instance, error) {
	rows, err := s.db.QueryContext(ctx, instanceGroupQuery, nodeID)
	if err != nil {
		return nil, fmt.Errorf("instances: %w", err)
	}

	defer rows.Close()
	var out []cluster.Instance
	for rows.Next() {
		in, err := scanInstance(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, withoutNamespaceDetail(in))
	}

	return out, rows.Err()
}

// withoutNamespaceDetail drops an instance's per-namespace maps: what a
// LITE read answers, so nothing downstream can read a legacy capped blob
// as the merged picture, and nothing tenant-facing can leak another
// tenant's namespace names through it (SR-29's rule).
func withoutNamespaceDetail(in cluster.Instance) cluster.Instance {
	in.Marks, in.Sizes, in.Indexes = nil, nil, nil
	return in
}

// queryer is the subset of *sql.DB / *sql.Tx that instancesForGroup needs,
// so the SAME group listing runs standalone (InstancesByGroup) or inside
// the promotion transaction (promoteOnce's override check, D4-13) without
// duplicating the SQL.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// instancesForGroup lists a replication group's members, most-caught-up
// first (by written_total). Shared by InstancesByGroup (reads outside any
// transaction) and promoteOnce (reads the pre-mutation state inside the
// SERIALIZABLE promotion transaction — D4-13 needs the group's current
// primary row and the candidate's marks from the SAME snapshot the CAS
// commits against).
// instanceGroupQuery lists one group's member rows, most-caught-up first.
const instanceGroupQuery = `SELECT instance_id, node_id, role, status, base_url, control_url, grpc_addr,
	        last_heartbeat, heartbeat_sent_at, registered_at, written_total, marks_json,
	        sizes_json::text, sizes_total_json::text, namespace_count, maintenance_json::text,
	        indexes_json::text, resources_json::text, position_kept_role,
	        read_requests_total, read_rows_total
	   FROM statefs_cluster_node_instance
	  WHERE node_id = $1
	  ORDER BY written_total DESC, instance_id`

func instancesForGroup(ctx context.Context, q queryer, nodeID string) ([]cluster.Instance, error) {
	rows, err := q.QueryContext(ctx, instanceGroupQuery, nodeID)
	if err != nil {
		return nil, fmt.Errorf("instances: %w", err)
	}

	defer rows.Close()
	var out []cluster.Instance
	for rows.Next() {
		in, err := scanInstance(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, in)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Overlay statefs_cluster_namespace_member_state, per namespace, on
	// top of the legacy capped blob just decoded above — see
	// mergedInstances and mergeNamespaceMemberState for the fallback rule.
	// Batched for the whole group, never one query per member.
	return mergedInstances(ctx, q, nodeID, out)
}

// referencePrimary reads nodeID's REFERENCE PRIMARY — the instance row that
// most recently held PRIMARY role, or, when a re-registration flipped that
// row's role away, the instance the group's term ledger last promoted
// (D4-13's promotion freshness floor; cluster.ReferencePrimary applies the
// preference between the two).
//
// One narrow query fetches every row that can be the reference (see the
// comment in the body); the term ledger is read first, one indexed row,
// so the promotion transaction pays for nothing else.
//
// found=false: the roster holds no primary record for this group at all
// (see cluster.ReferencePrimary's doc comment for what that means).
func referencePrimary(ctx context.Context, q queryer, nodeID string) (cluster.Instance, bool, error) {
	const columns = `SELECT instance_id, node_id, role, status, base_url, control_url, grpc_addr,
	                        last_heartbeat, heartbeat_sent_at, registered_at, written_total, marks_json,
	                        sizes_json::text, sizes_total_json::text, namespace_count, maintenance_json::text,
	                        indexes_json::text, resources_json::text, position_kept_role,
	                        read_requests_total, read_rows_total
	                   FROM statefs_cluster_node_instance`

	// The rows that can be the reference, and no others: a PRIMARY-role row,
	// the instance the term ledger last promoted, and a row whose kept
	// position was reported while it held PRIMARY. cluster.ReferencePrimary
	// then chooses between them, so this lookup and the reaper's (which
	// hands it the whole group) can never disagree about who the reference
	// is — they did, once: this query knew only the first two sources, so
	// overriding a group whose first primary was raw-registered and had
	// since restarted recorded no FLOOR OVERRIDDEN tag although the console
	// had just shown the block. Still narrow: never the group's
	// heartbeat-churning replicas.
	lastPromoted, err := lastPromotedInstance(ctx, q, nodeID)
	if err != nil {
		return cluster.Instance{}, false, err
	}

	rows, err := q.QueryContext(ctx, columns+`
		 WHERE node_id = $1
		   AND (role = 'PRIMARY' OR position_kept_role = 'PRIMARY' OR instance_id = $2)`, nodeID, lastPromoted)
	if err != nil {
		return cluster.Instance{}, false, fmt.Errorf("reference primary: %w", err)
	}

	defer rows.Close()
	var candidates []cluster.Instance
	for rows.Next() {
		in, err := scanInstance(rows)
		if err != nil {
			return cluster.Instance{}, false, err
		}

		candidates = append(candidates, in)
	}

	if err := rows.Err(); err != nil {
		return cluster.Instance{}, false, err
	}

	// The reference primary's evidence must be as complete as any other
	// reader's — see mergedInstances. This candidate set is small (a
	// PRIMARY-role row, at most one kept-position row, and the
	// last-promoted instance), so the extra queries cost nothing the
	// promotion transaction needs to worry about.
	merged, err := mergedInstances(ctx, q, nodeID, candidates)
	if err != nil {
		return cluster.Instance{}, false, err
	}

	primary, found := cluster.ReferencePrimary(merged, lastPromoted)
	return primary, found, nil
}

// lastPromotedInstance names the instance the group's term ledger last
// promoted — the group's most recent leader by the one record that role
// churn cannot rewrite (a member's own re-registration rewrites its role;
// the ledger is append-only). "" when the group has no ledger row at all:
// a group whose primary was raw-registered through the register-instance
// route rather than installed by Promote has no promotion on record.
func lastPromotedInstance(ctx context.Context, q queryer, nodeID string) (string, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT promoted_instance_id FROM statefs_cluster_term_ledger
		  WHERE node_id = $1 ORDER BY term DESC LIMIT 1`, nodeID)
	if err != nil {
		return "", fmt.Errorf("last promoted instance: %w", err)
	}

	defer rows.Close()
	if !rows.Next() {
		return "", rows.Err()
	}

	var id string
	if err := rows.Scan(&id); err != nil {
		return "", err
	}

	return id, rows.Err()
}

// CurrentTerm returns the group's leadership term (the fencing token source).
func (s *Store) CurrentTerm(ctx context.Context, nodeID string) (int64, error) {
	var term int64
	err := s.db.QueryRowContext(ctx,
		`SELECT current_term FROM statefs_cluster_node WHERE node_id = $1`, nodeID).Scan(&term)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, cluster.ErrNodeNotFound
	}

	return term, err
}

// TermRecordOf returns one promotion event from the term ledger — the
// authoritative FORK POINT for the transition INTO that term (RFC-0003 §2:
// a rejoiner whose head exceeds these positions carries a forked suffix).
// ErrNodeNotFound when the group has no ledger row at that term.
func (s *Store) TermRecordOf(ctx context.Context, nodeID string, term int64) (cluster.TermRecord, error) {
	rec := cluster.TermRecord{NodeID: nodeID, Term: term}
	var marks string
	err := s.db.QueryRowContext(ctx,
		`SELECT promoted_instance_id, fork_positions_json::text, reason, at
		   FROM statefs_cluster_term_ledger WHERE node_id = $1 AND term = $2`,
		nodeID, term).Scan(&rec.PromotedInstance, &marks, &rec.Reason, &rec.At)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, cluster.ErrNodeNotFound
	}

	if err != nil {
		return rec, fmt.Errorf("term record: %w", err)
	}

	if err := json.Unmarshal([]byte(marks), &rec.PromotionMarks); err != nil {
		return rec, fmt.Errorf("term record marks: %w", err)
	}

	return rec, nil
}

// TermRecords lists a group's promotion history, newest first (capped).
// Every leadership change with its reason — the group's story: switchover
// vs failover, who, when.
func (s *Store) TermRecords(ctx context.Context, nodeID string, limit int) ([]cluster.TermRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT term, promoted_instance_id, fork_positions_json::text, reason, at
		   FROM statefs_cluster_term_ledger
		  WHERE node_id = $1 ORDER BY term DESC LIMIT $2`, nodeID, limit)
	if err != nil {
		return nil, fmt.Errorf("term records: %w", err)
	}

	defer rows.Close()
	var out []cluster.TermRecord
	for rows.Next() {
		rec := cluster.TermRecord{NodeID: nodeID}
		var marks string
		if err := rows.Scan(&rec.Term, &rec.PromotedInstance, &marks, &rec.Reason, &rec.At); err != nil {
			return nil, err
		}

		_ = json.Unmarshal([]byte(marks), &rec.PromotionMarks)
		out = append(out, rec)
	}

	return out, rows.Err()
}

// scanInstance reads one instance row (works for Row and Rows).
func scanInstance(row interface{ Scan(...any) error }) (cluster.Instance, error) {
	var in cluster.Instance
	var role, status, marks, sizes, keptRole string
	var totalJSON, maintJSON, indexesJSON, resourcesJSON sql.NullString
	var sentAt sql.NullTime
	err := row.Scan(&in.ID, &in.NodeID, &role, &status, &in.BaseURL, &in.ControlURL, &in.GRPCAddr,
		&in.LastHeartbeat, &sentAt, &in.RegisteredAt, &in.WrittenTotal, &marks, &sizes,
		&totalJSON, &in.NamespaceCount, &maintJSON, &indexesJSON, &resourcesJSON, &keptRole,
		&in.ReadRequestsTotal, &in.ReadRowsTotal)
	if err != nil {
		return in, err
	}

	in.Role, in.Status = cluster.Role(role), cluster.InstanceStatus(status)
	in.PositionKeptRole = cluster.Role(keptRole)
	if sentAt.Valid {
		t := sentAt.Time
		in.HeartbeatSentAt = &t
	}

	if err := json.Unmarshal([]byte(marks), &in.Marks); err != nil {
		return in, fmt.Errorf("unmarshal marks: %w", err)
	}

	if err := json.Unmarshal([]byte(sizes), &in.Sizes); err != nil {
		return in, fmt.Errorf("unmarshal sizes: %w", err)
	}

	// The reported index state is a MAP like marks and sizes, so a
	// malformed document is an error, not something to shrug at: shrugging
	// would answer "this member reports no indexes", which the directory
	// would aggregate as "not ready" without anyone knowing why.
	if reported, ok := decodableJSON(indexesJSON); ok {
		if err := json.Unmarshal(reported, &in.Indexes); err != nil {
			return in, fmt.Errorf("unmarshal indexes: %w", err)
		}
	}

	// The two optional documents stay best effort, as they have been:
	// unreadable reads as unreported, and both are telemetry.
	if reported, ok := decodableJSON(maintJSON); ok {
		var m cluster.Maintenance
		if err := json.Unmarshal(reported, &m); err == nil {
			in.Maintenance = &m
		}
	}

	if reported, ok := decodableJSON(totalJSON); ok {
		var total cluster.NamespaceSize
		if err := json.Unmarshal(reported, &total); err == nil {
			in.SizesTotal = &total
		}
	}

	// Resources is telemetry (RFC-0020, I-6): best effort, like
	// Maintenance and SizesTotal — unreadable reads as unreported.
	if reported, ok := decodableJSON(resourcesJSON); ok {
		var res resources.Resources
		if err := json.Unmarshal(reported, &res); err == nil {
			in.Resources = &res
		}
	}

	return in, nil
}

// decodableJSON tells a nullable jsonb column that holds something from
// the three ways it holds nothing: SQL NULL, the empty string, and the
// JSON document `null` (which is what marshalling a nil map writes).
func decodableJSON(column sql.NullString) ([]byte, bool) {
	if !column.Valid || column.String == "" || column.String == "null" {
		return nil, false
	}

	return []byte(column.String), true
}

// isSerializationFailure reports a Postgres serialization conflict (SQLSTATE
// 40001) — the expected, retryable outcome when a SERIALIZABLE promotion races
// concurrent heartbeat updates on the same rows.
func isSerializationFailure(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code == "40001"
}

// Promote is the PG-arbiter (D4-4): in ONE transaction it demotes the dead
// primary, promotes the named candidate, bumps the group term, and records
// the promotion event (the candidate's written positions = the FORK POINT,
// RFC-0003 §5). The WHERE predicates are the compare-and-swap: a concurrent
// promotion loses on the unique-live-primary index or the term ledger PK and
// rolls back — at most one winner per term, guaranteed by Postgres.
//
//	nodeID      the replication GROUP whose leadership changes.
//	candidateID the instance to promote — must be an ACTIVE REPLICA of that
//	            group at CAS time, or the promotion is refused
//	            (ErrNodeNotFound). Promoting the current leader is an
//	            idempotent no-op returning the current term.
//	reason      free text recorded in the term ledger ("switchover from X",
//	            "reaper: primary dead") — the audit trail, never parsed.
//
// Returns the term the candidate now leads at.
func (s *Store) Promote(
	ctx context.Context,
	nodeID, candidateID string,
	// --
	reason string) (int64, error) {
	return s.PromoteWithFork(ctx, nodeID, candidateID, reason, nil)
}

// PromoteWithFork is Promote with the TRUE fork positions supplied by a
// drained leader. The ledger's default fork source — the candidate's last
// heartbeat marks — is up to a heartbeat STALE; after a clean drain the
// real heads exceed it, and recording the stale numbers makes every
// follower's rejoin gate see a PHANTOM forked suffix (observed live:
// fork=647350 vs true head=648000 → whole-namespace discard → a
// 20M-row bootstrap for a fork that never existed). A drained leader
// passes the exact heads it verified; nil keeps the marks fallback
// (failover — where staleness is conservative-safe).
//
//	forkPositions per-namespace TRUE positions at the leadership change,
//	              or nil to record the candidate's reported marks.
func (s *Store) PromoteWithFork(
	ctx context.Context,
	nodeID, candidateID, reason string,
	forkPositions map[string]cluster.Marks) (int64, error) {
	return s.promote(ctx, nodeID, candidateID, reason, forkPositions, false)
}

// PromoteIfLeaderless is Promote for the reaper: it goes through only if
// the group has no live PRIMARY at promote time (DB-3, code review
// 2026-09-21). The reaper decides from a snapshot; a primary installed
// after that snapshot — a switchover, another sweeper — would otherwise
// be deposed by a promotion answering a question already settled.
// Answers cluster.ErrGroupHasPrimary instead, and changes nothing.
func (s *Store) PromoteIfLeaderless(ctx context.Context, nodeID, candidateID, reason string) (int64, error) {
	return s.promote(ctx, nodeID, candidateID, reason, nil, true)
}

func (s *Store) promote(ctx context.Context, nodeID, candidateID, reason string,
	forkPositions map[string]cluster.Marks, requireLeaderless bool) (int64, error) {
	// SERIALIZABLE transactions lose races against concurrent heartbeat
	// UPDATEs with SQLSTATE 40001 — retryable by definition. Without this
	// loop, manual promotion is effectively broken under any live heartbeat
	// load (found by the cluster demo: every switchover 409'd).
	var term int64
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		term, err = s.promoteOnce(ctx, nodeID, candidateID, reason, forkPositions, requireLeaderless)
		if !isSerializationFailure(err) {
			return term, err
		}

		time.Sleep(time.Duration(10+attempt*20) * time.Millisecond)
	}

	return term, err
}

// promoteOnce is one attempt of the promotion transaction.
func (s *Store) promoteOnce(ctx context.Context, nodeID, candidateID, reason string, forkPositions map[string]cluster.Marks, requireLeaderless bool) (int64, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return 0, fmt.Errorf("promote begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// Idempotency: promoting the instance that ALREADY leads is a no-op
	// returning the current term — without this, two concurrent identical
	// switchovers would demote-then-repromote and burn a term each. This
	// read is intentionally the single row by PRIMARY KEY (instance_id),
	// same as before D4-13 — narrow, so it never contends with another
	// instance's heartbeat.
	//
	// sizes_json rides along because it is the merge rule's discriminator:
	// the namespaces in the candidate's LAST-SENT capped detail take their
	// evidence from that blob rather than from a table row that a capped
	// beat may not have reached yet (mergeNamespaceMemberState).
	var curRole, curStatus, candidateMarksJSON string
	var candidateSizesJSON sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT role, status, marks_json::text, sizes_json::text FROM statefs_cluster_node_instance
		  WHERE instance_id = $1 AND node_id = $2`, candidateID, nodeID).
		Scan(&curRole, &curStatus, &candidateMarksJSON, &candidateSizesJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, cluster.ErrNodeNotFound
	}

	if err != nil {
		return 0, err // incl. serialization failures — surfaced for retry
	}

	if curRole == string(cluster.RolePrimary) && curStatus != string(cluster.InstanceDead) {
		var term int64
		if err := tx.QueryRowContext(ctx,
			`SELECT current_term FROM statefs_cluster_node WHERE node_id = $1`, nodeID).Scan(&term); err != nil {
			return 0, fmt.Errorf("promote current term: %w", err)
		}

		return term, tx.Commit()
	}

	// RFC-0029 I-4: never promote a member with an unconfirmed pending
	// delete — its digest would list the deleted namespace and every
	// follower would install it again. Checked INSIDE this transaction, so
	// every promotion path (manual, switchover, reaper) is covered. A
	// teardown writing rows concurrently (read committed, outside SSI)
	// locks and bumps the group row this transaction bumps for the term
	// (UnpinWithPendingDeletes): committed first, it fails this commit
	// with a serialization error and the retry reads its rows; waiting on
	// this one, it then sees the candidate PRIMARY and refuses the unpin.
	pending, err := pendingNamespacesOf(ctx, tx, candidateID)
	if err != nil {
		return 0, fmt.Errorf("promote pending deletes: %w", err)
	}

	if len(pending) > 0 {
		return 0, &cluster.UnappliedDeletesError{Instance: candidateID, Namespaces: pending}
	}

	// The still-leaderless guard, inside the serializable transaction so
	// it reads the same rows the demote below will write: a live PRIMARY
	// other than the candidate means the reaper's snapshot is stale.
	if requireLeaderless {
		var livePrimary bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM statefs_cluster_node_instance
			                 WHERE node_id = $1 AND role = 'PRIMARY' AND status <> 'DEAD' AND instance_id <> $2)`,
			nodeID, candidateID).Scan(&livePrimary); err != nil {
			return 0, fmt.Errorf("promote leaderless check: %w", err)
		}

		if livePrimary {
			return 0, cluster.ErrGroupHasPrimary
		}
	}

	// D4-13: does the candidate clear the promotion freshness floor against
	// the group's REFERENCE PRIMARY (the row that most recently held
	// PRIMARY role — cluster.ReferencePrimary)? This lookup is scoped to
	// role='PRIMARY' rows ONLY (referencePrimary above), never the whole
	// group: those rows are exactly what the demote step just below
	// already writes to, so this read adds no NEW contention with the
	// group's replicas' routine heartbeats. A shortfall here does NOT
	// refuse the promotion — this transaction is reached only from an
	// override (a manual/failover promote past a blocked group) or a
	// switchover/reaper call that has ALREADY verified freshness by its
	// own means (drainTo's candidateHolds, or ReapInstances' own
	// FloorShortfall pre-filter), so a shortfall here should be rare and,
	// when it happens, is exactly the override the ledger must record.
	//
	// What the candidate HOLDS is its reported marks folded with
	// forkPositions (cluster.HeldMarks): a drained switchover passes the
	// positions it proved the candidate reached, and comparing stale
	// heartbeat marks instead would tag every switchover under write load
	// as an override — burying the real ones.
	var candidateMarks map[string]cluster.Marks
	if err := json.Unmarshal([]byte(candidateMarksJSON), &candidateMarks); err != nil {
		return 0, fmt.Errorf("promote candidate marks: %w", err)
	}

	var candidateSizes map[string]cluster.NamespaceSize
	if reported, ok := decodableJSON(candidateSizesJSON); ok {
		if err := json.Unmarshal(reported, &candidateSizes); err != nil {
			return 0, fmt.Errorf("promote candidate sizes: %w", err)
		}
	}

	// The candidate's evidence gets the same per-namespace overlay the
	// reference primary's does just below, read INSIDE this transaction so
	// both sides come from one snapshot: comparing a merged primary
	// against an unmerged candidate would make a NEW member look short on
	// namespaces its MarksCap-capped blob simply never carried, exactly
	// the false shortfall this whole change exists to remove.
	mergedCandidate, err := mergedInstances(ctx, tx, nodeID,
		[]cluster.Instance{{ID: candidateID, NodeID: nodeID, Marks: candidateMarks, Sizes: candidateSizes}})
	if err != nil {
		return 0, fmt.Errorf("promote candidate member state: %w", err)
	}

	candidateMarks = mergedCandidate[0].Marks

	primary, primaryFound, err := referencePrimary(ctx, tx, nodeID)
	if err != nil {
		return 0, fmt.Errorf("promote reference primary: %w", err)
	}

	if primaryFound {
		held := cluster.HeldMarks(candidateMarks, forkPositions)
		if ns, primaryWritten, candidateWritten, ok := cluster.FloorShortfall(primary.Marks, held); !ok {
			reason = fmt.Sprintf("%s — FLOOR OVERRIDDEN: namespace %s primary_written=%d candidate_written=%d",
				reason, ns, primaryWritten, candidateWritten)
		}
	}

	// Demote the group's current primary — ALIVE OR DEAD — inside the txn.
	// A live primary being demoted is the SWITCHOVER case (D4-11): at the
	// directory level manual promotion is switchover intent (the data-plane
	// drain is node-side, P5); the failover case (reaper) only reaches here
	// after the primary is DEAD. The unique live-primary index + serializable
	// isolation still admit exactly one winner per term under races.
	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_cluster_node_instance SET role = 'REPLICA'
		  WHERE node_id = $1 AND role = 'PRIMARY'`, nodeID); err != nil {
		return 0, fmt.Errorf("promote demote: %w", err)
	}

	// The CAS: candidate must be a LIVE replica of this group.
	res, err := tx.ExecContext(ctx,
		`UPDATE statefs_cluster_node_instance SET role = 'PRIMARY'
		  WHERE instance_id = $1 AND node_id = $2 AND role = 'REPLICA' AND status = 'ACTIVE'`,
		candidateID, nodeID)
	if err != nil {
		return 0, fmt.Errorf("promote cas: %w", err)
	}

	if n, _ := res.RowsAffected(); n != 1 {
		return 0, cluster.ErrNodeNotFound
	}

	// Bump the term on the group row and read it back.
	var term int64
	if err := tx.QueryRowContext(ctx,
		`UPDATE statefs_cluster_node SET current_term = current_term + 1
		  WHERE node_id = $1 RETURNING current_term`, nodeID).Scan(&term); err != nil {
		return 0, fmt.Errorf("promote term: %w", err)
	}

	// Ledger: the promotion event, positions included (fork-point source).
	//
	// RFC-0024: when the caller supplies
	// no forkPositions — EVERY crash failover (ReapInstances' Promote(...,
	// nil) call) and every manual failover — the fork point used to fall
	// back to the candidate's raw marks_json, i.e. only its MarksCap-64
	// largest namespaces (D4-1). A returning ex-primary's rejoin gate
	// (node/loops.go runGate) reads this record and reconciles a forked
	// suffix ONLY for namespaces present in it, skipping on absence rather
	// than risk destroying good data — so a namespace outside the old
	// candidate's top 64 was never reconciled after a crash failover, and
	// a never-adopted forked suffix survived there for good. candidateMarks
	// by this point is ALREADY the merged, uncapped picture (the overlay a
	// few lines above), so using it here instead of the raw column closes
	// exactly that gap. The graceful-switchover path (forkPositions
	// non-nil, node/loops.go Switchover) is UNCHANGED — it already supplies
	// the true heads of every namespace it drained. runGate's own
	// "absent means skip, never truncate on ambiguity" rule is untouched:
	// an OLD ledger row recorded before this change stays capped forever,
	// exactly as it does today.
	effectiveFork := forkPositions
	if effectiveFork == nil {
		effectiveFork = candidateMarks
	}

	// fork_positions_json is NOT NULL DEFAULT '{}'::jsonb (schema.sql): a
	// candidate with no marks at all (never heartbeated, e.g. the fresh-
	// group vacuous-floor case) must still record an empty object, never a
	// SQL NULL that would violate the column — forkJSON(nil) answers Go
	// nil precisely for that case, so it is caught here rather than left
	// to the database to reject.
	forkPositionsJSON := forkJSON(effectiveFork)
	if forkPositionsJSON == nil {
		forkPositionsJSON = "{}"
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_cluster_term_ledger (node_id, term, promoted_instance_id, fork_positions_json, reason)
		 VALUES ($1, $2, $3, $4::jsonb, $5)`,
		nodeID, term, candidateID, forkPositionsJSON, reason); err != nil {
		return 0, fmt.Errorf("promote ledger: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("promote commit: %w", err)
	}

	return term, nil
}

// sweepID keys the single row of statefs_cluster_sweep.
const sweepID = "instances"

// recordSweep stamps this sweep in the watermark row and reports whether
// liveness may be judged now. It may not while a grace window is open —
// one the previous sweep opened, or one this sweep opens because the
// previous sweep is older than deadTTL (the referee was away for at least
// a whole dead window). The grace is one suspectTTL: the time a live
// member needs to be heard. The very first sweep of a database has no
// previous one and judges at once: a fresh install is not an outage.
func (s *Store) recordSweep(ctx context.Context, now time.Time, suspectTTL, deadTTL time.Duration) (judge bool, err error) {
	var last time.Time
	var grace sql.NullTime
	err = s.db.QueryRowContext(ctx,
		`SELECT last_sweep_at, grace_until FROM statefs_cluster_sweep WHERE id = $1`, sweepID).Scan(&last, &grace)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = s.db.ExecContext(ctx,
			`INSERT INTO statefs_cluster_sweep (id, last_sweep_at, grace_until) VALUES ($1, $2, NULL)
			   ON CONFLICT (id) DO UPDATE SET last_sweep_at = EXCLUDED.last_sweep_at`, sweepID, now)
		if err != nil {
			return false, fmt.Errorf("record first sweep: %w", err)
		}

		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("read sweep watermark: %w", err)
	}

	graceUntil := sql.NullTime{}
	switch {
	case now.Sub(last) > deadTTL:
		// The referee was away longer than a dead window: open grace.
		graceUntil = sql.NullTime{Time: now.Add(suspectTTL), Valid: true}
	case grace.Valid && now.Before(grace.Time):
		// A grace window opened earlier is still running.
		graceUntil = grace
	}

	if _, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_sweep SET last_sweep_at = $2, grace_until = $3 WHERE id = $1`,
		sweepID, now, graceUntil); err != nil {
		return false, fmt.Errorf("record sweep: %w", err)
	}

	return !graceUntil.Valid, nil
}

// SweepGrace reports the open liveness-grace window, if any: until when
// the sweeper is holding its judgement after a directory outage (see
// recordSweep). For the reap loop's log line and for tests.
func (s *Store) SweepGrace(ctx context.Context) (until time.Time, open bool, err error) {
	var grace sql.NullTime
	err = s.db.QueryRowContext(ctx,
		`SELECT grace_until FROM statefs_cluster_sweep WHERE id = $1`, sweepID).Scan(&grace)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}

	if err != nil {
		return time.Time{}, false, fmt.Errorf("read sweep grace: %w", err)
	}

	if !grace.Valid || !time.Now().UTC().Before(grace.Time) {
		return time.Time{}, false, nil
	}

	return grace.Time, true, nil
}

// ReapInstances advances instance liveness in two stages and performs the
// PG-arbiter's one job for every LEADERLESS group:
//
//	ACTIVE  --suspectTTL-->  SUSPECT  --deadTTL-->  DEAD
//
// A group is leaderless when it has no live primary — whether the primary
// went DEAD (failover), or a deposed primary re-registered as a REPLICA
// before the ladder finished (rejoin racing the reaper), or a total outage
// left the group headless until a survivor revived (SCENARIOS S6 healing).
// Leaderlessness is recomputed from CURRENT state every sweep, never from
// this sweep's transitions: a group whose promotion could not happen when
// its primary died (no ACTIVE replica yet) is retried the moment a
// candidate appears. For each such group, ACTIVE replicas are tried in
// most-caught-up order (written_total DESC), but D4-13 (RFC-0005 §14) gates
// each one first: a candidate is promoted only if its per-namespace WRITTEN
// marks are at least the group's REFERENCE PRIMARY's last-reported ones
// (cluster.ReferencePrimary + cluster.FloorShortfall) — otherwise it is
// SKIPPED, never promoted, and the next candidate is tried. If no candidate
// clears the floor, the group is left leaderless on purpose (retried next
// sweep; the operator's manual promote, cluster/pkg/postgres's Promote /
// PromoteWithFork, remains an explicit OVERRIDE that still works and says
// so in the ledger). Returns the promotion term per group that WAS
// promoted, and, for every group left blocked this sweep with at least one
// candidate that fell short, the facts behind it (cluster.PromotionBlock) —
// callers use the second map to log a state CHANGE, not every sweep (see
// cluster/cmd/statefs-node-cluster/main.go's instanceReapLoop).
//
//	suspectTTL heartbeat silence before an ACTIVE instance turns SUSPECT.
//	deadTTL    heartbeat silence before a SUSPECT instance turns DEAD —
//	           this is the promotion threshold, and every member's lease
//	           must expire BELOW it (the pairing rule, D4-12).
func (s *Store) ReapInstances(
	ctx context.Context,
	suspectTTL, deadTTL time.Duration) (map[string]int64, map[string]cluster.PromotionBlock, error) {
	now := time.Now().UTC()

	// Stages 1 and 2 judge liveness from last_heartbeat, which is only
	// evidence while the referee itself was there to hear. The sweep
	// watermark says whether it was (STAB-REP-6): a gap longer than the
	// DEAD TTL since the previous sweep means this directory was away long
	// enough to have missed a whole dead window (a shorter gap is benign:
	// a SUSPECT that reports again resumes) — every instance's
	// last_heartbeat is stale for the same reason, and
	// judging on it now would take healthy primaries ACTIVE -> SUSPECT ->
	// DEAD in one pass and force a fleet-wide re-election. So the first
	// sweep back opens a grace window of one suspect TTL, and no liveness
	// transition runs until it has closed — long enough for every live
	// member to be heard again. Stage 3 still runs: it only ever acts on a
	// group that is ALREADY leaderless.
	judge, err := s.recordSweep(ctx, now, suspectTTL, deadTTL)
	if err != nil {
		return nil, nil, err
	}

	if judge {
		// Stage 1: stale ACTIVE -> SUSPECT.
		if _, err := s.db.ExecContext(ctx,
			`UPDATE statefs_cluster_node_instance SET status = 'SUSPECT'
			  WHERE status = 'ACTIVE' AND last_heartbeat < $1`, now.Add(-suspectTTL)); err != nil {
			return nil, nil, fmt.Errorf("reap suspect: %w", err)
		}

		// Stage 2: long-stale SUSPECT -> DEAD.
		if _, err := s.db.ExecContext(ctx,
			`UPDATE statefs_cluster_node_instance SET status = 'DEAD'
			  WHERE status = 'SUSPECT' AND last_heartbeat < $1`, now.Add(-deadTTL)); err != nil {
			return nil, nil, fmt.Errorf("reap dead: %w", err)
		}
	}

	// Stage 3: find every group that has a viable candidate but no live
	// primary, regardless of HOW it became leaderless.
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT i.node_id
		   FROM statefs_cluster_node_instance i
		  WHERE i.status = 'ACTIVE' AND i.role = 'REPLICA'
		    AND NOT EXISTS (
		      SELECT 1 FROM statefs_cluster_node_instance p
		       WHERE p.node_id = i.node_id
		         AND p.role = 'PRIMARY' AND p.status <> 'DEAD')`)
	if err != nil {
		return nil, nil, fmt.Errorf("reap leaderless scan: %w", err)
	}

	defer rows.Close()
	leaderless := map[string]bool{}
	for rows.Next() {
		var nodeID string
		if err := rows.Scan(&nodeID); err != nil {
			return nil, nil, err
		}

		leaderless[nodeID] = true
	}

	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	// Promotion pass: for each leaderless group, promote the most-caught-up
	// live replica that clears the D4-13 floor. Promote's CAS makes
	// concurrent reapers race-safe: exactly one wins per term; losers get
	// ErrNodeNotFound and move on.
	promoted := map[string]int64{}
	blocked := map[string]cluster.PromotionBlock{}
	for nodeID := range leaderless {
		members, err := s.InstancesByGroup(ctx, nodeID) // written_total DESC
		if err != nil {
			return promoted, blocked, err
		}

		// The leaderless scan above is a SNAPSHOT: another directory
		// replica's reaper (or an operator's promote) may have given this
		// group a leader in between. Re-check against the rows just read —
		// otherwise a loser of that race walks a member list whose new
		// PRIMARY no longer counts as a candidate, finds only the short
		// replicas, and reports a floor block for a group that is being
		// led, turning one promotion into warn lines, console badges and
		// events on every other replica
		// (TestPromotionFloor_NoBlockReportedWhenACandidateQualifies).
		if hasLivePrimary(members) {
			continue
		}

		// found=false (the roster holds no primary record for this group at
		// all — see cluster.ReferencePrimary's doc comment) leaves
		// primary.Marks nil, which FloorShortfall treats as vacuous: every
		// candidate qualifies, same as today's behavior. This is
		// deliberate — with nothing on file to compare against, refusing to
		// promote would deadlock a group whose primary record was
		// deregistered (D4-13's documented, accepted gap; see the RFC-0005
		// §14 amendment).
		//
		// The ledger lookup runs only when no PRIMARY-role row is on file
		// (a restarted ex-primary re-registers as a REPLICA, erasing the
		// role but not the evidence) — never on the common path.
		primary, found := cluster.ReferencePrimary(members, "")
		if !found {
			lastPromoted, err := lastPromotedInstance(ctx, s.db, nodeID)
			if err != nil {
				return promoted, blocked, err
			}

			primary, found = cluster.ReferencePrimary(members, lastPromoted)
		}

		var blockedOnBest cluster.PromotionBlock
		haveBlocked, anyQualified := false, false
		for _, m := range members {
			if m.Role != cluster.RoleReplica || m.Status != cluster.InstanceActive {
				continue
			}

			// A KEPT position is evidence about the past, not a claim the
			// member is making now: this row re-registered without one and
			// has not heartbeated since, so nobody yet knows whether it
			// still holds what it last reported (a member that came back
			// on a fresh disk holds nothing). Promoting on it would hand
			// leadership to a possibly-empty member over a replica that
			// demonstrably holds the rows. It is SKIPPED this sweep and
			// deliberately NOT reported as a block — "awaiting its first
			// heartbeat" is not a floor shortfall, and it resolves itself
			// within one heartbeat interval. The row is still a perfectly
			// good REFERENCE primary above: what it last reported is
			// exactly the evidence the floor needs about the dead leader.
			if m.PositionUnconfirmed() {
				continue
			}

			if ns, primaryWritten, candidateWritten, ok := cluster.FloorShortfall(primary.Marks, m.Marks); !ok {
				if !haveBlocked { // members is written_total DESC: first miss = best candidate
					blockedOnBest = cluster.PromotionBlock{
						BestCandidate: m.ID, Namespace: ns,
						PrimaryWritten: primaryWritten, CandidateWritten: candidateWritten,
					}
					haveBlocked = true
				}

				continue
			}

			// This candidate CLEARS the floor. Whether or not our own
			// Promote call wins the race, the group is not floor-blocked:
			// a concurrent reaper promoting the same candidate is a
			// promotion, not a refusal, and reporting a block here would
			// log and badge one that nobody is enforcing.
			anyQualified = true
			term, err := s.PromoteIfLeaderless(ctx, nodeID, m.ID, reapPromotionReason(found, primary.ID, m.ID))
			if errors.Is(err, cluster.ErrGroupHasPrimary) {
				break // a primary arrived after the snapshot: nothing to do for this group
			}

			if errors.Is(err, cluster.ErrUnappliedDeletes) {
				// RFC-0029 I-4: this candidate still owes a delete; another
				// candidate may qualify, so move on.
				slog.Warn("reaper: candidate skipped, it has unapplied deletes",
					"node_id", nodeID, "candidate", m.ID, "error", err)
				continue
			}

			if err != nil {
				continue // lost the race or candidate died meanwhile: next candidate
			}

			promoted[nodeID] = term
			break
		}

		if haveBlocked && !anyQualified {
			blocked[nodeID] = blockedOnBest
		}
	}

	return promoted, blocked, nil
}

// reapPromotionReason names WHY the reaper's promotion pass installed this
// candidate, for the term ledger's audit trail (free text, never parsed —
// see Promote's doc comment).
//
// "reaper: primary dead" is the FAILOVER case, and it is the common one: a
// replica takes leadership from a leader that did not come back. It is
// true of nothing at all in the HEALING case, where the candidate IS the
// group's reference primary: the old leader restarted, re-registered as a
// REPLICA (a member's own registration rewrites its role — node/node.go's
// register), confirmed its kept position with a heartbeat, and is now
// promoted back into the role it already held
// (TestPromotionFloor_UnconfirmedCandidateIsNotAShortfall's second sweep).
// Reading "primary dead" on that ledger row sends an operator hunting for
// a failover that never happened, so the healing path says what happened.
//
// referenceFound guards the empty reference: cluster.ReferencePrimary
// returns a zero Instance when the roster remembers no primary at all, and
// its empty ID must never be read as a match.
func reapPromotionReason(referenceFound bool, referenceID, candidateID string) string {
	if referenceFound && referenceID == candidateID {
		return "reaper: primary returned and resumed"
	}

	return "reaper: primary dead"
}

// hasLivePrimary reports whether a group's member rows already show a
// leader — the same predicate the leaderless scan's NOT EXISTS uses
// (role PRIMARY, status not DEAD), applied to rows in hand.
func hasLivePrimary(members []cluster.Instance) bool {
	for _, m := range members {
		if m.Role == cluster.RolePrimary && m.Status != cluster.InstanceDead {
			return true
		}
	}

	return false
}

// PrimaryOf returns the group's current PRIMARY role-holder (role is the
// authority — a SUSPECT primary still routes; only DEAD disqualifies, and
// the unique live-primary index guarantees at most one row).
func (s *Store) PrimaryOf(ctx context.Context, nodeID string) (cluster.Instance, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT instance_id, node_id, role, status, base_url, control_url, grpc_addr,
		        last_heartbeat, heartbeat_sent_at, registered_at, written_total, marks_json,
		        sizes_json::text, sizes_total_json::text, namespace_count, maintenance_json::text,
		        indexes_json::text, resources_json::text, position_kept_role,
		        read_requests_total, read_rows_total
		   FROM statefs_cluster_node_instance
		  WHERE node_id = $1 AND role = 'PRIMARY' AND status <> 'DEAD'`, nodeID)

	in, err := scanInstance(row)
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.Instance{}, false, nil
	}

	if err != nil {
		return cluster.Instance{}, false, err
	}

	// The group view's per-namespace sizes (handleGroupNamespaces reads
	// PrimaryOf().Sizes) must see the same merged picture every other
	// reader does.
	merged, err := mergedInstances(ctx, s.db, nodeID, []cluster.Instance{in})
	if err != nil {
		return cluster.Instance{}, false, err
	}

	return merged[0], true, nil
}

// PrimaryOfLite is PrimaryOf WITHOUT the per-namespace overlay: the
// primary's row only, Marks/Sizes/Indexes nil. The route and resolve
// answers, and the switchover admin verb, keep five scalar fields of the
// primary and nothing else, yet PrimaryOf ran the whole group's
// mergedInstances for them — O(namespaces), 26 ms at 10k and 127 ms at
// 50k on the pool the heartbeats share, for data the SR-29 view never
// exposes (PERF-1). Anything that reads the primary's Sizes or Marks
// must keep calling PrimaryOf.
func (s *Store) PrimaryOfLite(ctx context.Context, nodeID string) (cluster.Instance, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT instance_id, node_id, role, status, base_url, control_url, grpc_addr,
		        last_heartbeat, heartbeat_sent_at, registered_at, written_total, marks_json,
		        sizes_json::text, sizes_total_json::text, namespace_count, maintenance_json::text,
		        indexes_json::text, resources_json::text, position_kept_role,
		        read_requests_total, read_rows_total
		   FROM statefs_cluster_node_instance
		  WHERE node_id = $1 AND role = 'PRIMARY' AND status <> 'DEAD'`, nodeID)

	in, err := scanInstance(row)
	if errors.Is(err, sql.ErrNoRows) {
		return cluster.Instance{}, false, nil
	}

	if err != nil {
		return cluster.Instance{}, false, err
	}

	return withoutNamespaceDetail(in), true, nil
}

// forkJSON renders supplied fork positions for the ledger insert (nil ->
// SQL NULL -> the candidate's stored marks are used instead).
func forkJSON(fork map[string]cluster.Marks) any {
	if fork == nil {
		return nil
	}

	b, err := json.Marshal(fork)
	if err != nil {
		return nil
	}

	return string(b)
}

// DeregisterInstance removes one member from the roster — the DELIBERATE
// leave (operator/console scale-down). Refused for a live PRIMARY (demote
// or switch over first); a DEAD primary may be removed. Once the row is
// gone, the group leader's roster prune evicts the member's retention
// marks and the WAL floor advances past it — dying alone never does this
// (2026-07-28, user: a dead follower is different from a removed one).
//
//	instanceID the member to remove.
//
// RFC-0029: the member becomes DEPARTED in the same statement
// (statefs_departed_instance), exactly as a purge does. Leaving the roster
// is what makes the delete fan-out blind to it, and the chart's members
// are StatefulSet ordinals with their own volumes, so a deregistered id
// can come back holding its data; a namespace deleted meanwhile must
// still be a pending row for it (I-1, I-2). Deregistering removes no
// pending row it already owes: those end only when it confirms them or
// the operator releases it, and so does the departed record (or a new
// registration, which puts it back on the roster).
//
// Returns false when the instance was unknown OR was a live primary.
func (s *Store) DeregisterInstance(
	ctx context.Context,
	// --
	instanceID string) (bool, error) {
	var removed string
	err := s.db.QueryRowContext(ctx,
		`WITH gone AS (
		   DELETE FROM statefs_cluster_node_instance
		    WHERE instance_id = $1
		      AND NOT (role = 'PRIMARY' AND status <> 'DEAD')
		   RETURNING instance_id, node_id)
		 INSERT INTO statefs_departed_instance (instance_id, node_id, departed_at)
		 SELECT instance_id, node_id, now() FROM gone
		 ON CONFLICT (instance_id) DO UPDATE SET node_id = EXCLUDED.node_id, departed_at = EXCLUDED.departed_at
		 RETURNING instance_id`, instanceID).Scan(&removed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("deregister instance: %w", err)
	}

	return true, nil
}

// PurgeInstances is the retention backstop: DEAD members silent past the
// purge TTL are removed from the roster entirely, releasing whatever WAL
// retention their marks still pinned on the group leader. The TTL is
// GENEROUS by design — a briefly-dead member must come back to a held
// floor and replay the WAL tail; only the long-gone re-seed from blocks.
//
// ONE row is never purged: the dead PRIMARY of a group that currently has
// no live primary (D4-13). That row's marks are the promotion freshness
// floor's entire evidence, and the floor has no expiry — purging it at
// InstancePurgeTTL (default 15 minutes) would have silently reversed a
// blocked group's verdict a quarter of an hour after the primary died,
// promoting the very replica the floor refused, with the console showing
// nothing but a routine purge line (TestPurgeKeepsTheFloorsEvidence).
// Nothing is leaked by keeping it: WAL retention is held by a group's
// LEADER for its followers, and a leaderless group has no leader holding
// anything. The row becomes purgeable again the moment leadership is
// settled — a promotion demotes it to REPLICA in the same transaction.
//
// RFC-0029 (SR-48): a purged member is not GONE, only off the roster —
// a node lost overnight comes back under the same StatefulSet ordinal
// with its volume. Each purged row becomes DEPARTED in the same statement
// (statefs_departed_instance), so a namespace deleted while it is away
// still becomes a pending row for it (I-1, I-2) instead of silently
// skipping it; registering again ends the record.
//
//	purgeTTL how long past the last heartbeat a DEAD row survives.
//
// Returns the removed instance ids.
func (s *Store) PurgeInstances(
	ctx context.Context,
	// --
	purgeTTL time.Duration) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`WITH purged AS (
		   DELETE FROM statefs_cluster_node_instance t
		    WHERE t.status = 'DEAD' AND t.last_heartbeat < $1
		      AND NOT (t.role = 'PRIMARY' AND NOT EXISTS (
		            SELECT 1 FROM statefs_cluster_node_instance p
		             WHERE p.node_id = t.node_id
		               AND p.role = 'PRIMARY' AND p.status <> 'DEAD'))
		   RETURNING t.instance_id, t.node_id)
		 INSERT INTO statefs_departed_instance (instance_id, node_id, departed_at)
		 SELECT instance_id, node_id, now() FROM purged
		 ON CONFLICT (instance_id) DO UPDATE SET node_id = EXCLUDED.node_id, departed_at = EXCLUDED.departed_at
		 RETURNING instance_id`, time.Now().UTC().Add(-purgeTTL))
	if err != nil {
		return nil, fmt.Errorf("purge instances: %w", err)
	}

	defer rows.Close()
	var purged []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}

		purged = append(purged, id)
	}

	return purged, rows.Err()
}
