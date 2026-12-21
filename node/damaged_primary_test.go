package node

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// TestAFollowerKeepsTheRowsThatADamagedPrimaryLost pins what
// docs/guides/damaged-wal-file.md says in sections 4 and 8. The newest WAL
// file of the primary is damaged, and a follower has its rows. When it
// connects, it moves them to forked/, where they can be read.
func TestAFollowerKeepsTheRowsThatADamagedPrimaryLost(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 1}))
	ctx := context.Background()
	rows := make([]types.Record, 30)
	for i := range rows {
		rows[i] = types.Record{"i": int64(i)}
	}

	// The primary has rows 0 to 19, and a file from row 20 that it cannot read.
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath, cfg.ManifestPath = filepath.Join(dir, "blocks"), filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	open := func() *engine.Engine {
		e, err := engine.NewEngine(cfg, quiet)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = e.Close() })
		return e
	}
	primary := open()
	if _, err := primary.Append(ctx, "ns", rows[:20]); err != nil {
		t.Fatal(err)
	}
	if err := primary.Close(); err != nil {
		t.Fatal(err)
	}
	damaged := filepath.Join(cfg.LocalPath, "ns", "wal", "00000000000000000020.wal")
	if err := os.WriteFile(damaged, []byte("a file of rows with a header that nobody can read"), 0o600); err != nil {
		t.Fatal(err)
	}
	primary = open()
	if head, err := primary.Head(ctx, "ns"); err != nil || head != 20 || primary.DamagedWALFiles() != 1 {
		t.Fatalf("the primary: head %d, %v, %d damaged files", head, err, primary.DamagedWALFiles())
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, replication.NewFeedServer(primary, replication.ServerOptions{}, quiet))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	follower := newSettingsTestNode(t, "http://127.0.0.1:1")
	follower.cfg.Reconcile = ArchiveTruncate{Engine: follower.eng}
	if _, err := follower.eng.Append(ctx, "ns", rows); err != nil {
		t.Fatal(err)
	}
	if err := follower.reconcileAheadOfLeader(ctx, conn); err != nil {
		t.Fatal(err)
	}
	if head, err := follower.eng.Head(ctx, "ns"); err != nil || head != 20 {
		t.Fatalf("the follower's head = %d, %v, want the primary's 20", head, err)
	}

	archives, err := filepath.Glob(filepath.Join(follower.eng.Config().LocalPath, "ns", "forked", "*"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("archives = %v, %v, want one", archives, err)
	}
	if _, err := os.Stat(filepath.Join(archives[0], "ARCHIVE.json")); err != nil {
		t.Error(err)
	}
	files, err := filepath.Glob(filepath.Join(archives[0], "*.wal"))
	if err != nil || len(files) != 1 {
		t.Fatalf("archived files = %v, %v, want one", files, err)
	}
	kept, err := wal.Replay(files[0])
	if err != nil || len(kept.Records) != 30 || kept.Records[29]["i"] != int64(29) {
		t.Fatalf("the archived file replays %+v, %v, want rows 0 to 29", kept, err)
	}
}
