// indexes.go — the namespace index DECLARATION surface (P15 §1,
// docs/phases/P15-indexing.md; RFC-0018 §3,
// docs/rfcs/cluster/RFC-0018-index-read-surface-and-query-path.md):
// POST /namespaces accepts `indexes` at birth, PATCH .../indexes replaces
// the declaration later (an empty list drops every index), and the
// namespace record aggregates per-member index STATE from heartbeats.
//
// The directory never builds an index — pkg/index does that, member-side
// (see pkg/index/maintainer.go's Open) — so validation here MIRRORS
// pkg/index's rules (pkg/index/index.go:179 validateDefinition, :205
// validateVectorDefinition, pkg/index/maintainer.go:264 the duplicate-name
// check) instead of calling them. Two reasons, and the second is the
// binding one: those functions are unexported, AND importing pkg/index for
// them links Pebble into the directory binary (measured: +58 packages,
// 11.3 MB -> 23.6 MB), so the declaration type is mirrored too, in
// cluster/pkg/cluster/indexes.go. A declaration the directory accepts today
// is one Open would also accept; if pkg/index's rules change, this mirror
// needs a matching change.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// validateIndexDeclaration checks a whole declaration: every definition on
// its own, and no name declared twice (pkg/index/maintainer.go:264, which
// refuses the second occurrence rather than silently keeping one).
func validateIndexDeclaration(defs []cluster.IndexDefinition) error {
	seen := make(map[string]bool, len(defs))
	for _, def := range defs {
		if err := validateIndexDefinition(def); err != nil {
			return err
		}

		if seen[def.Name] {
			return fmt.Errorf("index %q: declared twice", def.Name)
		}

		seen[def.Name] = true
	}

	return nil
}

// validateIndexDefinition mirrors pkg/index/index.go's validateDefinition:
// a name is a directory name on disk (a file-backed type keeps its files
// under <namespace>/index/<name>/), so it may not contain a separator or
// a zero byte, and may not start with an underscore or a dot; a column is
// required; the type must be one pkg/index builds today. `bitmap` is
// P15's eventual shape (docs/phases/P15-indexing.md §1's example declares
// one) but pkg/index refuses it with ErrUnsupportedType until its slice
// lands, so the directory refuses it too, for the same reason — declaring
// what a member cannot build is not a kindness.
func validateIndexDefinition(def cluster.IndexDefinition) error {
	if def.Name == "" {
		return errors.New("index: a definition has no name")
	}

	if strings.ContainsAny(def.Name, "\x00/\\") || def.Name[0] == '_' || def.Name[0] == '.' {
		return fmt.Errorf("index %q: a name may not contain a separator or a zero byte, or start with _ or .", def.Name)
	}

	if def.Column == "" {
		return fmt.Errorf("index %q: no column to index", def.Name)
	}

	if def.Generation < 0 {
		return fmt.Errorf("index %q: generation may not be negative", def.Name)
	}

	switch def.Type {
	case "hash", "btree":
		return nil
	case "vector":
		return validateIndexVectorDefinition(def)
	}

	return fmt.Errorf("index %q: type %q: unsupported index type (hash, btree, or vector)", def.Name, def.Type)
}

// validateIndexVectorDefinition mirrors pkg/index/index.go's
// validateVectorDefinition (the vector-only fields, RFC-0016 §6.1).
func validateIndexVectorDefinition(def cluster.IndexDefinition) error {
	if def.Dimensions <= 0 {
		return fmt.Errorf("index %q: a vector index needs positive dimensions", def.Name)
	}

	switch def.Metric {
	case cluster.MetricCosine, cluster.MetricDot, cluster.MetricL2:
	default:
		return fmt.Errorf("index %q: metric %q is not cosine, dot, or l2", def.Name, def.Metric)
	}

	if def.Model == "" {
		return fmt.Errorf("index %q: a vector index names the model that produced its vectors", def.Name)
	}

	return nil
}

// decodeIndexDeclaration reads and validates a {"indexes": [...]} body.
// An absent, null, or empty list all mean the same thing on a WHOLESALE
// replacement — declare nothing — and are normalised to an empty list, so
// what the response echoes is `[]`, exactly what was stored. Refusals are
// already written to w.
func (s *Server) decodeIndexDeclaration(w http.ResponseWriter, r *http.Request) ([]cluster.IndexDefinition, bool) {
	var req struct {
		Indexes []cluster.IndexDefinition `json:"indexes"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {indexes: [...]}")
		return nil, false
	}

	if err := validateIndexDeclaration(req.Indexes); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return nil, false
	}

	if req.Indexes == nil {
		req.Indexes = []cluster.IndexDefinition{}
	}

	return req.Indexes, true
}

// handleNamespaceIndexes: PATCH /api/v1/cluster/namespaces/{ns}/indexes
// {"indexes": [...]} — replaces the namespace's index declaration
// WHOLESALE; an empty list drops every index, and is stored as `[]` (see
// postgres.NamespaceMeta.Indexes), never as the `null` that means "never
// declared". Permission is the SAME lifecycle rule as durability and
// cordon (namespaceWritePlane + bearerOwnsNamespace,
// docs/cluster/PERMISSIONS.md §0): declaring an index changes what a
// namespace's members build and serve, exactly like changing its
// durability floor.
func (s *Server) handleNamespaceIndexes(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.namespaceWritePlane(w, r)
	if !ok || !s.scopesEnabled(w) {
		return
	}

	defs, ok := s.decodeIndexDeclaration(w, r)
	if !ok {
		return
	}

	ns := r.PathValue("ns")
	if claims != nil && !s.bearerOwnsNamespace(w, r, ns, claims, false) {
		return
	}

	if s.refuseIfTrashed(w, r, ns) {
		return
	}

	s.storeIndexDeclaration(w, r, ns, defs)
}

// storeIndexDeclaration records a validated declaration on the pin row,
// pushes it to the group's live members, and answers the declaration, the
// fan-out, and the namespace record. Every route that changes a
// declaration (this file's PATCH and indexmanage.go's add, drop and
// rebuild) ends here, so they all record, push, and answer the same way.
func (s *Server) storeIndexDeclaration(w http.ResponseWriter, r *http.Request, ns string, defs []cluster.IndexDefinition) {
	if err := s.scopes.SetIndexes(r.Context(), ns, defs); err != nil {
		writeError(w, statusForScopeWrite(err), err.Error())
		return
	}

	// The declaration is recorded; the members may or may not have it.
	// Both facts go in the answer (see declareIndexesOnMembers).
	s.RecordEvent("warn", "", "namespace-indexes", "namespace "+ns+" indexes -> "+strconv.Itoa(len(defs))+" declared")
	s.logChange(r, "namespace indexes set", s.namespaceChanger(r), "namespace", ns, "count", len(defs))
	fanout := s.declareIndexesOnMembers(r.Context(), ns, defs)
	s.reportIndexFanout(ns, fanout)

	out := map[string]any{"namespace": ns, "indexes": defs}
	fanout.describe(out)
	if meta, found, err := s.scopes.NamespaceMetaOf(r.Context(), ns); err != nil {
		s.log.Warn("namespace record unreadable after index declaration", "namespace", ns, "error", err)
	} else if found {
		out["meta"] = s.namespaceRecordFor(r.Context(), meta)
	}

	writeJSON(w, http.StatusOK, out)
}

// statusForScopeWrite maps a pin-row write failure onto a status: a
// namespace that is not pinned is the caller's mistake (404), anything
// else is ours (500). Without this every storage failure reads as 404 and
// an operator chases a namespace that is in fact right there.
func statusForScopeWrite(err error) int {
	if errors.Is(err, postgres.ErrNamespaceNotPinned) {
		return http.StatusNotFound
	}

	return http.StatusInternalServerError
}

// indexFanout is what one declaration fan-out did: the per-member outcome
// ("ok" or the error), and the reason the fan-out could not be attempted
// at all when that is what happened. Both are reported to the caller and
// to the log rather than dropped — see declareIndexesOnMembers.
type indexFanout struct {
	Outcomes map[string]string
	Reason   string
}

// converged reports whether EVERY live member took the declaration. False
// means the directory's record and at least one member's state disagree.
func (f indexFanout) converged() bool {
	if f.Reason != "" {
		return false
	}

	for _, outcome := range f.Outcomes {
		if outcome != "ok" {
			return false
		}
	}

	return true
}

// describe folds the fan-out into a response body: `members` as cordon and
// durability already answer it, plus `converged` and, when there is one, a
// `fanout_error`. `converged: false` is now transient (RFC-0018 §10): a
// member the push missed reconciles on its own settings pull — a live one
// on its next heartbeat plus the apply, one that was down when it
// registers again — so a caller need not re-issue the PATCH to close the
// gap, only to know the declaration has not reached everyone YET (see
// declareIndexesOnMembers).
func (f indexFanout) describe(out map[string]any) {
	out["members"] = f.Outcomes
	out["converged"] = f.converged()
	if f.Reason != "" {
		out["fanout_error"] = f.Reason
	}
}

// declareIndexesOnMembers pushes a namespace's index declaration to the
// owning group's live members — the SAME path as fanoutDurability and
// fanoutCordon (namespaces.go): one POST per live member to its in-cluster
// control endpoint, and every failure kept, not swallowed.
//
//	POST {control_url}/admin/indexes/{ns}
//	{"indexes": [{"name":"by_user","type":"hash","column":"user"}, ...]}
//
// The member answers it in node/cmd/statefs-member/declarations.go, which
// decodes the body into []index.Definition and calls engine.SetIndexes —
// so the encoding of cluster.IndexDefinition must stay byte-identical to
// pkg/index.Definition's (guarded by indexes_mirror_test.go). A
// declaration the member refuses is a 400 that leaves its PREVIOUS
// declaration in place, which lands here as that member's outcome.
//
// # The divergence gap, closed by the member-side pull (RFC-0018 §10)
//
// The pin row is written BEFORE this runs and is never rolled back, so a
// member that is down, unreachable, or answers non-200 leaves the
// directory saying "declared" while that member builds nothing — this
// push is still the fast path, and nothing here retries it. What closes
// the gap is the member: SetIndexes (like SetCordon and SetDurability)
// bumps the owning group's settings_version in the same statement as the
// pin write, every heartbeat ack carries that version, and a member whose
// applied version falls behind pulls GET .../groups/{id}/settings and
// reconciles cordon, durability, and the index declaration together — on
// registration (a restart with a stale on-disk _definitions.json) and on
// any ack whose version moved. So `converged: false` on this call's
// response is now a TRANSIENT fact, not a standing one: it says the push
// has not landed everywhere yet, not that it never will.
//
// The heartbeat also makes the gap visible while it lasts: a member that
// has not yet pulled a declaration reports no state for it, so the
// namespace record's index_state shows that index as not ready with that
// member silent (IndexStateView).
func (s *Server) declareIndexesOnMembers(ctx context.Context, ns string, defs []cluster.IndexDefinition) indexFanout {
	members, err := s.groupMembers(ctx, ns)
	if err != nil {
		s.log.Warn("index fanout skipped", "namespace", ns, "error", err)
		return indexFanout{Outcomes: map[string]string{}, Reason: err.Error()}
	}

	fanout := indexFanout{Outcomes: make(map[string]string, len(members))}
	for _, m := range members {
		if !m.Alive() || m.ControlURL == "" {
			continue
		}

		if err := postJSON(ctx, memberAdminURL(m.ControlURL, "indexes", ns), map[string]any{"indexes": defs}, s.cluster); err != nil {
			fanout.Outcomes[m.ID] = fmt.Errorf("declare indexes on %s: %w", m.ID, err).Error()
			continue
		}

		fanout.Outcomes[m.ID] = "ok"
	}

	return fanout
}

// groupMembers resolves the group holding ns and lists its instances.
// A directory with no instance store has nobody to notify, which is not a
// failure — it answers no members and no error. Every other way of coming
// up empty IS a failure and says which, because the caller has already
// written a declaration that those members now need.
func (s *Server) groupMembers(ctx context.Context, ns string) ([]cluster.Instance, error) {
	if s.instances == nil {
		return nil, nil
	}

	nodeID, found, err := s.dir.Lookup(ctx, ns)
	if err != nil {
		return nil, fmt.Errorf("look up the group holding %q: %w", ns, err)
	}

	if !found {
		return nil, fmt.Errorf("namespace %q is not pinned to a group", ns)
	}

	members, err := s.instances.InstancesByGroup(ctx, nodeID)
	if err != nil {
		return nil, fmt.Errorf("list members of group %q: %w", nodeID, err)
	}

	return members, nil
}

// reportIndexFanout logs one fan-out and raises a cluster event when the
// directory's record and the members' state have diverged, so the gap
// documented on declareIndexesOnMembers is visible without reading the
// response of the call that caused it.
func (s *Server) reportIndexFanout(ns string, fanout indexFanout) {
	if fanout.converged() {
		s.log.Info("index declaration fanned out", "namespace", ns, "members", fanout.Outcomes)
		return
	}

	s.log.Warn("index declaration did not reach every member",
		"namespace", ns, "members", fanout.Outcomes, "reason", fanout.Reason)
	s.RecordEvent("warn", "", "namespace-indexes",
		"namespace "+ns+" index declaration did not reach every member; re-issue PATCH .../indexes")
}

// namespaceRecord is the namespace directory record's wire shape: the
// stored pin (scope, cordon, durability, the declared indexes, ...) plus
// index_state, which is computed at READ time from live group membership
// and never stored on the pin row.
type namespaceRecord struct {
	postgres.NamespaceMeta
	IndexState map[string]IndexStateView `json:"index_state,omitempty"`
}

// namespaceRecordFor builds one namespace's full directory record,
// aggregating index_state from the owning group's current heartbeats.
func (s *Server) namespaceRecordFor(ctx context.Context, meta postgres.NamespaceMeta) namespaceRecord {
	return namespaceRecord{NamespaceMeta: meta, IndexState: s.namespaceIndexState(ctx, meta.Namespace, meta.Indexes)}
}

// IndexStateView is one declared index's aggregated state across a
// namespace's group (P15 §1). Two rules, both conservative on purpose:
//
//   - Ready only when every LIVE member reports IndexStateReady at the
//     SAME epoch, that epoch being the highest any live member has
//     reported. A member silent on the index has not started it (or has
//     fallen out of heartbeat range) and blocks readiness; a member still
//     on an older epoch is building a different declaration and blocks it
//     too. A DEAD member is ignored entirely — it reports nothing anyone
//     should wait on.
//   - BuiltThrough is the MINIMUM over live members, counting a silent
//     member and a stale-epoch member as 0. That is the honest floor a
//     reader may trust: a stale-epoch member has built nothing OF THIS
//     declaration however far its old index got, so its number would be a
//     claim about a different index.
//
// Members carries what each live member actually reported, so a caller can
// see WHICH member is behind rather than only that one is.
type IndexStateView struct {
	Ready        bool                          `json:"ready"`
	BuiltThrough int64                         `json:"built_through"`
	Members      map[string]cluster.IndexState `json:"members"`
}

// namespaceIndexState aggregates every DECLARED index's state across ns's
// owning group. No declared indexes, no instance store, or ns not pinned
// to a live group all answer nil — nothing to aggregate, and the caller
// omits index_state from the record (same as an unset optional field).
func (s *Server) namespaceIndexState(
	ctx context.Context,
	ns string,
	// --
	declared []cluster.IndexDefinition) map[string]IndexStateView {
	if len(declared) == 0 || s.instances == nil {
		return nil
	}

	members, err := s.groupMembers(ctx, ns)
	if err != nil {
		s.log.Warn("index state unavailable", "namespace", ns, "error", err)
		return nil
	}

	live := make([]cluster.Instance, 0, len(members))
	for _, m := range members {
		if m.Alive() {
			live = append(live, m)
		}
	}

	out := make(map[string]IndexStateView, len(declared))
	for _, def := range declared {
		out[def.Name] = aggregateIndexState(ns, def, live)
	}

	return out
}

// aggregateIndexState folds one index's per-member heartbeat reports into
// the directory's answer (see IndexStateView's doc comment for the
// readiness and built_through rules).
//
// The epoch readiness is judged at is never below the declaration's own
// (its generation plus one): right after a rebuild every member's last
// report is the replaced index's, "ready" at the older epoch, and that
// must not read as the rebuilt index being ready.
func aggregateIndexState(ns string, def cluster.IndexDefinition, live []cluster.Instance) IndexStateView {
	reports := collectIndexReports(ns, def.Name, live)
	view := IndexStateView{Members: reports}
	if len(live) == 0 || len(reports) == 0 {
		return view // nobody live, or no live member has ever reported it
	}

	epoch := max(highestIndexEpoch(reports), def.Generation+1)
	view.Ready, view.BuiltThrough = foldIndexReports(live, reports, epoch)
	return view
}

// collectIndexReports picks out what each live member last reported for
// one namespace's one index. A member missing from the result reported
// nothing for it.
func collectIndexReports(ns, name string, live []cluster.Instance) map[string]cluster.IndexState {
	reports := make(map[string]cluster.IndexState, len(live))
	for _, m := range live {
		if state, ok := m.Indexes[ns][name]; ok {
			reports[m.ID] = state
		}
	}

	return reports
}

// highestIndexEpoch is the newest declaration epoch any live member has
// reported — the one the group is converging ON, and so the one readiness
// is judged at.
func highestIndexEpoch(reports map[string]cluster.IndexState) int {
	highest := 0
	for _, state := range reports {
		if state.Epoch > highest {
			highest = state.Epoch
		}
	}

	return highest
}

// foldIndexReports applies the two rules to the live membership: ready
// needs unanimity at epoch, built_through is the minimum, and anything
// silent or stale contributes 0.
func foldIndexReports(live []cluster.Instance, reports map[string]cluster.IndexState, epoch int) (ready bool, builtThrough int64) {
	ready = true
	builtThrough = -1
	for _, m := range live {
		state, reported := reports[m.ID]
		contributed := int64(0)
		switch {
		case !reported:
			ready = false // silent: not started, or out of heartbeat range
		case state.Epoch != epoch:
			ready = false // building an older declaration: its progress is not this index's
		case state.State != cluster.IndexStateReady:
			ready = false
			contributed = state.BuiltThrough
		default:
			contributed = state.BuiltThrough
		}

		if builtThrough < 0 || contributed < builtThrough {
			builtThrough = contributed
		}
	}

	if builtThrough < 0 {
		builtThrough = 0
	}

	return ready, builtThrough
}

// ─── console index visibility: the listing summary and the operator's
// per-namespace detail route (the gap: indexes are declared and built by
// members, and no surface showed them) ──────────────────────────────────
//
// # The vocabulary, and why it is this short
//
// A member reports one of two state strings: index.StateReady ("ready")
// or index.StateBuilding ("building"), the second for an index a
// background build is still filling over rows that existed before it was
// declared (pkg/index build.go). There is no "failed": a build step that
// fails is retried, and its error rides on the building state. A
// declaration that cannot be opened at all fails the DECLARATION instead
// of leaving a failed index behind (pkg/engine
// TestFailedDeclarationLeavesNamespaceWritable). What this file offers an
// operator:
//
//   - the state a member actually reported, verbatim;
//   - IndexStateUnreported plus a REASON, when a member reported no state
//     for the pair (the two reasons are structural and are named below);
//   - Behind, a DERIVED number — how many rows the namespace's head has
//     that the slowest reporting member has not indexed yet. For a
//     building index it is the build's progress; for a ready one it is
//     the honest form of "catching up": a vector index's mark only
//     advances when a block SEALS (pkg/index/vector_index.go), so a busy
//     vector namespace is legitimately and visibly behind while reporting
//     "ready".
//
// # Positions are 0-based; heads are counts
//
// BuiltThrough is the last POSITION indexed, and positions are the global
// row numbers starting at 0 — a fresh index sits at -1 and five appended
// rows leave the mark at 4 (pkg/engine/index_test.go
// TestIndexFollowsAppendsAcrossSealsAndRestart). NamespaceMeta.Head is a
// row COUNT (node/loops.go buildHeartbeat: "Rows == Head: the same
// number"). So a fully caught-up index has BuiltThrough == Head-1, and
// `Head - BuiltThrough` — the shape this file first shipped with — reads
// "behind by 1" forever. indexRowsBehind is the corrected arithmetic.

// indexStateSeverity ranks a state worst-first, for the listing's
// one-cell "worst across declared indexes and live members" summary.
//
// The order is deliberate and is NOT the order an earlier draft used.
// IndexStateUnreported ranks above ready but BELOW an unrecognised state,
// because silence here is structurally expected, not alarming: a member
// reports index detail only for the namespaces in its own MarksCap-capped
// heartbeat list (node/loops.go:388-399, default 64, chosen by FOOTPRINT)
// and only for indexes currently OPEN on it (pkg/engine/index.go:166-184
// — "it never opens them"). Ranking silence worst would paint the common
// case red. A state string this build does not recognise ranks worst of
// all: the engine cannot produce one today, so if one ever arrives it is
// news, and news must never be rendered as healthy.
func indexStateSeverity(state string) int {
	switch state {
	case cluster.IndexStateReady:
		return 0
	case cluster.IndexStateUnreported:
		return 1
	case cluster.IndexStateBuilding:
		return 2 // expected and transient, but the index does not answer yet
	default:
		return 3 // a state no build of the engine produces today
	}
}

// worstIndexState answers whichever of a, b ranks worse (indexStateSeverity),
// keeping a on a tie.
func worstIndexState(a, b string) string {
	if indexStateSeverity(b) > indexStateSeverity(a) {
		return b
	}

	return a
}

// indexRowsBehind answers how many rows of a namespace whose head is
// `head` a member built through `builtThrough` has NOT indexed yet, given
// that positions are 0-based and head is a count (see this section's doc
// comment).
//
// Nil when there is no head to measure against, which is TWO states of
// postgres' own head column, not one: NULL (a repin left the head unknown
// until the new primary's first report is adopted — postgres.go's Pin sets
// `head = NULL`) and 0, the DEFAULT a fresh pin carries, meaning no rise
// has ever been recorded for it. Answering "behind 0" for either would
// read as "caught up" about a namespace the directory has not measured.
//
// Never negative otherwise: a member may report a mark taken after the
// head the directory last recorded, and "behind by -3" is not a thing an
// operator should have to read.
func indexRowsBehind(head *int64, builtThrough int64) *int64 {
	if head == nil || *head <= 0 {
		return nil
	}

	behind := *head - 1 - builtThrough
	if behind < 0 {
		behind = 0
	}

	return &behind
}

// indexReport is what ONE member has to say about ONE declared index,
// after the directory has worked out which of the three cases it is in.
// Reported false means the member sent no state for the pair, and Reason
// says which structural silence it was — never "the index is not built",
// which the directory cannot know from a heartbeat.
type indexReport struct {
	cluster.IndexState
	Reported bool
	Reason   string
}

// indexReportOf classifies one member's silence or report for (ns, name).
//
// The discriminator is m.Sizes[ns], not m.Indexes[ns]: buildHeartbeat
// fills Sizes for exactly the namespaces that made the capped detail list
// and Indexes only for those of them with at least one OPEN index
// (node/loops.go:391-399, node/loops.go indexStatesFor). So
//
//	Sizes has ns, Indexes[ns][name] present -> a genuine report
//	Sizes has ns, the pair absent           -> IndexReasonNotOpen
//	Sizes lacks ns                          -> IndexReasonNotInHeartbeat
//
// and the last case is the one that matters in a live deployment, because it is
// the one a small namespace on a member holding thousands lands in
// forever. Neither silence is evidence about the index itself.
//
// A report at an epoch other than def's (its generation plus one) is
// counted as silence too, IndexReasonOlderDeclaration: right after a
// rebuild the member's last heartbeat still describes the index being
// replaced, and printing its "ready" would tell a console the rebuild is
// done before it has started.
func indexReportOf(ns string, def cluster.IndexDefinition, m cluster.Instance) indexReport {
	if state, ok := m.Indexes[ns][def.Name]; ok {
		if state.Epoch != def.Generation+1 {
			return indexReport{Reason: cluster.IndexReasonOlderDeclaration}
		}

		return indexReport{IndexState: state, Reported: true}
	}

	if _, held := m.Sizes[ns]; held {
		return indexReport{Reason: cluster.IndexReasonNotOpen}
	}

	return indexReport{Reason: cluster.IndexReasonNotInHeartbeat}
}

// state answers what a console should PRINT for this report: the member's
// own word when it reported one, IndexStateUnreported otherwise.
func (r indexReport) state() string {
	if r.Reported {
		return r.IndexState.State
	}

	return cluster.IndexStateUnreported
}

// summarizeIndexAcrossLive folds one declared index across a group's live
// members for the listing's compact cell: the worst state anyone is in,
// the SMALLEST built_through among the members that actually reported
// (never counting a silent member as 0 — that would report a namespace
// whose index is fine as "built through 0" the moment one member's
// heartbeat list filled up), and how many of the live members reported at
// all.
func summarizeIndexAcrossLive(ns string, def cluster.IndexDefinition, live []cluster.Instance) (state string, builtThrough *int64, reporting int) {
	if len(live) == 0 {
		return cluster.IndexStateUnreported, nil, 0
	}

	worst := cluster.IndexStateReady
	lowest := int64(0)
	for _, m := range live {
		report := indexReportOf(ns, def, m)
		worst = worstIndexState(worst, report.state())
		if !report.Reported {
			continue
		}

		if reporting == 0 || report.BuiltThrough < lowest {
			lowest = report.BuiltThrough
		}

		reporting++
	}

	if reporting == 0 {
		return worst, nil, 0
	}

	return worst, &lowest, reporting
}

// namespaceIndexSummary folds every declared index into the ONE cell the
// listing column shows. nil when nothing is declared — the listing renders
// "—" for both "never declared" and "declared then dropped"
// (postgres.NamespaceMeta.Indexes' three states already distinguish those
// two on the wire; this field only ever answers the fourth question, "how
// are the declared ones doing", for a row that has something declared).
//
// Behind is filled only when the head is known AND every live member
// reported every declared index: with one member silent the smallest
// built_through is a floor over a SUBSET, and subtracting it from the head
// would put a number on a gap the directory cannot actually see.
func namespaceIndexSummary(ns string, declared []cluster.IndexDefinition, head *int64, live []cluster.Instance) *cluster.IndexSummary {
	if len(declared) == 0 {
		return nil
	}

	summary := &cluster.IndexSummary{
		Declared:   len(declared),
		WorstState: cluster.IndexStateReady,
		Members:    len(live),
		Reporting:  len(live),
	}

	var lowest *int64
	for _, def := range declared {
		state, builtThrough, reporting := summarizeIndexAcrossLive(ns, def, live)
		summary.WorstState = worstIndexState(summary.WorstState, state)
		if reporting < summary.Reporting {
			summary.Reporting = reporting
		}

		if builtThrough != nil && (lowest == nil || *builtThrough < *lowest) {
			lowest = builtThrough
		}
	}

	summary.BuiltThrough = lowest
	if lowest != nil && summary.Reporting == len(live) && len(live) > 0 {
		summary.Behind = indexRowsBehind(head, *lowest)
	}

	return summary
}

// liveInstancesOf filters to non-DEAD members — the same "a DEAD member
// reports nothing anyone should wait on" rule aggregateIndexState applies.
func liveInstancesOf(members []cluster.Instance) []cluster.Instance {
	live := make([]cluster.Instance, 0, len(members))
	for _, m := range members {
		if m.Alive() {
			live = append(live, m)
		}
	}

	return live
}

// attachIndexSummaries fills IndexSummary on every row of an operator
// listing page that declares at least one index, batched at ONE
// InstancesByGroup call per DISTINCT node_id among those rows — never once
// per namespace. A page of 100 namespaces spanning 4 groups costs 4
// lookups; a page all pinned to one group costs 1, whatever the row count,
// and a page where NOTHING declares an index costs none at all. Rows are
// ordered by the listing's own ORDER BY rather than grouped by node_id, so
// this cache — not a single-pass grouping — is what keeps the second and
// later rows of a group free.
//
// No instance store at all leaves every row's IndexSummary nil (nothing to
// aggregate against, same as namespaceIndexState's own rule); a group
// lookup that ERRORS, or a row with an empty or unknown node_id, degrades
// that group's rows to an empty live set rather than failing the whole
// listing — a console showing "unreported" for one group is still useful;
// a 500 on the whole page for it is not.
func (s *Server) attachIndexSummaries(ctx context.Context, rows []postgres.NamespaceListingRow) {
	if s.instances == nil {
		return
	}

	live := map[string][]cluster.Instance{} // node_id -> its live members, fetched at most once
	for i := range rows {
		row := &rows[i]
		if len(row.Indexes) == 0 {
			continue
		}

		members, cached := live[row.NodeID]
		if !cached {
			all, err := s.instances.InstancesByGroup(ctx, row.NodeID)
			if err != nil {
				s.log.Warn("index summary unavailable", "namespace", row.Namespace, "node_id", row.NodeID, "error", err)
			}

			members = liveInstancesOf(all)
			live[row.NodeID] = members
		}

		row.IndexSummary = namespaceIndexSummary(row.Namespace, row.Indexes, row.Head, members)
	}
}

// requireOperatorRead is the gate GET .../namespaces/{ns}/indexes shares
// with handleNamespaceFind's operator branch: authorizeRead first (no
// credential at all answers 401, exactly as the listing), then
// isOperatorCaller — the cluster token, or a _cluster bearer holding
// manage — with anything less answering 403.
//
// The read-only cluster token (CLUSTER_READ_TOKEN, what dashboards hold)
// passes authorizeRead and is then refused by isOperatorCaller, which is
// the SAME answer it already gets from the operator listing: presenting it
// with ?tenant= does not reach findNamespacesOperator at all. Telemetry is
// the deliberate exception, not the rule (PERMISSIONS §5.5), and this
// route names every member of every group holding a namespace — operator
// detail, not dashboard material.
//
// Deliberately NOT authorizeConsole (see that function's doc comment in
// server.go): this is a read-only route on the SAME operator plane as
// every other /api/v1/cluster/namespaces route, not the
// console-credential-only bulk move surface.
//
// SR-30 review (2026-09-20): this is NOT folded into authorizeOperatorRead.
// That gate widens the eleven routes it replaces to accept the read and
// service tokens too, which is right for a dashboard listing fleet-wide
// facts; this route deliberately keeps refusing both, for the reason
// above (operator detail, not dashboard material — the same call this
// function's comment already made). Its one caller, the operator
// console's per-namespace index panel, reaches it through ui/nginx.conf.template's
// /api/ proxy, which injects X-Cluster-Token from CLUSTER_TOKEN (the full
// cluster credential) on every request — never the read token — so
// nothing that caller does needs the read token to work here.
func (s *Server) requireOperatorRead(w http.ResponseWriter, r *http.Request) bool {
	if !s.authorizeRead(w, r) {
		return false
	}

	if !s.isOperatorCaller(r) {
		writeError(w, http.StatusForbidden, "operator credential required")
		return false
	}

	return true
}

// namespaceIndexesDetail is GET .../namespaces/{ns}/indexes' answer — the
// operator console's per-namespace index panel: the declaration joined
// with every group member's reported state for it, the namespace's head,
// and how far behind that head each member is. Indexes is never null (an
// empty array when nothing is declared), matching the read surface's own
// "every collection answers as an empty array or object" rule
// (node/cmd/statefs-member/index_routes.go).
//
// Head is the namespace's head as the directory last recorded it, a row
// COUNT, omitted when unknown (a repin leaves it so —
// postgres.NamespaceMeta.Head's doc comment). A caller must not read a
// missing head as zero.
type namespaceIndexesDetail struct {
	Namespace string                    `json:"namespace"`
	NodeID    string                    `json:"node_id"`
	Head      *int64                    `json:"head,omitempty"`
	Indexes   []namespaceIndexDetailRow `json:"indexes"`
}

// namespaceIndexDetailRow is one declared index's full picture: what it is
// (name, type, column, and the vector-only fields when present — the same
// shape a declaration carries) and every group member's state for it.
type namespaceIndexDetailRow struct {
	cluster.IndexDefinition
	Members []namespaceIndexDetailMember `json:"members"`
}

// namespaceIndexDetailMember is one group member's report for one declared
// index. DEAD members are deliberately INCLUDED (unlike the listing
// summary and index_state's readiness aggregate, which both ignore them as
// "nothing anyone should wait on"): an operator opening this panel is
// often trying to understand exactly why a group looks unhealthy, and a
// dead member's own staleness is part of that picture, named via Status.
//
// State is what the member reported, verbatim — "ready", or "building"
// while a background build fills the index — or IndexStateUnreported when
// the directory cannot use the report. Reason names which
// (indexReportOf): IndexReasonNotInHeartbeat, IndexReasonNotOpen, or
// IndexReasonOlderDeclaration. There is no "failed": a failed build step
// is retried and its error rides on the building state. Silence is never
// rendered as a claim about
// the index: BuiltThrough, Behind and Epoch are all OMITTED rather than
// sent as zero, because "built through 0" and "epoch 0" are readable
// numbers that would be read as facts.
//
// ReportedNamespaces/HeldNamespaces ride along only on
// IndexReasonNotInHeartbeat, and are what lets a console say the true
// thing instead of guessing: "this member reported 64 of its 3412
// namespaces in its last heartbeat, and this one was not among them."
//
// ReportedAt is the member's own LAST HEARTBEAT, whether or not that
// heartbeat carried this namespace at all: a capped member still
// heartbeats normally, so this says the member is not gone, only silent
// about this namespace.
type namespaceIndexDetailMember struct {
	InstanceID         string     `json:"instance_id"`
	Role               string     `json:"role"`
	Status             string     `json:"status"`
	State              string     `json:"state"`
	Reason             string     `json:"reason,omitempty"`
	BuiltThrough       *int64     `json:"built_through,omitempty"`
	Behind             *int64     `json:"behind,omitempty"`
	Epoch              *int       `json:"epoch,omitempty"`
	Error              string     `json:"error,omitempty"`
	ReportedNamespaces int        `json:"reported_namespaces,omitempty"`
	HeldNamespaces     int64      `json:"held_namespaces,omitempty"`
	ReportedAt         *time.Time `json:"reported_at,omitempty"`
}

// namespaceIndexesDetailFor builds the detail answer for meta, reading
// EVERY member of the owning group — dead ones included, per
// namespaceIndexDetailMember's doc comment. The group comes from meta's
// own pin row (NamespaceMetaOf and Directory.Lookup read the same
// statefs_cluster_namespace_pin row, so a second lookup would only add a
// round trip and a window in which the two disagree after a repin). A
// membership lookup failure degrades to no members rather than failing the
// request: the declaration is still worth showing.
func (s *Server) namespaceIndexesDetailFor(ctx context.Context, meta postgres.NamespaceMeta) namespaceIndexesDetail {
	out := namespaceIndexesDetail{Namespace: meta.Namespace, NodeID: meta.NodeID, Head: meta.Head, Indexes: []namespaceIndexDetailRow{}}

	var members []cluster.Instance
	if s.instances != nil {
		found, err := s.instances.InstancesByGroup(ctx, meta.NodeID)
		if err != nil {
			s.log.Warn("index detail members unavailable", "namespace", meta.Namespace, "node_id", meta.NodeID, "error", err)
		}

		members = found
	}

	for _, def := range meta.Indexes {
		row := namespaceIndexDetailRow{IndexDefinition: def, Members: make([]namespaceIndexDetailMember, 0, len(members))}
		for _, m := range members {
			row.Members = append(row.Members, namespaceIndexDetailMemberFor(meta.Namespace, def, m, meta.Head))
		}

		out.Indexes = append(out.Indexes, row)
	}

	return out
}

// namespaceIndexDetailMemberFor is one (declared index, group member) cell
// — see namespaceIndexDetailMember's doc comment for what each field means
// and why a silent member's numbers are omitted rather than zeroed.
func namespaceIndexDetailMemberFor(ns string, def cluster.IndexDefinition, m cluster.Instance, head *int64) namespaceIndexDetailMember {
	report := indexReportOf(ns, def, m)
	cell := namespaceIndexDetailMember{
		InstanceID: m.ID, Role: string(m.Role), Status: string(m.Status),
		State: report.state(), Reason: report.Reason,
	}

	if !m.LastHeartbeat.IsZero() {
		t := m.LastHeartbeat
		cell.ReportedAt = &t
	}

	if report.Reason == cluster.IndexReasonNotInHeartbeat {
		cell.ReportedNamespaces, cell.HeldNamespaces = len(m.Sizes), m.NamespaceCount
		return cell
	}

	if !report.Reported {
		return cell
	}

	builtThrough, epoch := report.BuiltThrough, report.Epoch
	cell.BuiltThrough, cell.Epoch, cell.Error = &builtThrough, &epoch, report.Error
	cell.Behind = indexRowsBehind(head, builtThrough)
	return cell
}

// handleNamespaceIndexesDetail: GET /api/v1/cluster/namespaces/{ns}/indexes
// — the operator console's per-namespace index panel (the gap this closes:
// indexes are declared by an operator and built by members, and no surface
// showed either). See requireOperatorRead for the gate and
// namespaceIndexesDetailFor for the join.
//
// A tenant bearer may read it too (the home portal's Indexes panel), for a
// namespace whose record it may read (namespaceReadableByBearer, the same
// walls as GET .../namespaces/{ns}). Its answer leaves out each member's
// fleet-wide namespace counts, which describe other tenants' data.
func (s *Server) handleNamespaceIndexesDetail(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeRead(w, r) || !s.scopesEnabled(w) || !s.bearerMayRead(w, r) {
		return
	}

	ns := r.PathValue("ns")
	operator := s.isOperatorCaller(r)
	if !operator && !s.isTenantBearer(r) {
		writeError(w, http.StatusForbidden, "operator credential required")
		return
	}

	meta, ok, err := s.scopes.NamespaceMetaOf(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	wrote, closed := s.holdSeat(w, r)
	if wrote {
		return
	}

	if !ok || (!operator && (closed || !s.namespaceReadableByBearer(r, meta))) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	detail := s.namespaceIndexesDetailFor(r.Context(), meta)
	if !operator {
		detail.redactFleetCounts()
	}

	writeJSON(w, http.StatusOK, detail)
}
