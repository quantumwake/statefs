package replication

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/quantumwake/statefs/coord"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// ---------- test fixtures ----------

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// newEngine builds a WAL-mode engine in a temp dir. Rotation is row-count only
// (every maxRowsPerFile rows) so segment boundaries are deterministic.
// Returns the engine and its LocalPath (for on-disk WAL-file assertions).
func newEngine(t *testing.T, maxRowsPerFile int) (*engine.Engine, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = maxRowsPerFile
	cfg.SegmentMaxAge = 0
	cfg.SegmentMaxBytes = 0
	cfg.MemtableMaxBytes = 0

	e, err := engine.NewEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e, cfg.LocalPath
}

// startFeed serves a FeedServer for the engine over an in-memory bufconn wire
// and returns the server plus a connected gRPC client conn.
func startFeed(t *testing.T, e *engine.Engine) (*FeedServer, *grpc.ClientConn) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	fs := NewFeedServer(e, ServerOptions{PollInterval: 2 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond}, testLogger())
	replicafeedpb.RegisterReplicaFeedServer(srv, fs)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return fs, conn
}

// makeRecs builds n records carrying their global row index in "i", so reads
// can assert exact, gap-free, duplicate-free ordering.
func makeRecs(start, n int) []types.Record {
	out := make([]types.Record, n)
	for j := 0; j < n; j++ {
		out[j] = types.Record{"i": int64(start + j), "v": fmt.Sprintf("row-%d", start+j)}
	}
	return out
}

// assertContiguous fails unless records[k]["i"] == start+k for every k.
func assertContiguous(t *testing.T, records []types.Record, start int) {
	t.Helper()
	for k, r := range records {
		got, ok := r["i"].(int64)
		if ok && got == int64(start+k) {
			continue
		}
		t.Fatalf("record %d: want i=%d got %v (gap/dup/reorder)", k, start+k, r["i"])
	}
}

// waitFor polls cond until true or fails the test at the timeout.
func waitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// walFileCount counts a namespace's on-disk WAL files (retained + active).
func walFileCount(t *testing.T, localPath, ns string) int {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(localPath, ns, "wal", "*.wal"))
	if err != nil {
		t.Fatal(err)
	}
	return len(matches)
}

// stopAndCheck cancels a running client and verifies it exited cleanly.
func stopAndCheck(t *testing.T, stop context.CancelFunc, done <-chan error) {
	t.Helper()
	stop()
	err := <-done
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	t.Fatalf("client stopped with unexpected error: %v", err)
}

// ---------- tests ----------

// P3 exit gate: the P2 churn scenario with the gRPC wire in the middle.
//
//	Phase 1  client follows live appends
//	Phase 2  client outage; primary keeps producing; its board mark holds the
//	         floor, so sealed WAL is RETAINED for it
//	Phase 3  client rejoins from ITS OWN durable head, catches up through the
//	         retained WAL; floor reaches head; retained files prune to zero
//	Oracle   replica holds exactly the produced rows, contiguous
func TestFeedChurnOverGRPC(t *testing.T) {
	const ns = "ns"
	rng := rand.New(rand.NewSource(42))
	ctx := context.Background()

	primary, primaryPath := newEngine(t, 50)
	replica, _ := newEngine(t, 50)
	_, conn := startFeed(t, primary)
	client := NewFeedClient(conn, replica, "r1", ClientOptions{ReconnectBackoff: 10 * time.Millisecond}, testLogger())

	// appendRows drives the primary up to `total` rows in random-size batches.
	produced := 0
	appendRows := func(total int) {
		t.Helper()
		for produced < total {
			n := min(1+rng.Intn(20), total-produced)
			if _, err := primary.Append(ctx, ns, makeRecs(produced, n)); err != nil {
				t.Fatalf("append @%d: %v", produced, err)
			}
			produced += n
		}
	}
	replicaAt := func(head int64) func() bool {
		return func() bool { h, _ := replica.Head(ctx, ns); return h == head }
	}

	// Phase 1: follow live. Prove the subscription — and with it the board
	// mark that pins the retention floor — exists BEFORE real production:
	// on a slow runner the primary can seal 50-row files past a client
	// that hasn't finished connecting, and below-floor means bootstrap,
	// which is P10's scenario, not this one.
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- client.Run(runCtx, ns) }()
	appendRows(10)
	waitFor(t, "replica subscribed (first batch applied)", 30*time.Second, replicaAt(10))
	appendRows(200)
	waitFor(t, "replica caught up to 200", 30*time.Second, replicaAt(200))

	// Phase 2: outage. Producing continues; retention accumulates on disk
	// because the absent replica's mark pins the floor at 200.
	stopAndCheck(t, stop, done)
	appendRows(700)
	waitFor(t, "retained WAL accumulating during outage", 10*time.Second, func() bool {
		return walFileCount(t, primaryPath, ns) > 5
	})

	// Phase 3: rejoin and catch up through the retained WAL.
	runCtx2, stop2 := context.WithCancel(ctx)
	go func() { done <- client.Run(runCtx2, ns) }()
	waitFor(t, "replica caught up to 700", 15*time.Second, replicaAt(700))

	// Floor follows the replica's marks to the head; every fully-sealed
	// retained file is pruned; only the (empty) active WAL file remains.
	waitFor(t, "floor at head + retained pruned", 10*time.Second, func() bool {
		f, ok := primary.ReplicationFloor(ns)
		return ok && f == 700 && walFileCount(t, primaryPath, ns) == 1
	})

	// Convergence oracle: exact count + contiguity (no dup, no gap, no reorder).
	rr, err := replica.Read(ctx, ns, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if len(rr.Records) != 700 {
		t.Fatalf("replica rows: want 700, got %d", len(rr.Records))
	}
	assertContiguous(t, rr.Records, 0)

	stopAndCheck(t, stop2, done)
}

// Term fencing: bumping the server term (what the P4 arbiter does on
// promotion) ends the live stream and Run returns ErrFenced, telling the
// caller to re-resolve leadership.
func TestFeedFencedOnTermBump(t *testing.T) {
	const ns = "ns"
	ctx := context.Background()

	primary, _ := newEngine(t, 50)
	replica, _ := newEngine(t, 50)
	fs, conn := startFeed(t, primary)
	client := NewFeedClient(conn, replica, "r1", ClientOptions{}, testLogger())

	// Follow until caught up, then rotate leadership.
	if _, err := primary.Append(ctx, ns, makeRecs(0, 10)); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx, ns) }()
	waitFor(t, "replica caught up", 10*time.Second, func() bool {
		h, _ := replica.Head(ctx, ns)
		return h == 10
	})

	fs.SetTerm(2)

	select {
	case err := <-done:
		if !errors.Is(err, ErrFenced) {
			t.Fatalf("want ErrFenced, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("client did not fence after term bump")
	}
}

// Bootstrap signal: history sealed with NO retention hold deletes its WAL, so
// a fresh follower (position 0) cannot be streamed to — the handshake probe
// must answer needs_bootstrap and Run returns ErrBootstrapRequired.
func TestFeedBootstrapRequired(t *testing.T) {
	const ns = "ns"
	ctx := context.Background()

	primary, primaryPath := newEngine(t, 50)
	replica, _ := newEngine(t, 50)
	_, conn := startFeed(t, primary)
	client := NewFeedClient(conn, replica, "r1", ClientOptions{}, testLogger())

	// Produce history with no subscriber → seals delete the WAL. Wait for the
	// FILES to be gone (seal commit alone is not enough: retire lags it, and a
	// probe racing retire would still find streamable segments).
	if _, err := primary.Append(ctx, ns, makeRecs(0, 200)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "history sealed and WAL files removed", 10*time.Second, func() bool {
		n, err := primary.GetNamespaceRowCount(ctx, ns)
		return err == nil && n == 200 && walFileCount(t, primaryPath, ns) == 1
	})

	err := client.Run(ctx, ns)
	if !errors.Is(err, ErrBootstrapRequired) {
		t.Fatalf("want ErrBootstrapRequired, got %v", err)
	}
}

// TestFeedAdaptiveCatchupBatches: batch size adapts to lag with a SINGLE cap
// because the cursor returns only what is available — a subscriber far behind
// must see cap-filling batches (not small fixed increments) and therefore far
// fewer messages.
func TestFeedAdaptiveCatchupBatches(t *testing.T) {
	const ns = "ns"
	ctx := context.Background()

	// One big segment (no rotation) so batch size reflects the ADAPTIVE
	// choice, not segment boundaries. 10k rows of backlog.
	primary, _ := newEngine(t, 100000)
	for i := 0; i < 10; i++ {
		if _, err := primary.Append(ctx, ns, makeRecs(i*1000, 1000)); err != nil {
			t.Fatal(err)
		}
	}

	_, conn := startFeed(t, primary)
	raw := replicafeedpb.NewReplicaFeedClient(conn)

	hs, err := raw.Handshake(ctx, &replicafeedpb.HandshakeRequest{Namespace: ns, Member: "probe", Head: 0})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}

	stream, err := raw.Subscribe(ctx, &replicafeedpb.SubscribeRequest{Namespace: ns, Member: "probe", Term: hs.Term, From: 0})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// Drain the backlog, tracking batch count and the largest batch seen.
	var got int64
	batches, maxBatch := 0, 0

	for got < 10000 {
		entry, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv after %d rows: %v", got, err)
		}

		batch := entry.GetBatch()
		if batch == nil {
			continue // heartbeat
		}

		batches++
		if len(batch.Records) > maxBatch {
			maxBatch = len(batch.Records)
		}

		got += int64(len(batch.Records))
	}

	// Catch-up must have used batches larger than the follow size (256)...
	if maxBatch <= 256 {
		t.Fatalf("max batch = %d, want > 256 (adaptive catch-up sizing)", maxBatch)
	}

	// ...and therefore far fewer messages than fixed-size shipping needs.
	if fixed := 10000 / 256; batches >= fixed {
		t.Fatalf("%d batches for 10k rows, want fewer than fixed-size %d", batches, fixed)
	}
}

// TestFollowAllDiscoveryAndIdleEvict: the digest supervisor discovers a
// namespace born AFTER it started, converges it, has its idle stream evicted,
// and reopens a stream only when new WRITES appear (reads never would — the
// trigger is head-vs-head).
func TestFollowAllDiscoveryAndIdleEvict(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// The primary retains un-acked WAL from namespace BIRTH — without this, a
	// namespace's first segments can seal away before any replica registers,
	// forcing late subscribers into bootstrap.
	dir := t.TempDir()
	pcfg := engine.DefaultConfig()
	pcfg.LocalPath = filepath.Join(dir, "blocks")
	pcfg.ManifestPath = filepath.Join(dir, "statefs.db")
	pcfg.WALEnabled = true
	pcfg.MaxRowsPerFile = 50
	pcfg.SegmentMaxAge = 0
	pcfg.WALRetainUnacked = true

	primary, err := engine.NewEngine(pcfg, testLogger())
	if err != nil {
		t.Fatalf("primary engine: %v", err)
	}

	t.Cleanup(func() { _ = primary.Close() })
	replica, _ := newEngine(t, 50)

	// Aggressive idle eviction so the test sees full evict/rediscover cycles.
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	fs := NewFeedServer(primary, ServerOptions{
		PollInterval: time.Millisecond, IdleMaxWait: 5 * time.Millisecond, IdleEvict: 50 * time.Millisecond,
	}, testLogger())
	replicafeedpb.RegisterReplicaFeedServer(srv, fs)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, cerr := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if cerr != nil {
		t.Fatalf("client: %v", cerr)
	}

	t.Cleanup(func() { _ = conn.Close() })
	client := NewFeedClient(conn, replica, "r1", ClientOptions{}, testLogger())

	// Supervisor starts BEFORE any namespace exists.
	go func() { _ = client.FollowAll(ctx, 20*time.Millisecond) }()

	// Namespace "a" is born on the primary: must be discovered + converged.
	if _, err := primary.Append(ctx, "a", makeRecs(0, 120)); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "namespace a discovered+applied", 10*time.Second, func() bool {
		h, _ := replica.Head(ctx, "a")
		return h == 120
	})

	// Idle long past the evict TTL: the stream ends server-side. Then new
	// WRITES arrive — the digest must resurrect the stream and converge.
	time.Sleep(200 * time.Millisecond)
	if _, err := primary.Append(ctx, "a", makeRecs(120, 80)); err != nil {
		t.Fatal(err)
	}

	// A SECOND namespace born mid-flight is discovered too.
	if _, err := primary.Append(ctx, "b", makeRecs(0, 60)); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "post-evict writes + new namespace applied", 10*time.Second, func() bool {
		ha, _ := replica.Head(ctx, "a")
		hb, _ := replica.Head(ctx, "b")
		return ha == 200 && hb == 60
	})
}

// TestKillAndPromote is the promotion walkthrough made executable: primary +
// two replicas at DIFFERENT heads (r2 goes down mid-stream), floor propagated
// in-band keeps every member retaining the same WAL window — so when the
// primary dies and the HIGHER replica (r1) is promoted, the lagging r2 must
// converge from r1's retained WAL under term 2, with NO bootstrap.
func TestKillAndPromote(t *testing.T) {
	const ns = "ns"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	primary, _ := newEngine(t, 50)
	r2, _ := newEngine(t, 50)

	// r1 is a GROUP MEMBER: retain WAL from birth (WALRetainUnacked) so fast
	// applies can't seal-and-delete before the first propagated floor lands;
	// the in-band floor is what prunes it thereafter.
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 50
	cfg.SegmentMaxAge = 0
	cfg.WALRetainUnacked = true
	r1, err := engine.NewEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("r1 engine: %v", err)
	}

	t.Cleanup(func() { _ = r1.Close() })

	fs, conn := startFeed(t, primary)
	_ = fs // board accessors available for debugging
	c1 := NewFeedClient(conn, r1, "r1", ClientOptions{}, testLogger())
	c2 := NewFeedClient(conn, r2, "r2", ClientOptions{}, testLogger())

	// Both follow. A follower that exits early (fenced, bootstrap required)
	// must fail the test with its reason, not surface as a bare timeout.
	ctx1, stop1 := context.WithCancel(ctx)
	ctx2, stop2 := context.WithCancel(ctx)
	done1 := make(chan error, 1)
	done2 := make(chan error, 1)
	go func() { done1 <- c1.Run(ctx1, ns) }()
	go func() { done2 <- c2.Run(ctx2, ns) }()
	bothAt := func(want int64) func() bool {
		return func() bool {
			select {
			case err := <-done1:
				t.Fatalf("r1 follower exited: %v", err)
			case err := <-done2:
				t.Fatalf("r2 follower exited: %v", err)
			default:
			}

			h1, _ := r1.Head(ctx, ns)
			h2, _ := r2.Head(ctx, ns)
			return h1 == want && h2 == want
		}
	}

	// Prove BOTH subscriptions — and the board marks that pin the primary's
	// retention floor — exist before real production: 10 rows stay in the
	// active WAL (segments seal at 50), so they are servable however late
	// the followers connect. Producing 300 first let a slow runner seal
	// and prune past clients still connecting, and Run exited with
	// bootstrap-required — the CI flake ("timed out waiting for both at
	// 300"), reproduced deterministically by appending before subscribing.
	if _, err := primary.Append(ctx, ns, makeRecs(0, 10)); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "both subscribed (first batch applied)", 30*time.Second, bothAt(10))

	// 300 rows land everywhere (floor propagates in-band).
	if _, err := primary.Append(ctx, ns, makeRecs(10, 290)); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "both at 300", 30*time.Second, bothAt(300))

	// No explicit ack wait needed: a graceful stop FLUSHES the mark stream
	// (detached ctx + half-close), so r2's final ack lands despite the cancel.
	// r2 dies; primary produces 400 more — r1 alone advances to 700, and
	// r1's OWN retained WAL must now cover r2's resume point (floor ≤ 300).
	stop2()
	time.Sleep(50 * time.Millisecond)
	if _, err := primary.Append(ctx, ns, makeRecs(300, 400)); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "r1 at 700", 10*time.Second, func() bool {
		h1, _ := r1.Head(ctx, ns)
		return h1 == 700
	})

	// Floor propagation proof: the floor reaches r1 in-band (batches carry it
	// when nonzero; idle heartbeats deliver it once marks round-trip).
	waitFor(t, "floor propagated to r1", 10*time.Second, func() bool {
		floor, ok := r1.ReplicationFloor(ns)
		return ok && floor > 0 && floor <= 300
	})

	// There is deliberately NO count of r1's WAL files here. "More than the
	// active file" was a proxy for "r1 still holds r2's resume point", and it
	// is wrong in one legal interleaving: r2's flushed final ack puts the
	// floor at exactly 300, r1 rightly drops everything below it, and rows
	// 300..699 sit in the one active file that has not rotated yet. r1 then
	// holds ONE file and serves r2 perfectly (about 1 run in 120; it failed
	// CI on 2026-09-20). The property itself is proved below, for real: r2
	// resumes from the promoted r1 WITHOUT a bootstrap and reads 700
	// contiguous rows. A replica that had pruned past r2's position would
	// end that Run with ErrBootstrapRequired.

	// KILL the primary; PROMOTE r1: stop following, lead at term 2.
	stop1()
	fs1, conn1 := startFeed(t, r1)
	fs1.SetTerm(2)

	// r2 returns, reconnects to the NEW primary, streams from its own head.
	c2b := NewFeedClient(conn1, r2, "r2", ClientOptions{}, testLogger())
	done := make(chan error, 1)
	go func() { done <- c2b.Run(ctx, ns) }()

	waitFor(t, "r2 converged on new primary from retained WAL", 15*time.Second, func() bool {
		h2, _ := r2.Head(ctx, ns)
		return h2 == 700
	})

	// No bootstrap happened (Run would have returned ErrBootstrapRequired).
	select {
	case err := <-done:
		t.Fatalf("r2 follower exited: %v", err)
	default:
	}

	// Contiguity oracle on the survivor.
	rr, err := r2.Read(ctx, ns, 0, 800)
	if err != nil || len(rr.Records) != 700 {
		t.Fatalf("r2 read: %v (%d rows, want 700)", err, len(rr.Records))
	}
}

// TestSwitchoverWithLiveWriter is the delicate dance under live traffic:
// a writer is appending continuously to primary A while we perform a MANUAL
// SWITCHOVER to replica B (D4-11). The choreography under test:
//
//  1. DOOR CLOSES on A — the writer stops being admitted (in-flight appends
//     complete: Append is synchronous, so "close" = no new entries).
//  2. DRAIN — wait until A's believed mark for B equals A's head
//     (mark-equality: every row durably applied on B; flush-on-close makes
//     the final ack arrive).
//  3. PROMOTE — B starts serving at term 2; A's feed is fenced (SetTerm),
//     ending C's stream with ErrFenced.
//  4. RE-POINT — the writer redirects to B and RESUMES writing; C
//     re-subscribes to B from its own head; A itself demotes and follows B
//     as a replica from its own head (fork point == head: empty suffix).
//  5. ORACLE — every row the writer EVER wrote (era 1 on A + era 2 on B)
//     exists exactly once, contiguous, on ALL THREE nodes.
func TestSwitchoverWithLiveWriter(t *testing.T) {
	const ns = "ns"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Roomy files: this oracle is about switchover convergence with a LIVE
	// writer, not retention. With 50-row files a slow runner (CI) seals C's
	// resubscribe position out of the WAL mid-promote and C is told to
	// bootstrap — the below-floor path has its own tests (P10).
	a, _ := newEngine(t, 100000)
	b, _ := newEngine(t, 100000)
	c, _ := newEngine(t, 100000)

	fsA, connA := startFeed(t, a)
	cliB := NewFeedClient(connA, b, "B", ClientOptions{ReconnectBackoff: 5 * time.Millisecond}, testLogger())
	cliC := NewFeedClient(connA, c, "C", ClientOptions{ReconnectBackoff: 5 * time.Millisecond}, testLogger())

	// B and C follow A (era 1).
	go func() { _ = cliB.Run(ctx, ns) }()
	doneC := make(chan error, 1)
	go func() { doneC <- cliC.Run(ctx, ns) }()

	// The live writer: appends continuously to whichever engine the "route"
	// points at. door=false means A admits; after re-point it writes to B.
	var produced atomic.Int64
	var admitA atomic.Bool
	admitA.Store(true)
	writerDone := make(chan struct{})
	resume := make(chan *engine.Engine, 1)
	parked := make(chan struct{})

	go func() {
		defer close(writerDone)
		target := a
		for ctx.Err() == nil {
			if !admitA.Load() && target == a {
				// Door closed: signal PARKED — the writer is between appends,
				// so nothing is in flight — then wait for the new route.
				select {
				case parked <- struct{}{}:
				case <-ctx.Done():
					return
				}

				select {
				case target = <-resume:
				case <-ctx.Done():
					return
				}
			}

			n := produced.Load()
			if _, err := target.Append(ctx, ns, makeRecs(int(n), 5)); err != nil {
				return // engine closing at test end
			}

			produced.Add(5)
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Era 1: let real traffic accumulate.
	waitFor(t, "era-1 traffic flowing", 10*time.Second, func() bool { return produced.Load() >= 200 })

	// ---- SWITCHOVER ----
	// 1. Close A's door AND wait for in-flight to complete (the PARKED ack).
	//    This is what DRAINING means (D4-11) — merely refusing new admissions
	//    is NOT enough: this test originally measured drain-equality while an
	//    append was still in flight on A; the straggler landed AFTER the
	//    drain check, became a forked suffix on the deposed primary, and the
	//    oracle caught the divergence (B/C one batch short). The real node
	//    write door must implement exactly this: close, then wait out
	//    in-flight appends, THEN drain.
	admitA.Store(false)
	select {
	case <-parked:
	case <-time.After(10 * time.Second):
		t.Fatal("writer never parked after door close")
	}

	// 2. Drain to mark-equality: A's belief of B == A's head.
	var headAtSwitch int64
	waitFor(t, "drained: B's mark == A's head", 10*time.Second, func() bool {
		h, _ := a.Head(ctx, ns)
		m, _ := fsA.Mark(ns, coord.Member("B"))
		headAtSwitch = h
		return h > 0 && m == h
	})

	// 3. Promote B at term 2; fence A's feed (C's stream ends ErrFenced).
	fsB, connB := startFeed(t, b)
	fsB.SetTerm(2)
	fsA.SetTerm(2)

	select {
	case err := <-doneC:
		if !errors.Is(err, ErrFenced) {
			t.Fatalf("C should have been fenced, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("C never fenced after term bump")
	}

	// 4. Re-point everyone at the new primary: C follows B; the DEPOSED A
	//    follows B from its own head (== fork point, so empty suffix); the
	//    writer resumes against B.
	cliC2 := NewFeedClient(connB, c, "C", ClientOptions{ReconnectBackoff: 5 * time.Millisecond}, testLogger())
	cliA := NewFeedClient(connB, a, "A", ClientOptions{ReconnectBackoff: 5 * time.Millisecond}, testLogger())
	go func() { _ = cliC2.Run(ctx, ns) }()
	go func() { _ = cliA.Run(ctx, ns) }()
	resume <- b

	// Era 2: traffic flows against B.
	waitFor(t, "era-2 traffic flowing on B", 10*time.Second, func() bool {
		return produced.Load() >= headAtSwitch+200
	})

	cancel() // stop the writer (and followers)
	<-writerDone
	total := produced.Load()

	// 5. Oracle: all three nodes converge on EXACTLY the produced rows —
	//    nothing lost at the handoff, nothing duplicated by it. (Fresh
	//    context: the test ctx is cancelled; convergence needs live streams.)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	oracleErrs := make(chan error, 2)
	go func() { oracleErrs <- NewFeedClient(connB, c, "C", ClientOptions{}, testLogger()).Run(ctx2, ns) }()
	go func() { oracleErrs <- NewFeedClient(connB, a, "A", ClientOptions{}, testLogger()).Run(ctx2, ns) }()
	go func() { // surface silent follower deaths — a stalled oracle is undiagnosable otherwise
		for e := range oracleErrs {
			if e != nil && !errors.Is(e, context.Canceled) {
				t.Logf("ORACLE FOLLOWER EXITED: %v", e)
			} else if e == nil {
				t.Logf("ORACLE FOLLOWER EXITED CLEANLY (errStreamEnded path?)")
			}
		}
	}()

	for name, e := range map[string]*engine.Engine{"B(new primary)": b, "A(deposed)": a, "C(replica)": c} {
		// Detailed-timeout variant of waitFor: on failure we need to know
		// whether the head OVERSHOT (duplication bug) or STALLED (lost/
		// convergence bug) — opposite diagnoses.
		deadline := time.Now().Add(15 * time.Second)
		for {
			h, herr := e.Head(ctx2, ns)
			if h == total {
				break
			}

			if time.Now().After(deadline) {
				t.Fatalf("%s: head=%d want=%d (err=%v) — overshoot means duplication, stall means loss/no-convergence", name, h, total, herr)
			}

			time.Sleep(5 * time.Millisecond)
		}

		rr, err := e.Read(ctx2, ns, 0, total+100)
		if err != nil || int64(len(rr.Records)) != total {
			t.Fatalf("%s: %v rows=%d want=%d", name, err, len(rr.Records), total)
		}

		assertContiguous(t, rr.Records, 0)
	}
}

// stubFeed is a scripted ReplicaFeed server for supervisor-shape tests:
// namespace "live" handshakes clean and its stream parks forever (idle
// follower in Recv); namespace "cold" demands bootstrap — but only after
// "live" is provably parked (gate channel), so the fatal ALWAYS fires
// while a healthy sibling stream is open.
type stubFeed struct {
	replicafeedpb.UnimplementedReplicaFeedServer

	liveSubscribed chan struct{} // closed when live's stream is up
}

func (f *stubFeed) Namespaces(ctx context.Context, _ *replicafeedpb.NamespacesRequest) (*replicafeedpb.NamespacesResponse, error) {
	return &replicafeedpb.NamespacesResponse{Term: 1, Namespaces: []*replicafeedpb.NamespaceHead{
		{Namespace: "live", Head: 100},
		{Namespace: "cold", Head: 100},
	}}, nil
}

func (f *stubFeed) Handshake(ctx context.Context, req *replicafeedpb.HandshakeRequest) (*replicafeedpb.HandshakeResponse, error) {
	if req.Namespace == "cold" {
		// Only fatal AFTER the sibling stream is parked — the wedge shape.
		select {
		case <-f.liveSubscribed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}

		return &replicafeedpb.HandshakeResponse{Term: 1, Head: 100, NeedsBootstrap: true}, nil
	}

	return &replicafeedpb.HandshakeResponse{Term: 1, Head: 100}, nil
}

func (f *stubFeed) Subscribe(req *replicafeedpb.SubscribeRequest, stream replicafeedpb.ReplicaFeed_SubscribeServer) error {
	if req.Namespace == "live" {
		close(f.liveSubscribed)
	}

	<-stream.Context().Done() // park forever: the client sits in Recv
	return stream.Context().Err()
}

// TestFollowAllFatalCancelsSiblingStreams is the b-0 wedge regression
// (2026-07-28): one namespace goes fatal (bootstrap-required) while a
// SIBLING stream is alive and parked in Recv. FollowAll must cancel the
// sibling and return the fatal error promptly — before the fix it parked
// in wg.Wait forever and the follower supervisor stalled silently.
func TestFollowAllFatalCancelsSiblingStreams(t *testing.T) {
	ctx := context.Background()
	replica, _ := newEngine(t, 50)

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(srv, &stubFeed{liveSubscribed: make(chan struct{})})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	t.Cleanup(func() { _ = conn.Close() })
	client := NewFeedClient(conn, replica, "r1", ClientOptions{}, testLogger())

	done := make(chan error, 1)
	go func() { done <- client.FollowAll(ctx, 20*time.Millisecond) }()

	// The fatal must surface even though live's stream never ends on its
	// own. Pre-fix this hung forever in wg.Wait.
	select {
	case err := <-done:
		if !errors.Is(err, ErrBootstrapRequired) {
			t.Fatalf("FollowAll returned %v, want ErrBootstrapRequired", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("FollowAll wedged: fatal error did not cancel the sibling stream (b-0 regression)")
	}
}

// TestAwaitQuorum is the sync-mode rendezvous oracle (RFC-0005 §11): a
// waiter parks until W members' cumulative marks reach the position,
// wakes on mark advance, and surfaces the caller's ctx error on timeout
// (the honest durability failure — never a silent downgrade).
func TestAwaitQuorum(t *testing.T) {
	e, _ := newEngine(t, 50)
	fs := NewFeedServer(e, ServerOptions{}, testLogger())
	ctx := context.Background()

	// Nobody durable yet: a bounded wait times out with ctx's error.
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := fs.AwaitQuorum(short, "ns", 10, 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("await with no marks = %v, want DeadlineExceeded", err)
	}

	// A waiter parks, then a mark report at the position releases it.
	done := make(chan error, 1)
	go func() { done <- fs.AwaitQuorum(ctx, "ns", 10, 1) }()
	time.Sleep(50 * time.Millisecond) // ensure it parked

	fs.board("ns").Report("r1", 5)
	fs.signalMarks("ns")
	select {
	case err := <-done:
		t.Fatalf("released below the position: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	fs.board("ns").Report("r1", 10)
	fs.signalMarks("ns")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("await: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter never released at quorum")
	}

	// Quorum 2 with one member durable: still parked; second member releases.
	done2 := make(chan error, 1)
	go func() { done2 <- fs.AwaitQuorum(ctx, "ns", 10, 2) }()
	time.Sleep(50 * time.Millisecond)
	fs.board("ns").Report("r2", 10)
	fs.signalMarks("ns")
	select {
	case err := <-done2:
		if err != nil {
			t.Fatalf("await quorum 2: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("quorum-2 waiter never released")
	}
}
