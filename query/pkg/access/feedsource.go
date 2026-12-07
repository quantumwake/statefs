package access

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// FeedSource is the v1 BlockSource: manifest + verbatim block bytes over
// the member's replica-feed gRPC (the P10 bootstrap RPCs, reused — no new
// wire format). Connections are cached per address.
type FeedSource struct {
	// Dial overrides the connection factory (tests use a bufconn dialer).
	Dial func(ctx context.Context, addr string) (*grpc.ClientConn, error)

	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
}

func (f *FeedSource) conn(ctx context.Context, addr string) (*grpc.ClientConn, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conns == nil {
		f.conns = map[string]*grpc.ClientConn{}
	}

	if c, ok := f.conns[addr]; ok {
		return c, nil
	}

	dial := f.Dial
	if dial == nil {
		dial = func(_ context.Context, a string) (*grpc.ClientConn, error) {
			opts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, replication.DialOptions()...)
			return grpc.NewClient(a, opts...)
		}
	}

	c, err := dial(ctx, addr)
	if err != nil {
		return nil, err
	}

	f.conns[addr] = c
	return c, nil
}

// Manifest implements BlockSource.
func (f *FeedSource) Manifest(ctx context.Context, m Member, ns string) (Manifest, error) {
	c, err := f.conn(ctx, m.GRPCAddr)
	if err != nil {
		return Manifest{}, err
	}

	feed := replicafeedpb.NewReplicaFeedClient(c)
	resp, err := feed.SnapshotManifest(ctx, &replicafeedpb.SnapshotManifestRequest{Namespace: ns})
	if err != nil {
		return Manifest{}, err
	}

	out := Manifest{Watermark: resp.Watermark}
	for _, b := range resp.Blocks {
		out.Blocks = append(out.Blocks, BlockRef{ID: b.Id, RowStart: b.RowStart, RowEnd: b.RowEnd})
	}

	return out, nil
}

// FetchBlock implements BlockSource: stream → temp file → atomic rename.
func (f *FeedSource) FetchBlock(ctx context.Context, m Member, ns string, ref BlockRef, destPath string) error {
	c, err := f.conn(ctx, m.GRPCAddr)
	if err != nil {
		return err
	}

	feed := replicafeedpb.NewReplicaFeedClient(c)
	stream, err := feed.FetchBlock(ctx, &replicafeedpb.FetchBlockRequest{Namespace: ns, Id: ref.ID})
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(fileDir(destPath), ".fetch-*")
	if err != nil {
		return err
	}

	defer os.Remove(tmp.Name())
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			tmp.Close()
			return fmt.Errorf("fetch stream: %w", err)
		}

		if _, err := tmp.Write(chunk.Data); err != nil {
			tmp.Close()
			return err
		}
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), destPath)
}

func fileDir(p string) string {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] == '/' {
			return p[:i]
		}
	}

	return "."
}
