// deletegen.go — the per-namespace delete generation (RFC-0029 C3 step 9).
//
// DeleteNamespace removes a namespace under its write lock, but three
// kinds of work create the namespace's files or manifest rows WITHOUT
// that lock for most of their run:
//
//   - a bootstrap install (InstallBlock) writes the block file, then
//     inserts its manifest row;
//   - a disk-cache fill (fetchBlockToDisk) streams an S3 block into
//     <LocalPath>/<ns>/blocks/;
//   - a follower AppendAt waits for the lock, then opens a WAL segment
//     under <ns>/wal/ (the namespace's first, at position 0; a fresh one
//     at any later position, before the position gap is seen).
//
// The member's install guard (RFC-0029 step 6, node/) makes bootstrap and
// the follow loop skip a namespace whose delete the directory listed, but
// the check and the work are two moments: the skip check can pass just
// BEFORE the guard goes up, and the work then runs on after the delete
// finished. Without a second check, a file lands after RemoveAll, or a
// manifest row outlives its file, until the next delete.
//
// So each namespace has a generation that DeleteNamespace moves, and each
// of the three paths takes a token (DeleteToken) when it STARTS and hands
// it to commitIfUnchanged right before it commits; if the generation
// moved, a delete ran in between and the work is discarded (its temp file
// removed, nothing registered). A caller that checks the install guard
// first takes the token BEFORE that check (node/bootstrap.go,
// replication/client.go), so a delete the guard did not yet show still
// moves the generation past it.
//
// The generation moves TWICE per delete, seqlock-style: beginDelete makes
// it odd before the delete removes anything, endDelete makes it even again
// after the last removal. An odd token never commits. Without the odd
// phase, work that STARTED while a delete was running (after its bump,
// before its RemoveAll and manifest delete) would read the bumped value
// and commit against it, landing a file or row behind the delete.
//
// The counter lives in a map no delete wipes, so it survives the namespace
// being deleted and recreated in this process. It does not survive a
// process restart, and does not need to: the race is between two
// goroutines of one process, and a restart ends every in-flight install
// and fill. The tier retry list relies on the same fact (tierretry.go).

package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"
)

// ErrNamespaceDeleted answers work discarded because the namespace was
// deleted while it was in flight (RFC-0029 C3 step 9). Nothing of it was
// committed.
var ErrNamespaceDeleted = errors.New("statefs: namespace was deleted while this work was in flight")

// nsGen is one namespace's generation. mu makes "compare, then commit" one
// step against a delete's begin; it is a lock of its own, not the
// namespace write lock, because a disk-cache fill runs on the READ path,
// and readers never take the namespace lock (namespace.go
// getNamespaceLock). Some holders of that lock read blocks while holding
// it (SetIndexes' backfill, TruncateToFork), so a fill that waited for it
// could wait on its own caller. mu is held only for a compare and one
// short commit step (a rename, a manifest insert, a cache registration),
// never across the network.
//
// deletes counts the deletes begun; deleting is true from beginDelete to
// endDelete. The token work carries is 2*deletes + deleting.
type nsGen struct {
	mu       sync.Mutex
	deletes  uint64
	deleting bool
}

func (g *nsGen) token() uint64 {
	if g.deleting {
		return 2*g.deletes + 1
	}

	return 2 * g.deletes
}

func (e *Engine) nsGenFor(namespace string) *nsGen {
	v, _ := e.deleteGens.LoadOrStore(namespace, &nsGen{})
	return v.(*nsGen)
}

// DeleteToken answers the namespace's delete generation as work that may
// create the namespace first sees it (RFC-0029 C3 step 9). Take it BEFORE
// the install guard's skip check and before fetching what will be
// installed, then pass it to InstallBlockSince or AppendAtSince: any
// delete that begins after this call discards that work. A token taken
// while a delete runs never commits.
func (e *Engine) DeleteToken(namespace string) uint64 {
	g := e.nsGenFor(namespace)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.token()
}

// deleteGen answers how many deletes of the namespace this process has
// begun. The tier retry list stamps its entries with it (tierretry.go).
func (e *Engine) deleteGen(namespace string) uint64 {
	g := e.nsGenFor(namespace)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.deletes
}

// beginDelete records a delete and answers its number. DeleteNamespace
// calls it right after it takes the namespace lock, before it removes
// anything, and calls endDelete when it is done; no commit runs between
// the two.
func (e *Engine) beginDelete(namespace string) uint64 {
	g := e.nsGenFor(namespace)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deletes++
	g.deleting = true
	return g.deletes
}

// endDelete ends what beginDelete started, after the delete's last
// removal. Work that took its token before beginDelete still fails its
// compare: the count moved.
func (e *Engine) endDelete(namespace string) {
	g := e.nsGenFor(namespace)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.deleting = false
}

// commitIfUnchanged runs commit only if no delete of the namespace has
// begun since token was taken, and none is running now; it answers
// ErrNamespaceDeleted otherwise. The compare and commit are one step
// against a delete's begin, so a delete cannot slip between them: a commit
// before the begin is something the delete then lists and removes; after
// it, commit never runs.
func (e *Engine) commitIfUnchanged(namespace string, token uint64, commit func() error) error {
	g := e.nsGenFor(namespace)
	g.mu.Lock()
	defer g.mu.Unlock()
	if token%2 == 1 || g.token() != token {
		return ErrNamespaceDeleted
	}

	return commit()
}

// deletedSince reports that a delete of the namespace began after token
// was taken, or was running when it was (an odd token).
func (e *Engine) deletedSince(namespace string, token uint64) bool {
	g := e.nsGenFor(namespace)
	g.mu.Lock()
	defer g.mu.Unlock()
	return token%2 == 1 || g.token() != token
}

// stageLocalFile writes data to a temp file beside the block's local path
// and answers the temp file's path relative to LocalPath. Install and fill
// write here first and rename into place inside commitIfUnchanged (RFC-0029
// C3 step 9, "the rename into place"): work a delete discards then removes
// only its own temp file, never the block path, which a namespace
// re-seeded under the same block ids may already hold again.
func (e *Engine) stageLocalFile(ctx context.Context, blockPath string, data io.Reader) (string, int64, error) {
	tmp := fmt.Sprintf("%s.stage-%s", blockPath, uuid.NewString())
	n, err := e.local.Write(ctx, tmp, data)
	if err != nil {
		e.discardLocalFile(tmp)
		return "", n, err
	}

	return tmp, n, nil
}

// renameIntoPlace moves a staged file onto its block path. Call it inside
// commitIfUnchanged's commit.
func (e *Engine) renameIntoPlace(tmp, blockPath string) error {
	return os.Rename(filepath.Join(e.config.LocalPath, tmp), filepath.Join(e.config.LocalPath, blockPath))
}

// discardLocalFile removes a staged file and then the directories its write
// created, if they are empty (os.Remove never removes a non-empty one): a
// discarded install must leave nothing, not even <ns>/blocks/ and <ns>/,
// which would make the namespace look present.
func (e *Engine) discardLocalFile(relPath string) {
	full := filepath.Join(e.config.LocalPath, relPath)
	_ = os.Remove(full)
	dir := filepath.Dir(full)
	for dir != e.config.LocalPath && len(dir) > len(e.config.LocalPath) {
		if os.Remove(dir) != nil {
			return
		}

		dir = filepath.Dir(dir)
	}
}
