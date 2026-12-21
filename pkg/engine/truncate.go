// truncate.go — truncate-to-fork (RFC-0003 `discard=archive`): cut a
// namespace back to a fork position, ARCHIVING the orphaned suffix into
// `<ns>/forked/<tag>/` instead of destroying it. The blast radius of a
// fork drops from "the whole namespace" (DiscardRebuild) to "the suffix
// past the fork" — and nothing is ever deleted: an application that
// wants the orphaned rows back can read them from the quarantine.
//
// Two modes, decided by where the fork sits:
//
//	SUFFIX  (fork ≥ sealed watermark — the common case; the rejoin gate
//	        catches forks within seconds, so they live in the WAL tail):
//	        WAL segments wholly past the fork are moved to the archive;
//	        a straddling segment is REWRITTEN keep-prefix (its original
//	        file goes to the archive whole); sealed blocks untouched.
//	        The namespace's live state is rebuilt from the surviving
//	        files by per-namespace recovery.
//
//	NAMESPACE (fork < sealed watermark — a deep fork, rows already
//	        sealed into blocks): v1 does no block surgery — every block
//	        and WAL file moves to the archive and the namespace resets
//	        empty (the feed/bootstrap re-seeds it). Still nothing
//	        destroyed; the v1 bound is recorded in the P5/RFC-0003 docs.
//	        S3-tiered blocks can't be moved into a local directory: their
//	        objects stay in the bucket and ARCHIVE.json names them.
//
// The archive lives under the namespace's root, so DeleteNamespace removes
// it with everything else, the S3 objects it names included (SR-47).
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// ForkArchive reports what a truncate archived and where.
type ForkArchive struct {
	Namespace string `json:"namespace"`
	Mode      string `json:"mode"` // "suffix" | "namespace"
	Fork      int64  `json:"fork"`
	Head      int64  `json:"head"` // head before the cut
	Dir       string `json:"dir"`  // archive directory (tier-relative)
	Rows      int64  `json:"rows_archived"`
	Files     int    `json:"files_archived"`
	At        string `json:"at"`
	// S3Blocks names the S3-tiered blocks a whole-namespace archive took
	// out of the manifest (SR-47). Their objects stay in the bucket as
	// part of the quarantine — this member's prefix only, so no other
	// member's data — and DeleteNamespace removes them with the archive.
	S3Blocks []string `json:"s3_blocks,omitempty"`
}

// TruncateToFork cuts the namespace back to `fork`, archiving the suffix.
// No-op (nil report) when the head is at or below the fork already.
//
//	namespace the forked namespace.
//	fork      first row the new timeline never adopted — rows [fork, head)
//	          are the orphaned suffix.
//	tag       names the archive directory (callers use the adopted term:
//	          "term-<n>"); "" takes a timestamp.
func (e *Engine) TruncateToFork(
	ctx context.Context,
	namespace string,
	fork int64,
	// --
	tag string) (*ForkArchive, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	done, err := e.enter()
	if err != nil {
		return nil, err
	}

	defer done()
	if fork < 0 {
		return nil, fmt.Errorf("statefs: negative fork %d", fork)
	}

	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()

	// Wait out any seal already in flight, and keep new ones out, before
	// reading a single position. The async sealer holds only sealMu, never
	// the namespace lock above, so without this a seal can commit a block
	// after the watermark below is read (choosing suffix mode while a block
	// past the fork lands) and retire a WAL segment this truncate is about
	// to archive and replay (the "file already closed" / missing-segment
	// failure of TestIndexFollowsTruncateToFork). The hold is held to the end:
	// the same quiesce delete and bootstrap-adopt use (quiesce.go).
	handle, releaseSeals := e.holdSeals(namespace)
	defer releaseSeals()

	head, err := e.logicalRowCount(ctx, namespace)
	if err != nil {
		return nil, err
	}

	if head <= fork {
		return nil, nil // nothing past the fork — nothing to do
	}

	if tag == "" {
		tag = fmt.Sprintf("t%d", time.Now().UnixNano())
	}

	// Rows behind a WAL file that could not be read cannot stay without the
	// ones in it. The caller has the group's rows from the fork on, and the
	// feed brings the ones before it too, so the cut goes down to that file.
	// The file goes to the archive with the rest.
	cut := fork
	if damaged, ok := e.firstDamagedRow(namespace); ok {
		cut = min(cut, damaged)
	}

	watermark, err := e.manifest.GetNamespaceRowCount(ctx, namespace)
	if err != nil {
		return nil, err
	}

	report := &ForkArchive{
		Namespace: namespace, Fork: fork, Head: head,
		Dir: filepath.Join(namespace, "forked", tag),
		At:  time.Now().UTC().Format(time.RFC3339),
	}
	archiveDir := filepath.Join(e.config.LocalPath, report.Dir)
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return nil, err
	}

	// Quiesce: close the namespace's live WAL state. Readers fall back to
	// sealed blocks for the duration (a bounded blip; this runs on a
	// reconciling follower, not a serving leader). The indexes close too;
	// the next touch reopens them and cuts what is past the new head.
	e.closeIndexes(namespace)
	if handle != nil {
		// Empties the handle's view too, so a seal queued on it before the
		// truncate finds nothing once sealMu is released, instead of sealing
		// rows this truncate has archived (recoverNamespace below re-reserves
		// whatever write budget survives the fork).
		e.dropLiveState(namespace, handle)
	}

	if cut < watermark {
		report.Mode = "namespace"
		err = e.archiveWholeNamespace(ctx, namespace, archiveDir, report)
	} else {
		report.Mode = "suffix"
		err = e.archiveSuffix(ctx, namespace, cut, archiveDir, report)
	}

	if err != nil {
		// The live state is down and some files may have moved. Stand the
		// namespace up from what is there, so that the next try starts from
		// the true head and knows each file that cannot be read.
		return nil, errors.Join(err, e.recoverNamespace(ctx, namespace))
	}

	// Descriptor: the quarantine is self-describing.
	desc, _ := json.MarshalIndent(report, "", "  ")
	if err := os.WriteFile(filepath.Join(archiveDir, "ARCHIVE.json"), desc, 0o644); err != nil {
		return nil, err
	}

	// Rebuild live state from whatever survived; metering re-derives.
	if err := e.recoverNamespace(ctx, namespace); err != nil {
		return nil, fmt.Errorf("truncate %s: rebuild: %w", namespace, err)
	}

	e.invalidateSizes(namespace)
	if _, marked := e.rowFaults.Load(namespace); marked {
		if _, err := e.CheckRows(ctx, namespace); err != nil {
			e.logger.Warn("truncate: check of the block positions failed", "namespace", namespace, "error", err)
		}
	}

	e.logger.Warn("forked suffix archived",
		"namespace", namespace, "mode", report.Mode, "fork", fork, "cut", cut, "head", head,
		"rows_archived", report.Rows, "archive", report.Dir)
	return report, nil
}

// archiveSuffix trims the WAL tail: segments wholly past the fork move to
// the archive; a straddling segment is rewritten keep-prefix (original
// archived whole). Sealed blocks are all below the fork here.
func (e *Engine) archiveSuffix(ctx context.Context, namespace string, fork int64, archiveDir string, report *ForkArchive) error {
	files, err := filepath.Glob(filepath.Join(e.walDir(namespace), "*.wal"))
	if err != nil {
		return err
	}

	for _, path := range files {
		res, err := e.replayWAL(namespace, path)
		if row, ok := walFileRow(path); err != nil && ok && row >= fork {
			// All of it is past the cut, whatever it holds.
			if err := os.Rename(path, filepath.Join(archiveDir, filepath.Base(path))); err != nil {
				return err
			}

			report.Files++
			continue
		}

		if err != nil {
			return fmt.Errorf("truncate: replay %s: %w", path, err)
		}

		if res == nil {
			continue // no rows in it, and it is gone
		}

		start := res.Header.RowStart
		end := start + int64(len(res.Records))

		// Fully below the fork: survives untouched.
		if end <= fork {
			continue
		}

		// Every affected file is archived WHOLE — the suffix rows are in it.
		if err := os.Rename(path, filepath.Join(archiveDir, filepath.Base(path))); err != nil {
			return err
		}

		report.Files++

		// Fully past the fork: nothing to keep.
		if start >= fork {
			report.Rows += end - start
			continue
		}

		// Straddler: rewrite the keep-prefix [start, fork) in place.
		report.Rows += end - fork
		keep := res.Records[:fork-start]
		w, err := wal.Create(path, namespace, start, res.Header.CreatedAtUnixNano)
		if err != nil {
			return fmt.Errorf("truncate: rewrite %s: %w", path, err)
		}

		if _, err := w.Append(keep); err != nil {
			_ = w.Close()
			return err
		}

		if err := w.Sync(); err != nil {
			_ = w.Close()
			return err
		}

		if err := w.Close(); err != nil {
			return err
		}
	}

	return nil
}

// archiveWholeNamespace is the deep-fork (v1) path: every block and WAL
// file moves into the archive; the manifest forgets the namespace. The
// namespace resets empty and re-seeds from its group (bootstrap/feed).
func (e *Engine) archiveWholeNamespace(ctx context.Context, namespace, archiveDir string, report *ForkArchive) error {
	blocks, err := e.manifest.DeleteNamespace(ctx, namespace)
	if err != nil {
		return fmt.Errorf("truncate: manifest: %w", err)
	}

	for _, b := range blocks {
		if b.Tier == types.TierS3 {
			report.S3Blocks = append(report.S3Blocks, b.Path)
		}

		src := e.localBlockPath(b)
		if err := os.Rename(src, filepath.Join(archiveDir, filepath.Base(src))); err != nil && !os.IsNotExist(err) {
			return err
		}

		if e.cache != nil {
			e.cache.Remove(b.Path)
		}

		report.Files++
		report.Rows += int64(b.RowCount)
	}

	files, _ := filepath.Glob(filepath.Join(e.walDir(namespace), "*.wal"))
	for _, path := range files {
		if err := os.Rename(path, filepath.Join(archiveDir, filepath.Base(path))); err != nil {
			return err
		}

		report.Files++
	}

	e.nsSizes.Delete(namespace)
	return nil
}
