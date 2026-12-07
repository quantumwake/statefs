package access

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// serveFeed serves srv over an in-memory listener and answers a FeedSource
// whose Dial reaches it, plus a count of the dials it made.
func serveFeed(t *testing.T, srv replicafeedpb.ReplicaFeedServer) (*FeedSource, *atomic.Int32) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	dials := &atomic.Int32{}
	fs := &FeedSource{Dial: func(context.Context, string) (*grpc.ClientConn, error) {
		dials.Add(1)
		return grpc.NewClient("passthrough:///bufnet",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
			grpc.WithTransportCredentials(insecure.NewCredentials()))
	}}
	return fs, dials
}

// sealedEngine is a WAL engine holding rows [0, rows) of ns, sealed into
// blocks of 10 rows.
func sealedEngine(t *testing.T, ns string, rows int) *engine.Engine {
	t.Helper()
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10
	cfg.SegmentMaxAge = 0

	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	e, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })

	ctx := context.Background()
	for i := 0; i < rows; i += 10 {
		recs := make([]types.Record, 10)
		for j := range recs {
			recs[j] = types.Record{"i": int64(i + j)}
		}

		if _, err := e.Append(ctx, ns, recs); err != nil {
			t.Fatal(err)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		blocks, err := e.SealedBlocks(ctx, ns)
		if err == nil && len(blocks) == rows/10 {
			return e
		}

		if time.Now().After(deadline) {
			t.Fatalf("history did not seal into %d blocks (err %v)", rows/10, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestFeedSource_AgainstARealFeed: the v1 BlockSource against a member's
// real replica feed. The manifest names every sealed block and the
// watermark past them; each fetched block is the member's file byte for
// byte; one connection serves every call.
func TestFeedSource_AgainstARealFeed(t *testing.T) {
	const ns = "feed-ns"
	ctx := context.Background()
	e := sealedEngine(t, ns, 30)
	fs, dials := serveFeed(t, replication.NewFeedServer(e, replication.ServerOptions{}, slog.New(slog.NewTextHandler(io.Discard, nil))))
	m := Member{ID: "m-0", GRPCAddr: "member-0:9001"}

	mf, err := fs.Manifest(ctx, m, ns)
	if err != nil {
		t.Fatal(err)
	}

	if len(mf.Blocks) != 3 || mf.Watermark != 30 {
		t.Fatalf("manifest = %d blocks, watermark %d; want 3 blocks, watermark 30", len(mf.Blocks), mf.Watermark)
	}

	dir := t.TempDir()
	for _, ref := range mf.Blocks {
		dest := filepath.Join(dir, ref.ID+".parquet")
		if err := fs.FetchBlock(ctx, m, ns, ref, dest); err != nil {
			t.Fatalf("fetch %s: %v", ref.ID, err)
		}

		got, _ := os.ReadFile(dest)
		want, _, err := e.ReadBlockFile(ctx, ns, ref.ID)
		if err != nil {
			t.Fatal(err)
		}

		if !bytes.Equal(got, want) {
			t.Fatalf("block %s: fetched %d bytes, the member holds %d different ones", ref.ID, len(got), len(want))
		}
	}

	if n := dials.Load(); n != 1 {
		t.Fatalf("%d dials for one member; the connection must be cached", n)
	}

	// An unknown block is NotFound, and leaves neither the file nor a temp.
	dest := filepath.Join(dir, "missing.parquet")
	err = fs.FetchBlock(ctx, m, ns, BlockRef{ID: "no-such-block"}, dest)
	if status.Code(errors.Unwrap(err)) != codes.NotFound && status.Code(err) != codes.NotFound {
		t.Fatalf("unknown block: %v, want NotFound", err)
	}

	assertOnlyBlocks(t, dir, 3)
}

// TestFeedSource_ThroughTheLayer: OpenView over the real feed binds the
// fetched files, in position order, and a second view fetches nothing.
func TestFeedSource_ThroughTheLayer(t *testing.T) {
	const ns = "layer-ns"
	e := sealedEngine(t, ns, 20)
	fs, _ := serveFeed(t, replication.NewFeedServer(e, replication.ServerOptions{}, slog.New(slog.NewTextHandler(io.Discard, nil))))

	l, err := New(t.TempDir(), 1, fixedPlacement{m: Member{ID: "m-0", GRPCAddr: "x"}}, fs, fakeTail{head: 20})
	if err != nil {
		t.Fatal(err)
	}

	v, err := l.OpenView(context.Background(), ns, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()

	if len(v.BlockFiles) != 2 || v.Blocks[0].RowStart != 0 || v.Blocks[1].RowStart != 10 {
		t.Fatalf("view = %d files, refs %+v; want 2 in position order", len(v.BlockFiles), v.Blocks)
	}

	if v.TailFile != "" || v.AsOfHead != 20 {
		t.Fatalf("tail %q head %d; want no tail at head 20", v.TailFile, v.AsOfHead)
	}

	for i, f := range v.BlockFiles {
		got, _ := os.ReadFile(f)
		want, _, _ := e.ReadBlockFile(context.Background(), ns, v.Blocks[i].ID)
		if !bytes.Equal(got, want) {
			t.Fatalf("bound file %d differs from the member's block", i)
		}
	}
}

// chunkedFeed serves FetchBlock as scripted chunks, then an optional error.
type chunkedFeed struct {
	replicafeedpb.UnimplementedReplicaFeedServer
	chunks [][]byte
	failAt error
}

func (c *chunkedFeed) FetchBlock(_ *replicafeedpb.FetchBlockRequest, stream replicafeedpb.ReplicaFeed_FetchBlockServer) error {
	for _, ch := range c.chunks {
		if err := stream.Send(&replicafeedpb.BlockChunk{Data: ch}); err != nil {
			return err
		}
	}

	return c.failAt
}

// TestFeedSource_ChunksJoinInOrder: a block streamed in several chunks is
// written as their concatenation.
func TestFeedSource_ChunksJoinInOrder(t *testing.T) {
	fs, _ := serveFeed(t, &chunkedFeed{chunks: [][]byte{[]byte("PAR1"), []byte("-middle-"), []byte("PAR1")}})
	dest := filepath.Join(t.TempDir(), "b.parquet")

	if err := fs.FetchBlock(context.Background(), Member{GRPCAddr: "x"}, "ns", BlockRef{ID: "b"}, dest); err != nil {
		t.Fatal(err)
	}

	if got, _ := os.ReadFile(dest); string(got) != "PAR1-middle-PAR1" {
		t.Fatalf("wrote %q", got)
	}
}

// TestFeedSource_BrokenStreamLeavesNoFile: "a present file is a complete
// file". A stream that fails part-way must leave neither the destination
// nor its temp file: a later view would otherwise bind half a block.
func TestFeedSource_BrokenStreamLeavesNoFile(t *testing.T) {
	fs, _ := serveFeed(t, &chunkedFeed{
		chunks: [][]byte{[]byte("PAR1-first-half")},
		failAt: status.Error(codes.Unavailable, "member went away"),
	})
	dir := t.TempDir()

	err := fs.FetchBlock(context.Background(), Member{GRPCAddr: "x"}, "ns", BlockRef{ID: "b"}, filepath.Join(dir, "b.parquet"))
	if err == nil || !strings.Contains(err.Error(), "fetch stream") {
		t.Fatalf("broken stream answered %v", err)
	}

	assertOnlyBlocks(t, dir, 0)
}

// TestFeedSource_DialAndManifestErrors: a dial that fails, and a member
// that refuses the manifest, both answer errors and no manifest.
func TestFeedSource_DialAndManifestErrors(t *testing.T) {
	ctx := context.Background()
	refused := &FeedSource{Dial: func(context.Context, string) (*grpc.ClientConn, error) {
		return nil, errors.New("no route to member")
	}}

	if _, err := refused.Manifest(ctx, Member{GRPCAddr: "x"}, "ns"); err == nil || !strings.Contains(err.Error(), "no route") {
		t.Fatalf("dial error answered %v", err)
	}

	if err := refused.FetchBlock(ctx, Member{GRPCAddr: "x"}, "ns", BlockRef{ID: "b"}, filepath.Join(t.TempDir(), "b")); err == nil {
		t.Fatal("fetch over a failed dial succeeded")
	}

	// The unimplemented server refuses SnapshotManifest.
	fs, _ := serveFeed(t, &chunkedFeed{})
	if mf, err := fs.Manifest(ctx, Member{GRPCAddr: "x"}, "ns"); status.Code(err) != codes.Unimplemented || len(mf.Blocks) != 0 {
		t.Fatalf("refused manifest answered %+v, %v", mf, err)
	}
}

func TestFileDir(t *testing.T) {
	for in, want := range map[string]string{
		"/cache/ns/b.parquet": "/cache/ns",
		"rel/b.parquet":       "rel",
		"b.parquet":           ".",
		"/b":                  "",
	} {
		if got := fileDir(in); got != want {
			t.Fatalf("fileDir(%q) = %q, want %q", in, got, want)
		}
	}
}

// assertOnlyBlocks fails unless dir holds exactly n files, none a fetch
// temp.
func assertOnlyBlocks(t *testing.T, dir string, n int) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".fetch-") {
			t.Fatalf("fetch temp %s left behind", e.Name())
		}
	}

	if len(entries) != n {
		t.Fatalf("%d files in %s, want %d", len(entries), dir, n)
	}
}
