package replication

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// errStreamEnded marks a clean server-side stream close (idle eviction or an
// orderly shutdown) — a session boundary, not a failure.
var errStreamEnded = errors.New("replication: stream ended by server")

// ErrFenced is returned by Run when the leader reports a different term than
// the one this client subscribed under — leadership rotated. The caller
// re-resolves the primary (rotation event or directory) and runs again.
var ErrFenced = errors.New("replication: fenced (leader term changed) — re-resolve the primary")

// ErrBootstrapRequired is returned when the follower's position is below the
// leader's retained WAL: the history it needs is only available as sealed
// blocks (bootstrap = blocks + snapshot, P10 — not built in v1).
var ErrBootstrapRequired = errors.New("replication: position below retained WAL — bootstrap required")

// ClientOptions tune the feed client.
type ClientOptions struct {
	// Skip, when set, names namespaces this client must not install
	// (RFC-0029 I-5): a namespace in the member's pending-delete set is
	// being deleted, and following it would install it again from the
	// leader. FollowAll starts no stream for one, and a stream already
	// open ends cleanly before its next batch or reconnect. It is called
	// per digest entry and per batch, so it must be cheap and never block.
	// nil skips nothing.
	Skip func(namespace string) bool

	// ReconnectBackoff is the FLOOR wait after a transient stream failure
	// (default 200ms). It doubles on each consecutive failure with no
	// intervening applied batch, up to ReconnectBackoffMax, and resets to
	// this floor the moment a batch is applied — a follower parked on a
	// permanently-failing stream (e.g. SR-7: a row the peer's message-size
	// limit rejects on every attempt) backs off instead of hot-looping
	// hundreds of times a second, while a follower that is making real
	// progress and hits one blip reconnects promptly.
	ReconnectBackoff time.Duration

	// ReconnectBackoffMax caps the doubling (default 10s). 10s is chosen
	// against what actually bounds a follower's recovery: a follower only
	// runs a stream for a namespace the leader is AHEAD on (FollowAll's
	// head-vs-head trigger), so a healthy one applies rows and resets to the
	// floor on its first reconnect; only a stream that gets nowhere ever
	// reaches this cap, and there the worst cost is 10s of extra lag once
	// whatever was broken is fixed. Leadership changes do not pay it at all —
	// the host drops the client and re-dials the new leader.
	ReconnectBackoffMax time.Duration

	// MarksCloseTimeout bounds the graceful half-close of the marks stream
	// when a follow ends: how long to wait for the leader to ack the
	// buffered final mark before the stream is cancelled anyway (default
	// 2s). A leader host that vanishes without a RST would otherwise hold
	// that close until the kernel's TCP timeout (~15 minutes) and wedge
	// whatever waits on the follower to stop — the newly promoted member,
	// in a failover (STAB-REP-5).
	MarksCloseTimeout time.Duration
}

func (o ClientOptions) withDefaults() ClientOptions {
	if o.ReconnectBackoff <= 0 {
		o.ReconnectBackoff = 200 * time.Millisecond
	}

	if o.ReconnectBackoffMax <= 0 {
		o.ReconnectBackoffMax = 10 * time.Second
	}

	// A max below the floor would make the backoff shrink on each failure.
	if o.ReconnectBackoffMax < o.ReconnectBackoff {
		o.ReconnectBackoffMax = o.ReconnectBackoff
	}

	if o.MarksCloseTimeout <= 0 {
		o.MarksCloseTimeout = 2 * time.Second
	}

	return o
}

// jitter returns a random wait in [d/2, d] ("equal jitter"): staggering
// reconnect attempts so many followers hitting the same failure do not
// retry in lockstep, while never dropping below half the intended backoff
// (so growth across attempts stays observable, not swamped by randomness).
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}

	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// FeedClient is the replica-side driver: handshake, subscribe from this
// engine's own durable head, apply via AppendAt (the idempotency boundary),
// report written marks. Its resume position always comes from ITS OWN engine —
// never from remote state — which is what makes crash-recovery self-healing.
type FeedClient struct {
	rpc    replicafeedpb.ReplicaFeedClient
	engine *engine.Engine
	member string
	opts   ClientOptions
	log    *slog.Logger

	// follows writes the line of each follow, and one line for many that come
	// after a wait for room.
	follows *followLog

	// sleep waits out a reconnect backoff without outliving ctx. It is a seam
	// for tests: overriding it lets a test observe the requested backoff
	// durations (and assert they grow, then reset) without the test itself
	// running in real time.
	sleep func(ctx context.Context, d time.Duration)
}

// NewFeedClient wraps an established gRPC connection to the current primary.
//
//	conn   an OPEN connection to the leader's feed service — the caller
//	       owns dialing and closing it (a client never picks its leader;
//	       the host resolves leadership and hands the connection in).
//	engine THIS follower's engine — received rows are applied to it
//	       positionally (AppendAt) and its head is the resume position.
//	member this follower's identity on the leader's board — the name its
//	       written marks (and so the retention floor) are held under.
//	opts   reconnect backoff etc.; the zero value takes defaults.
//	logger may be nil (falls back to slog.Default).
func NewFeedClient(
	conn grpc.ClientConnInterface,
	engine *engine.Engine,
	member string,
	// --
	opts ClientOptions, logger *slog.Logger) *FeedClient {
	if logger == nil {
		logger = slog.Default()
	}

	return &FeedClient{
		rpc:     replicafeedpb.NewReplicaFeedClient(conn),
		engine:  engine,
		member:  member,
		opts:    opts.withDefaults(),
		log:     logger,
		follows: newFollowLog(logger, "feed: following again after a wait for room in the write budget"),
		sleep: func(ctx context.Context, d time.Duration) {
			select {
			case <-ctx.Done():
			case <-time.After(d):
			}
		},
	}
}

// skipped reports whether opts.Skip names namespace (RFC-0029 I-5).
func (c *FeedClient) skipped(namespace string) bool {
	return c.opts.Skip != nil && c.opts.Skip(namespace)
}

// Run follows one namespace until the context is cancelled (returns
// context.Canceled), leadership rotates (ErrFenced), or the follower has
// fallen below the leader's retained WAL (ErrBootstrapRequired). Transient
// stream failures reconnect internally with a bounded exponential backoff
// (jittered, floor ReconnectBackoff doubling to ReconnectBackoffMax): a
// stream that fails before applying a single row (e.g. the peer permanently
// rejects it — SR-7) backs off further each attempt instead of hot-looping;
// a stream that DID make progress before failing resets to the floor, so a
// one-off blip on an otherwise-healthy follower reconnects promptly. It
// also ends clean (nil) once opts.Skip names the namespace (RFC-0029 I-5).
//
// When this engine's write budget has no room for a batch, Run ends the
// session, waits for the room, and follows again from its own head, which is
// the first row of that batch. The wait holds nothing: not the batch here, and
// no pull on the leader, which would keep one per namespace in memory for as
// long as a stream does not read. The leader keeps the WAL files past our
// mark, and it ships the same rows again.
func (c *FeedClient) Run(ctx context.Context, namespace string) error {
	backoff := c.opts.ReconnectBackoff
	room := c.engine.ApplyRoom()
	defer room.Release()
	waited := false // the next session comes from a wait for room

	for {
		// A namespace guarded since the last attempt is not re-followed: a
		// reconnect from our (now empty) head would reinstall it (I-5).
		if c.skipped(namespace) {
			return nil
		}

		progressed, err := c.followOnce(ctx, namespace, room, waited)
		waited = false
		if progressed {
			backoff = c.opts.ReconnectBackoff
		}

		var full *noRoomError
		if errors.As(err, &full) {
			err = room.Wait(ctx, full.bytes)
			if err == nil {
				waited = true
				continue
			}
		}

		room.Release()

		// Clean exits pass through unchanged. A server-side clean close
		// (idle eviction) ends this session: the FollowAll supervisor — or
		// the host — decides if/when a new one is justified.
		switch {
		case errors.Is(err, errStreamEnded):
			return nil
		case err == nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return ctx.Err()
		case errors.Is(err, ErrFenced), errors.Is(err, ErrBootstrapRequired):
			return err
		}

		// Anything else is transient: back off and re-follow from our own head.
		wait := jitter(backoff)
		c.log.Warn("feed: stream failed; reconnecting", "namespace", namespace, "member", c.member, "error", err, "backoff", wait)

		c.sleep(ctx, wait)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		backoff = min(backoff*2, c.opts.ReconnectBackoffMax)
	}
}

// followOnce is one handshake + subscribe + apply loop. The mark stream is
// opened alongside the subscription; written marks are reported after each
// apply returns (the disk-ack at this engine's own durability level).
//
// The returned bool reports whether at least one batch was applied before
// the error (or before ctx ended) — Run's progress signal for resetting the
// reconnect backoff: a stream that ships real rows before failing is not the
// hot-loop-on-a-stuck-row case that backoff exists to bound.
//
// room is the write-budget room this namespace has in hand, from a wait or
// none. A batch that finds no room ends the session with a noRoomError.
// waited says that the session goes on after such a wait.
func (c *FeedClient) followOnce(ctx context.Context, ns string, room *engine.ApplyRoom, waited bool) (bool, error) {
	// A namespace with a damaged WAL file takes no rows until an operator
	// repairs it (engine.WALDamage). Ask before the handshake: that could
	// answer "bootstrap required", which ends the follow of every namespace,
	// and the bootstrap could not install here either. Run tries again with
	// its backoff, so the repair needs no restart.
	if err := c.engine.WALDamage(ns); err != nil {
		return false, err
	}

	// Resume position = OUR OWN durable head, never remote state.
	head, err := c.engine.Head(ctx, ns)
	if err != nil {
		return false, fmt.Errorf("own head: %w", err)
	}

	// Handshake: learn the current term and whether we can still be streamed to.
	hs, err := c.rpc.Handshake(ctx, &replicafeedpb.HandshakeRequest{
		Namespace: ns, Member: c.member, Head: head,
	})
	if err != nil {
		return false, fmt.Errorf("handshake: %w", err)
	}

	if hs.NeedsBootstrap {
		return false, ErrBootstrapRequired
	}

	term := hs.Term

	// Open the data stream (leader -> us) on its own cancel, so every
	// return below — the guarded-namespace exit included (RFC-0029 I-5) —
	// tears it down at once instead of leaving the leader's Subscribe
	// blocked in Send on a stream nobody reads ...
	subCtx, cancelSub := context.WithCancel(ctx)
	defer cancelSub()
	if waited {
		subCtx = sayWaited(subCtx)
	}

	sub, err := c.rpc.Subscribe(subCtx, &replicafeedpb.SubscribeRequest{
		Namespace: ns, Member: c.member, Term: term, From: head,
	})
	if err != nil {
		return false, fmt.Errorf("subscribe: %w", err)
	}

	// ... and the mark stream (us -> leader). It is DETACHED from the run
	// ctx: cancellation stops the apply loop, but the deferred half-close
	// below still FLUSHES the buffered final mark (gRPC sends are buffered;
	// an aborted stream discards them — a graceful stop should not lose its
	// last ack). A real crash still loses it; re-register covers that.
	marksCtx, cancelMarks := context.WithCancel(context.WithoutCancel(ctx))
	marks, err := c.rpc.ReportMarks(marksCtx)
	if err != nil {
		cancelMarks()
		return false, fmt.Errorf("marks stream: %w", err)
	}

	defer func() {
		// Flush then close: half-close writes everything buffered, then the
		// ack round-trips. A broken transport errors out on its own — a
		// BLACKHOLED one does not: a leader host that vanishes without a RST
		// left CloseAndRecv blocked until the kernel TCP timeout, and that
		// chained up through FollowAll → stopFollower → enactPromotion, so
		// the member promoted to replace that leader never opened its door
		// (STAB-REP-5). The close is therefore BOUNDED: the graceful flush
		// gets MarksCloseTimeout, then the stream is cancelled regardless.
		// A final mark lost that way is what re-register already covers.
		closed := make(chan struct{})
		go func() {
			_, _ = marks.CloseAndRecv()
			close(closed)
		}()

		select {
		case <-closed:
		case <-time.After(c.opts.MarksCloseTimeout):
			c.log.Warn("feed: marks stream did not close in time; cancelling it (leader unreachable?)",
				"namespace", ns, "member", c.member, "timeout", c.opts.MarksCloseTimeout)
		}

		cancelMarks()
	}()

	// report sends a written mark. In-process apply means heard == written.
	report := func(written int64) error {
		err := marks.Send(&replicafeedpb.MarkReport{
			Namespace: ns, Member: c.member, Term: term,
			Written: written, Heard: written,
		})
		if errors.Is(err, io.EOF) {
			// gRPC hides the server's termination reason behind io.EOF on
			// Send; CloseAndRecv surfaces the real status.
			_, cerr := marks.CloseAndRecv()
			return fmt.Errorf("mark stream closed by server: %w", cerr)
		}

		return err
	}

	// Register at the resume position so the leader holds retention for us.
	if err := report(head); err != nil {
		return false, fmt.Errorf("register mark: %w", err)
	}

	c.follows.add("feed: following", waited, "namespace", ns, "member", c.member, "from", head, "term", term)

	// The apply loop: receive a batch, apply idempotently, ack the new head.
	// progressed tracks whether ANY batch was applied this session — Run's
	// signal to reset the reconnect backoff to its floor.
	progressed := false

	for {
		entry, err := sub.Recv()
		if err != nil {
			return progressed, mapStreamErr(ctx, err)
		}

		// Every entry is term-stamped; a mismatch means leadership rotated.
		if entry.Term != term {
			return progressed, ErrFenced
		}

		// Floor propagation: adopt the group floor so this replica retains
		// the same WAL window as the primary (promotion-streamability). The
		// engine enforces monotonicity; 0 = no floor yet.
		if entry.Floor > 0 {
			c.engine.SetReplicationFloor(ns, entry.Floor)
		}

		// Heartbeat = we are at head; nothing to apply.
		batch := entry.GetBatch()
		if batch == nil {
			room.Release() // caught up
			continue
		}

		size := payloadBytes(batch.Records)
		if !room.Take(size) {
			return progressed, &noRoomError{bytes: size}
		}

		// Guarded while this stream was open (RFC-0029 I-5): end it clean
		// rather than append into a namespace being deleted. The delete
		// token is taken BEFORE the check (C3 step 9): a delete the guard
		// did not yet show began after it, and AppendAtSince then refuses a
		// batch that would reopen the namespace at position 0.
		token := c.engine.DeleteToken(ns)
		if c.skipped(ns) {
			return progressed, errStreamEnded
		}

		// Decode the WAL TLV payloads back into records.
		recs := make([]types.Record, len(batch.Records))
		for i, payload := range batch.Records {
			rec, derr := wal.DecodeRecord(payload)
			if derr != nil {
				return progressed, fmt.Errorf("decode record at %d: %w", batch.StartPosition+int64(i), derr)
			}

			recs[i] = rec
		}

		// Apply at the batch position — AppendAt dedups any redelivered prefix.
		res, err := c.engine.AppendAtSince(ctx, ns, token, recs, batch.StartPosition)
		if errors.Is(err, engine.ErrPositionGap) {
			return progressed, fmt.Errorf("stream gap: %w", err) // transient: reconnect resumes from own head
		}

		if err != nil {
			return progressed, fmt.Errorf("apply at %d: %w", batch.StartPosition, err)
		}

		room.Spend(size)
		if res.RowEnd+1 >= hs.Head {
			room.Release() // it has the rows that it waited for: let the next one in
		}

		progressed = true

		// Ack: our durable head moved to RowEnd+1.
		if err := report(res.RowEnd + 1); err != nil {
			return progressed, fmt.Errorf("report mark: %w", err)
		}
	}
}

// noRoomError ends a session whose next batch has no room in this engine's
// write budget. It is not a failure of the stream: Run waits for the room.
type noRoomError struct {
	bytes int64 // the size of that batch
}

func (e *noRoomError) Error() string {
	return fmt.Sprintf("no room in the write budget for %d bytes", e.bytes)
}

// payloadBytes is what a batch costs the write budget: its WAL payloads, and
// they travel in the WAL's own encoding.
func payloadBytes(records [][]byte) int64 {
	var n int64
	for _, payload := range records {
		n += int64(len(payload))
	}

	return n
}

// mapStreamErr classifies a Subscribe.Recv failure into the client's error
// contract: FailedPrecondition = fenced (re-resolve leadership), OutOfRange =
// bootstrap required, context errors pass through, anything else is transient
// (Run reconnects with backoff).
func mapStreamErr(ctx context.Context, err error) error {
	// Clean server close = the stream was idle-evicted (or the server is
	// rotating): the session simply ends; the supervisor re-subscribes only
	// when the digest shows NEW WRITES.
	if errors.Is(err, io.EOF) {
		return errStreamEnded
	}

	switch status.Code(err) {
	case codes.FailedPrecondition:
		return ErrFenced
	case codes.OutOfRange:
		return ErrBootstrapRequired
	}

	if ctx.Err() != nil {
		return ctx.Err()
	}

	return fmt.Errorf("recv: %w", err)
}

// FollowAll supervises this member's followers across ALL of the primary's
// namespaces. It polls the Namespaces digest and starts a follower ONLY for a
// namespace where the primary holds rows this engine does not; a follower
// whose stream is idle-evicted simply exits. The result: streams exist only
// where data is flowing, new namespaces are discovered automatically, and
// only WRITES can resurrect a stream — the trigger is a head-vs-head
// comparison, so reads on any node never justify a reconnection.
//
// Fatal follower errors (ErrFenced, ErrBootstrapRequired) end the supervisor;
// the host re-resolves leadership or bootstraps and calls FollowAll again.
func (c *FeedClient) FollowAll(ctx context.Context, poll time.Duration) error {
	if poll <= 0 {
		poll = 2 * time.Second
	}

	var mu sync.Mutex
	running := make(map[string]bool)
	fatal := make(chan error, 1)
	var wg sync.WaitGroup

	// Streams run on a DERIVED context so every exit path can end them
	// before waiting. Without this, one stream's fatal error (fence,
	// bootstrap-required) leaves the siblings blocked in Recv on live idle
	// streams and wg.Wait() deadlocks the whole supervisor SILENTLY — the
	// b-0 wedge of 2026-07-28: follower stalled 10+ minutes, zero logs.
	sctx, scancel := context.WithCancel(ctx)
	defer scancel()

	tick := time.NewTicker(poll)
	defer tick.Stop()

	for {
		// One digest pass: start followers where the primary is ahead of us.
		if resp, err := c.rpc.Namespaces(ctx, &replicafeedpb.NamespacesRequest{}); err == nil {
			for _, nh := range resp.Namespaces {
				ns := nh.Namespace
				if c.skipped(ns) {
					continue
				}

				mu.Lock()
				busy := running[ns]
				mu.Unlock()
				if busy {
					continue
				}

				// Only new WRITES justify a stream: primary head above ours.
				own, err := c.engine.Head(ctx, ns)
				if err != nil || nh.Head <= own {
					continue
				}

				mu.Lock()
				running[ns] = true
				mu.Unlock()

				wg.Add(1)
				go func(ns string) {
					defer wg.Done()
					err := c.Run(sctx, ns)

					mu.Lock()
					delete(running, ns)
					mu.Unlock()

					// Fenced/bootstrap are supervisor-fatal; clean ends are not.
					if err != nil && !errors.Is(err, context.Canceled) {
						select {
						case fatal <- err:
						default:
						}
					}
				}(ns)
			}
		}

		select {
		case <-ctx.Done():
			scancel()
			wg.Wait()
			return ctx.Err()
		case err := <-fatal:
			scancel() // end the healthy siblings too — the caller restarts us
			wg.Wait()
			return err
		case <-tick.C:
		}
	}
}
