// Package node is the COMPOSED group member (P5): one engine standing
// behind one write door, wired to the replication feed (data plane) and the
// cluster directory (control plane). Consumers embed a Node, inject their
// own authnz / state-id semantics ABOVE it, and get the entire rotation
// story — door, lease, redirect, follower supervision, rejoin — for free.
//
// The design invariant is the SINGLE CONDUCTOR: every role, door, and term
// transition happens on one goroutine, fed by events (heartbeat acks,
// deposal notices, lease-expiry observations). Loops and callers never
// mutate role state directly — they send events — so there are no
// transition races to reason about.
//
// A node NEVER assumes leadership: it is born a FOLLOWER, registers as a
// REPLICA (even a restarted ex-primary — its lease died with the process;
// the leaderless reaper will re-promote the best candidate, possibly this
// very node), and only opens its door when a heartbeat ack says PRIMARY.
package node

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/node/lease"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/resources"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// Role is the node's leadership belief (what the conductor last enacted).
type Role int32

const (
	RoleFollower Role = iota
	RolePrimary
)

// String names the role for logs and dashboards.
func (r Role) String() string {
	if r == RolePrimary {
		return "PRIMARY"
	}

	return "FOLLOWER"
}

// DefaultFeedIdleEvict is Config.FeedIdleEvict's default: how long a
// replica's Subscribe stream may ship nothing before the primary closes
// it. Five minutes is well past any heartbeat or poll interval the node
// runs on, so only a genuinely quiet namespace reaches it; a consumer
// that wants the old never-evict behaviour sets a negative value.
const DefaultFeedIdleEvict = 5 * time.Minute

// Config assembles a Node. Engine and Directory are injected — the consumer
// owns engine construction (paths, WAL posture) and directory addressing.
type Config struct {
	GroupID    string // the replication group (node_id in the directory)
	InstanceID string
	BaseURL    string // advertised application URL (redirect payload)
	ControlURL string // in-cluster control endpoint (switchover, bootstrap reads); "" = BaseURL
	GRPCAddr   string // advertised feed address; "" = the bound FeedListen address
	FeedListen string // feed listen address; "" = "127.0.0.1:0"

	Engine    *engine.Engine
	Directory *directory.Client

	HeartbeatInterval time.Duration // default 2s
	LeaseTTL          time.Duration // default lease.TTLFor(45s) = 36s
	FollowPoll        time.Duration // FollowAll digest poll; default 250ms
	MarksCap          int           // max namespaces per heartbeat (D4-1 capped list); default 64

	// FeedIdleEvict is how long a replica's Subscribe stream may ship
	// nothing before the feed server closes it (replication.ServerOptions.
	// IdleEvict): a clean close — the member's board mark stays, so WAL
	// retention holds — and the follower re-subscribes via FollowAll's
	// digest poll the moment the primary is ahead again, so the first write
	// after an idle spell costs up to one FollowPoll plus a subscribe.
	// Default DefaultFeedIdleEvict. A NEGATIVE value means never evict (a
	// stream then lives for the member's whole life); zero takes the
	// default, since a zero-value Config must not silently mean "never".
	FeedIdleEvict time.Duration

	// AppendedCap bounds how many namespaces one heartbeat's Appended
	// detail may carry (delta 14 / RFC-0018 §11) — analogous to MarksCap,
	// but keyed by ROWS RISEN this beat rather than footprint, since
	// Appended exists precisely to surface a namespace MarksCap would
	// never show. Default 512. Kept — and Appended itself keeps being
	// populated exactly as before — for a rolling update against an OLD
	// directory (see UpdatesCap below); a NEW directory reads Updates
	// instead once it says so in the ack (HeartbeatAck.AcceptsUpdates).
	AppendedCap int

	// UpdatesCap bounds how many namespaces one heartbeat's Updates batch
	// may carry — the generalization of AppendedCap to the full
	// per-namespace report (head, footprint, index state) that removes the
	// MarksCap-64 ceiling on directory-side detail. <=0 takes AppendedCap's
	// value (they default to the same number, 512, and most deployments
	// have no reason to size them differently — Updates carries strictly
	// more per entry than Appended did, never less).
	UpdatesCap int

	// Maintenance, when set, is sampled on every heartbeat: compaction
	// stats and the S3 tier the member offloads to (the console shows both).
	Maintenance func() cluster.Maintenance

	// Reads counts the client HTTP reads this member serves (state_routes.go's
	// readHandler, index_routes.go's rowsHandler/postingsHandler/rangeHandler),
	// so a read rate can ride the heartbeat the way written_total's ingest
	// rate already does ("we don't have visibility into the reads
	// per second"). nil = this member does not count reads at all —
	// ReadMeter.Totals is nil-safe, so buildHeartbeat sends zero either way,
	// and the wire field's omitempty drops it from the beat entirely.
	Reads *ReadMeter

	// DataDir is the filesystem RFC-0020's resource collector reports free
	// space for (the engine's own data directory); default "." when unset.
	DataDir string

	// ResourceSampleInterval is RFC-0020's sample cadence (Q1): unset
	// means the heartbeat interval, so every beat carries a fresh block
	// and the history has no staircase. NEGATIVE means "do not sample" —
	// the collector goroutine returns at once, Latest never answers, and
	// no heartbeat carries a block. Zero cannot mean that here, because
	// zero is also "unset"; the member's RESOURCE_SAMPLE_INTERVAL
	// translates an operator's "0" into it.
	ResourceSampleInterval time.Duration

	// SyncQuorum is how many REPLICA durable acks a sync append waits for
	// beyond the leader's own fsync (RFC-0005 §11 W-1; default 1 — with 3
	// data members that is W=majority=2). SyncTimeout bounds the wait
	// (default 5s) before the HONEST failure, ErrDurabilityTimeout.
	SyncQuorum  int
	SyncTimeout time.Duration

	// Gate is the write-door backpressure valve (D4-5 mechanism): when any
	// threshold is set, appends pass replication.Gate.Admit AFTER door
	// admission — OPEN costs nothing, SLOWDOWN sleeps a scaled delay, STOP
	// blocks until quorum lag / resident bytes drop. The zero value keeps
	// the valve out of the path entirely. Followers are naturally exempt
	// (their boards are empty → the gate disengages by design).
	Gate replication.GateConfig

	// Reconcile resolves forked suffixes at the rejoin gate. nil takes
	// the DEFAULT, ArchiveTruncate (truncate to the fork, quarantine the
	// suffix — never destroys). Bootstrap re-seeds below the retained WAL.
	// Bootstrap nil takes the DEFAULT: BlockBootstrap (P10), which fetches
	// the leader's sealed block files over the feed endpoint. See ports.go
	// and bootstrap.go.
	Reconcile Reconciler
	Bootstrap Bootstrapper

	// PendingDeleteKey is the directory's ticket verify key (RFC-0029 I-10):
	// the settings pull applies a pending delete only if its signature
	// verifies under it (I-10). nil — an open data plane, or a directory
	// that advertises no key — applies none. PendingDeleteMax caps how
	// many one answer may apply (I-9; default DefaultPendingDeleteMax):
	// more than that and the member applies none and reports them held.
	PendingDeleteKey ed25519.PublicKey
	PendingDeleteMax int

	Logger *slog.Logger
}

func (c *Config) withDefaults() error {
	if c.GroupID == "" || c.InstanceID == "" || c.Engine == nil || c.Directory == nil {
		return fmt.Errorf("node: GroupID, InstanceID, Engine and Directory are required")
	}

	// P10: bootstrap-from-blocks is the default re-seed path.
	if c.Bootstrap == nil {
		c.Bootstrap = &BlockBootstrap{Engine: c.Engine}
	}

	if c.PendingDeleteMax <= 0 {
		c.PendingDeleteMax = DefaultPendingDeleteMax
	}

	// RFC-0003: archive-truncate is the default fork policy — it
	// quarantines the suffix instead of destroying anything, which is why
	// a default is acceptable (the old nil = loud stall guarded against
	// silent destruction).
	if c.Reconcile == nil {
		c.Reconcile = ArchiveTruncate{Engine: c.Engine}
	}

	if c.SyncQuorum <= 0 {
		c.SyncQuorum = 1
	}

	if c.SyncTimeout <= 0 {
		c.SyncTimeout = 5 * time.Second
	}

	if c.HeartbeatInterval <= 0 {
		c.HeartbeatInterval = 2 * time.Second
	}

	if c.LeaseTTL <= 0 {
		c.LeaseTTL = lease.TTLFor(45 * time.Second)
	}

	if c.FollowPoll <= 0 {
		c.FollowPoll = 250 * time.Millisecond
	}

	if c.FeedIdleEvict == 0 {
		c.FeedIdleEvict = DefaultFeedIdleEvict
	}

	if c.MarksCap <= 0 {
		c.MarksCap = 64
	}

	if c.AppendedCap <= 0 {
		c.AppendedCap = 512
	}

	if c.UpdatesCap <= 0 {
		c.UpdatesCap = c.AppendedCap
	}

	if c.FeedListen == "" {
		c.FeedListen = "127.0.0.1:0"
	}

	if c.DataDir == "" {
		c.DataDir = "."
	}

	if c.ResourceSampleInterval == 0 {
		c.ResourceSampleInterval = c.HeartbeatInterval
	}

	if c.Logger == nil {
		c.Logger = slog.Default()
	}

	return nil
}

// Node is one live group member. Construct with New, run with Start.
type Node struct {
	cfg  Config
	log  *slog.Logger
	eng  *engine.Engine
	dir  *directory.Client
	door *door.Door
	auth *lease.Clock

	feed     *replication.FeedServer
	gate     *replication.Gate // nil = no backpressure valve configured
	gs       *grpc.Server
	feedAddr string // the address peers dial (advertised in the directory)

	// resources is RFC-0020's own-process sampler read port: read by
	// buildHeartbeat and Status via Latest, which never blocks. nil only
	// for a Node built by hand outside New (tests).
	//
	// resourceSampler is the same object as the thing that RUNS it,
	// held concretely so Start needs no type assertion; a test that
	// substitutes a Collector for `resources` leaves this nil and no
	// sampling goroutine starts, which is exactly what it wants.
	resources       resources.Collector
	resourceSampler *resources.ProcessCollector

	seq  atomic.Int64 // heartbeat seq; reset by re-registration
	role atomic.Int32 // Role belief (conductor-written)
	term atomic.Int64 // last term seen from the directory

	// The rejoin gate (S7): adopted is the last term whose timeline this
	// node has verified itself against; pendingGate is a term adoption the
	// follower must gate through (fork check vs the ledger) before it may
	// follow. Cold start adopts the first observed term WITHOUT a gate —
	// distinguishing an own legitimate tail from a forked one across a
	// restart needs per-entry term stamps (P9); v1 gates only on rotations
	// it witnesses (the clean-kill milestone's scope).
	adopted     atomic.Int64
	pendingGate atomic.Int64

	// repairedFrom is the leader and term that repairMissingRows asked last.
	// Only the follow loop reads and writes it.
	repairedFrom string

	events chan event
	stop   context.CancelFunc
	done   chan struct{}

	followMu     sync.Mutex
	followCancel context.CancelFunc
	followWG     sync.WaitGroup

	// Member-local settings state (RFC-0018 §10): cordoned and syncFloor
	// are the ONE record of a namespace's write freeze and durability
	// floor, written by the push routes and the settings pull alike (see
	// settings.go). settingsApplied is the last settings_version fully
	// applied (-1 = never, including right after every register());
	// settingsSeen is the last heartbeat ack's version; a mismatch
	// between the two kicks settingsKick, which settingsLoop drains.
	// settingsNotFoundLogged guards the S8 log line (an older directory
	// with no settings route) to once per registration.
	cordoned               sync.Map
	syncFloor              sync.Map
	settingsApplied        atomic.Int64
	settingsSeen           atomic.Int64
	settingsNotFoundLogged atomic.Bool
	settingsKick           chan struct{}

	settingsMu     sync.Mutex
	settingsReport settingsReport

	// deletes is the pending-delete state (RFC-0029, pendingdelete.go):
	// applyPendingDeletes is its ONE writer, under settingsMu. deleteGuard
	// is the install guard's namespace set, an atomic snapshot so the
	// follow loop never waits on a pull (nil = no pull yet, skip nothing);
	// guardLogged keeps its skip log line to once per namespace.
	// directoryOffset is local minus directory clock, in seconds, from the
	// latest heartbeat ack (nil = that ack carried no clock); heldForClock
	// says the last pull held its deletes on the clock bound, so the ack
	// that brings the clock into bound kicks a fresh pull.
	deletes         pendingDeleteState
	deleteGuard     atomic.Pointer[map[string]struct{}]
	guardLogged     sync.Map
	directoryOffset atomic.Pointer[int64]
	heldForClock    atomic.Bool

	// now is the clock a pending delete's expiry is checked against
	// (RFC-0029 I-10): time.Now, replaced only by tests.
	now func() time.Time

	// corsOrigins and originsByTenant are the CORS allowlists the
	// directory's settings pull hands down (RFC-0019 §15.5, D-A9, amended
	// 2026-09-13) — cluster-wide facts, not member-local state, so they
	// ride settingsMu (the lock this file already holds for the pull's
	// own report) rather than their own knob. corsOrigins is the UNION of
	// every live application's own list plus the operator's; empty (the
	// zero value, and also what a member without a directory or before
	// its first pull holds) means no CORS header on any response.
	// originsByTenant narrows further — a tenant's slug -> the origins of
	// the application that created it — for the per-request "tighter
	// check" a ticket's own tenant claim applies (see
	// CORSOriginAllowedForTenant, cors.go).
	corsOrigins     []string
	originsByTenant map[string][]string

	// reportedHeads is the head this member last SENT for each namespace
	// in Heartbeat.Appended (delta 14 / RFC-0018 §11) — the baseline
	// buildHeartbeat compares this beat's sizes against to find rises.
	// SINGLE-GOROUTINE INVARIANT: only the heartbeat loop's own goroutine
	// (heartbeatLoop -> buildHeartbeat -> appendedSince, node/loops.go)
	// ever reads or writes this map; it carries no lock because nothing
	// else touches it, the same way settingsReport's own fields are
	// scoped to the settings loop. A namespace's entry advances only when
	// its rise is actually SENT (not when it merely rose past the cap),
	// and is deleted the beat a namespace stops being HELD (a failed
	// sizing read is explicitly not a deletion — see forgetUnheld).
	reportedHeads map[string]int64
	// sampledHeads is the head this member last OBSERVED for each
	// namespace in its own sizing pass, whether or not that head was ever
	// SENT. It is what makes "is this namespace active right now"
	// answerable after a restart, when reportedHeads is empty and every
	// namespace would otherwise look equally new (see appendedSince).
	sampledHeads map[string]int64
	// roseAtBeat is the beat on which a namespace's currently unreported
	// rise first appeared — the age that keeps a rise from starving
	// behind bigger ones. Cleared the beat the rise is sent, or the beat
	// the head stops standing above what was sent.
	roseAtBeat map[string]uint64
	// appendBeat counts calls to appendedSince: the clock roseAtBeat's
	// ages are measured in, and nothing else. Same single-goroutine
	// invariant as the three maps above.
	appendBeat uint64

	// ─── per-namespace updates (D4-14 / RFC-0024) ─────────────────────────
	//
	// ackedUpdates is the two-phase baseline: what the directory has
	// CONFIRMED storing for each namespace (head, sizes, index states).
	// updatesSince (node/loops.go) diffs a fresh reading against it to
	// find DIRTY namespaces. pendingUpdates is what the beat CURRENTLY
	// being sent proposed — held separate from ackedUpdates until
	// settleUpdates promotes it, which heartbeatLoop calls only once the
	// POST has succeeded AND the ack said the batch was applied. On a
	// failed, stale, or unapplied heartbeat pendingUpdates is simply
	// discarded (never promoted), so ackedUpdates never advances for those
	// namespaces and updatesSince finds them dirty again next beat — the
	// fix for reportedHeads's own weakness of advancing at BUILD time.
	//
	// The baseline is also dropped wholesale when the directory turns out
	// to hold fewer rows than it records (settleUpdates' drift check) and
	// when the directory stops knowing this instance at all (heartbeatLoop
	// on ErrMustReregister), which are the two ways state can go missing
	// behind a member's back.
	//
	// sampledUpdateHeads and updateWaitSince are updatesSince's own
	// counterparts to appendedSince's sampledHeads/roseAtBeat (the "moved
	// since the last local sample" and "how long has this been waiting"
	// signals the same moved-first/drain-reserve tiering needs);
	// updateBeat is their clock.
	//
	// owedTombstones and pendingTombstones are the same two-phase pair for
	// namespaces this member has STOPPED holding: forgetDirty owes one for
	// every namespace it drops out of the acknowledged set, takeUpdates
	// stages it as pending when it fits a beat, and settleUpdates forgets
	// the debt only once the ack said that beat's batch was applied. A
	// namespace that reappears before its tombstone was sent cancels the
	// debt — the ordinary update overwrites the row anyway. Together with
	// the process-life epoch they are what makes the directory's row set
	// and ackedUpdates the SAME set, which is the only thing that makes
	// HeartbeatAck.UpdatesKnown a usable drift signal (see its doc
	// comment).
	//
	// updatesAccepted mirrors the LAST heartbeat ack's AcceptsUpdates —
	// not latched, so a rolling deploy that regresses (this beat happens
	// to land on an old directory replica after a new one) stops building
	// batches nothing would acknowledge, within one beat.
	//
	// updatesEpoch names this PROCESS (start time, unix nanoseconds, fixed
	// for the process's life). It rides every heartbeat and is the
	// directory's cue to drop rows a previous process life left behind —
	// see cluster.Heartbeat.UpdatesEpoch. Written once, in New; read-only
	// afterwards.
	//
	// updatesExcessBeats counts consecutive beats on which the directory
	// reported MORE rows than this member can account for (see
	// settleUpdates) — a ghost-row detector, logged, never repaired.
	//
	// SINGLE-GOROUTINE INVARIANT: exactly like reportedHeads above, every
	// one of these is read or written ONLY by the heartbeat loop's own
	// goroutine — buildHeartbeat (via updatesSince) and the loop's own
	// post-POST settle, never anything else. In particular NOT register(),
	// which the conductor's goroutine runs. updatesEpoch is the exception
	// only because it never changes after New.
	ackedUpdates       map[string]updateBaseline
	pendingUpdates     map[string]updateBaseline
	owedTombstones     map[string]struct{}
	pendingTombstones  map[string]struct{}
	sampledUpdateHeads map[string]int64
	updateWaitSince    map[string]uint64
	updateBeat         uint64
	updatesAccepted    bool
	updatesEpoch       int64
	updatesExcessBeats int

	// updatesPending and updatesOldestWaitBeat are Status's own backlog
	// telemetry (the operator-facing status fields `updates_pending` /
	// `updates_oldest_age_seconds`): how many namespaces updatesSince
	// found dirty on the last beat, and the oldest of their
	// n.updateWaitSince ages, in beats. Atomics because Status (GET
	// /status) reads them from a caller's own goroutine, never the
	// heartbeat loop's — unlike every map above, which the single-
	// goroutine invariant otherwise protects.
	updatesPending        atomic.Int64
	updatesOldestWaitBeat atomic.Uint64
}

// updateBaseline is one namespace's Updates report, as either the
// ACKNOWLEDGED baseline (ackedUpdates) or a PENDING proposal
// (pendingUpdates) — see Node's own doc comment above. Sizes and Indexes
// are compared by value (NamespaceSize and IndexState are plain
// comparable structs), which is what makes dirty detection a handful of
// map lookups and struct comparisons rather than a JSON round-trip.
type updateBaseline struct {
	head    int64
	sizes   cluster.NamespaceSize
	indexes map[string]cluster.IndexState
}

// processEpoch answers this process's Heartbeat.UpdatesEpoch: its start
// time in unix nanoseconds, guaranteed non-zero, since 0 is reserved on
// the wire for "a member that sends no epoch at all" (one rolled back to
// a build without this field). A clock so far back that UnixNano answers
// exactly 0 is not a real case, but answering 1 there costs nothing and
// keeps the reserved value reserved.
func processEpoch() int64 {
	epoch := time.Now().UnixNano()
	if epoch == 0 {
		return 1
	}

	return epoch
}

// Status is a dashboard snapshot.
type Status struct {
	Role            Role
	Term            int64
	Door            door.State
	InFlight        int
	LeaseRemaining  time.Duration
	FeedAddr        string
	SettingsVersion int64 // last settings_version fully applied (RFC-0018 §10); -1 = never
	SettingsRefused int   // namespaces the last settings pull refused (S4)

	// PendingDeletesApplied, PendingDeletesHeld and PendingDeletesRefused
	// are the last settings answer's pending deletes (RFC-0029): applied
	// and awaiting the directory's clear; held, and why
	// (PendingDeletesHoldReason: "no key", "clock", "over cap", or empty);
	// refused for a bad signature or a passed expiry. Held or refused
	// above zero is the operator's cue.
	PendingDeletesApplied    int
	PendingDeletesHeld       int
	PendingDeletesRefused    int
	PendingDeletesHoldReason string

	// PendingTierDeletes is how many failed S3 deletes wait for the
	// engine's retry loop (RFC-0029 C3 step 8). It grows while S3 is down
	// and returns to zero once the retries land.
	PendingTierDeletes int

	// Resources is the collector's last published sample (RFC-0020 Q6),
	// however stale — GET /status serves it as-is, unlike the heartbeat's
	// own freshness rule (S4), so an operator can see a wedged collector.
	// nil = no sample published yet, or no collector configured.
	Resources *resources.Resources

	// UpdatesPending and UpdatesOldestAge are the namespace-update
	// backlog telemetry (D4-14 / RFC-0024): how many
	// namespaces were DIRTY (by head, sizes, or index state) as of the
	// last heartbeat build, and how long the oldest of them has been
	// waiting, in beats * HeartbeatInterval (an approximation — beats are
	// only roughly periodic — good enough for "is this backlog growing").
	// Both read the SAME atomics updatesSince (node/loops.go) writes on
	// every beat, so GET /status never blocks behind the heartbeat loop.
	// Zero on a member that has never built a heartbeat, or holds nothing
	// dirty right now — indistinguishable on purpose, since both mean
	// "nothing to worry about".
	UpdatesPending   int
	UpdatesOldestAge time.Duration

	// FeedStreams is how many replica Subscribe streams this member is
	// serving right now (replication.FeedServer.ActiveStreams). It is the
	// operator-visible proof that Config.FeedIdleEvict works: on a primary
	// it rises with replicas catching up and falls back towards zero as
	// quiet namespaces are evicted, and a member whose streams never fall
	// is a member whose eviction is off or not firing. Always zero on a
	// follower (nothing subscribes to it) and before Start has bound the
	// feed server.
	FeedStreams int64

	// IndexStoresOpen and IndexIdleCloses are the operator-visible proof
	// that the engine's idle-close janitor works (RFC-0018 §12,
	// engine.Config.IndexIdleClose): IndexStoresOpen is how many
	// namespaces have an open index store on THIS engine right now, and
	// IndexIdleCloses is how many times the janitor has closed one for
	// idleness since the engine started. IndexStoresOpen should fall
	// towards the namespaces actually in use as the TTL passes, not sit
	// at "every namespace ever touched"; IndexIdleCloses rising with no
	// matching fall in IndexStoresOpen (or the reverse — never rising at
	// all on a member with idle indexed namespaces) both mean the janitor
	// is not doing what it should.
	IndexStoresOpen int
	IndexIdleCloses int64

	// ReadRequestsTotal and ReadRowsTotal mirror Config.Reads' running
	// counts — the read-rate visibility parity with WrittenTotal's
	// own ingest rate. Both zero when Reads is nil (not counting) or on a
	// member that has genuinely served nothing yet — indistinguishable on
	// purpose, same as UpdatesPending above.
	ReadRequestsTotal int64
	ReadRowsTotal     int64
}

// New validates the config and assembles a Node (no I/O yet).
func New(cfg Config) (*Node, error) {
	if err := cfg.withDefaults(); err != nil {
		return nil, err
	}

	n := &Node{
		cfg:           cfg,
		log:           cfg.Logger,
		eng:           cfg.Engine,
		dir:           cfg.Directory,
		door:          door.New(),
		auth:          lease.New(cfg.LeaseTTL, nil),
		events:        make(chan event, 16),
		done:          make(chan struct{}),
		settingsKick:  make(chan struct{}, 1),
		reportedHeads: map[string]int64{},
		sampledHeads:  map[string]int64{},
		roseAtBeat:    map[string]uint64{},

		ackedUpdates:       map[string]updateBaseline{},
		pendingUpdates:     map[string]updateBaseline{},
		owedTombstones:     map[string]struct{}{},
		pendingTombstones:  map[string]struct{}{},
		sampledUpdateHeads: map[string]int64{},
		updateWaitSince:    map[string]uint64{},
		// This PROCESS's identity for the directory's row bookkeeping — a
		// restart under the same instance id gets a new one, which is what
		// makes the directory drop the previous life's rows. Never 0: a
		// zero epoch on the wire means "a member that does not send one".
		updatesEpoch: processEpoch(),
	}

	sampler := resources.New(cfg.DataDir, cfg.Engine.Metrics)
	n.resources, n.resourceSampler = sampler, sampler

	n.settingsApplied.Store(-1)
	n.now = time.Now

	// The install guard (RFC-0029 I-5): the block bootstrap skips
	// namespaces the member has a pending delete for. A bootstrapper the
	// host built itself keeps whatever Skip it chose.
	if bb, ok := cfg.Bootstrap.(*BlockBootstrap); ok && bb.Skip == nil {
		bb.Skip = n.skipDeleted
	}

	return n, nil
}

// Start binds the feed listener, registers with the directory (group upsert
// + instance as REPLICA — never PRIMARY), and launches the conductor and
// heartbeat loops. The follower supervisor starts under the conductor.
func (n *Node) Start(ctx context.Context) error {
	// The feed serves from birth at term 0: harmless (nobody dials a
	// non-primary — followers dial the directory's designated primary) and
	// it makes the advertised address REAL before registration.
	lis, err := net.Listen("tcp", n.cfg.FeedListen)
	if err != nil {
		return fmt.Errorf("node: feed listen: %w", err)
	}

	// A negative Config.FeedIdleEvict means "never evict"; ServerOptions
	// spells that as zero (see its own doc comment), so it is translated
	// here rather than leaking the negative-means-off convention into
	// replication.
	idleEvict := n.cfg.FeedIdleEvict
	if idleEvict < 0 {
		idleEvict = 0
	}

	n.feed = replication.NewFeedServer(n.eng, replication.ServerOptions{IdleEvict: idleEvict}, n.log)

	// The backpressure valve, armed only when the consumer set thresholds.
	if n.cfg.Gate.SlowdownRows > 0 || n.cfg.Gate.StopRows > 0 ||
		n.cfg.Gate.SlowdownResident > 0 || n.cfg.Gate.StopResident > 0 {
		n.gate = replication.NewGate(n.feed, n.eng, n.cfg.Gate)
	}
	n.gs = grpc.NewServer(replication.GRPCServerOptions()...)
	replicafeedpb.RegisterReplicaFeedServer(n.gs, n.feed)
	go func() { _ = n.gs.Serve(lis) }()

	n.feedAddr = n.cfg.GRPCAddr
	if n.feedAddr == "" {
		n.feedAddr = lis.Addr().String()
	}

	if err := n.dir.RegisterGroup(ctx, n.cfg.GroupID, n.cfg.BaseURL); err != nil {
		n.gs.Stop()
		return fmt.Errorf("node: register group: %w", err)
	}

	if err := n.register(ctx); err != nil {
		n.gs.Stop()
		return err
	}

	runCtx, cancel := context.WithCancel(context.Background())
	n.stop = cancel
	go n.conduct(runCtx)
	go n.heartbeatLoop(runCtx)
	go n.settingsLoop(runCtx)

	// RFC-0020: the resource collector's own goroutine, on the heartbeat
	// interval (Q1) — sampling never runs inline with a heartbeat build.
	if n.resourceSampler != nil {
		go n.resourceSampler.Run(runCtx, n.cfg.ResourceSampleInterval)
	}

	return nil
}

// register (re-)announces this instance as a REPLICA and resets the
// heartbeat seq epoch (the directory resets its stored seq on the upsert).
// It also resets the settings pull to run again from scratch: a fresh
// registration may follow a restart with stale on-disk state (RFC-0018
// §10 S7), so settingsApplied is forced back to "never" and the pull is
// kicked rather than waiting for the next ack to notice a mismatch.
func (n *Node) register(ctx context.Context) error {
	controlURL := n.cfg.ControlURL
	if controlURL == "" {
		controlURL = n.cfg.BaseURL
	}

	in := cluster.Instance{
		ID: n.cfg.InstanceID, NodeID: n.cfg.GroupID, Role: cluster.RoleReplica,
		BaseURL: n.cfg.BaseURL, ControlURL: controlURL, GRPCAddr: n.feedAddr,
	}

	if err := n.dir.RegisterInstance(ctx, in); err != nil {
		return fmt.Errorf("node: register instance: %w", err)
	}

	n.seq.Store(0)
	n.settingsApplied.Store(-1)
	n.settingsNotFoundLogged.Store(false)
	n.kickSettings()
	return nil
}

// Close stops the loops and the feed transport. The engine is the
// consumer's to close — the node never owns what it did not construct.
func (n *Node) Close() error {
	if n.stop != nil {
		n.stop()
		<-n.done
	}

	if n.gs != nil {
		n.gs.Stop()
	}

	return nil
}

// Append is the door-gated write path. A refusal returns *RefusalError
// carrying the typed answer (redirect target or re-resolve) for the
// consumer to translate onto its wire.
func (n *Node) Append(ctx context.Context, namespace string, records []types.Record) (*types.AppendResult, error) {
	release, refusal := n.door.Enter()
	if refusal != nil {
		return nil, &RefusalError{Refusal: refusal}
	}

	defer release()

	// Backpressure (P5 wiring of the D4-5 valve): admission may sleep
	// (SLOWDOWN) or block (STOP) while replication pressure is high; the
	// caller's context bounds the stall.
	if n.gate != nil {
		if err := n.gate.Admit(ctx, namespace); err != nil {
			return nil, err
		}
	}

	return n.eng.Append(ctx, namespace, records)
}

// ErrDurabilityTimeout is the sync append's honest failure: the batch is
// durable on the LEADER but the replica quorum did not confirm within
// SyncTimeout. The caller decides (retry, surface, degrade) — the system
// never silently downgrades to async (RFC-0005 §11).
var ErrDurabilityTimeout = errors.New("node: sync append timed out awaiting the durable quorum")

// AppendDurable is the SYNC write path (RFC-0005 §11): door admission →
// gate → engine append → LEADER FSYNC → park until SyncQuorum replicas'
// durable marks cover the batch. On timeout the rows exist (leader-
// durable, replicating) but the durability contract was not met —
// ErrDurabilityTimeout says exactly that.
func (n *Node) AppendDurable(ctx context.Context, namespace string, records []types.Record) (*types.AppendResult, error) {
	release, refusal := n.door.Enter()
	if refusal != nil {
		return nil, &RefusalError{Refusal: refusal}
	}

	defer release()
	if n.gate != nil {
		if err := n.gate.Admit(ctx, namespace); err != nil {
			return nil, err
		}
	}

	res, err := n.eng.Append(ctx, namespace, records)
	if err != nil {
		return nil, err
	}

	// The leader's own durability is a fact before we count anyone else.
	if err := n.eng.SyncNamespace(ctx, namespace); err != nil {
		return nil, err
	}

	wait, cancel := context.WithTimeout(ctx, n.cfg.SyncTimeout)
	defer cancel()
	if err := n.feed.AwaitQuorum(wait, namespace, res.RowEnd+1, n.cfg.SyncQuorum); err != nil {
		return res, fmt.Errorf("%w (position %d, quorum %d): %v", ErrDurabilityTimeout, res.RowEnd+1, n.cfg.SyncQuorum, err)
	}

	return res, nil
}

// Role reports the conductor's current leadership belief.
func (n *Node) Role() Role { return Role(n.role.Load()) }

// Door reports the write door's current posture.
func (n *Node) Door() door.State { return n.door.State() }

// Term reports the last directory term this node has seen.
func (n *Node) Term() int64 { return n.term.Load() }

// GroupID answers the node group that this member belongs to.
func (n *Node) GroupID() string { return n.cfg.GroupID }

// Status snapshots the node for dashboards and tests.
func (n *Node) Status() Status {
	st := Status{
		Role: n.Role(), Term: n.Term(), Door: n.door.State(),
		InFlight: n.door.InFlight(), LeaseRemaining: n.auth.Remaining(),
		FeedAddr:        n.feedAddr,
		SettingsVersion: n.settingsApplied.Load(),
		SettingsRefused: n.settingsStatus().Refused,
	}

	st.PendingDeletesApplied, st.PendingDeletesHeld, st.PendingDeletesRefused = n.pendingDeleteStatus()
	st.PendingDeletesHoldReason = n.pendingDeleteHoldReason()
	st.PendingTierDeletes = n.eng.PendingTierDeletes()

	if n.resources != nil {
		if r, ok := n.resources.Latest(); ok {
			st.Resources = &r
		}
	}

	// nil before Start has built the feed server — a Node assembled but
	// never started serves a status with zero streams, which is true.
	if n.feed != nil {
		st.FeedStreams = n.feed.ActiveStreams()
	}

	// n.eng is required at New (withDefaults refuses a nil Engine), so
	// unlike n.feed this needs no nil check.
	st.IndexStoresOpen = n.eng.IndexStoresOpen()
	st.IndexIdleCloses = n.eng.IndexIdleCloses()

	st.UpdatesPending = int(n.updatesPending.Load())
	if oldest := n.updatesOldestWaitBeat.Load(); oldest > 0 && n.cfg.HeartbeatInterval > 0 {
		st.UpdatesOldestAge = time.Duration(oldest) * n.cfg.HeartbeatInterval
	}

	st.ReadRequestsTotal, st.ReadRowsTotal = n.cfg.Reads.Totals()

	return st
}

// RefusalError is Append's typed non-admission answer.
type RefusalError struct {
	Refusal *door.Refusal
}

// Error describes the refusal; the structured half is the Refusal field.
func (e *RefusalError) Error() string {
	if e.Refusal.Kind == door.KindRedirect && e.Refusal.Target != nil {
		return fmt.Sprintf("node: not the primary (%s) — redirect to %s (%s, term %d)",
			e.Refusal.State, e.Refusal.Target.Instance, e.Refusal.Target.BaseURL, e.Refusal.Target.Term)
	}

	return fmt.Sprintf("node: not accepting writes (%s) — re-resolve the primary via the directory", e.Refusal.State)
}
