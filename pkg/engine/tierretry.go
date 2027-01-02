// tierretry.go — the durable list of tier deletes that failed, and the loop
// that retries them (RFC-0029 C3 step 8, "a delete that finishes").
//
// DeleteNamespace and deleteArchivedS3Blocks used to log a failed S3 delete
// and move on, so an S3 outage during a delete left the objects in the
// bucket for good: nothing remembered their keys once the manifest rows
// were gone. Now each failed (namespace, path) is appended to a file the
// operator's data directory keeps, and a background loop deletes those
// exact keys once the tier answers again.
//
// Compaction uses the same list for an S3 block that it merged into a larger
// one and could not delete (recordCompactedTierFailures). Such an entry is
// marked "compacted", because its namespace goes on living and the last
// safety rule below would drop it.
//
// Safety rules, in the order that keeps a namespace's data from
// ever being deleted by mistake:
//
//   - A retry deletes only a path a failed delete listed, never a prefix
//     scan and never an inferred key.
//   - Every path is re-checked at retry time to start with its namespace +
//     "/" (the same check the first attempt makes) and to be a clean
//     path, so a hand-edited or corrupt line cannot reach another
//     namespace. A line that fails the check is DROPPED (with an Error
//     log), not kept: it can never become valid, and keeping it would
//     leave a poisoned line in the file forever.
//   - A retry never deletes anything while the namespace exists again on
//     this member (see retryNamespace): an S3 outage can outlast the
//     directory's re-pin quarantine, and a name reused in the meantime
//     must never lose its new data to an old delete.
//   - A "compacted" entry has another check instead: no block of the manifest
//     has its path (retryCompactedEntry).
//
// The file lives BESIDE Config.LocalPath, never inside it: ValidateNamespace
// admits a name like ".pending-tier-deletes", so a file under LocalPath
// would be wiped by deleting that namespace. Config.Validate
// refuses a path inside LocalPath.

package engine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/quantumwake/statefs/pkg/internal/durable"
)

const (
	// maxPendingTierDeletes bounds the list (and so the file). Past it the
	// engine logs at Error and stops recording; a delete never fails
	// because the list is full.
	maxPendingTierDeletes = 100_000

	// tierRetryInitialDelay and tierRetryMaxDelay are the loop's backoff:
	// it doubles from the first to the second while a pass makes no
	// progress, and falls back after one that does.
	tierRetryInitialDelay = 30 * time.Second
	tierRetryMaxDelay     = 10 * time.Minute

	// tierRetryDeleteTimeout bounds one tier delete, made under the
	// namespace lock, so it bounds how long a creator of that (absent) name
	// can wait on a retry.
	tierRetryDeleteTimeout = 20 * time.Second
)

// errEntryRefused wraps the reason a listed entry fails checkTierEntry.
var errEntryRefused = errors.New("entry refused")

// tierEntry is one line of the file: a path a failed delete listed, the
// namespace it belongs to, and the delete generation the failure was
// written under. Encoded as one JSON object per line, so a namespace or
// path holding a newline or tab (ValidateNamespace does not forbid every
// byte an S3 key may carry) cannot split or confuse a line.
type tierEntry struct {
	Namespace string `json:"ns"`
	Path      string `json:"path"`
	Gen       uint64 `json:"gen"`

	// Compacted marks an object that compaction no longer needs, in a
	// namespace that can still exist. An older version does not know the
	// field: it drops the entry when the namespace exists and deletes nothing.
	Compacted bool `json:"compacted,omitempty"`

	// genKnown is false for an entry read back from the file after a
	// restart: the generation counter is in-process memory, so the number
	// on disk means nothing to the new process. Such an entry relies on the
	// namespace-absent check alone.
	genKnown bool
}

func (t tierEntry) key() string { return t.Namespace + "\x00" + t.Path }

// tierRetry is the list: in memory for the loop and Status, and in the file
// for restarts. mu serialises the file and the slice; it is never held
// across a network call.
type tierRetry struct {
	mu      sync.Mutex
	file    string
	entries []tierEntry
	keys    map[string]struct{}
	limit   int
	full    bool // the cap was hit and logged once

	// backoff bounds, fields so tests can run the loop in milliseconds.
	initial, ceiling time.Duration

	stop chan struct{}
	done chan struct{}
}

// openTierRetry reads the file, if there is one; a missing file (a member
// upgrading to this version) is an empty list. A file that exists but
// cannot be read fails the engine's start: its entries are objects owed a
// delete, and starting without them, then rewriting the file after the
// first retry, would forget them for good.
//
// A line that does not parse (the torn tail of an append a crash cut off)
// is skipped with a warning. When the file does not end in a newline, or a
// line was skipped, it is rewritten at once from the entries that parsed:
// otherwise the next append would land on the end of the torn line and be
// unreadable after the following restart. A failed repair is logged, not
// fatal.
func (e *Engine) openTierRetry(file string) (*tierRetry, error) {
	t := &tierRetry{file: file, keys: map[string]struct{}{}, limit: maxPendingTierDeletes,
		initial: tierRetryInitialDelay, ceiling: tierRetryMaxDelay}
	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return t, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read pending tier deletes: %w", err)
	}

	repair := len(raw) > 0 && raw[len(raw)-1] != '\n'
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}

		var entry tierEntry
		if err := json.Unmarshal(line, &entry); err != nil {
			e.logger.Warn("pending tier deletes: unreadable line skipped", "file", file, "error", err)
			repair = true
			continue
		}

		if _, dup := t.keys[entry.key()]; dup {
			continue
		}

		t.entries = append(t.entries, entry) // genKnown stays false
		t.keys[entry.key()] = struct{}{}
	}

	if !repair {
		return t, nil
	}

	if err := rewriteTierEntries(file, t.entries); err != nil {
		// Not fatal: the entries are in memory, and the worst left is that
		// the next append's line is lost to the torn one after a restart.
		e.logger.Error("pending tier deletes: could not repair a torn file", "file", file, "error", err)
	}

	return t, nil
}

// PendingTierDeletes is how many tier deletes still wait for a retry
// (Status's pending_tier_deletes). Zero with the feature off.
func (e *Engine) PendingTierDeletes() int {
	if e.tierRetry == nil {
		return 0
	}

	e.tierRetry.mu.Lock()
	defer e.tierRetry.mu.Unlock()
	return len(e.tierRetry.entries)
}

// recordTierFailures appends the paths whose tier delete failed to the
// list, written by append + fsync. Callers hold the namespace lock and have
// already logged the failure; the generation recorded is the one the
// delete bumped, so the retry can tell the namespace was not reused since.
// A write error is logged at Error and the entries stay in memory: the
// retry still runs this process's lifetime.
func (e *Engine) recordTierFailures(namespace string, paths []string) {
	e.recordTierEntries(namespace, paths, false)
}

// recordCompactedTierFailures is recordTierFailures for the S3 objects that
// compaction could not delete (compaction.OnTierDeleteFailed). The caller
// holds no namespace lock and needs none: the retry does not read the
// generation of these entries.
func (e *Engine) recordCompactedTierFailures(namespace string, paths []string) {
	e.recordTierEntries(namespace, paths, true)
}

func (e *Engine) recordTierEntries(namespace string, paths []string, compacted bool) {
	t := e.tierRetry
	if t == nil || len(paths) == 0 {
		return
	}

	gen := e.deleteGen(namespace)
	t.mu.Lock()
	defer t.mu.Unlock()

	var added []tierEntry
	for _, p := range paths {
		entry := tierEntry{Namespace: namespace, Path: p, Gen: gen, Compacted: compacted, genKnown: true}
		if _, dup := t.keys[entry.key()]; dup {
			// Listed already, under an earlier generation (a reused name whose
			// new block took the same key). The object is owed under THIS
			// delete now: restamp it, or the retry would drop it as stale.
			t.restampEntry(entry.key(), gen)
			continue
		}

		if len(t.entries)+len(added) >= t.limit {
			if !t.full {
				t.full = true
				e.logger.Error("pending tier deletes: list is full, no further failed deletes are recorded",
					"limit", t.limit, "file", t.file)
			}

			break
		}

		added = append(added, entry)
	}

	if len(added) == 0 {
		return
	}

	if err := appendTierEntries(t.file, added); err != nil {
		e.logger.Error("pending tier deletes: could not persist; kept in memory only",
			"file", t.file, "error", err)
	}

	for _, entry := range added {
		t.entries = append(t.entries, entry)
		t.keys[entry.key()] = struct{}{}
	}
}

// restampEntry moves one listed entry to gen. Callers hold t.mu.
func (t *tierRetry) restampEntry(key string, gen uint64) {
	for i := range t.entries {
		if t.entries[i].key() != key {
			continue
		}

		t.entries[i].Gen, t.entries[i].genKnown = gen, true
		return
	}
}

// restampTierEntries moves a namespace's entries to a new generation. A
// delete of a namespace that was ABSENT calls it: nothing was reused, the
// delete is a repeat (the directory re-lists a pending delete on every
// pull), and without this the bump would orphan every entry the earlier
// delete left. A delete of a namespace that EXISTED does not restamp, so
// the entries of the earlier incarnation fail the generation check and are
// dropped, never run against the new one.
func (e *Engine) restampTierEntries(namespace string, gen uint64) {
	t := e.tierRetry
	if t == nil {
		return
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	for i := range t.entries {
		if t.entries[i].Namespace == namespace {
			t.entries[i].Gen, t.entries[i].genKnown = gen, true
		}
	}
}

// appendTierEntries writes the lines in one write and fsyncs the file (and
// the directory when the file is new).
func appendTierEntries(file string, entries []tierEntry) error {
	var buf []byte
	for _, entry := range entries {
		line, err := json.Marshal(entry)
		if err != nil {
			return err
		}

		buf = append(append(buf, line...), '\n')
	}

	_, statErr := os.Stat(file)
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	if _, err := f.Write(buf); err != nil {
		f.Close()
		return err
	}

	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}

	if err := f.Close(); err != nil {
		return err
	}

	if statErr == nil {
		return nil
	}

	return durable.SyncDir(filepath.Dir(file))
}

// rewriteTierEntries replaces the file with the entries by atomic rename:
// write a temp file beside it, fsync, rename, fsync the directory. Callers
// hold t.mu.
func rewriteTierEntries(file string, entries []tierEntry) error {
	tmp := file + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	w := bufio.NewWriter(f)
	for _, entry := range entries {
		line, err := json.Marshal(entry)
		if err != nil {
			f.Close()
			os.Remove(tmp)
			return err
		}

		w.Write(line)
		w.WriteByte('\n')
	}

	if err := w.Flush(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}

	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}

	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}

	if err := os.Rename(tmp, file); err != nil {
		os.Remove(tmp)
		return err
	}

	return durable.SyncDir(filepath.Dir(file))
}

// startTierRetry runs the retry loop; a no-op with the feature off, with no
// tier to delete from, or when it already runs. It backs off from
// tierRetryInitialDelay toward tierRetryMaxDelay while passes make no
// progress, with +/-20% jitter so members that lose S3 together do not
// retry in step.
func (e *Engine) startTierRetry() {
	t := e.tierRetry
	if t == nil || e.s3 == nil {
		return
	}

	t.mu.Lock()
	if t.stop != nil {
		t.mu.Unlock()
		return
	}

	stop, done := make(chan struct{}), make(chan struct{})
	t.stop, t.done = stop, done
	t.mu.Unlock()

	go func() {
		defer close(done)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()

		delay := t.initial
		for {
			jitter := time.Duration((rand.Float64()*0.4 - 0.2) * float64(delay))
			select {
			case <-stop:
				return
			case <-time.After(delay + jitter):
			}

			before := e.PendingTierDeletes()
			after := e.retryTierDeletes(ctx)
			if after == 0 || after < before {
				delay = t.initial
				continue
			}

			delay *= 2
			if delay > t.ceiling {
				delay = t.ceiling
			}
		}
	}()
}

func (e *Engine) stopTierRetry() {
	t := e.tierRetry
	if t == nil {
		return
	}

	t.mu.Lock()
	stop, done := t.stop, t.done
	t.stop, t.done = nil, nil
	t.mu.Unlock()
	if stop == nil {
		return
	}

	close(stop)
	<-done
}

// retryTierDeletes makes one pass over the list and answers how many
// entries remain. An entry is dropped when its object is deleted or already
// gone, or when it is refused (see retryNamespace); it stays on any other
// error. The file is rewritten once, by atomic rename, from the live list,
// so an entry recorded during the pass is never lost.
func (e *Engine) retryTierDeletes(ctx context.Context) int {
	t := e.tierRetry
	if t == nil || e.s3 == nil {
		return e.PendingTierDeletes()
	}

	t.mu.Lock()
	snapshot := append([]tierEntry(nil), t.entries...)
	t.mu.Unlock()

	byNamespace := map[string][]tierEntry{}
	var order []string
	for _, entry := range snapshot {
		if _, seen := byNamespace[entry.Namespace]; !seen {
			order = append(order, entry.Namespace)
		}

		byNamespace[entry.Namespace] = append(byNamespace[entry.Namespace], entry)
	}

	dropped := map[string]struct{}{}
	for _, namespace := range order {
		if ctx.Err() != nil {
			break
		}

		keys, tierDown := e.retryNamespace(ctx, namespace, byNamespace[namespace])
		for _, key := range keys {
			dropped[key] = struct{}{}
		}

		if tierDown {
			break // the tier still fails: back off rather than time out on every entry
		}
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if len(dropped) == 0 {
		return len(t.entries)
	}

	kept := t.entries[:0:0]
	for _, entry := range t.entries {
		if _, gone := dropped[entry.key()]; gone {
			delete(t.keys, entry.key())
			continue
		}

		kept = append(kept, entry)
	}

	t.entries = kept
	t.full = false
	if err := rewriteTierEntries(t.file, kept); err != nil {
		// The in-memory list is right; the file still holds the dropped
		// lines, which a restart would retry as harmless no-ops.
		e.logger.Error("pending tier deletes: rewrite failed", "file", t.file, "error", err)
	}

	return len(kept)
}

// retryNamespace retries a namespace's entries and answers the keys to
// drop, and whether a tier delete failed (the pass then stops: a tier that
// is still down would otherwise cost tierRetryDeleteTimeout per entry, and
// the loop's backoff would never apply). Decisions, in order:
//
//  1. A path that is not a clean path under namespace + "/" is refused and
//     dropped (the delete must reach only this namespace's own objects).
//  2. The namespace must be ABSENT (no manifest rows, no live WAL rows, no
//     directory under LocalPath), and, for an entry written by this
//     process, the delete generation must be unchanged. If the name exists
//     again, or was deleted again after being reused, the entry is dropped
//     with an Error log and NOTHING is deleted (RFC-0029 C3 step 9).
//     Block object keys are uuids today (append.go,
//     wal_view.go), so an old key could not collide with a new block's;
//     the rule does not lean on that.
//  3. Only then a tier delete. Success and not-found drop the entry; any
//     other error keeps it for the next pass.
//
// Steps 2 and 3 run for each entry under one hold of the namespace lock,
// so the name cannot be recreated between the check and the delete; a
// check made under one hold and a delete under another would let it. One
// hold is one tier delete, bounded by tierRetryDeleteTimeout, and only a
// creator of this absent name waits on it.
//
// A "compacted" entry goes to retryCompactedEntry in place of steps 2 and 3.
func (e *Engine) retryNamespace(ctx context.Context, namespace string, entries []tierEntry) (drop []string, tierDown bool) {
	for _, entry := range entries {
		if ctx.Err() != nil {
			return drop, false
		}

		if err := checkTierEntry(entry); err != nil {
			e.logger.Error("pending tier deletes: entry refused and dropped, nothing deleted",
				"namespace", entry.Namespace, "path", entry.Path, "error", err)
			drop = append(drop, entry.key())
			continue
		}

		retry := e.retryTierEntry
		if entry.Compacted {
			retry = e.retryCompactedEntry
		}

		dropIt, failed := retry(ctx, entry)
		if dropIt {
			drop = append(drop, entry.key())
		}

		if failed {
			return drop, true
		}
	}

	return drop, false
}

// retryTierEntry checks and deletes one entry under the namespace lock. It
// answers whether to drop the entry, and whether the tier delete failed.
func (e *Engine) retryTierEntry(ctx context.Context, entry tierEntry) (dropIt, failed bool) {
	lock := e.getNamespaceLock(entry.Namespace)
	lock.Lock()
	defer lock.Unlock()

	absent, err := e.namespaceAbsent(ctx, entry.Namespace)
	if err != nil {
		e.logger.Warn("pending tier deletes: cannot tell if the namespace exists, kept",
			"namespace", entry.Namespace, "error", err)
		return false, false
	}

	gen := e.deleteGen(entry.Namespace)
	if !absent || (entry.genKnown && entry.Gen != gen) {
		e.logger.Error("pending tier deletes: namespace exists again or was deleted again since the failed delete; entry dropped, nothing deleted",
			"namespace", entry.Namespace, "path", entry.Path,
			"namespace_absent", absent, "entry_gen", entry.Gen, "gen", gen, "gen_known", entry.genKnown)
		return true, false
	}

	return e.deleteTierEntry(ctx, entry)
}

// retryCompactedEntry retries an object that compaction no longer needs. Its
// namespace can be there and take rows, or be gone, or be a new one with the
// same name; the object is garbage in each case, because its key has the uuid
// of a block that the manifest gave up. If a block of the manifest does have
// the path (a manifest restored from a copy, say), the entry is dropped and
// nothing is deleted.
//
// It does not take the namespace lock: appends wait on that lock, and a slow
// S3 delete would stop the writes of a live namespace. It needs no lock,
// because only a merge adds an S3 block, and each merge makes a new uuid.
func (e *Engine) retryCompactedEntry(ctx context.Context, entry tierEntry) (dropIt, failed bool) {
	blocks, err := e.manifest.ListBlocks(ctx, entry.Namespace)
	if err != nil {
		e.logger.Warn("pending tier deletes: cannot read the blocks of the namespace, kept",
			"namespace", entry.Namespace, "error", err)
		return false, false
	}

	for _, block := range blocks {
		if block.Path != entry.Path {
			continue
		}

		e.logger.Error("pending tier deletes: a block of the manifest has this path; entry dropped, nothing deleted",
			"namespace", entry.Namespace, "path", entry.Path, "block_id", block.ID)
		return true, false
	}

	return e.deleteTierEntry(ctx, entry)
}

// deleteTierEntry makes the tier delete of an entry that passed its checks.
func (e *Engine) deleteTierEntry(ctx context.Context, entry tierEntry) (dropIt, failed bool) {
	dctx, cancel := context.WithTimeout(ctx, tierRetryDeleteTimeout)
	err := e.s3.Delete(dctx, entry.Path)
	cancel()
	if err != nil && !isNotFound(err) {
		e.logger.Warn("pending tier deletes: retry failed, kept",
			"namespace", entry.Namespace, "path", entry.Path, "error", err)
		return false, true
	}

	return true, false
}

// checkTierEntry is the retry-time form of the first attempt's check.
func checkTierEntry(entry tierEntry) error {
	if err := ValidateNamespace(entry.Namespace); err != nil {
		return fmt.Errorf("%w: %v", errEntryRefused, err)
	}

	if !strings.HasPrefix(entry.Path, entry.Namespace+"/") || path.Clean(entry.Path) != entry.Path {
		return fmt.Errorf("%w: %q is not a clean path under %q", errEntryRefused, entry.Path, entry.Namespace+"/")
	}

	return nil
}

// namespaceAbsent reports that this member holds nothing of the namespace:
// no active manifest block, no unsealed WAL rows, no directory under
// LocalPath. Any doubt answers an error, which the caller reads as "keep".
func (e *Engine) namespaceAbsent(ctx context.Context, namespace string) (bool, error) {
	blocks, err := e.manifest.ListBlocks(ctx, namespace)
	if err != nil {
		return false, err
	}

	if len(blocks) > 0 {
		return false, nil
	}

	if total, ok := e.loadView(namespace).totalRows(); ok && total > 0 {
		return false, nil
	}

	_, err = os.Stat(filepath.Join(e.config.LocalPath, namespace))
	if err == nil {
		return false, nil
	}

	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}

	return false, err
}

// isNotFound reads an object that is already gone as success. The tier
// contract says Delete of a missing object is not an error, so this is a
// backstop for a tier that reports it anyway.
func isNotFound(err error) bool {
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}

	msg := err.Error()
	return strings.Contains(msg, "NoSuchKey") || strings.Contains(msg, "NotFound")
}
