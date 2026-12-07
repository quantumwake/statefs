// Package cluster is the domain core of statefs-node-cluster: the directory of
// namespace -> node pinnings, node membership, and the router that resolves a
// namespace to its owning node.
//
// This package has NO infrastructure imports (no DB, no HTTP, no NATS). Postgres,
// Gin, and the statefs-node HTTP client are adapters that implement the ports
// defined here (see ports.go), which keeps the domain fully unit-testable with
// in-memory fakes (see clustertest).
package cluster

import (
	"time"

	"github.com/quantumwake/statefs/coord"
	"github.com/quantumwake/statefs/pkg/resources"
)

// NodeStatus is the lifecycle state of a registered statefs-node.
type NodeStatus string

const (
	// NodeActive means the node is registered and heartbeating; it can own and
	// serve namespaces.
	NodeActive NodeStatus = "ACTIVE"
	// NodeDraining means the node is shutting down gracefully and should not
	// receive new placements (it may still serve existing pins until gone).
	NodeDraining NodeStatus = "DRAINING"
	// NodeDown means the node's heartbeat went stale; it is presumed unreachable.
	NodeDown NodeStatus = "DOWN"
)

// Node is one registered statefs-node. Because a node holds a per-node local
// SQLite manifest, any namespace it owns is bound to it — there is no free
// relocation, which is why the directory (not a hash) is authoritative.
type Node struct {
	ID            string            `json:"node_id"`
	BaseURL       string            `json:"base_url"`
	Status        NodeStatus        `json:"status"`
	LastHeartbeat time.Time         `json:"last_heartbeat"`
	RegisteredAt  time.Time         `json:"registered_at"`
	Meta          map[string]string `json:"meta,omitempty"`
}

// IsActive reports whether the node may receive NEW placements (ACTIVE only).
func (n Node) IsActive() bool { return n.Status == NodeActive }

// CanServe reports whether the node may serve EXISTING pins. A DRAINING node
// keeps serving its namespaces (no new placements) until it's emptied/removed.
func (n Node) CanServe() bool { return n.Status == NodeActive || n.Status == NodeDraining }

// Pin is the authoritative record that a namespace lives on a node. It is sticky:
// once written it does not change until an explicit move (migration/failover).
type Pin struct {
	Namespace string    `json:"namespace"`
	NodeID    string    `json:"node_id"`
	PinnedAt  time.Time `json:"pinned_at"`
}

// ─── P4: replication groups — instances, roles, terms ──────────────────────

// Role is an instance's replication role within its node_id group.
type Role string

const (
	RolePrimary Role = "PRIMARY"
	RoleReplica Role = "REPLICA"
	RoleWitness Role = "WITNESS"
)

// InstanceStatus is liveness as judged by the directory's reaper.
type InstanceStatus string

const (
	InstanceActive  InstanceStatus = "ACTIVE"
	InstanceSuspect InstanceStatus = "SUSPECT"
	InstanceDead    InstanceStatus = "DEAD"
)

// Marks is one instance's replication progress for a namespace — the feed
// protocol's heard/written pair, taken from the SHARED vocabulary
// (statefs/coord) so the node side and the directory speak one language.
type Marks = coord.Marks

// Instance is one member of a replication group (node_id). The directory
// tracks membership, role, liveness and marks — never data.
type Instance struct {
	ID            string         `json:"instance_id"`
	NodeID        string         `json:"node_id"`
	Role          Role           `json:"role"`
	Status        InstanceStatus `json:"status"`
	BaseURL       string         `json:"base_url"`
	ControlURL    string         `json:"control_url,omitempty"` // in-cluster control endpoint (switchover, bootstrap reads)
	GRPCAddr      string         `json:"grpc_addr,omitempty"`
	LastHeartbeat time.Time      `json:"last_heartbeat"`
	// HeartbeatSentAt is the member's own clock at the moment it SENT the
	// last accepted heartbeat (telemetry only — D4-12). received-sent =
	// control-path delay + clock offset: the connectivity signal.
	HeartbeatSentAt *time.Time `json:"heartbeat_sent_at,omitempty"`
	RegisteredAt    time.Time  `json:"registered_at"`
	WrittenTotal    int64      `json:"written_total"`
	// ReadRequestsTotal and ReadRowsTotal are this member's CURRENT process
	// life's client-read counters ("we don't have visibility into
	// the reads per second") — node.ReadMeter's running totals, folded in
	// exactly like WrittenTotal above. Both 0 on a member that does not
	// count reads (Config.Reads nil) or an old member that sends neither
	// field at all; cluster/pkg/telemetry's sampler treats a beat-to-beat
	// DROP in either (a member restart) the same way it already treats a
	// written_total drop — the tick that sees it emits nothing rather than
	// a fabricated negative rate.
	ReadRequestsTotal int64                    `json:"read_requests_total,omitempty"`
	ReadRowsTotal     int64                    `json:"read_rows_total,omitempty"`
	Marks             map[string]Marks         `json:"marks,omitempty"`
	Sizes             map[string]NamespaceSize `json:"sizes,omitempty"`           // last reported footprint
	SizesTotal        *NamespaceSize           `json:"sizes_total,omitempty"`     // aggregate over ALL namespaces (uncapped)
	Maintenance       *Maintenance             `json:"maintenance,omitempty"`     // compaction + tier, as last reported
	NamespaceCount    int64                    `json:"namespace_count,omitempty"` // total namespaces held
	// Indexes is this member's last-reported index state, per namespace,
	// per index name (P15 §1) — the same heartbeat detail Sizes carries,
	// folded in by HeartbeatInstance and aggregated across a group's
	// members into the namespace record's index_state (cluster/pkg/api).
	Indexes map[string]map[string]IndexState `json:"indexes,omitempty"`
	// Resources is this member's last reported CPU/memory/disk/IO sample
	// (RFC-0020, D-R1) — per member, never per namespace, so D4-1's cap
	// does not apply to it.
	Resources *resources.Resources `json:"resources,omitempty"`
	// PositionKeptRole is set when WrittenTotal/Marks are what this member
	// reported BEFORE its latest registration rather than a claim it has
	// made since (D4-13), and names the role it held when it reported
	// them. A registration carries no position, so the stored one is
	// KEPT — it is the promotion floor's evidence about a dead primary —
	// but a member that came back on a fresh disk holds nothing, and until
	// its first heartbeat lands the two are indistinguishable. So while
	// this is non-empty the reaper will not PROMOTE on that position
	// (PositionUnconfirmed below), and RolePrimary additionally makes the
	// row the group's reference primary even after re-registration
	// rewrote its role — which is the only evidence left for a group whose
	// primary was seeded through the register route and so has no term
	// ledger row. Every accepted heartbeat clears it; empty is every
	// steady-state row, and it is then absent from the wire.
	PositionKeptRole Role `json:"position_kept_role,omitempty"`
}

// PositionUnconfirmed reports that this row's WrittenTotal/Marks were kept
// across its latest registration and the member has not heartbeated since
// — evidence about the past, not a claim the member is making now, so the
// promotion pass must not promote ON it (see PositionKeptRole).
func (i Instance) PositionUnconfirmed() bool { return i.PositionKeptRole != "" }

// Alive reports whether the reaper still counts this instance as live.
func (i Instance) Alive() bool { return i.Status != InstanceDead }

// Heartbeat is one instance's liveness report (D4-12 payload). Seq is a
// member-monotonic counter guarding against out-of-order delivery (0 = a
// client without seq support; the guard is skipped). SentAt is the member's
// wall clock at send time — TELEMETRY ONLY (delay/skew observability); the
// staleness decision is always elapsed time on the directory's own clock.
// Maintenance is what a member reports about its own housekeeping: the
// compaction scheduler's state and, when configured, the S3 tier it
// offloads to (the seed for browsing each member's objects later).
type Maintenance struct {
	Compaction CompactionInfo `json:"compaction"`
	Tier       *TierInfo      `json:"tier,omitempty"`
}

// CompactionInfo mirrors the engine's stats in wire form.
type CompactionInfo struct {
	Scheduled  bool       `json:"scheduled"`
	Interval   string     `json:"interval,omitempty"`
	OffloadS3  bool       `json:"offload_s3"`
	Runs       int64      `json:"runs"`
	LastRun    *time.Time `json:"last_run,omitempty"`
	LastTook   string     `json:"last_took,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
	Namespaces int        `json:"namespaces,omitempty"`
}

// TierInfo names where a member's offloaded blocks live.
type TierInfo struct {
	Bucket   string `json:"bucket"`
	Prefix   string `json:"prefix"`
	Endpoint string `json:"endpoint,omitempty"`
}

type Heartbeat struct {
	Maintenance  *Maintenance     `json:"maintenance,omitempty"`
	Marks        map[string]Marks `json:"marks,omitempty"`
	WrittenTotal int64            `json:"written_total"`
	// ReadRequestsTotal and ReadRowsTotal are node.ReadMeter's running
	// counts — additive, like Resources below: an old member
	// sends neither field, which decodes as 0 and changes nothing for a
	// directory that does not yet understand them either.
	ReadRequestsTotal int64                            `json:"read_requests_total,omitempty"`
	ReadRowsTotal     int64                            `json:"read_rows_total,omitempty"`
	Seq               int64                            `json:"seq,omitempty"`
	SentAt            time.Time                        `json:"sent_at,omitempty"`
	Sizes             map[string]NamespaceSize         `json:"sizes,omitempty"`           // metering (capped like Marks)
	SizesTotal        *NamespaceSize                   `json:"sizes_total,omitempty"`     // aggregate over ALL namespaces (uncapped)
	NamespaceCount    int64                            `json:"namespace_count,omitempty"` // total namespaces held
	Indexes           map[string]map[string]IndexState `json:"indexes,omitempty"`         // per namespace, per index name (capped like Marks; P15 §1)
	// Resources is this member's last-published sample (RFC-0020, D-R1),
	// attached only from Collector.Latest and only when fresh — see
	// node.buildHeartbeat. Additive: an old member sends none.
	Resources *resources.Resources `json:"resources,omitempty"`
	// DeletesApplied lists the pending_ids this member has deleted and
	// still sees listed in its settings answer (RFC-0029 C3 step 4). The
	// directory clears the rows for (pending_id, this instance). Additive:
	// an old member sends none and so never clears its rows (I-7).
	DeletesApplied []string `json:"deletes_applied,omitempty"`
	// Appended is this member's own activity signal (delta 14 / RFC-0018
	// §11): namespace -> new head, for every namespace whose head rose
	// since the last heartbeat this member SENT one for, capped at
	// Config.AppendedCap (default 512). A JSON object carries no order,
	// so rise-descending is not a promise about the wire — it is how the
	// member CHOOSES which namespaces fill the cap when more rose than
	// fit (biggest rise first, ties by name). It exists
	// because Sizes/Marks are capped to MarksCap namespaces BY FOOTPRINT
	// (node/loops.go buildHeartbeat) — a small, busy namespace among large
	// ones never appears there, so activity needs its own, uncapped-by-size
	// channel. AppendedOverflow counts namespaces that also rose but did
	// not fit the cap; they are not lost — buildHeartbeat only advances its
	// reported-head baseline for namespaces actually sent, so an
	// overflowed one keeps its rise and is retried on the next heartbeat.
	Appended map[string]int64 `json:"appended,omitempty"`
	// AppendedOverflow is the count of namespaces whose head rose but did
	// not fit Appended's cap this beat (see Appended's doc comment).
	AppendedOverflow int64 `json:"appended_overflow,omitempty"`
	// Updates generalises Appended into the full per-namespace report
	// MarksCap used to cap (head, footprint, and index state), riding the
	// SAME heartbeat under the SAME moved-first/drain-reserve tiering
	// (node/loops.go updatesSince) — the streaming-batch design: no new
	// route, no second loop. What one beat carries here is only PENDING
	// until this heartbeat POST itself succeeds AND the ack says
	// UpdatesApplied (node.Node's two-phase baseline); anything else
	// leaves every namespace in it dirty, to be re-diffed and resent on
	// the next beat, never silently dropped.
	//
	// A member fills this only once an ack has told it the directory reads
	// it (HeartbeatAck.AcceptsUpdates). Against an old directory the field
	// stays empty and nothing changes. The capped Marks/Sizes/Indexes
	// detail above is filled on EVERY beat either way, so the instance
	// row's blob columns are rewritten by every beat exactly as they
	// always were and can never freeze at a stale value.
	Updates []NamespaceUpdate `json:"updates,omitempty"`
	// UpdatesOverflow counts namespaces that were DIRTY this beat (head,
	// sizes, or index state changed since the last ACKNOWLEDGED report, or
	// a namespace this member has stopped holding and owes a tombstone
	// for) but did not fit Updates' cap or its byte budget — not lost: an
	// overflowed namespace's baseline does not advance, so it competes
	// again next beat.
	UpdatesOverflow int64 `json:"updates_overflow,omitempty"`
	// UpdatesEpoch identifies this member PROCESS, not the instance: the
	// process's start time in unix nanoseconds, fixed for its whole life
	// and never 0. Sent on EVERY heartbeat, whether or not the directory
	// said it reads Updates, because it is the directory that acts on it.
	//
	// Instance ids are stable (StatefulSet pod names), so the rows a
	// previous process life wrote survive a restart. A member whose volume
	// was lost re-registers under the SAME id, holds nothing, and reports
	// nothing — while its old rows still say "head 72,000". As the
	// reference primary those rows would block every promotion for good;
	// as a candidate they would let an EMPTY replica clear the promotion
	// floor and write stale fork positions into the term ledger. A member
	// ROLLED BACK to a build that sends no Updates at all has the same
	// hazard, and lands here as epoch 0.
	//
	// So the directory compares this against the epoch stored on the
	// instance row and, when they differ, stores the new one and deletes
	// every namespace row of that instance — atomically, in the heartbeat's
	// own statement, because two directory pods share one Postgres. See
	// cluster/pkg/postgres/instances.go HeartbeatInstance.
	UpdatesEpoch int64 `json:"updates_epoch,omitempty"`
}

// NamespaceUpdate is one namespace's per-beat report on the generalized
// batch path. HasSizes/HasIndexes distinguish "unchanged since the last
// acknowledged report" from "measured and found empty": the directory's
// upsert must keep the last known value for an omitted part rather than
// erase it (an index declaration dropped to nothing is expressed by an
// explicit empty map with HasIndexes true, never by HasIndexes false).
//
// A namespace's FIRST report always carries both (node/loops.go
// updatesSince treats an absent baseline as dirty in every dimension), so
// a stored row always has a footprint and an index state — which is what
// lets cluster/pkg/api/indexes.go keep using Instance.Sizes as its "this
// member holds the namespace" discriminator.
type NamespaceUpdate struct {
	Namespace string `json:"namespace"`
	Head      int64  `json:"head"`
	// Gone is a TOMBSTONE: this member no longer holds the namespace, so
	// the directory must DELETE its row rather than update it. Every other
	// field is ignored for such an entry.
	//
	// It exists to keep one set equal to another. HeartbeatAck.UpdatesKnown
	// counts every row the directory holds for the instance, and the member
	// compares it against the size of its own acknowledged set; without
	// tombstones, a namespace deleted on the member leaves a row nobody
	// will ever mention again, and those ghosts accumulate over a process
	// life until the count is high enough to mask a genuinely lost row —
	// at which point the drift repair silently stops working. A tombstone
	// is two-phase like every other entry: owed until a beat carrying it
	// is acknowledged with UpdatesApplied.
	Gone       bool                  `json:"gone,omitempty"`
	HasSizes   bool                  `json:"has_sizes,omitempty"`
	Sizes      NamespaceSize         `json:"sizes,omitempty"`
	HasIndexes bool                  `json:"has_indexes,omitempty"`
	Indexes    map[string]IndexState `json:"indexes,omitempty"`
}

// IndexState mirrors one index's state as pkg/index reports it (P15 §1:
// `{"by_user": {"state": "ready", "built_through": 412000, "epoch": 1}}`),
// so the cluster module does not import pkg/index directly — the same
// arm's-length pattern CompactionInfo uses for the engine's compaction
// stats.
type IndexState struct {
	State        string `json:"state"`
	BuiltThrough int64  `json:"built_through"`
	Epoch        int    `json:"epoch"`
	Error        string `json:"error,omitempty"`
}

// NamespaceSize is one namespace's reported footprint (the metering
// pipeline: engine -> heartbeat -> directory -> console/billing). Bytes are
// split by component: sealed blocks (long-term storage cost) vs WAL
// segments (replication/recovery cost right now).
type NamespaceSize struct {
	Rows        int64 `json:"rows"`
	Blocks      int64 `json:"blocks,omitempty"`
	BlockBytes  int64 `json:"block_bytes"`
	WALBytes    int64 `json:"wal_bytes"`
	TotalBytes  int64 `json:"total_bytes"`
	AvgRowBytes int64 `json:"avg_row_bytes"`
}

// HeartbeatAck is the directory's answer to a heartbeat (D4-12): the
// lease-renewal receipt. Role and Term are the directory's CURRENT view —
// the first ack after an outage is how a deposed-while-invisible primary
// learns what it has become. SettingsVersion is the group's current
// settings counter (RFC-0018 §10): a member compares it with the version
// it last applied and pulls GET .../groups/{id}/settings on a mismatch, so
// a missed cordon, durability, or index push converges without an
// operator re-issuing it.
type HeartbeatAck struct {
	Role            Role  `json:"role"`
	Term            int64 `json:"term"`
	SettingsVersion int64 `json:"settings_version"`
	// AcceptsUpdates: this directory reads Heartbeat.Updates (an old
	// directory, unaware of the field, never sets it — the zero value is
	// false). A member fills Updates only while the last ack said this, so
	// a rolling update (new members, old directory) never spends a beat
	// building a batch nothing will ever acknowledge. The capped
	// Marks/Sizes/Indexes detail is filled either way.
	AcceptsUpdates bool `json:"accepts_updates,omitempty"`
	// UpdatesApplied: the Updates batch THIS ack answers reached the
	// directory's table. The member advances its acknowledged baseline
	// only on a true here — an apply that failed would otherwise leave
	// those namespaces reported-but-unstored, and nothing would ask for
	// them again until they changed, which is exactly the silent loss the
	// two-phase baseline exists to prevent. A beat that carried no
	// Updates at all answers true: an empty batch is trivially applied.
	UpdatesApplied bool `json:"updates_applied,omitempty"`
	// UpdatesKnown is how many namespace rows the directory holds for the
	// reporting instance, counted BEFORE this beat's batch was applied and
	// AFTER any process-life clear Heartbeat.UpdatesEpoch triggered, so it
	// always describes the state this beat's batch is about to land on.
	// It is the anti-entropy signal, and it is only as sharp as the two
	// sets being equal: NamespaceUpdate.Gone is what keeps the directory's
	// row set and the member's acknowledged set the same set, so that in
	// steady state this number and len(acknowledged) match exactly.
	//
	// Rows can go missing behind a
	// member's back — a repin drops the moved namespace's rows, a
	// restored directory database can be older than the member's memory
	// of what it reported — and a member whose in-memory baseline still
	// says "all reported" would then stay silent for as long as those
	// namespaces did not change, leaving the promotion floor, the term
	// ledger's fork positions and the index surface stale with nobody
	// noticing. So the member compares this against the size of its own
	// acknowledged baseline and, when the directory holds FEWER, drops
	// the baseline and re-reports everything under the normal per-beat
	// cap. See node/loops.go heartbeatLoop.
	UpdatesKnown int64 `json:"updates_known,omitempty"`
	// DirectoryUnix is the directory's clock (unix seconds) when it
	// answered. A member applies pending deletes only while its own clock
	// is within skew of this (RFC-0029 I-10), since it judges
	// their expiries by its own clock. Additive: an old directory sends
	// none, and a member then holds every pending delete.
	DirectoryUnix int64 `json:"directory_unix,omitempty"`
}

// HeartbeatObservation is what the DIRECTORY learns from storing one
// heartbeat, beside the member's own ack. It never goes on the wire.
//
// NodeID is the group the reporting instance belongs to — the identity the
// console's event feed and its `?node=` filter are keyed by, so an event a
// member's report earns is filed under its GROUP with the instance named
// in the message, exactly as every other producer files one (RFC-0020
// amendment §14.6's event rule).
//
// PreviousResources is the instance's resources block as of its PREVIOUS
// heartbeat, read back inside the SAME atomic statement that stores this
// one (RFC-0020 amendment §14, finding 6) — nil on the instance's
// first-ever heartbeat, or when that previous report carried no block.
// Comparing against the ROW rather than a per-replica memory baseline is
// what stops two directory replicas each reporting the same counter rise.
type HeartbeatObservation struct {
	NodeID            string
	PreviousResources *resources.Resources
	// ReceivedAt is the directory's own receive-time stamp for this
	// heartbeat (delta 14 / RFC-0018 §11) — the same instant written to
	// last_heartbeat, never the member's SentAt and never a later
	// wall-clock read at the handler, so RecordAppends's last_append_at
	// means exactly what the heartbeat's own liveness stamp means.
	ReceivedAt time.Time
}

// NamespaceSettings is what a member must hold for one namespace pinned
// to its group: the write freeze, the durability floor, and the index
// declaration (RFC-0018 §10). Indexes keeps the record's three states:
// nil (never declared), an empty list (declared, then dropped), a list.
type NamespaceSettings struct {
	Namespace  string            `json:"namespace"`
	Cordoned   bool              `json:"cordoned"`
	Durability string            `json:"durability"`
	Indexes    []IndexDefinition `json:"indexes"`
}

// GroupSettings is the directory's answer to a member's settings pull
// (RFC-0018 §10.9.2): the group's settings version, read BEFORE the
// rows so it never claims more than the rows carry, and one entry per
// pinned namespace.
//
// CORSOrigins and OriginsByTenant are the browser-origin allowlists a
// member's data-plane CORS middleware enforces (RFC-0019 §15.5, D-A9,
// amended 2026-09-13) — cluster-wide facts, not per-group ones, filled
// on every pull regardless of which group asked. CORSOrigins is the
// UNION of every live application's own list plus the operator's own
// configured one (the preflight and the ordinary "is this origin on the
// list at all" check). OriginsByTenant narrows further: a tenant's
// slug -> the origins of the application that CREATED it (already
// folded together with the operator's own list), which the member's
// per-request "tighter check" applies once a ticket names that tenant —
// a tenant absent from this map (operator-created, or no application
// has registered any origin) falls back to CORSOrigins alone.
// SettingsVersion already folds in the settings epoch (§15.10) that any
// origin-affecting change bumps, so a member converges within one
// heartbeat without its own env knob or a second pull route.
type GroupSettings struct {
	NodeID          string              `json:"node_id"`
	SettingsVersion int64               `json:"settings_version"`
	Namespaces      []NamespaceSettings `json:"namespaces"`
	CORSOrigins     []string            `json:"cors_origins"`
	OriginsByTenant map[string][]string `json:"origins_by_tenant"`

	// Deleted lists the group's pending deletes (RFC-0029): namespaces the
	// owner deleted while this member was away. A member that verifies an
	// entry's signature deletes the namespace and confirms the pending_id
	// on its next heartbeat (Heartbeat.DeletesApplied). Additive: an old
	// directory sends none, an old member ignores it.
	Deleted []PendingDelete `json:"deleted,omitempty"`
}

// PendingDelete is one delete a member must still apply (RFC-0029, security
// ledger SR-48). Sig is the directory's Ed25519 signature over (group,
// namespace, pending_id, expires_at) made with the ticket signing key
// (ticket.SignPendingDelete), where group is the settings route's {id}
// (GroupSettings.NodeID — the member's own GroupID); a member applies the
// entry only if it verifies, so a forged settings answer cannot delete
// anything, and one group's entry never verifies on another (I-10).
// ExpiresAt (unix seconds) is the freshness binding: the directory
// re-signs every entry on every answer with a short expiry, and a member
// refuses one past it (beyond clock skew), so a replayed entry cannot
// delete a later namespace of the same name.
type PendingDelete struct {
	Namespace string `json:"namespace"`
	PendingID string `json:"pending_id"`
	ExpiresAt int64  `json:"expires_at"`
	Sig       string `json:"sig"`
}

// TermRecord is one promotion event from the term ledger — including the
// promoted candidate's per-namespace written positions at the term bump:
// the FORK POINT (RFC-0003 §5) a deposed primary rebases against.
type TermRecord struct {
	NodeID           string           `json:"node_id"`
	Term             int64            `json:"term"`
	PromotedInstance string           `json:"promoted_instance"`
	PromotionMarks   map[string]Marks `json:"promotion_marks,omitempty"`
	Reason           string           `json:"reason,omitempty"`
	At               time.Time        `json:"at"`
}

// Route is the full routing answer clients cache: the owning group, its
// current PRIMARY instance (the direct write path), and the leadership term
// (the fencing token to present). Cacheable indefinitely — fencing at the
// data plane catches staleness; a fenced/unreachable error means re-resolve.
type Route struct {
	Group   Node     `json:"group"`
	Primary Instance `json:"primary"`
	Term    int64    `json:"term"`
}
