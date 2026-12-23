// namespace.go — namespace-level lifecycle and bookkeeping: listing namespaces,
// logical row counts, deletion, and per-namespace write-lock acquisition (the
// mutex behind every write path's single-writer semantics). The WAL view/handle
// helpers (nsHandleFor, loadView) live in wal_view.go.

package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/quantumwake/statefs/pkg/types"
)

// ListNamespaces returns every namespace with logical rows: those with
// sealed blocks in the manifest UNION those living only in unsealed WAL
// segments. A young namespace exists the moment its first append lands in
// the WAL — before its first seal — and it must already be visible here:
// the replication feed's discovery digest, heartbeat marks, and drain
// checks all enumerate through this method (a namespace invisible until
// its first seal would be undiscoverable by followers exactly while it is
// newest and hottest). WAL handles are restored by recovery at startup, so
// the union is complete across restarts.
func (e *Engine) ListNamespaces(ctx context.Context) ([]string, error) {
	done, err := e.enter()
	if err != nil {
		return nil, err
	}

	defer done()
	names, err := e.manifest.ListNamespaces(ctx)
	if err != nil {
		return nil, err
	}

	seen := make(map[string]bool, len(names))
	for _, ns := range names {
		seen[ns] = true
	}

	e.segments.Range(func(key, value any) bool {
		ns := key.(string)
		if seen[ns] {
			return true
		}

		// Only namespaces that actually hold unsealed rows — an empty
		// handle (created then never written, or fully sealed away) is not
		// a namespace.
		if total, ok := value.(*nsHandle).view.Load().totalRows(); ok && total > 0 {
			names = append(names, ns)
			seen[ns] = true
		}

		return true
	})

	sort.Strings(names)
	return names, nil
}

// GetNamespaceRowCount returns the total number of logical rows in a namespace —
// sealed blocks plus the unsealed active-segment tail (WAL mode). With WAL
// disabled this equals the manifest's sealed count.
func (e *Engine) GetNamespaceRowCount(ctx context.Context, namespace string) (int64, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return 0, err
	}

	return e.logicalRowCount(ctx, namespace)
}

// DeleteNamespace removes a namespace entirely: its unsealed WAL segments and
// wal directory (WAL mode), its manifest rows, its block files on every tier,
// its cache entries, and finally its whole local root — fork archives
// included, with the S3 objects they name (SR-47). Takes the per-namespace write lock so no append can
// interleave. The manifest delete is the authoritative step (its error is
// returned); block-file deletion is best-effort (failures logged, not returned).
func (e *Engine) DeleteNamespace(ctx context.Context, namespace string) error {
	if err := ValidateNamespace(namespace); err != nil {
		return err
	}

	done, err := e.enter()
	if err != nil {
		return err
	}

	defer done()
	// Acquire per-namespace lock to prevent concurrent writes during deletion.
	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()
	e.frozen.Delete(namespace)
	e.importing.Delete(namespace)
	// A namespace made again under this name logs its mixed columns again.
	e.forgetMixedColumns(namespace)

	// RFC-0029 C3 steps 8 and 9. Begin the delete generation FIRST, under
	// the lock and before anything is removed, and end it only after the
	// last removal: a bootstrap install, a disk-cache fill or an AppendAt
	// that started earlier, or starts while this runs, finds the move at its
	// commit and discards its work (deletegen.go). A repeat delete of a
	// namespace that is already absent (one answer can list it once per
	// member still owing it, and a restarted member applies it again) moves
	// the tier retry entries to the new generation; a delete of a namespace
	// that exists does not, so entries from an earlier incarnation never run
	// against this one.
	wasAbsent := false
	if e.tierRetry != nil {
		absent, err := e.namespaceAbsent(ctx, namespace)
		wasAbsent = err == nil && absent
	}

	gen := e.beginDelete(namespace)
	defer e.endDelete(namespace)
	if wasAbsent {
		e.restampTierEntries(namespace, gen)
	}

	// Wait out a seal in flight and keep new ones out before the live state
	// goes: the async sealer holds only sealMu, so without this a seal could
	// commit a block of rows this delete is removing — into a namespace the
	// manifest no longer has — or retire a WAL file out from under it
	// (STAB-ENG-4). dropLiveState also gives the segments' write budget back
	// (RFC-0022 D-M8) and releases the retained-WAL readers; RemoveAll below
	// deletes the files.
	h, releaseSeals := e.holdSeals(namespace)
	defer releaseSeals()
	if h != nil {
		e.dropLiveState(namespace, h)
	}
	if e.config.WALEnabled {
		if err := os.RemoveAll(e.walDir(namespace)); err != nil {
			e.logger.Warn("delete: remove wal dir failed", "namespace", namespace, "error", err)
		}
	}

	e.dropIndexesForDelete(namespace)

	// Delete from manifest — returns all blocks so we can clean up storage.
	blocks, err := e.manifest.DeleteNamespace(ctx, namespace)
	if err != nil {
		return fmt.Errorf("delete from manifest: %w", err)
	}

	// Drop the namespace's size counter (metering).
	e.nsSizes.Delete(namespace)
	e.rowFaults.Delete(namespace)

	// Delete block files from each tier and evict from the caches. A failed
	// S3 delete is logged and recorded for the retry loop (RFC-0029 C3
	// step 8), so an S3 outage cannot leave the objects behind for good.
	var tierFailed []string
	for _, block := range blocks {
		if e.cache != nil {
			e.cache.Remove(block.Path)
		}
		// Drop the local disk-cache copy of an S3 block (no-op for untracked paths,
		// so it never touches an authoritative LOCAL-tier file).
		if e.diskCache != nil {
			e.diskCache.Drop(block.Path)
		}

		var tierStorage types.TierStorage
		switch block.Tier {
		case types.TierLocal:
			tierStorage = e.local
		case types.TierS3:
			if e.s3 == nil {
				e.logger.Warn("s3 tier not configured, cannot delete block",
					"block_id", block.ID, "path", block.Path)
				continue
			}
			tierStorage = e.s3
		}

		if err := tierStorage.Delete(ctx, block.Path); err != nil {
			e.logger.Warn("failed to delete block file",
				"block_id", block.ID, "tier", block.Tier, "path", block.Path, "error", err)
			if block.Tier == types.TierS3 {
				tierFailed = append(tierFailed, block.Path)
			}
		}
	}
	e.recordTierFailures(namespace, tierFailed)

	// SR-47: fork archives (<ns>/forked/<tag>/) live under the namespace's
	// root, outside the WAL and index directories removed above, and a
	// whole-namespace archive's S3 blocks are named only in its
	// ARCHIVE.json. Remove those objects, then the whole root, so a
	// deleted namespace leaves nothing on this member or in its bucket.
	e.deleteArchivedS3Blocks(ctx, namespace)
	if err := os.RemoveAll(filepath.Join(e.config.LocalPath, namespace)); err != nil {
		e.logger.Warn("delete: remove namespace root failed", "namespace", namespace, "error", err)
	}

	// The namespace's write lock is NOT dropped from nsLocks here. This
	// delete still holds it; dropping the entry hands the next appender a
	// fresh mutex from LoadOrStore, so two writers run on the namespace at
	// once — an append recreating segments under a delete still removing
	// files (STAB-ENG-4's split lock). One mutex per namespace name ever
	// written is the cost, and a recreated namespace reuses it.

	e.logger.Info("namespace deleted",
		"namespace", namespace,
		"blocks_removed", len(blocks),
	)

	return nil
}

// dropIndexesForDelete closes the namespace's indexes and removes their
// directory, under the namespace's index open lock. A reader's first touch
// (IndexOf) takes no namespace lock, so without the open lock its open could
// run while the directory goes: the open then keeps a store for a namespace
// that no longer exists, or its store loses files under it. With the lock,
// an open in progress finishes first, and closeIndexes closes its store.
// The caller holds the namespace lock and holdSeals' hold; the open lock
// comes after both, as in every other path.
func (e *Engine) dropIndexesForDelete(namespace string) {
	openLock := e.indexes.openLock(namespace)
	openLock.Lock()
	defer openLock.Unlock()

	e.closeIndexes(namespace)
	if err := os.RemoveAll(e.indexDirectory(namespace)); err != nil {
		e.logger.Warn("delete: remove index dir failed", "namespace", namespace, "error", err)
	}
}

// getNamespaceLock returns the namespace's write mutex, creating it on first
// use. Every mutating path (Append, AppendAt, rotation, DeleteNamespace) locks
// it for single-writer semantics; readers never take it.
func (e *Engine) getNamespaceLock(namespace string) *sync.Mutex {
	v, _ := e.nsLocks.LoadOrStore(namespace, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// deleteArchivedS3Blocks removes the S3 objects every fork archive of the
// namespace names (ARCHIVE.json's s3_blocks, SR-47). Best effort, like
// the live blocks' deletes: a failure is logged, recorded for the retry
// loop (RFC-0029 C3 step 8), and the delete goes on. The namespace write
// lock is held by the caller.
func (e *Engine) deleteArchivedS3Blocks(ctx context.Context, namespace string) {
	if e.s3 == nil {
		return
	}

	var failed []string
	defer func() { e.recordTierFailures(namespace, failed) }()
	descriptors, _ := filepath.Glob(filepath.Join(e.config.LocalPath, namespace, "forked", "*", "ARCHIVE.json"))
	for _, path := range descriptors {
		raw, err := os.ReadFile(path)
		if err != nil {
			e.logger.Warn("delete: read fork archive failed", "namespace", namespace, "path", path, "error", err)
			continue
		}

		var report ForkArchive
		if err := json.Unmarshal(raw, &report); err != nil {
			e.logger.Warn("delete: parse fork archive failed", "namespace", namespace, "path", path, "error", err)
			continue
		}

		for _, block := range report.S3Blocks {
			// A descriptor is a file on disk: a corrupt or hand-edited one
			// must never reach another namespace's objects.
			if !strings.HasPrefix(block, namespace+"/") {
				e.logger.Warn("delete: archived s3 block outside the namespace, skipped",
					"namespace", namespace, "path", block)
				continue
			}

			if err := e.s3.Delete(ctx, block); err != nil {
				e.logger.Warn("delete: remove archived s3 block failed",
					"namespace", namespace, "path", block, "error", err)
				failed = append(failed, block)
			}
		}
	}
}
