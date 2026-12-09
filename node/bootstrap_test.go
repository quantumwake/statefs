package node

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/coord"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// bootEngine builds a small-block engine for the bootstrap tests.
func bootEngine(t *testing.T, quiet *slog.Logger) *engine.Engine {
	t.Helper()

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10 // seal every 10 rows — history becomes blocks fast
	cfg.SegmentMaxAge = 0

	e, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = e.Close() })
	return e
}

// TestBlockBootstrapSeedsFreshMember is the P10 oracle: a leader whose
// history has sealed into blocks, a joiner with NOTHING — one Bootstrap
// call transfers the block files verbatim and the joiner's readable
// history equals the leader's sealed history (same rows, same block IDs).
func TestBlockBootstrapSeedsFreshMember(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()

	// The leader: 30 rows, sealing every 10 — three blocks.
	leader := bootEngine(t, quiet)
	for i := 0; i < 30; i += 10 {
		recs := make([]types.Record, 10)
		for j := range recs {
			recs[j] = types.Record{"i": int64(i + j)}
		}

		if _, err := leader.Append(ctx, ns, recs); err != nil {
			t.Fatal(err)
		}
	}

	await(t, "leader history sealed into 3 blocks", 5*time.Second, func() bool {
		blocks, err := leader.SealedBlocks(ctx, ns)
		return err == nil && len(blocks) == 3
	})

	// Serve the leader's feed on a real gRPC listener.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	feed := replication.NewFeedServer(leader, replication.ServerOptions{}, quiet)
	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, feed)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	// The joiner: a completely fresh engine.
	joiner := bootEngine(t, quiet)
	boot := &BlockBootstrap{Engine: joiner}
	primary := cluster.Instance{ID: "leader", GRPCAddr: lis.Addr().String()}

	if err := boot.Bootstrap(ctx, primary); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	// The joiner now holds the leader's SEALED history (the WAL tail past
	// the watermark is the follow loop's job, not bootstrap's).
	head, err := joiner.Head(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}

	if head != 30 {
		t.Fatalf("joiner head = %d, want 30 (all sealed rows installed)", head)
	}

	// Rows read back identically.
	res, err := joiner.Read(ctx, ns, 0, 30)
	if err != nil {
		t.Fatal(err)
	}

	if len(res.Records) != 30 {
		t.Fatalf("joiner rows = %d, want 30", len(res.Records))
	}

	for i, rec := range res.Records {
		if got := rec["i"]; got != int64(i) {
			t.Fatalf("row %d = %v, want %d", i, got, i)
		}
	}

	// Block identity is preserved — the copy IS the leader's history.
	leaderBlocks, _ := leader.SealedBlocks(ctx, ns)
	joinerBlocks, _ := joiner.SealedBlocks(ctx, ns)
	if len(joinerBlocks) != len(leaderBlocks) {
		t.Fatalf("joiner blocks = %d, want %d", len(joinerBlocks), len(leaderBlocks))
	}

	ids := map[string]bool{}
	for _, b := range leaderBlocks {
		ids[b.ID] = true
	}

	for _, b := range joinerBlocks {
		if !ids[b.ID] {
			t.Fatalf("joiner holds block %s the leader never sealed", b.ID)
		}
	}

	// Metering followed the install: the joiner's size counter sees the bytes.
	size, err := joiner.NamespaceSize(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}

	if size.Rows != 30 || size.BlockBytes <= 0 {
		t.Fatalf("joiner size = %+v, want 30 rows and nonzero block bytes", size)
	}

	// Idempotent: a second pass installs nothing and changes nothing.
	if err := boot.Bootstrap(ctx, primary); err != nil {
		t.Fatalf("re-bootstrap: %v", err)
	}

	again, _ := joiner.SealedBlocks(ctx, ns)
	if len(again) != len(leaderBlocks) {
		t.Fatalf("re-bootstrap duplicated blocks: %d, want %d", len(again), len(leaderBlocks))
	}
}

// TestRemovedFollowerReleasesRetention is the "dying is not leaving"
// oracle (2026-07-28, user): a follower's retention mark survives its
// death — only roster REMOVAL (deregistration) lets the leader's prune
// evict it and advance the WAL floor past it.
func TestRemovedFollowerReleasesRetention(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	a := r.member("a")
	b := r.member("b")

	// Elect a leader; make sure it is a (deterministic: reap prefers the
	// most-advanced, and both are empty — accept either and rebind).
	if _, _, err := r.store.ReapInstances(ctx, time.Minute, 2*time.Minute); err != nil {
		t.Fatalf("reap: %v", err)
	}

	var p, f *Node
	await(t, "a leader elected", 5*time.Second, func() bool {
		switch {
		case a.Role() == RolePrimary:
			p, f = a, b
			return true
		case b.Role() == RolePrimary:
			p, f = b, a
			return true
		default:
			return false
		}
	})

	// Flow rows so the follower subscribes and marks land on the board.
	recs := make([]types.Record, 50)
	for j := range recs {
		recs[j] = types.Record{"i": int64(j)}
	}

	if _, err := p.Append(ctx, ns, recs); err != nil {
		t.Fatal(err)
	}

	follower := coord.Member(f.cfg.InstanceID)
	await(t, "follower mark on the leader's board", 10*time.Second, func() bool {
		mark, held := p.feed.Mark(ns, follower)
		return held && mark == 50
	})

	// The follower DIES (close, no deregistration): its mark must survive
	// the prune — dying alone never releases retention.
	_ = f.Close()
	time.Sleep(8 * p.cfg.HeartbeatInterval) // > one prune cycle (every 5th beat)
	if _, held := p.feed.Mark(ns, follower); !held {
		t.Fatal("dead follower's mark was evicted — dying must not release retention")
	}

	// Deliberate REMOVAL: deregister from the roster; the next prune
	// cycle evicts the mark and the floor advances past the member.
	removed, err := r.store.DeregisterInstance(ctx, f.cfg.InstanceID)
	if err != nil || !removed {
		t.Fatalf("deregister: removed=%v err=%v", removed, err)
	}

	await(t, "mark evicted after roster removal", 10*time.Second, func() bool {
		_, held := p.feed.Mark(ns, follower)
		return !held
	})
}

// TestBlockBootstrapLaggingMidBlock: the joiner is not empty — its head
// sits INSIDE a leader block (applied 15 of 30 rows, blocks seal every
// 10). Installing the boundary block overlaps the joiner's own WAL tail
// [10,15); reads and counts must stay exact — no duplicates, no gaps.
func TestBlockBootstrapLaggingMidBlock(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()

	leader := bootEngine(t, quiet)
	for i := 0; i < 30; i += 10 {
		recs := make([]types.Record, 10)
		for j := range recs {
			recs[j] = types.Record{"i": int64(i + j)}
		}

		if _, err := leader.Append(ctx, ns, recs); err != nil {
			t.Fatal(err)
		}
	}

	await(t, "leader sealed 3 blocks", 5*time.Second, func() bool {
		blocks, err := leader.SealedBlocks(ctx, ns)
		return err == nil && len(blocks) == 3
	})

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	feed := replication.NewFeedServer(leader, replication.ServerOptions{}, quiet)
	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, feed)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	// The joiner already holds rows 0..14 (replica-applied), head=15 —
	// inside the leader's middle block [10,20).
	joiner := bootEngine(t, quiet)
	recs := make([]types.Record, 15)
	for j := range recs {
		recs[j] = types.Record{"i": int64(j)}
	}

	if _, err := joiner.AppendAt(ctx, ns, recs, 0); err != nil {
		t.Fatal(err)
	}

	boot := &BlockBootstrap{Engine: joiner}
	if err := boot.Bootstrap(ctx, cluster.Instance{ID: "leader", GRPCAddr: lis.Addr().String()}); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}

	head, err := joiner.Head(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}

	if head != 30 {
		t.Fatalf("joiner head = %d, want 30", head)
	}

	res, err := joiner.Read(ctx, ns, 0, 100)
	if err != nil {
		t.Fatal(err)
	}

	if res.TotalRows != 30 || len(res.Records) != 30 {
		t.Fatalf("joiner rows = %d (total %d), want exactly 30", len(res.Records), res.TotalRows)
	}

	for i, rec := range res.Records {
		if got := rec["i"]; got != int64(i) {
			t.Fatalf("row %d = %v, want %d (overlap corruption)", i, got, i)
		}
	}
}

// TestGateStallsOnLaggingQuorum is the P5 gate-wiring oracle (D4-5): a
// leader configured with a STOP threshold keeps admitting while its
// follower keeps up, BLOCKS appends (caller-context bounded) once the
// follower dies and lag passes the threshold, and reopens when the
// pressure clears (here: the dead follower is deregistered, which
// evicts its mark — the gate disengages below quorum membership).
func TestGateStallsOnLaggingQuorum(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	a := r.member("a", func(cfg *Config) {
		cfg.Gate = replication.GateConfig{Quorum: 1, SlowdownRows: 200, StopRows: 400}
	})
	b := r.member("b", func(cfg *Config) {
		cfg.Gate = replication.GateConfig{Quorum: 1, SlowdownRows: 200, StopRows: 400}
	})

	if _, _, err := r.store.ReapInstances(ctx, time.Minute, 2*time.Minute); err != nil {
		t.Fatalf("reap: %v", err)
	}

	var p, f *Node
	await(t, "a leader elected", 5*time.Second, func() bool {
		switch {
		case a.Role() == RolePrimary:
			p, f = a, b
			return true
		case b.Role() == RolePrimary:
			p, f = b, a
			return true
		default:
			return false
		}
	})

	// Follower alive and reporting: writes flow freely.
	batch := func() []types.Record {
		recs := make([]types.Record, 50)
		for j := range recs {
			recs[j] = types.Record{"i": int64(j)}
		}

		return recs
	}
	if _, err := p.Append(ctx, ns, batch()); err != nil {
		t.Fatal(err)
	}

	follower := coord.Member(f.cfg.InstanceID)
	await(t, "follower mark on the board", 10*time.Second, func() bool {
		mark, held := p.feed.Mark(ns, follower)
		return held && mark == 50
	})

	// The follower dies; its mark freezes (dying is not leaving). Push
	// the lag past StopRows — appends must STALL on the caller's context.
	_ = f.Close()
	for i := 0; i < 10; i++ { // 500 rows > StopRows past the frozen mark
		quick, done := context.WithTimeout(ctx, 2*time.Second)
		_, err := p.Append(quick, ns, batch())
		done()
		if err != nil {
			break // gate engaged mid-loop — that IS the behavior
		}
	}

	stallCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if _, err := p.Append(stallCtx, ns, batch()); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("append with dead follower past StopRows = %v, want context.DeadlineExceeded (STOP stall)", err)
	}

	// Deliberate removal releases the pressure: the mark is evicted, the
	// gate disengages (no quorum members), writes flow again.
	removed, err := r.store.DeregisterInstance(ctx, f.cfg.InstanceID)
	if err != nil || !removed {
		t.Fatalf("deregister: removed=%v err=%v", removed, err)
	}

	await(t, "writes flow after the lagging member is removed", 20*time.Second, func() bool {
		okCtx, done := context.WithTimeout(ctx, 2*time.Second)
		defer done()
		_, err := p.Append(okCtx, ns, batch())
		return err == nil
	})
}

// TestAppendDurableQuorum is the sync-mode oracle (RFC-0005 §11): a sync
// append succeeds while a replica confirms durable marks, and fails
// HONESTLY (ErrDurabilityTimeout; rows leader-durable) when the quorum
// cannot confirm — never a silent downgrade.
func TestAppendDurableQuorum(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()

	a := r.member("a", func(cfg *Config) {
		cfg.SyncQuorum = 1
		cfg.SyncTimeout = 2 * time.Second
	})
	b := r.member("b")

	if _, err := r.cli.Promote(ctx, r.group, a.cfg.InstanceID, "test: seed leader", nil); err != nil {
		t.Fatalf("seed promote: %v", err)
	}

	await(t, "A leads", 5*time.Second, func() bool { return a.Role() == RolePrimary })

	// Warm the stream (first append async so the follower subscribes).
	if _, err := a.Append(ctx, ns, []types.Record{{"i": int64(0)}}); err != nil {
		t.Fatal(err)
	}

	await(t, "follower streaming", 10*time.Second, func() bool {
		h, _ := b.eng.Head(ctx, ns)
		return h == 1
	})

	// Sync append with a live follower: must succeed within the timeout.
	res, err := a.AppendDurable(ctx, ns, []types.Record{{"i": int64(1)}, {"i": int64(2)}})
	if err != nil {
		t.Fatalf("sync append with live follower: %v", err)
	}

	if res.RowEnd != 2 {
		t.Fatalf("rowEnd = %d, want 2", res.RowEnd)
	}

	// Follower dies: the quorum cannot confirm — honest timeout, and the
	// rows still exist leader-side (the result is returned with the error).
	_ = b.Close()
	res, err = a.AppendDurable(ctx, ns, []types.Record{{"i": int64(3)}})
	if !errors.Is(err, ErrDurabilityTimeout) {
		t.Fatalf("sync append with dead follower = %v, want ErrDurabilityTimeout", err)
	}

	if res == nil || res.RowEnd != 3 {
		t.Fatalf("timeout must still return the leader-durable result, got %+v", res)
	}

	head, _ := a.eng.Head(ctx, ns)
	if head != 4 {
		t.Fatalf("leader head = %d, want 4 (rows exist despite the timeout)", head)
	}
}
