// indexes.go — the index DECLARATION as the cluster module carries it
// (P15 §1, docs/phases/P15-indexing.md; RFC-0018 §3).
//
// IndexDefinition mirrors pkg/index.Definition field for field, and the
// metric and state constants mirror pkg/index's, DECLARED HERE ON PURPOSE
// — the same call client/index.go already makes, for the same measured
// reason. pkg/index's storage is Pebble, so importing it for the struct
// links Pebble and its dependencies into the directory binary: measured on
// this change, 58 Pebble packages and 11.3 MB -> 23.6 MB for
// cluster/cmd/statefs-node-cluster. The directory never opens an index; it
// records a declaration, validates it, forwards it to the members, and
// reads back the state they report. None of that needs the engine.
//
// The JSON shape here IS pkg/index.Definition's, byte for byte. If a field
// is added there, add it here too — and to the validation mirror beside it
// in cluster/pkg/api/indexes.go, which is what keeps a declaration the
// directory accepts one the member's index.Open would also accept.
package cluster

// IndexDefinition is one index as a namespace declares it, alongside its
// scope and durability (P15 §1):
//
//	{"indexes": [{"name": "by_id", "type": "hash", "column": "id"}]}
//
// Name identifies the index within its namespace. Type is hash or btree,
// both served by one structure on the member, or vector (RFC-0016 §6).
// Column is the top-level field of each record whose value is indexed.
// Dimensions, Metric and Model are vector-only and stay off the wire when
// unset. Generation is the rebuild counter (pkg/index.Definition): raising
// it makes every member drop the index and build it again. Zero stays off
// the wire, so a declaration stored before the field existed is unchanged.
type IndexDefinition struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Column string `json:"column"`

	// Vector only (RFC-0016 §6.1).
	Dimensions int    `json:"dimensions,omitempty"`
	Metric     string `json:"metric,omitempty"`
	Model      string `json:"model,omitempty"`

	Generation int `json:"generation,omitempty"`
}

// The distance metrics a vector index may declare (RFC-0016 §6.1),
// mirroring pkg/index's MetricCosine/MetricDot/MetricL2.
const (
	MetricCosine = "cosine"
	MetricDot    = "dot"
	MetricL2     = "l2"
)

// IndexStateReady mirrors pkg/index.StateReady: every row at or below the
// reported BuiltThrough is indexed and the index answers.
const IndexStateReady = "ready"

// IndexStateBuilding mirrors pkg/index.StateBuilding: a background build
// is filling the index over rows that existed before it was declared, and
// BuiltThrough is how far it has got. The index refuses reads until it is
// ready. A member reports it for an index declared (or rebuilt) over a
// backlog larger than the engine's IndexSyncBuildRows.
//
// These two are the whole vocabulary a member puts on the wire. pkg/index
// has no "failed": a build step that fails is retried, and its error rides
// on the building state (IndexState.Error).
const IndexStateBuilding = "building"

// IndexStateUnreported is NOT a state any member ever puts on the wire —
// it is what the API layer (cluster/pkg/api) synthesizes for a (namespace,
// index) pair a member reported nothing for, so a console can say
// "unreported" rather than lying with "ready" or leaving the cell blank.
//
// It ranks worse than ready and BETTER than an unrecognised state (the
// API's indexStateSeverity), because silence here is structurally
// expected rather than alarming: a member reports index detail only for
// the namespaces inside its own MarksCap-capped heartbeat list
// (node/loops.go buildHeartbeat, default 64, chosen by FOOTPRINT) and only
// for indexes currently OPEN on it (Engine.IndexStates "never opens
// them"). Every unreported cell carries an IndexReason saying which of
// the reasons below it is.
const IndexStateUnreported = "unreported"

// The reasons a member's report is not usable for a declared index. None
// of them is evidence that the index is missing — that is the whole point
// of naming them. The first two are whether the namespace appears in the
// member's reported Sizes at all (see the API's indexReportOf). The third
// is a report at an older epoch.
const (
	// IndexReasonNotInHeartbeat: the namespace was not in this member's
	// last heartbeat detail at all. It may be outside the member's
	// footprint-ranked cap, or the member may not hold it. The cell
	// carries the member's reported/held namespace counts so a console can
	// say which.
	IndexReasonNotInHeartbeat = "namespace_not_in_heartbeat"
	// IndexReasonNotOpen: the member DID report this namespace, and
	// reported no state for this index. The engine reports only indexes
	// currently open on it, so an idle namespace reports nothing even when
	// its index is perfectly built on disk.
	IndexReasonNotOpen = "index_not_open"
	// IndexReasonOlderDeclaration: the member reported the index, but at
	// an epoch older than the declaration (an epoch is the definition's
	// generation plus one). It has not yet taken a rebuild the directory
	// recorded, so its numbers describe the index being replaced.
	IndexReasonOlderDeclaration = "older_declaration"
)

// IndexSummary is a namespace listing row's compact index picture (console
// index visibility, the operator "namespaces" tab). nil (omitted) on a row
// with nothing declared (Indexes is nil or empty) — see
// postgres.NamespaceMeta.Indexes' three-state doc comment; this field only
// ever answers the fourth question ("how are they doing"), never the
// declaration state itself.
//
// BuiltThrough and Behind are POINTERS because "we do not know" and "zero"
// are different answers and a console must not print the second for the
// first. BuiltThrough is the smallest position reported by a live member
// that actually REPORTED, omitted when none did. Behind is how many rows
// the namespace's head has that the slowest of them has not indexed —
// filled only when the head is known AND every live member reported every
// declared index, because with one member silent the floor is over a
// subset and subtracting it from the head would put a number on a gap
// nobody can see.
type IndexSummary struct {
	Declared     int    `json:"declared"`
	WorstState   string `json:"worst_state"`
	BuiltThrough *int64 `json:"built_through,omitempty"`
	Behind       *int64 `json:"behind,omitempty"`
	// Reporting/Members: how many of the group's live members reported
	// EVERY declared index, out of how many are live. Reporting < Members
	// is exactly when WorstState reads "unreported".
	Reporting int `json:"reporting"`
	Members   int `json:"members"`
}
