// namespacemember.go — statefs_cluster_namespace_member_state: the
// per-(instance, namespace) directory state riding Heartbeat.Updates, the
// streaming-batch generalization that removes D4-1's MarksCap-64
// footprint cap on per-namespace detail for a member whose directory
// understands it (HeartbeatAck.AcceptsUpdates).
//
// Three jobs live here: applying one heartbeat's Updates batch
// (UpsertNamespaceMemberState — one set-based upsert plus, for the beat's
// tombstones, one delete, in one transaction); reading it back MERGED
// with the member's capped detail blob, which every beat still rewrites,
// so every existing reader (the promotion floor, the group view, the
// index surface) sees strictly more than it did before, never less
// (mergeNamespaceMemberState); and nothing else — this table is directory
// METADATA about namespaces, never rows, blocks, WAL, or pins' existence,
// so every DELETE in this file names ONLY this table.
//
// SCOPING LIVES ON THE READ SIDE. The upsert stores whatever a member
// reports; the pin table decides what any reader may SEE. That split is
// deliberate: a writer that silently dropped rows would break the
// anti-entropy count the member uses to detect rows lost behind its back
// (HeartbeatAck.UpdatesKnown), because the member cannot tell a dropped
// report from a lost row. A row for a namespace pinned to another group
// is therefore written, and then ignored by every read.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// UpsertNamespaceMemberState applies one heartbeat's Updates batch: the
// ordinary entries in ONE set-based statement (unnest arrays, never a loop
// of statements — the same lesson RecordAppends already learned from a
// measured deadlock, see scopes.go's own finding), and the TOMBSTONES
// (NamespaceUpdate.Gone) in one DELETE beside it, both inside one
// transaction so a beat lands whole or not at all. Called by the API layer
// right after HeartbeatInstance accepts the heartbeat
// (handleInstanceHeartbeat, mirroring how RecordAppends is already called
// there) — its OWN transaction, never nested in HeartbeatInstance's
// statement, so a slow or failing apply here can never hold up the ack a
// member's lease renewal depends on. The error it answers IS load-bearing:
// the caller turns it into HeartbeatAck.UpdatesApplied, and a member only
// advances its baseline (and only forgets a tombstone debt) on a true
// there.
//
// An update whose HasSizes or HasIndexes is false must not erase what is
// already stored for that namespace: HasSizes gates a parallel has_sizes
// bool array (CASE WHEN u.has_sizes THEN u.rows END, ditto the other five
// size columns — a plain nullable bigint[] cannot itself carry "not
// reported" the way a sentinel string can); HasIndexes uses the JSON text
// "null" sentinel instead (never a mixed-nullability array, which lib/pq
// does not support cleanly), turned into SQL NULL inside the SELECT. The
// ON CONFLICT's COALESCE then keeps each existing column exactly as
// RecordAppends's own COALESCE patterns do elsewhere in this package.
//
//	instanceID the reporting member.
//	at         the heartbeat's own receive time
//	           (cluster.HeartbeatObservation.ReceivedAt), never a fresh
//	           read here — same rule RecordAppends already follows.
func (s *Store) UpsertNamespaceMemberState(
	ctx context.Context,
	instanceID string,
	updates []cluster.NamespaceUpdate,
	at time.Time,
) error {
	reports, gone := splitUpdatesAndTombstones(sortedDedupedUpdates(updates))
	if len(reports) == 0 && len(gone) == 0 {
		return nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("upsert namespace member state: begin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if err := upsertNamespaceReports(ctx, tx, instanceID, reports, at); err != nil {
		return err
	}

	if err := deleteNamespaceReports(ctx, tx, instanceID, gone); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("upsert namespace member state: commit: %w", err)
	}

	return nil
}

// splitUpdatesAndTombstones divides an already-sorted, already-deduped
// batch into the entries to store and the namespaces to remove. Last
// entry per namespace wins, which sortedDedupedUpdates has already
// settled — so a namespace named both ways in one beat is one or the
// other here, never both, and the DELETE can never race the upsert
// inside the transaction.
func splitUpdatesAndTombstones(sorted []cluster.NamespaceUpdate) (reports []cluster.NamespaceUpdate, gone []string) {
	for _, u := range sorted {
		if u.Gone {
			gone = append(gone, u.Namespace)
			continue
		}

		reports = append(reports, u)
	}

	return reports, gone
}

// deleteNamespaceReports removes one instance's rows for the namespaces it
// has told the directory it no longer holds — metadata cleanup ONLY, one
// statement for the whole beat, and scoped to the reporting instance so a
// member can never speak for another's rows.
func deleteNamespaceReports(ctx context.Context, tx *sql.Tx, instanceID string, gone []string) error {
	if len(gone) == 0 {
		return nil
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_cluster_namespace_member_state
		  WHERE instance_id = $1 AND namespace = ANY($2)`, instanceID, pq.Array(gone)); err != nil {
		return fmt.Errorf("delete namespace member state of %s: %w", instanceID, err)
	}

	return nil
}

// upsertNamespaceReports is the set-based half of one beat's apply — see
// UpsertNamespaceMemberState for the tri-state rules the statement encodes.
func upsertNamespaceReports(ctx context.Context, tx *sql.Tx, instanceID string, sorted []cluster.NamespaceUpdate, at time.Time) error {
	if len(sorted) == 0 {
		return nil
	}

	n := len(sorted)
	namespaces := make([]string, n)
	heads := make([]int64, n)
	hasSizes := make([]bool, n)
	rowsArr := make([]int64, n)
	blocks := make([]int64, n)
	blockBytes := make([]int64, n)
	walBytes := make([]int64, n)
	totalBytes := make([]int64, n)
	avgRowBytes := make([]int64, n)
	indexesJSON := make([]string, n)

	for i, u := range sorted {
		namespaces[i] = u.Namespace
		heads[i] = u.Head
		hasSizes[i] = u.HasSizes
		if u.HasSizes {
			rowsArr[i] = u.Sizes.Rows
			blocks[i] = u.Sizes.Blocks
			blockBytes[i] = u.Sizes.BlockBytes
			walBytes[i] = u.Sizes.WALBytes
			totalBytes[i] = u.Sizes.TotalBytes
			avgRowBytes[i] = u.Sizes.AvgRowBytes
		}

		indexesJSON[i] = "null" // the sentinel: "not reported" -> SQL NULL, keep the stored value
		if !u.HasIndexes {
			continue
		}

		encoded, encErr := json.Marshal(u.Indexes)
		if encErr != nil {
			continue // unencodable is "not reported", never a silent wipe
		}

		// HasIndexes with NO open indexes arrives as a nil map (the wire's
		// omitempty drops an empty one), which marshals to the very "null"
		// the sentinel above means "not reported". It IS a report — "nothing
		// is open here any more" — so it is stored as an empty object, or a
		// dropped declaration's last state would stay on file for good.
		indexesJSON[i] = string(encoded)
		if indexesJSON[i] == "null" {
			indexesJSON[i] = "{}"
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_cluster_namespace_member_state
		   (instance_id, namespace, head, rows, blocks, block_bytes, wal_bytes, total_bytes, avg_row_bytes, indexes_json, reported_at)
		 SELECT $1, u.namespace, u.head,
		        CASE WHEN u.has_sizes THEN u.rows END,
		        CASE WHEN u.has_sizes THEN u.blocks END,
		        CASE WHEN u.has_sizes THEN u.block_bytes END,
		        CASE WHEN u.has_sizes THEN u.wal_bytes END,
		        CASE WHEN u.has_sizes THEN u.total_bytes END,
		        CASE WHEN u.has_sizes THEN u.avg_row_bytes END,
		        CASE WHEN u.indexes_json = 'null' THEN NULL ELSE u.indexes_json::jsonb END,
		        $12
		   FROM unnest($2::text[], $3::bigint[], $4::bool[], $5::bigint[], $6::bigint[], $7::bigint[], $8::bigint[], $9::bigint[], $10::bigint[], $11::text[])
		        AS u(namespace, head, has_sizes, rows, blocks, block_bytes, wal_bytes, total_bytes, avg_row_bytes, indexes_json)
		 ON CONFLICT (instance_id, namespace) DO UPDATE SET
		   head          = EXCLUDED.head,
		   rows          = COALESCE(EXCLUDED.rows, statefs_cluster_namespace_member_state.rows),
		   blocks        = COALESCE(EXCLUDED.blocks, statefs_cluster_namespace_member_state.blocks),
		   block_bytes   = COALESCE(EXCLUDED.block_bytes, statefs_cluster_namespace_member_state.block_bytes),
		   wal_bytes     = COALESCE(EXCLUDED.wal_bytes, statefs_cluster_namespace_member_state.wal_bytes),
		   total_bytes   = COALESCE(EXCLUDED.total_bytes, statefs_cluster_namespace_member_state.total_bytes),
		   avg_row_bytes = COALESCE(EXCLUDED.avg_row_bytes, statefs_cluster_namespace_member_state.avg_row_bytes),
		   indexes_json  = COALESCE(EXCLUDED.indexes_json, statefs_cluster_namespace_member_state.indexes_json),
		   reported_at   = EXCLUDED.reported_at`,
		instanceID, pq.Array(namespaces), pq.Array(heads), pq.Array(hasSizes), pq.Array(rowsArr), pq.Array(blocks),
		pq.Array(blockBytes), pq.Array(walBytes), pq.Array(totalBytes), pq.Array(avgRowBytes),
		pq.Array(indexesJSON), at.UTC()); err != nil {
		return fmt.Errorf("upsert namespace member state: %w", err)
	}

	return nil
}

// sortedDedupedUpdates orders a batch by namespace and keeps only the LAST
// entry for any namespace named twice.
//
// Sorting is the deadlock rule RecordAppends already follows (scopes.go's
// own finding): every writer must take the per-row locks in the same order
// regardless of map or slice iteration, or concurrent heartbeats from
// different instances deadlock each other.
//
// Deduplication is what keeps the statement TOTAL. Postgres refuses an
// ON CONFLICT DO UPDATE that would touch one row twice in a single
// command ("cannot affect row a second time", SQLSTATE 21000) and fails
// the WHOLE batch — so one malformed report would cost every other
// namespace in it. node/loops.go builds each batch from a map and cannot
// produce a duplicate, but this runs on a wire-supplied value, and a
// directory must not be breakable by one.
func sortedDedupedUpdates(updates []cluster.NamespaceUpdate) []cluster.NamespaceUpdate {
	if len(updates) == 0 {
		return nil
	}

	sorted := make([]cluster.NamespaceUpdate, len(updates))
	copy(sorted, updates)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Namespace < sorted[j].Namespace })

	out := sorted[:0]
	for i, u := range sorted {
		if i+1 < len(sorted) && sorted[i+1].Namespace == u.Namespace {
			continue
		}

		out = append(out, u)
	}

	return out
}

// DeleteNamespaceMemberStateOf removes every member's stored Updates row
// for one namespace — metadata cleanup ONLY, never a namespace's data.
//
// Called from Repin: the namespace left THIS group, so the old group's
// members' reports describe a namespace they no longer own. Pin does the
// same cleanup for a name reused after a delete, but inside its own
// insert statement (postgres.go) so the pin and the cleanup cannot come
// apart.
//
// It is deliberately NOT called from Unpin: an unpinned namespace's rows
// are already invisible to every reader here (they are all pin-scoped),
// and the members that held it notice it is gone on their own next beat
// and tombstone it (cluster.NamespaceUpdate.Gone), which keeps the row
// count and the members' acknowledged sets in step. They also die with
// the instance row (ON DELETE CASCADE).
//
// A Repin's delete is the one case a member cannot see coming: an old
// group's member that still holds the data has the namespace in its
// acknowledged set, so the next ack's row count comes in short and it
// re-drains once. That is the accepted cost of a rare operator action.
func (s *Store) DeleteNamespaceMemberStateOf(ctx context.Context, namespace string) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM statefs_cluster_namespace_member_state WHERE namespace = $1`, namespace); err != nil {
		return fmt.Errorf("delete namespace member state: %w", err)
	}

	return nil
}

// namespaceMemberStateRow is one (instance, namespace) row from
// statefs_cluster_namespace_member_state, decoded into the same
// vocabulary the legacy blob columns already use.
type namespaceMemberStateRow struct {
	marks cluster.Marks
	// hasSize is false when this namespace's footprint has never been
	// reported (the six size columns are SQL NULL) — distinct from a
	// reported, all-zero footprint. mergeNamespaceMemberState must not
	// overlay Sizes for such a row: the legacy blob's own value (if any)
	// is strictly better evidence than a fabricated zero. A namespace's
	// FIRST report always carries its footprint (node/loops.go
	// updatesSince), so this is only false for a row rebuilt by a
	// head-only update after the original row went missing — a state the
	// member's own drift check repairs within a beat.
	hasSize bool
	size    cluster.NamespaceSize
	// indexes is nil when this namespace's index state has never been
	// reported through Updates (SQL NULL) — distinct from a reported,
	// empty declaration, which decodes to a non-nil empty map.
	indexes map[string]cluster.IndexState
}

// namespaceMemberStateByInstance batches ONE query for every id in
// instanceIDs — never one query per instance — and groups the rows by
// instance, then namespace. Empty (and cheap: one indexed query that
// matches nothing) for a group of instances that have never sent an
// Update, which is every OLD member and every NEW one before its first
// beat.
//
// The join against statefs_cluster_namespace_pin is the scoping rule this
// file's header describes: a row whose namespace is not pinned to nodeID
// is not evidence about nodeID's group, whether it was written before a
// repin moved the namespace away or after a member kept reporting a
// namespace it should no longer hold. RecordAppends already scopes its
// own writes exactly this way (`p.node_id = $4`).
func namespaceMemberStateByInstance(ctx context.Context, q queryer, nodeID string, instanceIDs []string) (map[string]map[string]namespaceMemberStateRow, error) {
	if len(instanceIDs) == 0 {
		return nil, nil
	}

	rows, err := q.QueryContext(ctx,
		`SELECT s.instance_id, s.namespace, s.head, s.rows, s.blocks, s.block_bytes,
		        s.wal_bytes, s.total_bytes, s.avg_row_bytes, s.indexes_json::text
		   FROM statefs_cluster_namespace_member_state s
		   JOIN statefs_cluster_namespace_pin p ON p.namespace = s.namespace AND p.node_id = $2
		  WHERE s.instance_id = ANY($1)`, pq.Array(instanceIDs), nodeID)
	if err != nil {
		return nil, fmt.Errorf("namespace member state: %w", err)
	}

	defer rows.Close()
	out := map[string]map[string]namespaceMemberStateRow{}
	for rows.Next() {
		var instanceID, namespace string
		var head int64
		var rowCount, blocks, blockBytes, walBytes, totalBytes, avgRowBytes sql.NullInt64
		var indexesJSON sql.NullString
		if err := rows.Scan(&instanceID, &namespace, &head, &rowCount, &blocks,
			&blockBytes, &walBytes, &totalBytes, &avgRowBytes, &indexesJSON); err != nil {
			return nil, fmt.Errorf("namespace member state: scan: %w", err)
		}

		// head is the namespace's own position, which is what the legacy
		// blob carried in BOTH fields for a primary and for a replica alike
		// (node/loops.go's capped detail loop builds
		// Marks{Heard: rows, Written: rows}) — so a row means exactly what
		// hb.Marks meant, for either role, and the promotion floor's
		// WRITTEN comparison is unchanged by where the number came from.
		row := namespaceMemberStateRow{marks: cluster.Marks{Heard: head, Written: head}}
		// The six size columns are written together or not at all (this
		// file's own upsert) — rows.Valid alone tells "was sizes reported".
		if rowCount.Valid {
			row.hasSize = true
			row.size = cluster.NamespaceSize{
				Rows: rowCount.Int64, Blocks: blocks.Int64, BlockBytes: blockBytes.Int64,
				WALBytes: walBytes.Int64, TotalBytes: totalBytes.Int64, AvgRowBytes: avgRowBytes.Int64,
			}
		}

		if decoded, ok := decodableJSON(indexesJSON); ok {
			if err := json.Unmarshal(decoded, &row.indexes); err != nil {
				return nil, fmt.Errorf("namespace member state: unmarshal indexes of %s/%s: %w", instanceID, namespace, err)
			}
		}

		if out[instanceID] == nil {
			out[instanceID] = map[string]namespaceMemberStateRow{}
		}

		out[instanceID][namespace] = row
	}

	return out, rows.Err()
}

// mergedInstances reads the per-namespace state for a group's instances
// and overlays it on their legacy blobs — the one entry point every
// reader uses, so the promotion floor, the console and the index surface
// can never disagree about what a member reported.
func mergedInstances(ctx context.Context, q queryer, nodeID string, instances []cluster.Instance) ([]cluster.Instance, error) {
	ids := make([]string, len(instances))
	for i, in := range instances {
		ids[i] = in.ID
	}

	byInstance, err := namespaceMemberStateByInstance(ctx, q, nodeID, ids)
	if err != nil {
		return nil, err
	}

	return mergeNamespaceMemberState(instances, byInstance), nil
}

// mergeNamespaceMemberState overlays
// statefs_cluster_namespace_member_state onto instances' Marks/Sizes/
// Indexes, per NAMESPACE, under one rule:
//
//	A namespace named in the instance's legacy capped blob takes ALL THREE
//	of marks, sizes and index state FROM THAT BLOB. Every other namespace
//	takes them from its table row.
//
// The blob wins for its own namespaces because it is REWRITTEN BY EVERY
// BEAT (node/loops.go buildHeartbeat fills the capped detail
// unconditionally), so for the MarksCap namespaces it names it can never
// be older than a row — while a row can lag by however many beats the
// per-beat cap needs to drain. It is also why the blob needs no pin
// filter here: a namespace that leaves the group simply stops appearing
// in the next beat's detail, exactly as it did before this table existed.
// And it is why a blob namespace takes its INDEX state from the blob too:
// there, an absent entry has always meant "no index open on this member",
// never "unknown", so reading a row's index state for a namespace the
// blob describes would resurrect a declaration the member has since
// dropped.
//
// Sizes is the blob's membership test because the capped loop writes
// Marks and Sizes together for every namespace it keeps. A namespace in
// the blob's marks but NOT its sizes (a fixture, or a value written before
// sizes existed) is therefore outside this beat's capped detail: its row,
// when it has one, supplies marks, sizes and index state; with no row it
// keeps the blob's marks. A real beat never produces that shape.
//
// An instance with NO rows at all in the table (an old member, or a new
// one before its first Updates beat) is returned untouched — the fallback
// that guarantees no reader ever sees LESS than before this change.
func mergeNamespaceMemberState(
	instances []cluster.Instance,
	byInstance map[string]map[string]namespaceMemberStateRow,
) []cluster.Instance {
	if len(byInstance) == 0 {
		return instances
	}

	for i := range instances {
		reported, ok := byInstance[instances[i].ID]
		if !ok || len(reported) == 0 {
			continue
		}

		blob := instances[i].Sizes
		marks := make(map[string]cluster.Marks, len(instances[i].Marks)+len(reported))
		for ns, m := range instances[i].Marks {
			marks[ns] = m
		}

		sizes := make(map[string]cluster.NamespaceSize, len(blob)+len(reported))
		for ns, sz := range blob {
			sizes[ns] = sz
		}

		indexes := make(map[string]map[string]cluster.IndexState, len(instances[i].Indexes)+len(reported))
		for ns, st := range instances[i].Indexes {
			indexes[ns] = st
		}

		for ns, row := range reported {
			if _, inBlob := blob[ns]; inBlob {
				continue // this beat's own detail already said it, fresher
			}

			marks[ns] = row.marks
			// hasSize false means this namespace's footprint has never
			// been reported through Updates (dirty by head or index state
			// alone) — leaving it absent is honest, and fabricating a zero
			// footprint would tell cluster/pkg/api/indexes.go that this
			// member holds a namespace it knows nothing about.
			if row.hasSize {
				sizes[ns] = row.size
			}

			if row.indexes != nil {
				indexes[ns] = row.indexes
			}
		}

		instances[i].Marks, instances[i].Sizes, instances[i].Indexes = marks, sizes, indexes
	}

	return instances
}

// InstancesForNamespace lists nodeID's members with their progress on ONE
// namespace, and nothing about any other namespace.
//
// It exists because the route answer needs a group's replicas and how far
// each has got on the namespace being resolved, and that is a TENANT-facing
// hot path: every session resolves a route. InstancesByGroup would serve it,
// but it merges the per-namespace state of EVERY namespace the group holds
// onto every member (mergedInstances) — the whole group's working set on a
// per-resolve query, and the shape that leaked across tenants once already
// (SR-29). Here the namespace is a WHERE clause, so a member
// comes back carrying at most one Marks entry and no Sizes or Indexes at
// all.
//
// Each returned Instance's Marks is empty when that member has reported
// nothing for the namespace (a replica that has not started, or a member on
// a build older than the Updates protocol whose capped blob does not name
// it). Where the position comes from is mergeNamespaceMemberState's rule,
// applied to one namespace so the two readers can never disagree: the blob
// wins when it names the namespace (Sizes is its membership test, because
// the capped loop writes Marks and Sizes together), the table row otherwise,
// and the blob's bare marks only when there is no row.
func (s *Store) InstancesForNamespace(ctx context.Context, nodeID, namespace string) ([]cluster.Instance, error) {
	instances, err := instancesOnNamespace(ctx, s.db, nodeID, namespace)
	if err != nil {
		return nil, err
	}

	if len(instances) == 0 {
		return nil, nil
	}

	ids := make([]string, len(instances))
	for i, in := range instances {
		ids[i] = in.ID
	}

	reported, err := namespaceMemberStateOf(ctx, s.db, nodeID, namespace, ids)
	if err != nil {
		return nil, err
	}

	for i := range instances {
		marks, found := positionOn(instances[i], reported, namespace)
		// Every other namespace's detail is dropped: this reader answers
		// about one namespace, so carrying the rest would re-create the
		// wide record the route answer must never hold.
		instances[i].Sizes, instances[i].SizesTotal, instances[i].Indexes, instances[i].Marks = nil, nil, nil, nil
		if found {
			instances[i].Marks = map[string]cluster.Marks{namespace: marks}
		}
	}

	return instances, nil
}

// instancesOnNamespace reads a group's roster with ONLY what the route
// answer uses: identity, role, status, the two URLs, and the capped blob's
// entry for this one namespace (its marks, and whether its sizes name it —
// the blob's membership test). The member's other blob contents, sizes,
// indexes and resources are never read off the row, so the hot path neither
// transfers nor decodes them.
func instancesOnNamespace(ctx context.Context, q queryer, nodeID, namespace string) ([]cluster.Instance, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT instance_id, role, status, base_url, control_url,
		        (marks_json -> $2)::text, sizes_json ? $2
		   FROM statefs_cluster_node_instance
		  WHERE node_id = $1
		  ORDER BY written_total DESC, instance_id`, nodeID, namespace)
	if err != nil {
		return nil, fmt.Errorf("instances on %s: %w", namespace, err)
	}

	defer rows.Close()
	var out []cluster.Instance
	for rows.Next() {
		in := cluster.Instance{NodeID: nodeID}
		var role, status string
		var controlURL, marks sql.NullString
		var inBlob bool
		if err := rows.Scan(&in.ID, &role, &status, &in.BaseURL, &controlURL, &marks, &inBlob); err != nil {
			return nil, fmt.Errorf("instances on %s: scan: %w", namespace, err)
		}

		in.Role, in.Status, in.ControlURL = cluster.Role(role), cluster.InstanceStatus(status), controlURL.String
		if !marks.Valid {
			out = append(out, in)
			continue
		}

		var m cluster.Marks
		if err := json.Unmarshal([]byte(marks.String), &m); err != nil {
			return nil, fmt.Errorf("instances on %s: unmarshal marks of %s: %w", namespace, in.ID, err)
		}

		in.Marks = map[string]cluster.Marks{namespace: m}
		if inBlob {
			// positionOn's membership test reads Sizes; its value is unused.
			in.Sizes = map[string]cluster.NamespaceSize{namespace: {}}
		}

		out = append(out, in)
	}

	return out, rows.Err()
}

// positionOn is one member's marks on namespace under
// mergeNamespaceMemberState's precedence (see InstancesForNamespace).
func positionOn(in cluster.Instance, reported map[string]namespaceMemberStateRow, namespace string) (cluster.Marks, bool) {
	blobMarks, inMarks := in.Marks[namespace]
	if _, inBlob := in.Sizes[namespace]; inBlob {
		return blobMarks, true
	}

	if row, ok := reported[in.ID]; ok {
		return row.marks, true
	}

	return blobMarks, inMarks
}

// namespaceMemberStateOf reads ONE namespace's row for each of instanceIDs,
// keyed by instance id: a primary-key lookup per member, whatever the group
// holds. The pin join is namespaceMemberStateByInstance's scoping rule,
// unchanged: a row for a namespace no longer pinned to nodeID is not
// evidence about nodeID's group.
func namespaceMemberStateOf(ctx context.Context, q queryer, nodeID, namespace string, instanceIDs []string) (map[string]namespaceMemberStateRow, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT s.instance_id, s.head
		   FROM statefs_cluster_namespace_member_state s
		   JOIN statefs_cluster_namespace_pin p ON p.namespace = s.namespace AND p.node_id = $1
		  WHERE s.namespace = $2 AND s.instance_id = ANY($3)`, nodeID, namespace, pq.Array(instanceIDs))
	if err != nil {
		return nil, fmt.Errorf("namespace member state of %s: %w", namespace, err)
	}

	defer rows.Close()
	out := map[string]namespaceMemberStateRow{}
	for rows.Next() {
		var instanceID string
		var head int64
		if err := rows.Scan(&instanceID, &head); err != nil {
			return nil, fmt.Errorf("namespace member state of %s: scan: %w", namespace, err)
		}

		// head means for a replica exactly what it means for a primary —
		// see namespaceMemberStateByInstance.
		out[instanceID] = namespaceMemberStateRow{marks: cluster.Marks{Heard: head, Written: head}}
	}

	return out, rows.Err()
}
