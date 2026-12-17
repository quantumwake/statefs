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

	last, err := source.SealTail(ctx, ns, false)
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

// fillSealed appends n rows tagged tag and seals them; answers the head.
func fillSealed(t *testing.T, e *engine.Engine, n int, tag string, freeze bool) int64 {
	t.Helper()

	ctx := context.Background()
	for i := 0; i < n; i++ {
		if _, err := e.Append(ctx, ns, []types.Record{{"i": int64(i), "tag": tag}}); err != nil {
			t.Fatal(err)
		}
	}

	head, err := e.SealTail(ctx, ns, freeze)
	if err != nil {
		t.Fatal(err)
	}

	return head
}

// TestImportRefusesALateAppend: the source is frozen by prepare. An append
// that arrives after it is refused, so the source head stays at the head
// that prepare answered and the import is not a partial copy.
func TestImportRefusesALateAppend(t *testing.T) {
	quiet := quietLogger()
	ctx := context.Background()
	source := bootEngine(t, quiet)
	head := fillSealed(t, source, 25, "s", true)
	if _, err := source.Append(ctx, ns, []types.Record{{"i": int64(99)}}); !errors.Is(err, engine.ErrNamespaceFrozen) {
		t.Fatalf("late append: %v, want ErrNamespaceFrozen", err)
	}

	target := bootEngine(t, quiet)
	got, err := (&BlockBootstrap{Engine: target}).ImportNamespace(ctx, serveSourceFeed(t, source, quiet), ns, head)
	if err != nil || got != head {
		t.Fatalf("import: head %d err %v", got, err)
	}

	if sh, _ := source.Head(ctx, ns); sh != head {
		t.Fatalf("source head %d, want %d", sh, head)
	}
}

// TestImportRefusesATargetThatHoldsOtherData: the three experiments of the
// review, and a resume that still works.
func TestImportRefusesATargetThatHoldsOtherData(t *testing.T) {
	quiet := quietLogger()
	ctx := context.Background()
	source := bootEngine(t, quiet)
	head := fillSealed(t, source, 25, "src", true)
	addr := serveSourceFeed(t, source, quiet)

	cases := map[string]int{
		"own sealed rows":      25, // the old code answered done with nothing installed
		"mixed history":        15,
		"rows only in the WAL": 8,
	}
	for name, rows := range cases {
		target := bootEngine(t, quiet)
		for i := 0; i < rows; i++ {
			if _, err := target.Append(ctx, ns, []types.Record{{"i": int64(i), "tag": "own"}}); err != nil {
				t.Fatal(err)
			}
		}

		if name == "own sealed rows" || name == "mixed history" {
			if _, err := target.SealTail(ctx, ns, false); err != nil {
				t.Fatal(err)
			}
		}

		_, err := (&BlockBootstrap{Engine: target}).ImportNamespace(ctx, addr, ns, head)
		if !errors.Is(err, ErrTargetHoldsOtherData) {
			t.Fatalf("%s: err = %v, want ErrTargetHoldsOtherData", name, err)
		}

		if h, _ := target.Head(ctx, ns); h != int64(rows) {
			t.Fatalf("%s: the refused import changed the target head to %d", name, h)
		}
	}

	// Resume: the target holds the source's first block only (same id, same
	// range). The import finishes the copy.
	target := bootEngine(t, quiet)
	blocks, _ := source.SealedBlocks(ctx, ns)
	data, meta, err := source.ReadBlockFile(ctx, ns, blocks[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := target.InstallBlock(ctx, meta, data); err != nil {
		t.Fatal(err)
	}

	got, err := (&BlockBootstrap{Engine: target}).ImportNamespace(ctx, addr, ns, head)
	if err != nil || got != head {
		t.Fatalf("resume: head %d err %v, want %d", got, err, head)
	}
}

// gapFeed drops the middle block from the manifest.
type gapFeed struct {
	replicafeedpb.ReplicaFeedClient
}

func (f gapFeed) SnapshotManifest(ctx context.Context, in *replicafeedpb.SnapshotManifestRequest, o ...grpc.CallOption) (*replicafeedpb.SnapshotManifestResponse, error) {
	m, err := f.ReplicaFeedClient.SnapshotManifest(ctx, in, o...)
	if err != nil {
		return nil, err
	}

	m.Blocks = append(m.Blocks[:1:1], m.Blocks[2:]...)
	return m, nil
}

func (f gapFeed) FetchBlock(context.Context, *replicafeedpb.FetchBlockRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[replicafeedpb.BlockChunk], error) {
	panic("a block was fetched from a manifest with a gap")
}

// TestImportRefusesASourceManifestWithAGap: nothing is fetched.
func TestImportRefusesASourceManifestWithAGap(t *testing.T) {
	quiet := quietLogger()
	ctx := context.Background()
	source := bootEngine(t, quiet)
	fillSealed(t, source, 30, "src", false)

	conn, err := dialFeed(serveSourceFeed(t, source, quiet))
	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()
	target := bootEngine(t, quiet)
	b := &BlockBootstrap{Engine: target}
	feed := gapFeed{replicafeedpb.NewReplicaFeedClient(conn)}
	_, err = b.bootstrapNamespaceTo(ctx, feed, ns, target.DeleteToken(ns), &importCheck{head: 30})
	if !errors.Is(err, ErrSourceBlocksNotContiguous) {
		t.Fatalf("err = %v, want ErrSourceBlocksNotContiguous", err)
	}
}

// TestImportGuards: a second import of one namespace is refused while the
// first runs, and a namespace being deleted is an error, not a quiet skip.
func TestImportGuards(t *testing.T) {
	quiet := quietLogger()
	ctx := context.Background()
	target := bootEngine(t, quiet)

	importing.Store(importKey{target, ns}, struct{}{})
	_, err := (&BlockBootstrap{Engine: target}).ImportNamespace(ctx, "127.0.0.1:1", ns, 0)
	importing.Delete(importKey{target, ns})
	if !errors.Is(err, ErrImportRunning) {
		t.Fatalf("err = %v, want ErrImportRunning", err)
	}

	skip := &BlockBootstrap{Engine: target, Skip: func(string) bool { return true }}
	if _, err := skip.ImportNamespace(ctx, "127.0.0.1:1", ns, 0); !errors.Is(err, engine.ErrNamespaceDeleted) {
		t.Fatalf("err = %v, want ErrNamespaceDeleted", err)
	}
}
