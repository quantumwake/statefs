package node

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// TestBootstrapPassesADamagedNamespace: a copy of blocks passes over the
// namespace whose WAL file cannot be read, and brings the others. An import of
// that namespace is refused with the reason. After the repair both work.
func TestBootstrapPassesADamagedNamespace(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 1}))
	ctx := context.Background()
	names := []string{"a", "b", "c"}
	leader := bootEngine(t, quiet)
	for _, name := range names {
		if _, err := leader.Append(ctx, name, []types.Record{{"i": int64(0)}, {"i": int64(1)}}); err != nil {
			t.Fatal(err)
		}
		if _, err := leader.SealTail(ctx, name, false); err != nil {
			t.Fatal(err)
		}
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, replication.NewFeedServer(leader, replication.ServerOptions{}, quiet))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath, cfg.ManifestPath = filepath.Join(dir, "blocks"), filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	damaged := filepath.Join(cfg.LocalPath, "b", "wal", "00000000000000000000.wal")
	if err := os.MkdirAll(filepath.Dir(damaged), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(damaged, []byte("a file of rows with a header that nobody can read"), 0o600); err != nil {
		t.Fatal(err)
	}
	joiner, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = joiner.Close() })

	boot := &BlockBootstrap{Engine: joiner}
	heads := func() (out [3]int64) {
		for i, name := range names {
			out[i], _ = joiner.Head(ctx, name)
		}
		return out
	}
	primary := cluster.Instance{ID: "leader", GRPCAddr: lis.Addr().String()}
	if err := boot.Bootstrap(ctx, primary); err != nil || heads() != [3]int64{2, 0, 2} {
		t.Fatalf("bootstrap: %v, heads %v, want 2 0 2", err, heads())
	}
	if _, err := boot.ImportNamespace(ctx, primary.GRPCAddr, "b", 2); !errors.Is(err, engine.ErrWALDamaged) {
		t.Fatalf("import = %v, want ErrWALDamaged", err)
	}
	if _, err := os.Stat(damaged); err != nil {
		t.Fatalf("the damaged file: %v", err)
	}

	if err := os.Rename(damaged, filepath.Join(dir, "kept.wal")); err != nil {
		t.Fatal(err)
	}
	if err := boot.Bootstrap(ctx, primary); err != nil || heads() != [3]int64{2, 2, 2} {
		t.Fatalf("bootstrap after the repair: %v, heads %v, want 2 2 2", err, heads())
	}
}
