package node

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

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

// blockIDs lists the namespace's sealed block ids in order, as one string.
func blockIDs(t *testing.T, e *engine.Engine) string {
	t.Helper()

	blocks, err := e.SealedBlocks(context.Background(), ns)
	if err != nil {
		t.Fatal(err)
	}

	ids := ""
	for _, b := range blocks {
		ids += b.ID + ","
	}

	return ids
}

// TestCompactionSkipsATransferNamespace: the premise first (a plain
// namespace of six blocks does merge). Then (i) a finished import is not
// merged on the target, so the same import again answers the same head and
// installs nothing; (ii) a partial target with a frozen source: the source is
// not merged either, and the resume completes. After release both compact.
func TestCompactionSkipsATransferNamespace(t *testing.T) {
	quiet := quietLogger()
	ctx := context.Background()

	control := bootEngine(t, quiet)
	fillSealed(t, control, 60, "c", false)
	before := blockIDs(t, control)
	if err := control.Compact(ctx, ns); err != nil {
		t.Fatal(err)
	}

	if blockIDs(t, control) == before {
		t.Fatal("the premise failed: compaction did not merge six blocks")
	}

	source := bootEngine(t, quiet)
	head := fillSealed(t, source, 60, "src", true)
	addr := serveSourceFeed(t, source, quiet)

	// (ii) a partial target: the first block only. The frozen source is not merged.
	srcBefore := blockIDs(t, source)
	if err := source.Compact(ctx, ns); err != nil {
		t.Fatal(err)
	}

	if blockIDs(t, source) != srcBefore {
		t.Fatal("compaction merged a frozen source")
	}

	target := bootEngine(t, quiet)
	blocks, _ := source.SealedBlocks(ctx, ns)
	data, meta, err := source.ReadBlockFile(ctx, ns, blocks[0].ID)
	if err != nil {
		t.Fatal(err)
	}

	if err := target.InstallBlock(ctx, meta, data); err != nil {
		t.Fatal(err)
	}

	boot := &BlockBootstrap{Engine: target}
	if got, err := boot.ImportNamespace(ctx, addr, ns, head); err != nil || got != head {
		t.Fatalf("resume: head %d err %v", got, err)
	}

	// (i) the finished import is not merged; the same import answers again.
	done := blockIDs(t, target)
	if err := target.Compact(ctx, ns); err != nil {
		t.Fatal(err)
	}

	if blockIDs(t, target) != done {
		t.Fatal("compaction merged an import target")
	}

	if got, err := boot.ImportNamespace(ctx, addr, ns, head); err != nil || got != head {
		t.Fatalf("second import: head %d err %v", got, err)
	}

	// After release, compaction works again on both.
	source.ReleaseTransfer(ns)
	target.ReleaseTransfer(ns)
	for name, e := range map[string]*engine.Engine{"source": source, "target": target} {
		prev := blockIDs(t, e)
		if err := e.Compact(ctx, ns); err != nil {
			t.Fatal(err)
		}

		if blockIDs(t, e) == prev {
			t.Fatalf("compaction stayed off on the %s after release", name)
		}
	}
}

// A compaction pass that passed the transfer check and then waited at the
// gate (behind a follower's fetch or an import) must not merge a namespace
// that a transfer marked while it waited: Compact checks the mark again
// behind the gate. Both sides: the source frozen by SealTail, the target
// marked by MarkImporting.
func TestCompactionWaitingAtTheGateSeesALateMark(t *testing.T) {
	quiet := quietLogger()
	ctx := context.Background()

	for _, side := range []string{"source", "target"} {
		e := bootEngine(t, quiet)
		fillSealed(t, e, 60, side, false)
		before := blockIDs(t, e)

		resume := e.PauseCompaction()
		passed := make(chan error, 1)
		go func() { passed <- e.Compact(ctx, ns) }()
		time.Sleep(150 * time.Millisecond) // the pass is past the first check, waiting at the gate

		if side == "source" {
			if _, err := e.SealTail(ctx, ns, true); err != nil {
				t.Fatal(err)
			}
		} else {
			e.MarkImporting(ns)
		}

		resume()
		if err := <-passed; err != nil {
			t.Fatal(err)
		}

		if blockIDs(t, e) != before {
			t.Fatalf("%s: a pass that waited at the gate merged a namespace marked while it waited", side)
		}
	}
}
