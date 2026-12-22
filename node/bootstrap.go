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
	"sync"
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

// Bootstrap pulls every namespace where the leader's sealed history has rows
// that we do not: manifest → fetch the blocks with them → install. Idempotent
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

	conn, err := dialFeed(primary.GRPCAddr)
	if err != nil {
		return err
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
		if errors.Is(err, engine.ErrWALDamaged) {
			continue // it waits for an operator; the feed logs it. The others go on.
		}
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

// dialFeed dials a leader's feed endpoint (the address the subscriber uses).
// The manifest/block RPCs are unbounded by row size (SR-7 is about
// AppendBatch), but this is still a feed dial: replication.DialOptions
// applies uniformly so no feed dial site drifts from the others. Bootstrap
// and ImportNamespace share it for that reason.
func dialFeed(addr string) (*grpc.ClientConn, error) {
	dialOpts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, replication.DialOptions()...)
	conn, err := grpc.NewClient(addr, dialOpts...)
	if err != nil {
		return nil, fmt.Errorf("bootstrap dial %s: %w", addr, err)
	}

	return conn, nil
}

// ErrSourceAhead means the source's sealed history runs past the head the
// caller expected: the source took writes after the prepare step, so the
// copy would not be the rows the caller asked for (RFC-0036 §5.2).
var ErrSourceAhead = errors.New("node: the source namespace has rows past the expected head")

// ErrTargetHoldsOtherData means this member already holds rows of the
// namespace that are not the source's: a block the source does not list (or
// lists with another row range), or rows that are only in the WAL. An import
// would skip, mix or drop them, so it refuses.
var ErrTargetHoldsOtherData = errors.New("node: the target already holds other data for this namespace")

// ErrImportRunning means another import of the same namespace runs on this
// member.
var ErrImportRunning = errors.New("node: an import of this namespace runs")

// ErrSourceBlocksNotContiguous means the source's block list has a gap or an
// overlap, so a copy would lose or double rows.
var ErrSourceBlocksNotContiguous = errors.New("node: the source's blocks are not contiguous")

// importing holds the (engine, namespace) pairs with an import in flight.
type importKey struct {
	eng       *engine.Engine
	namespace string
}

var importing sync.Map

// importCheck makes bootstrapNamespaceTo behave as an import: refuse a
// source above head, refuse a target that holds other data, check the
// source's blocks are contiguous, and report a delete as an error.
type importCheck struct {
	head int64
}

// ImportNamespace copies ONE namespace's sealed blocks from a source
// leader's feed address and answers the new head (RFC-0036 §5.2, step "import").
//
// WHY it is here: a move copies the history into the new group's leader with
// the two calls a new member uses (SnapshotManifest, FetchBlock), so it
// reuses bootstrapNamespace and does not copy it. The followers of this
// member's group get the blocks as today, through their normal bootstrap
// from this leader.
//
// head is the head the source answered at prepare. The call refuses, before
// it installs anything, when:
//   - the source's watermark is above head (ErrSourceAhead: it took writes);
//   - the source's blocks have a gap or an overlap;
//   - this member holds other data for the namespace (ErrTargetHoldsOtherData).
//
// A target that holds only blocks the source also lists (same id, same row
// range) is a resume: blocks already held are skipped, so a second call
// installs nothing. A namespace being deleted here is an error
// (engine.ErrNamespaceDeleted), unlike Bootstrap, which moves on. Two imports
// of one namespace do not run together (ErrImportRunning). The namespace need
// not be pinned to this member's group; the directory switches the owner later.
func (b *BlockBootstrap) ImportNamespace(ctx context.Context, sourceAddr, namespace string, head int64) (int64, error) {
	if err := engine.ValidateNamespace(namespace); err != nil {
		return 0, err
	}

	key := importKey{b.Engine, namespace}
	if _, running := importing.LoadOrStore(key, struct{}{}); running {
		return 0, ErrImportRunning
	}
	defer importing.Delete(key)

	// The delete token BEFORE the skip check, as Bootstrap does.
	token := b.Engine.DeleteToken(namespace)
	if b.Skip != nil && b.Skip(namespace) {
		return 0, fmt.Errorf("import %s: %w", namespace, engine.ErrNamespaceDeleted)
	}

	// Before any install, and kept after the call returns: compaction on this
	// namespace stays off until the release route (see Engine.transferHeld).
	b.Engine.MarkImporting(namespace)

	resume := b.Engine.PauseCompaction()
	defer resume()

	conn, err := dialFeed(sourceAddr)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	feed := replicafeedpb.NewReplicaFeedClient(conn)
	if _, err := b.bootstrapNamespaceTo(ctx, feed, namespace, token, &importCheck{head: head}); err != nil {
		return 0, err
	}

	return b.Engine.Head(ctx, namespace)
}

// checkTargetMatches refuses a target that holds anything but a prefix of the
// source's history: every block it holds must be in the manifest with the
// same id and row range, and it must have no rows only in the WAL.
func (b *BlockBootstrap) checkTargetMatches(ctx context.Context, namespace string, manifest *replicafeedpb.SnapshotManifestResponse) error {
	held, err := b.Engine.SealedBlocks(ctx, namespace)
	if err != nil {
		return fmt.Errorf("import %s: %w", namespace, err)
	}

	offered := make(map[string]*replicafeedpb.BlockMeta, len(manifest.Blocks))
	for _, meta := range manifest.Blocks {
		offered[meta.Id] = meta
	}

	var sealed int64
	for _, block := range held {
		meta, ok := offered[block.ID]
		if !ok || meta.RowStart != block.RowStart || meta.RowEnd != block.RowEnd {
			return fmt.Errorf("%w: block %s is not in the source", ErrTargetHoldsOtherData, block.ID)
		}

		sealed = max(sealed, block.RowEnd+1)
	}

	head, err := b.Engine.Head(ctx, namespace)
	if err != nil {
		return fmt.Errorf("import %s: %w", namespace, err)
	}

	if head != sealed {
		return fmt.Errorf("%w: %d rows are only in the WAL", ErrTargetHoldsOtherData, head-sealed)
	}

	return nil
}

// checkSourceContiguous refuses a manifest whose blocks do not cover rows 0
// to its watermark exactly once.
func checkSourceContiguous(manifest *replicafeedpb.SnapshotManifestResponse) error {
	blocks := make([]*types.Block, 0, len(manifest.Blocks))
	for _, meta := range manifest.Blocks {
		blocks = append(blocks, &types.Block{ID: meta.Id, RowStart: meta.RowStart, RowEnd: meta.RowEnd})
	}

	if err := engine.CheckContiguous(blocks, manifest.Watermark); err != nil {
		return fmt.Errorf("%w: %v", ErrSourceBlocksNotContiguous, err)
	}

	return nil
}

// bootstrapNamespace transfers ONE namespace's missing sealed blocks and
// answers how many it installed. token is the namespace's delete token
// from before the skip check.
func (b *BlockBootstrap) bootstrapNamespace(ctx context.Context, feed replicafeedpb.ReplicaFeedClient, namespace string, token uint64) (int, error) {
	return b.bootstrapNamespaceTo(ctx, feed, namespace, token, nil)
}

// bootstrapNamespaceTo is bootstrapNamespace; with imp set it is an import
// (see importCheck): the checks run before a block is fetched.
func (b *BlockBootstrap) bootstrapNamespaceTo(ctx context.Context, feed replicafeedpb.ReplicaFeedClient, namespace string, token uint64, imp *importCheck) (int, error) {
	// Before a block travels: the engine would refuse to install it.
	if err := b.Engine.WALDamage(namespace); err != nil {
		return 0, fmt.Errorf("bootstrap %s: %w", namespace, err)
	}

	// What does the leader's sealed history look like right now?
	manifest, err := feed.SnapshotManifest(ctx, &replicafeedpb.SnapshotManifestRequest{Namespace: namespace})
	if err != nil {
		return 0, fmt.Errorf("bootstrap manifest %s: %w", namespace, err)
	}

	if imp != nil {
		if manifest.Watermark > imp.head {
			return 0, fmt.Errorf("%w: %s has %d sealed rows, expected at most %d", ErrSourceAhead, namespace, manifest.Watermark, imp.head)
		}

		if err := checkSourceContiguous(manifest); err != nil {
			return 0, err
		}

		if err := b.checkTargetMatches(ctx, namespace, manifest); err != nil {
			return 0, err
		}
	}

	// Nothing sealed, or we hold every row below the watermark — the WAL
	// tail is the follow loop's job, not ours.
	wanted, err := b.Engine.RowsWanted(ctx, namespace, manifest.Watermark)
	if err != nil {
		return 0, fmt.Errorf("bootstrap rows of %s: %w", namespace, err)
	}

	if len(manifest.Blocks) == 0 || len(wanted) == 0 {
		return 0, nil
	}

	// Fetch and install, in row order, every block with a row we want. The
	// head does not decide this: it counts rows that are only in the WAL, and
	// it does not see a gap below it.
	installed := 0
	for _, meta := range manifest.Blocks {
		if !engine.Overlaps(wanted, meta.RowStart, meta.RowEnd) {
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
		if errors.Is(err, engine.ErrNamespaceDeleted) && imp == nil {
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

	if _, err := b.Engine.CheckRows(ctx, namespace); err != nil {
		return installed, fmt.Errorf("bootstrap check %s: %w", namespace, err)
	}

	return installed, nil
}

// Repair fetches from the leader the rows that this member's engine reports
// missing (Engine.NamespacesMissingRows), for those namespaces only, and
// answers how many blocks it installed. Rows that the leader does not have
// either stay missing; the engine goes on to report them. An error of one
// namespace does not stop the others.
func (b *BlockBootstrap) Repair(ctx context.Context, primary cluster.Instance) (int, error) {
	names := b.Engine.NamespacesMissingRows()
	if len(names) == 0 {
		return 0, nil
	}

	resume := b.Engine.PauseCompaction()
	defer resume()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()

	conn, err := dialFeed(primary.GRPCAddr)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	feed := replicafeedpb.NewReplicaFeedClient(conn)
	installed := 0
	var failed []error
	for _, name := range names {
		token := b.Engine.DeleteToken(name) // before the skip check, as in Bootstrap
		if b.Skip != nil && b.Skip(name) {
			continue
		}

		n, err := b.bootstrapNamespace(ctx, feed, name, token)
		installed += n
		if err != nil && !errors.Is(err, engine.ErrWALDamaged) { // that one waits for an operator, as in Bootstrap
			failed = append(failed, err) // the other namespaces do not wait for this one
		}
	}

	return installed, errors.Join(failed...)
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

// ImportNamespace is BlockBootstrap.ImportNamespace for this member's own
// engine, with the member's pending-delete skip: a namespace the directory is
// deleting here is never imported (RFC-0029 I-5). The member route calls it.
func (n *Node) ImportNamespace(ctx context.Context, sourceAddr, namespace string, head int64) (int64, error) {
	boot := &BlockBootstrap{Engine: n.eng, Skip: n.skipDeleted}
	return boot.ImportNamespace(ctx, sourceAddr, namespace, head)
}
