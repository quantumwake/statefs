// Package replication is the WAL-ship data plane (P3): a FeedServer on the
// primary streams the ordered append log to FeedClients on replicas, whose
// written marks drive the primary's retention floor.
//
// The package holds NO state of record — every durable fact lives in an engine
// (primary's log, replica's log) or, later, the directory (roster, terms).
// Design: docs/rfcs/cluster/RFC-0004-replica-feed-protocol.md (semantics) and
// docs/phases/P3-replication-lib.md (decisions P3-D1..D9).
package replication

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/quantumwake/statefs/coord"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// ServerOptions tune the feed server's streaming behavior.
type ServerOptions struct {
	// MaxBatch is the CEILING on records pulled from the cursor per ship-loop
	// iteration (default 4096). It is a row-count cap only, and a row count
	// says nothing about bytes, so it is not by itself a memory bound: the
	// ship loop sizes each pull from MaxPullBytes and the row sizes it has
	// already measured, and uses MaxBatch only as the upper limit of that
	// calculation. (Effective size is also bounded by segment size — the
	// cursor reads within one WAL segment per call — and by what is actually
	// AVAILABLE, which is what makes an at-head stream ship small
	// latency-optimal batches while a lagging one catches up in big strides.)
	MaxBatch int64

	// MaxPullBytes is the target for how many DECODED row bytes one cursor
	// pull may bring into the leader's memory (default: MaxBatchBytes).
	//
	// This exists because MaxBatch alone is a row count. On the catch-up path
	// the cursor decodes rows out of a WAL file (pkg/engine/segment.go:196 and
	// pkg/engine/replica_retention.go:70 both pread + decode), so a pull of
	// 4096 rows of 256 KiB materialises ~1 GiB per stream — per follower, and
	// the leader has several. That is the same class of failure as SR-7 itself
	// (a leader was OOM-killed), one level up from the message size.
	//
	// The ship loop divides this by the average encoded size of the rows it
	// has already shipped on this stream to choose the next pull's row count,
	// so the steady state holds about MaxPullBytes of decoded rows plus about
	// MaxBatchBytes of encoded ones, whatever the row size. RESIDUAL: the
	// first pull of a stream has no measurement to work from, so it asks for
	// initialPullRows rows blind, and growth is capped at pullGrowthFactor per
	// pull so one small-row measurement cannot authorise an enormous next
	// pull. A pull whose rows are far bigger than the previous pull's can
	// still overshoot by that factor; only a byte-aware cursor (a byte budget
	// threaded into wal.Reader.ReadAt) would make the bound hard.
	MaxPullBytes int64

	// MaxBatchBytes caps the SERIALIZED size of each shipped AppendBatch
	// message — row payloads plus proto framing (default 2 MiB; <= 0 takes
	// the default; values above what MaxMessageBytes can carry are clamped
	// down to it). The rows pulled per iteration are shipped as one or more
	// consecutive AppendBatch messages, each holding rows until adding the
	// next one would cross this bound — always at least one row per message,
	// so a single row bigger than MaxBatchBytes still ships, alone (see
	// MaxMessageBytes for the row size that truly cannot ship).
	//
	// This is what keeps a large pull (at ~4.5 KB/row and 4096 rows, ~18.7 MB)
	// from ever being sent as one message the follower's receive limit rejects
	// (SR-7). The 2 MiB default also sits under gRPC's 4 MiB DEFAULT receive
	// limit, so a new leader can still feed a follower running the old build.
	// Rows are encoded one message at a time, so this also bounds the encoded
	// bytes the leader holds per stream.
	MaxBatchBytes int64

	// PollInterval is the idle wait between head checks (default 10ms).
	PollInterval time.Duration

	// HeartbeatInterval is how often an idle stream sends a Heartbeat entry so
	// the follower can observe its lag (default 1s).
	HeartbeatInterval time.Duration

	// IdleMaxWait caps the ship loop's idle poll backoff (default 1s): polls
	// double from PollInterval to this while no data flows, and snap back on
	// the first row.
	IdleMaxWait time.Duration

	// IdleEvict, when > 0, ends a Subscribe stream that has shipped nothing
	// for this long (clean close; the member's board mark stays, so retention
	// holds). Followers re-discover data via the Namespaces digest and
	// re-subscribe — streams stay open only where data is flowing.
	IdleEvict time.Duration

	// OnShip, if set, is called after each cursor pull is fully shipped
	// (which may now be several AppendBatch messages — see MaxBatchBytes)
	// with the member, total row count and total encoded byte count — an
	// observability hook for the host (e.g. feeding batch-size and
	// batch-bytes distributions into its stats collector). Must be cheap and
	// non-blocking.
	OnShip func(member string, rows int, bytes int64)
}

func (o ServerOptions) withDefaults() ServerOptions {
	// Fill each unset knob with its default.
	if o.MaxBatch <= 0 {
		o.MaxBatch = 4096
	}

	if o.MaxBatchBytes <= 0 {
		o.MaxBatchBytes = 2 << 20
	}

	// A batch budget above what one message can carry would let the ship loop
	// build messages the wire must reject — the SR-7 failure, reachable by
	// configuration. Clamp rather than error: the host gets a working feed.
	if limit := int64(MaxMessageBytes - messageWireOverhead); o.MaxBatchBytes > limit {
		o.MaxBatchBytes = limit
	}

	// Default the pull budget to the message budget: one pull's decoded rows
	// then cost about what one shipped message costs, so a host that tunes
	// one knob gets a coherent pair without knowing about the other.
	if o.MaxPullBytes <= 0 {
		o.MaxPullBytes = o.MaxBatchBytes
	}

	if o.PollInterval <= 0 {
		o.PollInterval = 10 * time.Millisecond
	}

	if o.HeartbeatInterval <= 0 {
		o.HeartbeatInterval = time.Second
	}

	if o.IdleMaxWait <= 0 {
		o.IdleMaxWait = time.Second
	}

	return o
}

// FeedServer implements replicafeedpb.ReplicaFeedServer over a local engine.
// It is active on the PRIMARY. Term fencing is enforced at this door (P3-D4):
// the host (the node, wired to the directory's arbiter in P4) sets the current
// term; any request or live stream at a stale term is refused with
// FailedPrecondition so the peer re-resolves leadership.
type FeedServer struct {
	replicafeedpb.UnimplementedReplicaFeedServer

	engine *engine.Engine
	opts   ServerOptions
	log    *slog.Logger

	// subscribes writes the line of each new stream (follow_log.go).
	subscribes *followLog

	// term is the current leadership generation (fencing token).
	term atomic.Uint64

	// boards hold each namespace's member -> written marks (floor source).
	mu      sync.Mutex
	boards  map[string]*coord.Board
	signals map[string]chan struct{} // sync-mode waiters, per namespace
	syncNS  map[string]bool          // namespaces with the SYNC durability floor

	// loggedOversized remembers when each (namespace, position) row last had
	// its "cannot ship" Error logged, so a follower stuck reconnecting onto
	// the same unshippable row (it always will, until an operator intervenes)
	// does not spam the log on every retry. Guarded by mu; see logOversizedRow
	// for the throttle and why the map's growth is bounded.
	loggedOversized map[oversizedRow]time.Time

	// streams counts Subscribe calls currently in their ship loop — the
	// observability seam for IdleEvict (and a future telemetry surface):
	// it falls by one the instant a stream ends, evicted or otherwise. See
	// ActiveStreams.
	streams atomic.Int64
}

// oversizedRow identifies one row that exceeds MaxMessageBytes, for the
// log-once dedup above.
type oversizedRow struct {
	namespace string
	position  int64
}

// NewFeedServer wraps an engine as the serving side of the feed. Initial term
// is 1 until the host sets otherwise (SetTerm on every promotion/fence).
//
//	engine the leader's engine — the log being shipped; follower marks
//	       reported back here drive its WAL retention floor.
//	opts   poll/heartbeat cadence; the zero value takes defaults.
//	logger may be nil (falls back to slog.Default).
func NewFeedServer(
	engine *engine.Engine,
	// --
	opts ServerOptions, logger *slog.Logger) *FeedServer {
	if logger == nil {
		logger = slog.Default()
	}

	s := &FeedServer{
		engine:          engine,
		opts:            opts.withDefaults(),
		log:             logger,
		subscribes:      newFollowLog(logger, "feed: followers subscribe again after a wait for room in their write budget"),
		boards:          make(map[string]*coord.Board),
		signals:         make(map[string]chan struct{}),
		loggedOversized: make(map[oversizedRow]time.Time),
	}
	s.term.Store(1)

	return s
}

// SetTerm installs a new leadership term (P4: called by the host when the
// arbiter promotes/fences). Streams running at an older term end with
// FailedPrecondition on their next iteration.
func (s *FeedServer) SetTerm(t uint64) { s.term.Store(t) }

// Term returns the current leadership term.
func (s *FeedServer) Term() uint64 { return s.term.Load() }

// Floor reports the namespace's current floor (min written over members).
func (s *FeedServer) Floor(namespace string) (coord.Position, bool) {
	return s.board(namespace).Floor()
}

// Mark reports the primary's BELIEVED written mark for one member — an
// observability seam: comparing it to the replica's actual head shows ack lag.
func (s *FeedServer) Mark(namespace string, member coord.Member) (coord.Position, bool) {
	return s.board(namespace).Mark(member)
}

// EvictMember removes one member's marks from EVERY namespace board so the
// retention floor can advance past it. The leader's roster prune calls this
// for members the directory says are DEAD or gone (scale-down, eviction) —
// without it, a departed follower's last mark pins WAL retention forever.
// Returns how many namespaces held a mark for the member.
func (s *FeedServer) EvictMember(member coord.Member) int {
	s.mu.Lock()
	defer s.mu.Unlock()

	evicted := 0
	for _, b := range s.boards {
		if _, held := b.Mark(member); held {
			b.Evict(member)
			evicted++
		}
	}

	return evicted
}

// ActiveStreams reports how many Subscribe calls are currently in their ship
// loop. It is the observable for IdleEvict: a stream that goes idle past the
// TTL ends, and this count drops by one — without it, nothing on the server
// side distinguishes "streaming" from "evicted and not yet re-subscribed".
func (s *FeedServer) ActiveStreams() int64 { return s.streams.Load() }

// BoardMembers is the union of members holding marks on any namespace board —
// the roster the leader diffs against the directory's when pruning.
func (s *FeedServer) BoardMembers() []coord.Member {
	s.mu.Lock()
	defer s.mu.Unlock()

	seen := map[coord.Member]bool{}
	var out []coord.Member
	for _, b := range s.boards {
		for _, m := range b.Members() {
			if !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}

	return out
}

// board returns (creating if needed) the namespace's marks board.
func (s *FeedServer) board(namespace string) *coord.Board {
	s.mu.Lock()
	defer s.mu.Unlock()

	b, ok := s.boards[namespace]
	if !ok {
		b = coord.NewBoard()
		s.boards[namespace] = b
	}

	return b
}

// staleTerm is the fencing check applied to every data-plane request.
func (s *FeedServer) staleTerm(reqTerm uint64) error {
	if cur := s.term.Load(); reqTerm != cur {
		return status.Errorf(codes.FailedPrecondition, "stale term %d (current %d)", reqTerm, cur)
	}

	return nil
}

// needsBootstrap is the P3-D8 probe: can position `from` still be streamed?
// A throwaway cursor read answers with zero new engine surface — the cursor's
// ErrBelowWatermark IS the "history sealed away, bootstrap required" signal.
func (s *FeedServer) needsBootstrap(ns string, from, head int64) (bool, error) {
	// At or past head: nothing to stream, never bootstrap.
	if from >= head {
		return false, nil
	}

	// Probe with a throwaway cursor.
	_, err := s.engine.OpenReplicaCursor(ns, from).Next(1)
	if errors.Is(err, engine.ErrBelowWatermark) {
		return true, nil
	}

	return false, err
}

// Handshake agrees where the follower resumes. It never rejects on term — it
// TELLS the follower the current term; fencing applies to the data streams.
func (s *FeedServer) Handshake(ctx context.Context, req *replicafeedpb.HandshakeRequest) (*replicafeedpb.HandshakeResponse, error) {
	// Where does the leader's log end today?
	head, err := s.engine.Head(ctx, req.Namespace)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "head: %v", err)
	}

	// Can the follower's position still be served from retained WAL?
	boot, err := s.needsBootstrap(req.Namespace, req.Head, head)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "probe: %v", err)
	}

	return &replicafeedpb.HandshakeResponse{
		Term:           s.term.Load(),
		Head:           head,
		NeedsBootstrap: boot,
	}, nil
}

// Namespaces answers the discovery digest: every namespace + its head.
// Followers poll this instead of holding idle streams open.
func (s *FeedServer) Namespaces(ctx context.Context, _ *replicafeedpb.NamespacesRequest) (*replicafeedpb.NamespacesResponse, error) {
	names, err := s.engine.ListNamespaces(ctx)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "list: %v", err)
	}

	resp := &replicafeedpb.NamespacesResponse{Term: s.term.Load()}
	for _, ns := range names {
		head, err := s.engine.Head(ctx, ns)
		if err != nil {
			continue // transient: omit rather than fail the digest
		}

		resp.Namespaces = append(resp.Namespaces, &replicafeedpb.NamespaceHead{Namespace: ns, Head: head})
	}

	return resp, nil
}

// SnapshotManifest answers the P10 bootstrap manifest: the namespace's
// sealed LOCAL blocks and the watermark (first row past them). A joiner
// installs the blocks, lands at the watermark, then subscribes from it —
// the WAL tail covers the rest.
func (s *FeedServer) SnapshotManifest(ctx context.Context, req *replicafeedpb.SnapshotManifestRequest) (*replicafeedpb.SnapshotManifestResponse, error) {
	resume := s.engine.PauseCompactionOf(req.Namespace) // no merge tombstones a block being served
	defer resume()

	blocks, err := s.engine.SealedBlocks(ctx, req.Namespace)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "manifest: %v", err)
	}

	resp := &replicafeedpb.SnapshotManifestResponse{}
	tiered := 0
	for _, b := range blocks {
		resp.Blocks = append(resp.Blocks, &replicafeedpb.BlockMeta{
			Id: b.ID, Namespace: b.Namespace, Path: b.Path,
			RowStart: b.RowStart, RowEnd: b.RowEnd, RowCount: int32(b.RowCount),
		})
		if b.Tier == types.TierS3 {
			tiered++
		}

		if b.RowEnd+1 > resp.Watermark {
			resp.Watermark = b.RowEnd + 1
		}
	}

	// Said out loud so a drill can read from the leader's log that a joiner
	// came up from tiered history, not only from local blocks.
	s.log.Info("feed: bootstrap manifest served", "namespace", req.Namespace, "blocks", len(resp.Blocks), "tiered", tiered, "watermark", resp.Watermark)
	return resp, nil
}

// FetchBlock streams one immutable sealed block file in chunks.
func (s *FeedServer) FetchBlock(req *replicafeedpb.FetchBlockRequest, stream replicafeedpb.ReplicaFeed_FetchBlockServer) error {
	resume := s.engine.PauseCompactionOf(req.Namespace) // no merge tombstones a block being served
	defer resume()

	data, _, err := s.engine.ReadBlockFile(stream.Context(), req.Namespace, req.Id)
	if err != nil {
		return status.Errorf(codes.NotFound, "block: %v", err)
	}

	const chunk = 1 << 20 // 1 MiB
	for off := 0; off < len(data); off += chunk {
		end := min(off+chunk, len(data))
		if err := stream.Send(&replicafeedpb.BlockChunk{Data: data[off:end]}); err != nil {
			return err
		}
	}

	return nil
}

// Subscribe streams the ordered log from req.From, following the live head.
// Registering the member on the board FIRST (at its start position) is what
// holds the retention floor from there before any data flows.
func (s *FeedServer) Subscribe(req *replicafeedpb.SubscribeRequest, stream replicafeedpb.ReplicaFeed_SubscribeServer) error {
	// Fencing + input checks at the door.
	if err := s.staleTerm(req.Term); err != nil {
		return err
	}

	if req.Member == "" {
		return status.Error(codes.InvalidArgument, "member is required")
	}

	ns := req.Namespace
	ctx := stream.Context()

	// Register the retention hold at the resume position, before streaming.
	floor, _ := s.board(ns).Report(coord.Member(req.Member), req.From)
	s.signalMarks(ns)
	s.engine.SetReplicationFloor(ns, floor)
	s.subscribes.add("feed: subscribe", heardWaited(ctx), "namespace", ns, "member", req.Member, "from", req.From)

	s.streams.Add(1)
	defer s.streams.Add(-1)

	// The ship loop: read from the cursor, send batches, heartbeat when idle.
	// Idle polls back off (doubling to IdleMaxWait) so at-head streams cost
	// ~nothing; any data resets to the responsive interval. Past IdleEvict
	// with no data, the stream is ended entirely.
	cur := s.engine.OpenReplicaCursor(ns, req.From)
	lastBeat := time.Now()
	lastData := time.Now()
	wait := s.opts.PollInterval

	// Adaptive pull sizing: how many rows to ask the cursor for, and the
	// running measurement it is derived from. See ServerOptions.MaxPullBytes
	// and nextPullRows — the first pull is deliberately small because nothing
	// is known yet about this namespace's row size.
	pullRows := min(initialPullRows, s.opts.MaxBatch)
	var measuredRows, measuredBytes int64

	for {
		// Follower gone? Its board mark stays (keeps holding retention).
		if err := ctx.Err(); err != nil {
			return nil
		}

		// Superseded mid-stream? End so the follower re-resolves leadership.
		if err := s.staleTerm(req.Term); err != nil {
			return err
		}

		// Pull up to pullRows rows — MaxBatch capped by what MaxPullBytes
		// affords at the row size measured so far. The cursor returns only
		// what is available, so the batch still adapts to lag by itself:
		// tiny at head, budget-filling when the follower is catching up.
		recs, err := cur.Next(pullRows)
		if errors.Is(err, engine.ErrBelowWatermark) {
			return status.Error(codes.OutOfRange, "position below retained WAL; bootstrap required")
		}

		if err != nil {
			return status.Errorf(codes.Internal, "cursor: %v", err)
		}

		// Rows available: ship them — as one or more byte-bounded messages,
		// see shipRecords — and loop at full responsiveness.
		if len(recs) > 0 {
			wait = s.opts.PollInterval
			lastData = time.Now()

			shipped, ok, err := s.shipRecords(ns, cur.Position(), recs, stream)
			if err != nil {
				return err // a row cannot ever ship (bigger than MaxMessageBytes)
			}

			if !ok {
				return nil // stream closed by peer
			}

			// Feed the measurement back: the next pull is sized from the
			// average encoded row size of everything shipped so far.
			measuredRows += int64(shipped.rows)
			measuredBytes += shipped.bytes
			pullRows = nextPullRows(pullRows, measuredRows, measuredBytes, s.opts.MaxPullBytes, s.opts.MaxBatch)

			// Host observability: report the shipped rows and bytes.
			if s.opts.OnShip != nil {
				s.opts.OnShip(req.Member, shipped.rows, shipped.bytes)
			}

			continue
		}

		// At head: heartbeat occasionally so the follower can see it is current.
		if time.Since(lastBeat) >= s.opts.HeartbeatInterval {
			if ok := s.sendHeartbeat(ctx, ns, stream); !ok {
				return nil // stream closed by peer
			}

			lastBeat = time.Now()
		}

		// Idle past the TTL: evict the stream (clean close — mark/retention
		// unaffected; the follower re-subscribes when the digest shows rows).
		if s.opts.IdleEvict > 0 && time.Since(lastData) > s.opts.IdleEvict {
			s.log.Info("feed: idle stream evicted", "namespace", ns, "member", req.Member)
			return nil
		}

		// Wait for more rows (or the follower to go away), stretching the
		// wait while idle.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}

		wait = min(wait*2, s.opts.IdleMaxWait)
	}
}

// shipResult totals what one shipRecords call actually put on the wire —
// the OnShip observability hook's payload, and the ship loop's measurement
// for sizing the next pull.
type shipResult struct {
	rows  int
	bytes int64
}

// Pull-sizing constants for the ship loop. See ServerOptions.MaxPullBytes.
const (
	// initialPullRows is the first pull of a stream, made before any row size
	// is known. Small on purpose: a namespace of multi-megabyte rows would
	// otherwise make the very first pull of every (re)subscribe enormous, and
	// a reconnecting follower re-subscribes.
	initialPullRows = 16

	// pullGrowthFactor caps how much one pull may grow over the last, so a
	// measurement taken on small rows cannot authorise a pull that is huge if
	// the next rows happen to be much larger. Reaching MaxBatch from
	// initialPullRows takes four steps, which cost four extra loop iterations
	// with no wait between them.
	pullGrowthFactor = 4
)

// nextPullRows sizes the NEXT cursor pull from the rows already shipped on
// this stream: about maxPullBytes worth at the average encoded row size seen
// so far, never above maxBatch, never below one row, and never more than
// pullGrowthFactor times the current size.
//
// Shrinking is immediate and unclamped (that is the safe direction); only
// growth is damped. With no measurement yet the current size stands.
func nextPullRows(current, measuredRows, measuredBytes, maxPullBytes, maxBatch int64) int64 {
	if measuredRows <= 0 || measuredBytes <= 0 {
		return current
	}

	averageRowBytes := max(measuredBytes/measuredRows, 1)
	want := max(maxPullBytes/averageRowBytes, 1)

	// Growth ceiling, computed so an absurd MaxBatch cannot overflow it.
	ceiling := maxBatch
	if current < maxBatch/pullGrowthFactor {
		ceiling = current * pullGrowthFactor
	}

	return max(min(want, ceiling, maxBatch), 1)
}

// shipRecords encodes recs (the WAL's own codec, P3-D1, schema-exact) and
// ships them to the follower as one or more consecutive AppendBatch
// messages, each held under MaxBatchBytes of encoded row payload — always at
// least one row per message, so a single row bigger than MaxBatchBytes still
// ships, alone.
//
// Rows are encoded ONE MESSAGE AT A TIME and the reference dropped as soon as
// the message is sent, so the leader never holds the whole pull's encoded
// bytes: peak encoded residency per stream is one message, not one pull.
//
// posAfter is the cursor position AFTER all of recs (P3-D1: start_position +
// index addresses each row), so message k's StartPosition is computed from
// the running offset into recs — no separate "position after this message"
// needs to travel on the wire; row k of the ORIGINAL pull is simply at
// posAfter-len(recs)+k regardless of which message it rides in, which is
// exactly what makes a follower that applies message 1 and then drops the
// stream resume at the right row (its own durable head) with no gap or
// duplicate.
//
// A row whose encoded size exceeds MaxMessageBytes can never be shipped in
// ANY message (gRPC would reject it on the wire, and reject it identically on
// every retry). shipRecords ships the rows BEFORE it — so the follower's head
// and the leader's retention floor both advance to exactly that row, making
// the stuck point visible and precise instead of a whole pull wide — then
// logs it and returns a terminal ResourceExhausted error naming the
// namespace, position and both sizes. Subscribe ends the stream with it
// rather than looping on a batch the peer will never accept.
//
// Returns (result, ok, err):
//
//	ok == false   the peer closed the stream (a Send failed) — the caller
//	              ends the stream cleanly, as it always has for a closed peer.
//	err != nil    a row cannot ever ship; the caller ends the stream with it.
func (s *FeedServer) shipRecords(ns string, posAfter int64, recs []types.Record, stream replicafeedpb.ReplicaFeed_SubscribeServer) (shipResult, bool, error) {
	base := posAfter - int64(len(recs))

	var result shipResult
	var message [][]byte
	var messageBytes int64 // payload bytes only — what OnShip and pull sizing want
	var messageWire int64  // payload + framing — what gRPC will measure
	messageStart := 0

	// flush ships the message built so far (if any) and opens a new one at
	// nextStart. Returns false if the peer closed the stream.
	flush := func(nextStart int) bool {
		if len(message) == 0 {
			messageStart = nextStart
			return true
		}

		if !s.sendBatch(ns, base+int64(messageStart), message, stream) {
			return false
		}

		result.rows += len(message)
		result.bytes += messageBytes

		// A fresh slice, not a reslice: dropping the reference is what lets
		// the shipped payloads be collected while the rest of the pull is
		// still being encoded.
		message = nil
		messageBytes = 0
		messageWire = 0
		messageStart = nextStart

		return true
	}

	for i, rec := range recs {
		payload := wal.EncodeRecord(rec)
		size := int64(len(payload))
		wireSize := size + perRecordWireOverhead

		// Can this row ship AT ALL? Measured as the message it would have to
		// ride in, alone, framing included — not as its bare payload, or a
		// row just under MaxMessageBytes would pass here and be rejected on
		// the wire by framing, which is the loop this whole change removes.
		if messageWireOverhead+wireSize > MaxMessageBytes {
			if !flush(i) {
				return result, false, nil
			}

			s.logOversizedRow(ns, base+int64(i), size)

			return result, true, status.Errorf(codes.ResourceExhausted,
				"replication: namespace %q position %d row is %d bytes, exceeds what one feed message can carry (MaxMessageBytes %d, framing %d) — cannot ship",
				ns, base+int64(i), size, int64(MaxMessageBytes), int64(messageWireOverhead+perRecordWireOverhead))
		}

		// Adding this row would cross the message budget: ship what we have.
		// The len(message) > 0 guard is what lets a row bigger than
		// MaxBatchBytes (but shippable) ride in a message of its own.
		if len(message) > 0 && messageWireOverhead+messageWire+wireSize > s.opts.MaxBatchBytes && !flush(i) {
			return result, false, nil
		}

		message = append(message, payload)
		messageBytes += size
		messageWire += wireSize
	}

	if !flush(len(recs)) {
		return result, false, nil
	}

	return result, true, nil
}

// oversizedLogInterval throttles the per-row "cannot ship" Error. Not
// log-once-per-process: a stuck namespace is an ONGOING condition an operator
// needs to keep seeing (a single line hours ago scrolls away, and "is it
// still stuck?" is the question they will ask). Not every attempt either — a
// follower retries this forever. One line, then a heartbeat of the same line.
const oversizedLogInterval = 5 * time.Minute

// logOversizedRow logs, at Error, that (namespace, position) exceeds
// MaxMessageBytes — the first time, and at most once per oversizedLogInterval
// after that. The ResourceExhausted status still ends every attempt; only the
// log line is throttled.
//
// The dedup map is keyed by (namespace, position) and so is bounded by the
// number of DISTINCT unshippable rows the leader has ever met, which is a
// handful by construction (the stream stops at the first one). It lives for
// the life of the FeedServer, as boards and syncNS already do — this server
// has no namespace-deletion hook to clean any of them from.
func (s *FeedServer) logOversizedRow(ns string, position, size int64) {
	key := oversizedRow{namespace: ns, position: position}
	now := time.Now()

	s.mu.Lock()
	last, seen := s.loggedOversized[key]
	due := !seen || now.Sub(last) >= oversizedLogInterval
	if due {
		s.loggedOversized[key] = now
	}
	s.mu.Unlock()

	if !due {
		return
	}

	s.log.Error("feed: row exceeds MaxMessageBytes; cannot ship — bootstrap or manual remediation required",
		"namespace", ns, "position", position, "row_bytes", size, "max_message_bytes", int64(MaxMessageBytes))
}

// sendBatch ships one AppendBatch message: rows [start, start+len(payloads))
// beginning at position start. Returns false if the stream is closed.
func (s *FeedServer) sendBatch(ns string, start int64, payloads [][]byte, stream replicafeedpb.ReplicaFeed_SubscribeServer) bool {
	floor, _ := s.Floor(ns)
	err := stream.Send(&replicafeedpb.FeedEntry{
		Term:  s.term.Load(),
		Floor: floor,
		Kind: &replicafeedpb.FeedEntry_Batch{Batch: &replicafeedpb.AppendBatch{
			Namespace:     ns,
			StartPosition: start,
			Records:       payloads,
		}},
	})

	return err == nil
}

// sendHeartbeat ships the current head as an idle signal (lag observability).
// Returns false if the stream is closed.
func (s *FeedServer) sendHeartbeat(ctx context.Context, ns string, stream replicafeedpb.ReplicaFeed_SubscribeServer) bool {
	// Transient engine error: skip this beat, keep the stream alive.
	head, err := s.engine.Head(ctx, ns)
	if err != nil {
		return true
	}

	floor, _ := s.Floor(ns)
	serr := stream.Send(&replicafeedpb.FeedEntry{
		Term:  s.term.Load(),
		Floor: floor,
		Kind:  &replicafeedpb.FeedEntry_Heartbeat{Heartbeat: &replicafeedpb.Heartbeat{Head: head}},
	})

	return serr == nil
}

// ReportMarks ingests the follower's progress marks. WRITTEN anchors the floor;
// HEARD is observability only and never moves it (the erase rule).
func (s *FeedServer) ReportMarks(stream replicafeedpb.ReplicaFeed_ReportMarksServer) error {
	for {
		// io.EOF = follower closed the mark stream cleanly: ack and finish.
		m, err := stream.Recv()
		if err != nil {
			return stream.SendAndClose(&replicafeedpb.MarkAck{Term: s.term.Load()})
		}

		// Fencing applies to marks too — a deposed follower must re-resolve.
		if err := s.staleTerm(m.Term); err != nil {
			return err
		}

		// Fold the written mark into the board; push the new floor down to the
		// engine so retained WAL can be pruned.
		floor, ok := s.board(m.Namespace).Report(coord.Member(m.Member), m.Written)
		s.signalMarks(m.Namespace)
		if ok {
			s.engine.SetReplicationFloor(m.Namespace, floor)
		}
	}
}

// AwaitQuorum parks until at least `quorum` members' written marks reach
// position — the sync-mode rendezvous (RFC-0005 §11): the leader's sync
// append waits here after its own fsync. Any-W and anonymous: marks are
// cumulative, so WHICH members anchor is irrelevant; the fastest W race
// each batch. Returns ctx's error on timeout/cancel (the caller maps it
// to the honest durability failure — never a silent downgrade).
func (s *FeedServer) AwaitQuorum(ctx context.Context, namespace string, position coord.Position, quorum int) error {
	if quorum <= 0 {
		return nil
	}

	// Fast path, then wait on mark-advance signals.
	for {
		if s.quorumAt(namespace, position) >= quorum {
			return nil
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.markSignal(namespace):
		}
	}
}

// quorumAt counts members durable through position.
func (s *FeedServer) quorumAt(namespace string, position coord.Position) int {
	b := s.board(namespace)
	n := 0
	for _, m := range b.Members() {
		if mark, ok := b.Mark(m); ok && mark >= position {
			n++
		}
	}

	return n
}

// markSignal returns the namespace's current broadcast channel; it is
// closed (and replaced) whenever a mark advances, waking every waiter.
func (s *FeedServer) markSignal(namespace string) <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch, ok := s.signals[namespace]
	if !ok {
		ch = make(chan struct{})
		s.signals[namespace] = ch
	}

	return ch
}

// signalMarks wakes the namespace's waiters (called on every ReportMarks
// fold-in).
func (s *FeedServer) signalMarks(namespace string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ch, ok := s.signals[namespace]; ok {
		close(ch)
		delete(s.signals, namespace)
	}
}
