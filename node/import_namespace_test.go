package node

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"testing"

	"google.golang.org/grpc"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// serveSourceFeed serves an engine's feed on a real gRPC listener and answers its address.
func serveSourceFeed(t *testing.T, source *engine.Engine, quiet *slog.Logger) string {
	t.Helper()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, replication.NewFeedServer(source, replication.ServerOptions{}, quiet))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	return lis.Addr().String()
}

// TestImportNamespaceCopiesRowsAndIsIdempotent: a source with 25 rows (two
// full blocks and a tail) is sealed, then imported. Every row arrives at the
// same position with the same _by. A second call installs nothing. A caller
// that expects fewer rows than the source holds is refused.
func TestImportNamespaceCopiesRowsAndIsIdempotent(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	ctx := context.Background()
	source := bootEngine(t, quiet)
	const rows = 25
	for i := 0; i < rows; i++ {
		rec := types.Record{"i": int64(i), "_by": "user-" + string(rune('a'+i%3))}
		if _, err := source.Append(ctx, ns, []types.Record{rec}); err != nil {
			t.Fatal(err)
		}
	}

	last, err := source.SealTail(ctx, ns)
	if err != nil || last != rows {
		t.Fatalf("seal: head %d, err %v", last, err)
	}

	addr := serveSourceFeed(t, source, quiet)
	target := bootEngine(t, quiet)
	boot := &BlockBootstrap{Engine: target}

	// The source took writes after prepare: refused, and nothing installed.
	if _, err := boot.ImportNamespace(ctx, addr, ns, rows-1); !errors.Is(err, ErrSourceAhead) {
		t.Fatalf("err = %v, want ErrSourceAhead", err)
	}

	if blocks, _ := target.SealedBlocks(ctx, ns); len(blocks) != 0 {
		t.Fatalf("a refused import installed %d blocks", len(blocks))
	}

	head, err := boot.ImportNamespace(ctx, addr, ns, rows)
	if err != nil || head != rows {
		t.Fatalf("import: head %d, err %v; want %d", head, err, rows)
	}

	want, err := source.Read(ctx, ns, 0, rows)
	if err != nil {
		t.Fatal(err)
	}

	got, err := target.Read(ctx, ns, 0, rows)
	if err != nil {
		t.Fatal(err)
	}

	if len(got.Records) != rows {
		t.Fatalf("target rows = %d, want %d", len(got.Records), rows)
	}

	for i := range want.Records {
		if got.Records[i]["i"] != want.Records[i]["i"] || got.Records[i]["_by"] != want.Records[i]["_by"] {
			t.Fatalf("row %d = %v, want %v", i, got.Records[i], want.Records[i])
		}
	}

	before, _ := target.SealedBlocks(ctx, ns)
	again, err := boot.ImportNamespace(ctx, addr, ns, rows)
	if err != nil || again != rows {
		t.Fatalf("second import: head %d, err %v", again, err)
	}

	after, _ := target.SealedBlocks(ctx, ns)
	if len(after) != len(before) {
		t.Fatalf("second import changed the block count: %d -> %d", len(before), len(after))
	}
}
