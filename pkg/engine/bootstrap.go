// bootstrap.go — the engine surface for P10 bootstrap-from-blocks: the
// leader side serves its sealed block files; the joining side installs
// them verbatim. Blocks are immutable, so a transferred file is bit-for-bit
// the leader's history — same block IDs, same row ranges — and the
// manifest row makes the rows readable the moment it commits.

package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/quantumwake/statefs/pkg/internal/durable"
	"github.com/quantumwake/statefs/pkg/types"
)

// SealedBlocks lists the sealed blocks a leader can SERVE to a joiner,
// ordered by row range — the bootstrap manifest it answers with: every
// local block, and every S3-tiered block when the tier is configured
// (ReadBlockFile reads those through the tier, the same way a scan does).
//
// It used to list local blocks only. A namespace whose older history had
// been compacted and offloaded to the tier then bootstrapped as "nothing to
// do": the manifest named no block below the retained WAL, the joiner was
// told again that it was below it, and looped (~1,500 attempts a minute on
// the kind rig; HANDOFF-2026-09-20 item 3). A member that loses its volume,
// and any new member, could not catch up on a tiered namespace, and the
// group had no promotable replica for it. A tiered block the tier cannot
// serve (no tier configured on this engine) is still left out: the
// manifest never names what FetchBlock could not deliver.
func (e *Engine) SealedBlocks(ctx context.Context, namespace string) ([]*types.Block, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	done, err := e.enter()
	if err != nil {
		return nil, err
	}

	defer done()
	blocks, err := e.manifest.ListBlocks(ctx, namespace)
	if err != nil {
		return nil, err
	}

	served := make([]*types.Block, 0, len(blocks))
	for _, b := range blocks {
		switch b.Tier {
		case types.TierLocal:
			served = append(served, b)
		case types.TierS3:
			if e.s3 != nil {
				served = append(served, b)
			}
		}
	}

	return served, nil
}

// ReadBlockFile returns one sealed block's raw file bytes (leader side of
// a block transfer).
func (e *Engine) ReadBlockFile(ctx context.Context, namespace, blockID string) ([]byte, *types.Block, error) {
	done, err := e.enter()
	if err != nil {
		return nil, nil, err
	}

	defer done()
	blocks, err := e.manifest.ListBlocks(ctx, namespace)
	if err != nil {
		return nil, nil, err
	}

	for _, b := range blocks {
		if b.ID == blockID {
			// Deliberately readBlockDataUnbudgeted, not readBlockData: this
			// is the bootstrap transfer a joining member uses to fetch
			// another's sealed blocks (P10), which ships the block's bytes
			// WHOLE by design — there is no file-backed alternative here the
			// way readRows/Schema have, and refusing it under the block-load
			// budget would stall a cluster join rather than protect the
			// member. RFC-0022 Q4 leaves that ruling open.
			//
			// This load is not budgeted. It relies on the feed port being
			// reachable only by the group's members and the query service
			// (SECURITY.md, Deployment requirements). See
			// readBlockDataUnbudgeted's doc comment.
			data, err := e.readBlockDataUnbudgeted(ctx, b)
			if err != nil {
				return nil, nil, err
			}

			return data, b, nil
		}
	}

	return nil, nil, fmt.Errorf("statefs: block %s not found in %s", blockID, namespace)
}

// InstallBlock adopts a transferred sealed block: the file is written to
// the local tier at the engine's own path for its id
// (<ns>/blocks/<id>.parquet, whatever path the feed named; meta.Path is
// rewritten) and registered in the manifest with
// its ORIGINAL identity (id, row range) — after which its rows are part of
// this engine's readable history and Head advances accordingly.
// Idempotent: a block already present is skipped, so an interrupted
// bootstrap simply resumes.
//
// InstallBlock takes its delete token on entry; a caller that checks the
// install guard first uses InstallBlockSince with a token taken before
// that check.
func (e *Engine) InstallBlock(ctx context.Context, meta *types.Block, data []byte) error {
	return e.InstallBlockSince(ctx, e.DeleteToken(meta.Namespace), meta, data)
}

// InstallBlockSince is InstallBlock for work that began at token
// (DeleteToken). RFC-0029 C3 step 9: the install runs without the
// namespace lock, so a DeleteNamespace can run between the caller's skip
// check, the file write and the manifest insert, leaving a file under
// <ns>/blocks/ and a manifest row for a namespace the directory deleted.
// The file is staged beside its path and renamed into place, and the row
// inserted, only if no delete began since token (deletegen.go); otherwise
// the staged file is removed and ErrNamespaceDeleted answers, with nothing
// in the manifest.
func (e *Engine) InstallBlockSince(ctx context.Context, token uint64, meta *types.Block, data []byte) error {
	if err := ValidateNamespace(meta.Namespace); err != nil {
		return err
	}

	// The block's path is the engine's to choose, never the feed's. A
	// joining member used to write meta.Path exactly as the leader's
	// manifest named it, joined under the local tier root, and the feed
	// is unauthenticated on the cluster network: any pod that could
	// answer as a leader could name "../../x" and write any file the
	// member process can write. The id must be one plain token, and the
	// path is the same shape the engine seals its own blocks under
	// (append.go, wal_view.go), whatever path the leader stored it at
	// (a compacted or S3-tiered block included).
	if err := validateBlockID(meta.ID); err != nil {
		return fmt.Errorf("install block: %w", err)
	}

	meta.Path = blockPath(meta.Namespace, meta.ID)

	done, err := e.enter()
	if err != nil {
		return err
	}

	defer done()
	// Installed rows that go past the live tail take the WAL directory away
	// (adoptInstalledCoverage), and a damaged file with it.
	if err := e.WALDamage(meta.Namespace); err != nil {
		return err
	}

	existing, err := e.manifest.ListBlocks(ctx, meta.Namespace)
	if err != nil {
		return err
	}

	for _, b := range existing {
		if b.ID == meta.ID {
			return nil // already installed (resumed bootstrap)
		}
	}

	tmp, _, err := e.stageLocalFile(ctx, meta.Path, bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("install block %s: write: %w", meta.ID, err)
	}

	if e.beforeCommit != nil {
		e.beforeCommit("install")
	}

	install := *meta
	install.Tier = types.TierLocal
	install.Status = types.BlockStatusActive
	err = e.commitIfUnchanged(meta.Namespace, token, func() error {
		if err := e.renameIntoPlace(tmp, meta.Path); err != nil {
			e.discardLocalFile(tmp)
			return err
		}

		// The rename gave the block a new name, and the manifest names it
		// next: that name must be durable first.
		if err := durable.SyncDir(filepath.Dir(filepath.Join(e.config.LocalPath, meta.Path))); err != nil {
			return err
		}

		return e.manifest.InsertBlock(ctx, &install)
	})
	if errors.Is(err, ErrNamespaceDeleted) {
		e.discardLocalFile(tmp)
		e.logger.Warn("install block discarded: the namespace was deleted while it ran",
			"namespace", meta.Namespace, "block_id", meta.ID)
		return err
	}
	if err != nil {
		return fmt.Errorf("install block %s: commit: %w", meta.ID, err)
	}

	// Metering: the installed bytes join the running size counter exactly
	// like a locally-sealed block would.
	e.addSealedBlock(meta.Namespace, meta.RowEnd, int64(len(data)))

	// A LAGGING joiner (live WAL view) whose install just extended past
	// its own head: every WAL row below the installed coverage is now
	// shadowed by blocks — adopt the manifest as the namespace's truth.
	e.adoptInstalledCoverage(install.RowEnd+1, meta.Namespace)
	return nil
}

// adoptInstalledCoverage reconciles a namespace's live WAL state with
// block coverage that grew PAST it (a lagging member's bootstrap: its
// head sat mid-block, so the boundary block overlaps its own WAL tail).
// The WAL state — segments, memtable, retained files — is dropped
// entirely: the manifest now covers everything those rows held, and the
// next replica-apply lands at the manifest watermark in a fresh segment.
// Reads never lose a row: they switch from (blocks + WAL tail) to
// (blocks) covering a superset. No-op when no view exists (fresh joiner)
// or the view is still at/ahead of the installed coverage.
func (e *Engine) adoptInstalledCoverage(covered int64, namespace string) {
	v := e.loadView(namespace)
	total, ok := v.totalRows()
	if !ok || covered <= total {
		return
	}

	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()

	// Re-check under the lock (an apply may have advanced the view).
	v = e.loadView(namespace)
	if total, ok = v.totalRows(); !ok || covered <= total {
		return
	}

	// Under held seals: a seal in flight on this tail is waited out, and one
	// queued behind it finds an empty view instead of committing a block of
	// rows the installed coverage already holds (STAB-ENG-3, the class fixed
	// earlier in TruncateToFork). dropLiveState also returns the segments'
	// write budget (RFC-0022 D-M8): an installed snapshot shadows the whole
	// unsealed tail, so it is dropped, never sealed, and a follower that
	// bootstraps repeatedly would otherwise ratchet its budget to nothing.
	h, releaseSeals := e.holdSeals(namespace)
	defer releaseSeals()
	if h != nil {
		e.dropLiveState(namespace, h)
	}

	if e.config.WALEnabled {
		if err := os.RemoveAll(e.walDir(namespace)); err != nil {
			e.logger.Warn("bootstrap: remove shadowed wal dir failed", "namespace", namespace, "error", err)
		}
	}

	// Metering re-derives lazily from the manifest + (now absent) WAL.
	e.invalidateSizes(namespace)
}

// ErrInvalidBlockID is a block id that is not one plain token.
var ErrInvalidBlockID = errors.New("statefs: invalid block id")

// validateBlockID admits the UUIDs the engine mints and nothing that could
// be a path: ASCII letters, digits and "-", 1 to 64 bytes.
func validateBlockID(id string) error {
	if id == "" || len(id) > 64 {
		return fmt.Errorf("%w: %q", ErrInvalidBlockID, id)
	}

	for i := 0; i < len(id); i++ {
		if !isBlockIDByte(id[i]) {
			return fmt.Errorf("%w: %q", ErrInvalidBlockID, id)
		}
	}

	return nil
}

func isBlockIDByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

// blockPath is where a namespace's sealed block lives under a tier root:
// append.go and wal_view.go seal under it, and InstallBlock installs under it.
func blockPath(namespace, blockID string) string {
	return fmt.Sprintf("%s/blocks/%s.parquet", namespace, blockID)
}

// ErrNamespaceFrozen answers an append to a namespace that a transfer froze
// (SealTail with freeze). The member maps it to the answer a cordoned write
// gets.
var ErrNamespaceFrozen = errors.New("statefs: the namespace is frozen for a transfer")

func (e *Engine) isFrozen(namespace string) bool {
	_, frozen := e.frozen.Load(namespace)
	return frozen
}

// ReleaseTransfer lifts every transfer mark on the namespace: the freeze
// (SealTail with freeze) and the importing mark (MarkImporting). Only the
// release route (a cancelled or failed transfer) and DeleteNamespace call it.
// The cordon does NOT: the member's settings pull sets the cordon to false
// whenever its snapshot predates a cordon, and that must not lift a freeze.
// It takes the namespace lock, so it waits out an append in flight. It is
// idempotent.
func (e *Engine) ReleaseTransfer(namespace string) {
	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()
	e.frozen.Delete(namespace)
	e.importing.Delete(namespace)
}

// MarkImporting marks the namespace as the target of an import. Compaction
// skips it until ReleaseTransfer (see transferHeld). The mark stays after the
// import returns: a retry or a resume must find the blocks it copied with the
// ids and row ranges the source lists.
func (e *Engine) MarkImporting(namespace string) {
	e.importing.Store(namespace, struct{}{})
}

// transferHeld says whether a transfer holds the namespace: frozen as the
// source of a move, or importing as the target. Compaction merges blocks into
// new blocks with new ids; the import compares block ids and row ranges with
// the source's, so a merge on either side after the copy started would make a
// resume or a retry stop with "other data". Compact skips such a namespace.
func (e *Engine) transferHeld(namespace string) bool {
	if _, held := e.frozen.Load(namespace); held {
		return true
	}

	_, held := e.importing.Load(namespace)
	return held
}

// SealTail seals the namespace's whole WAL tail into blocks NOW and answers
// the head: the next row position, which is also the number of rows.
//
// WHY: a move (RFC-0036) copies sealed blocks only. The WAL tail is not in a
// block, so the source must seal it first, or the copy would miss the newest
// rows. The seal is the same one a clean shutdown runs (forceRotate, the
// twin of sealNamespaceOnClose, which returns its errors where the shutdown
// path only logs them).
//
// It holds the namespace write lock from the seal to the read of the head.
// Every append takes that lock, so no row can arrive between the two: when
// this call answers, every acknowledged row is in a sealed block, and the
// sealed watermark equals the head it answers. A namespace with nothing in
// the WAL is a no-op that answers the head.
//
// freeze is for a move. Under the same lock, it marks the namespace frozen,
// and every later append refuses with ErrNamespaceFrozen (checked under the
// lock). The cordon alone is not enough: an append that passed the member's
// cordon check before the directory cordoned, and then waited (body decode,
// admission), would land after this call and add a row the copy misses.
// Replica apply is not refused: a leader takes none, and a follower must
// keep applying.
//
// The freeze is NOT tied to the cordon: the cordon pull can set the cordon to
// false from a stale snapshot, and that must not reopen the namespace. Only
// ReleaseTransfer (a cancelled or failed transfer) and DeleteNamespace lift
// it. After a successful move the old copy stays frozen. The freeze is in
// memory only: a restart clears it, and until the first cordon pull after the
// restart the namespace may take writes (RFC-0036 §6).
func (e *Engine) SealTail(ctx context.Context, namespace string, freeze bool) (int64, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return 0, err
	}

	done, err := e.enter()
	if err != nil {
		return 0, err
	}

	defer done()
	head, err := e.sealTailLocked(ctx, namespace, freeze)
	if err != nil || !freeze {
		return head, err
	}

	// A merge that was already running when the freeze was set would still
	// change the block ids after this answer. Pass the compaction gate once
	// (outside the namespace lock): a running pass finishes first, and every
	// later pass sees the mark behind the gate (Compact checks it there).
	e.compactGate.RLock()
	e.compactGate.RUnlock()
	return head, nil
}

// sealTailLocked is SealTail's work under the namespace lock.
func (e *Engine) sealTailLocked(ctx context.Context, namespace string, freeze bool) (int64, error) {
	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()
	// The head this answers is what a move copies. Rows in a damaged file
	// are not under it, and the move would leave them behind in silence.
	if err := e.WALDamage(namespace); err != nil {
		return 0, err
	}

	if err := e.forceRotateLocked(ctx, namespace); err != nil {
		return 0, err
	}

	head, err := e.logicalRowCount(ctx, namespace)
	if err != nil {
		return 0, err
	}

	// Marked only after the seal worked, still under the lock: a failed seal
	// leaves no freeze. A prepare that refuses AFTER the seal (a gap, a head
	// that differs from the watermark) leaves the namespace frozen until the
	// directory releases it, which is the safe side.
	if freeze {
		e.frozen.Store(namespace, struct{}{})
	}

	return head, nil
}

// CheckContiguous refuses a block list that does not cover rows 0 to head-1
// exactly once: a gap (a block missing from the list) or an overlap. A move
// copies the list, so a gap would lose rows without any other sign.
func CheckContiguous(blocks []*types.Block, head int64) error {
	sorted := append([]*types.Block(nil), blocks...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].RowStart < sorted[j].RowStart })

	var next int64
	for _, b := range sorted {
		if b.RowStart != next {
			return fmt.Errorf("statefs: the blocks are not contiguous: expected a block at row %d, found one at %d", next, b.RowStart)
		}

		next = b.RowEnd + 1
	}

	if next != head {
		return fmt.Errorf("statefs: the blocks end at row %d but the head is %d", next, head)
	}

	return nil
}
