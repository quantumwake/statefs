package node

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	"google.golang.org/grpc"

	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// lyingFeed answers a manifest for one namespace with a block of another,
// and fails the test if the joiner then asks for that block's bytes.
type lyingFeed struct {
	replicafeedpb.ReplicaFeedClient
	t *testing.T
}

func (f lyingFeed) SnapshotManifest(_ context.Context, in *replicafeedpb.SnapshotManifestRequest, _ ...grpc.CallOption) (*replicafeedpb.SnapshotManifestResponse, error) {
	return &replicafeedpb.SnapshotManifestResponse{
		Watermark: 10,
		Blocks: []*replicafeedpb.BlockMeta{{
			Id: "0f6d9a2e-1b3c-4d5e-8f90-abcdef123456", Namespace: "other-tenant-ns",
			Path: "other-tenant-ns/blocks/x.parquet", RowStart: 0, RowEnd: 9, RowCount: 10,
		}},
	}, nil
}

func (f lyingFeed) FetchBlock(context.Context, *replicafeedpb.FetchBlockRequest, ...grpc.CallOption) (grpc.ServerStreamingClient[replicafeedpb.BlockChunk], error) {
	f.t.Fatal("a block of another namespace was fetched")
	return nil, nil
}

// The joiner asked the feed for ONE namespace's manifest: a block claiming
// another namespace is refused before a byte is fetched or installed.
func TestBootstrapRefusesABlockOfAnotherNamespace(t *testing.T) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	joiner := bootEngine(t, quiet)
	b := &BlockBootstrap{Engine: joiner}
	ctx := context.Background()

	n, err := b.bootstrapNamespace(ctx, lyingFeed{t: t}, "ns1", joiner.DeleteToken("ns1"))
	if err == nil || !strings.Contains(err.Error(), "other-tenant-ns") {
		t.Fatalf("err = %v, want a refusal naming the foreign namespace", err)
	}
	if n != 0 {
		t.Fatalf("installed %d blocks", n)
	}

	blocks, err := joiner.SealedBlocks(ctx, "other-tenant-ns")
	if err != nil {
		t.Fatal(err)
	}
	if len(blocks) != 0 {
		t.Fatalf("the foreign block was installed: %d blocks", len(blocks))
	}
}
