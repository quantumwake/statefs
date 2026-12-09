// BlockBootstrap — the P10 Bootstrapper: re-seed from the leader's sealed
// BLOCK FILES, not by re-reading rows. The feed only ever holds the WAL
// tail; everything older lives in immutable blocks — so a joiner (fresh
// member, wiped volume, discarded fork) fetches those files verbatim,
// lands at the snapshot watermark, and lets the ordinary follow loop
// stream the rest. Transferred blocks keep their ORIGINAL identity (id,
// row range): the copy is bit-for-bit the leader's history. The file's
// path on this member is the engine's own for that id, never the one the
// feed named.
package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// BlockBootstrap fetches sealed blocks over the leader's feed endpoint
// (the same gRPC address the follow loop subscribes to). It is the
// DEFAULT Bootstrapper: a Config with Bootstrap nil gets one wired to the
// node's engine automatically.
type BlockBootstrap struct {
	// Engine is the LOCAL engine blocks are installed into.
	Engine *engine.Engine

	// Skip, when set, names namespaces a pass must not install
	// (RFC-0029 I-5): one in the member's pending-delete set is being
	// deleted, and the leader's digest still lists it until its own copy
	// is gone. nil skips nothing.
	Skip func(namespace string) bool

	lastInstalled atomic.Int64
}

// Bootstrap pulls every namespace where the leader's sealed history runs
// past our head: manifest → fetch missing blocks → install. Idempotent
// and resumable — blocks already held are skipped, and an interrupted run
// simply continues on the next attempt. New seals happening mid-transfer
// are fine: the follow loop's next handshake either subscribes (caught
// up into retained WAL) or lands back here with a further watermark.
func (b *BlockBootstrap) Bootstrap(ctx context.Context, primary cluster.Instance) error {
	// Compaction stays off while blocks are being installed (the P10
	// compaction-pause lock): a merge mid-bootstrap would tombstone blocks
	// the manifest snapshot still names.
	resume := b.Engine.PauseCompaction()
	defer resume()

	// Bound a single pass; the caller retries on its own cadence.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	// Dial the leader's feed endpoint (same address the subscriber uses).
	// The manifest/block RPCs are unbounded by row size (SR-7 is about
	// AppendBatch), but this is still a feed dial: replication.DialOptions
	// applies uniformly so no feed dial site drifts from the others.
	dialOpts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, replication.DialOptions()...)
	conn, err := grpc.NewClient(primary.GRPCAddr, dialOpts...)
	if err != nil {
		return fmt.Errorf("bootstrap dial %s: %w", primary.GRPCAddr, err)
	}
	defer conn.Close()

	feed := replicafeedpb.NewReplicaFeedClient(conn)

	// Discover the leader's namespaces (the same digest the follower polls).
	digest, err := feed.Namespaces(ctx, &replicafeedpb.NamespacesRequest{})
	if err != nil {
		return fmt.Errorf("bootstrap digest: %w", err)
	}

	installed := 0
	for _, ns := range digest.Namespaces {
		// The delete token BEFORE the skip check (RFC-0029 C3 step 9): the
		// guard goes up before a pending delete runs, so a check that missed
		// the guard was made before that delete began, and the token then
		// refuses every install of this pass that would land after it.
		token := b.Engine.DeleteToken(ns.Namespace)
		if b.Skip != nil && b.Skip(ns.Namespace) {
			continue
		}

		n, err := b.bootstrapNamespace(ctx, feed, ns.Namespace, token)
		if err != nil {
			return err
		}
		installed += n
	}

	b.lastInstalled.Store(int64(installed))
	return nil
}

// LastInstalled answers how many blocks the last pass installed: zero means
// the leader named nothing this member lacked, which the follow loop treats
// as "wait before asking again" rather than a reason to ask at once.
func (b *BlockBootstrap) LastInstalled() int64 { return b.lastInstalled.Load() }

// bootstrapNamespace transfers ONE namespace's missing sealed blocks and
// answers how many it installed. token is the namespace's delete token
// from before the skip check.
func (b *BlockBootstrap) bootstrapNamespace(ctx context.Context, feed replicafeedpb.ReplicaFeedClient, namespace string, token uint64) (int, error) {
	// What does the leader's sealed history look like right now?
	manifest, err := feed.SnapshotManifest(ctx, &replicafeedpb.SnapshotManifestRequest{Namespace: namespace})
	if err != nil {
		return 0, fmt.Errorf("bootstrap manifest %s: %w", namespace, err)
	}

	// Nothing sealed, or we already cover the watermark — the WAL tail is
	// the follow loop's job, not ours.
	head, err := b.Engine.Head(ctx, namespace)
	if err != nil {
		return 0, fmt.Errorf("bootstrap head %s: %w", namespace, err)
	}

	if len(manifest.Blocks) == 0 || head >= manifest.Watermark {
		return 0, nil
	}

	// Fetch and install every block past our head. Blocks at or below the
	// head are already part of our readable history (resume case).
	installed := 0
	for _, meta := range manifest.Blocks {
		if meta.RowEnd < head {
			continue
		}

		// The manifest was asked for ONE namespace; a block claiming another
		// is refused before a byte is fetched. The feed is unauthenticated on
		// the cluster network, so its answer is checked, never trusted.
		if meta.Namespace != namespace {
			return installed, fmt.Errorf("bootstrap %s: the feed offered a block of namespace %q", namespace, meta.Namespace)
		}

		data, err := fetchBlock(ctx, feed, meta)
		if err != nil {
			return installed, err
		}

		// Reassemble the leader's manifest row: its identity and row range
		// verbatim. Its path is a hint only; the engine installs the block
		// under its own path for the id (InstallBlockSince).
		install := &types.Block{
			ID:        meta.Id,
			Namespace: meta.Namespace,
			Path:      meta.Path,
			RowStart:  meta.RowStart,
			RowEnd:    meta.RowEnd,
			RowCount:  int(meta.RowCount),
			CreatedAt: time.Now().UTC(),
		}
		err = b.Engine.InstallBlockSince(ctx, token, install, data)
		if errors.Is(err, engine.ErrNamespaceDeleted) {
			// A delete began after this namespace's skip check (RFC-0029 C3
			// step 9): the engine discarded the block, and every later one
			// would be discarded too. Carry on with the next namespace; a
			// namespace this member should hold again is re-seeded by the
			// next pass, with a fresh token.
			return installed, nil
		}
		if err != nil {
			return installed, err
		}
		installed++
	}

	return installed, nil
}

// fetchBlock drains one block's chunk stream into memory.
func fetchBlock(ctx context.Context, feed replicafeedpb.ReplicaFeedClient, meta *replicafeedpb.BlockMeta) ([]byte, error) {
	stream, err := feed.FetchBlock(ctx, &replicafeedpb.FetchBlockRequest{Namespace: meta.Namespace, Id: meta.Id})
	if err != nil {
		return nil, fmt.Errorf("bootstrap fetch %s/%s: %w", meta.Namespace, meta.Id, err)
	}

	var data []byte
	for {
		chunk, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, fmt.Errorf("bootstrap fetch %s/%s: %w", meta.Namespace, meta.Id, err)
		}

		data = append(data, chunk.Data...)
	}

	return data, nil
}
