package node

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// memTier is an S3 tier in memory, for a leader whose compaction offloads.
type memTier struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *memTier) Write(_ context.Context, path string, r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	m.data[path] = b
	m.mu.Unlock()
	return int64(len(b)), nil
}

func (m *memTier) Read(_ context.Context, path string) (io.ReadCloser, error) {
	m.mu.Lock()
	b, ok := m.data[path]
	m.mu.Unlock()
	if !ok {
		return nil, io.EOF
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memTier) Delete(_ context.Context, path string) error {
	m.mu.Lock()
	delete(m.data, path)
	m.mu.Unlock()
	return nil
}

func (m *memTier) Exists(_ context.Context, path string) (bool, error) {
	m.mu.Lock()
	_, ok := m.data[path]
	m.mu.Unlock()
	return ok, nil
}

func (m *memTier) Size(_ context.Context, path string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[path]
	if !ok {
		return 0, io.EOF
	}
	return int64(len(b)), nil
}

func (m *memTier) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.data)
}

// The S3-tier bootstrap defect (HANDOFF-2026-09-20 item 3): a leader whose
// history was compacted and offloaded to the tier has NO local block for
// the old rows; a joiner with nothing must still come up with every row.
// Before the fix the manifest named nothing and the joiner looped.
func TestBlockBootstrapSeedsFromTieredHistory(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()

	// The leader: seal every 10 rows, compact at 2 blocks, offload to the tier.
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10
	cfg.SegmentMaxAge = 0
	cfg.Compaction.MinBlocksToCompact = 2
	cfg.DiskCacheDisabled = true
	leader, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = leader.Close() })
	tier := &memTier{data: map[string][]byte{}}
	leader.WithS3(tier)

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
	if err := leader.Compact(ctx, ns); err != nil {
		t.Fatalf("compact: %v", err)
	}
	blocks, err := leader.SealedBlocks(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}
	tiered := 0
	for _, b := range blocks {
		if b.Tier == types.TierS3 {
			tiered++
		}
	}
	if tiered == 0 || tier.count() == 0 {
		t.Fatalf("the premise did not hold: after compaction the leader has %d blocks, %d tiered, %d objects in the tier", len(blocks), tiered, tier.count())
	}
	t.Logf("leader after compaction: %d blocks, %d in the tier (objects %d)", len(blocks), tiered, tier.count())

	// Serve the leader's feed.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	feed := replication.NewFeedServer(leader, replication.ServerOptions{}, quiet)
	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, feed)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	// A fresh joiner, with no tier of its own: the blocks arrive over the feed.
	joiner := bootEngine(t, quiet)
	boot := &BlockBootstrap{Engine: joiner}
	if err := boot.Bootstrap(ctx, cluster.Instance{ID: "leader", GRPCAddr: lis.Addr().String()}); err != nil {
		t.Fatalf("bootstrap from tiered history: %v", err)
	}
	if boot.LastInstalled() == 0 {
		t.Fatal("the pass installed nothing: the manifest named no tiered block")
	}
	head, err := joiner.Head(ctx, ns)
	if err != nil {
		t.Fatal(err)
	}
	lhead, _ := leader.Head(ctx, ns)
	if head != lhead {
		t.Fatalf("joiner head %d, leader head %d after bootstrap", head, lhead)
	}
	res, err := joiner.Read(ctx, ns, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Records) != 30 {
		t.Fatalf("joiner reads %d rows, want 30", len(res.Records))
	}
	for i, r := range res.Records {
		if v, _ := r["i"].(int64); v != int64(i) {
			t.Fatalf("row %d = %v, want %d", i, r["i"], i)
		}
	}

	// A second pass has nothing to do and says so.
	if err := boot.Bootstrap(ctx, cluster.Instance{ID: "leader", GRPCAddr: lis.Addr().String()}); err != nil {
		t.Fatal(err)
	}
	if boot.LastInstalled() != 0 {
		t.Fatalf("a second pass installed %d blocks, want 0", boot.LastInstalled())
	}
}
