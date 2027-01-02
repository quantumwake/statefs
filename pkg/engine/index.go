// index.go — the index seam: where the engine feeds the index subsystem
// (pkg/index) and what it asks of it. The contracts are RFC-0016 §7. The
// engine calls the namespace's Maintainer at four places that already
// exist: before the WAL append (Validate), after the WAL fsync and the
// memtable append (OnAppend), after a block is committed (OnSeal), and
// when a namespace is cut back to a fork. The one thing the index asks
// back is rows in position order, which is Read.
//
// Definitions are the engine's own state, persisted beside the store, so
// a restart recovers indexes without waiting to be told about them again.
// A Maintainer opens on the first touch of its namespace and closes with
// the engine, on delete, on truncate, on a declaration change, and — RFC-
// 0018 §12 — when a background janitor finds it idle past
// Config.IndexIdleClose. A closed store's cost (measured 2026-09-20: about
// 262 KiB of heap, 23 goroutines and 8 open files per namespace — the
// ninth file an indexed namespace holds is its own WAL segment, which a
// plain namespace pays too) is freed until the next touch reopens it and
// replays from its mark, exactly as the first open after a restart does.
// The reopen is not free: about 30-45 ms, almost all of it the Pebble
// open's fsyncs (RFC-0018 §12.2.1).

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

// ErrNoIndex is answered when a namespace declares no index of that name.
var ErrNoIndex = errors.New("statefs: no such index")

// ErrIndexOpenBusy is a first touch of a namespace whose index store must
// be opened while every opener slot (Config.IndexOpenConcurrency) is
// taken. The write is refused, not queued: the member answers 503 with
// Retry-After, and the next attempt finds either a free slot or the store
// already open.
var ErrIndexOpenBusy = errors.New("statefs: index store open capacity is in use")

// indexDefinitionsFile names the file under a namespace's index directory
// that records what the namespace declares. It and the store directory
// start with an underscore, which no index name may (pkg/index reserves
// the rest of the directory for per-index files).
const indexDefinitionsFile = "_definitions.json"

// recoveryPageRows is how many rows one Read fetches while an index is
// replaying. A page smaller than a block parses the block once per page,
// so this stays above the default rows per block.
const recoveryPageRows = 16384

// indexes is the engine's per-namespace index state: the open Maintainers,
// the namespaces known to declare nothing (so the append path does not
// read a definitions file for every row of every plain namespace), and
// the lock that serialises opening.
type indexes struct {
	// openMu guards the REGISTRY only (maintainers/undeclared): held for a
	// map check or store, never across an open. It used to be held across
	// the whole open — a Pebble open plus a replay — so every namespace's
	// first touch queued behind every other's (PERF-4).
	openMu sync.Mutex

	// declaring lets one SetIndexes at a time open a store. A declaration
	// takes no slot of openSlots, so without this lock many declarations at
	// once would open many stores at once. It comes after the namespace lock
	// and the open lock, and no open takes either of those, so a wait here
	// cannot close a cycle. Only SetIndexes takes it: a first touch of
	// another namespace never waits for it.
	declaring sync.Mutex

	maintainers sync.Map // namespace → *openIndex
	undeclared  sync.Map // namespace → struct{}: no definitions on disk
	cache       *index.Cache
	queueLimit  *index.QueueLimit // member-wide held rows; nil when unbounded
	buildLimit  *index.BuildLimit // member-wide background build throttle

	// opening is the per-namespace singleflight: namespace → *sync.Mutex.
	// Two first touches of the SAME namespace still pay for one open — the
	// second finds it in the registry when the first releases — while
	// different namespaces open side by side. Each open of a namespace's
	// indexes holds its lock from the catch-up read of the sealed rows to
	// the registry store, and a seal that finds nothing open waits on it
	// (acquireForSeal). Entries are never removed: every caller of
	// openLock gets the same mutex.
	opening sync.Map

	// openSlots bounds how many opens run at once (Config.IndexOpenConcurrency).
	// A first touch that cannot take a slot without waiting is refused with
	// ErrIndexOpenBusy: refuse, never queue.
	openSlots chan struct{}

	// beforeOpen is a test seam, called with the slot and the namespace's
	// open lock held, just before the store opens.
	beforeOpen func(namespace string)

	// afterCatchUp is a test seam, called with the namespace's open lock
	// held, after catchUpSeals read the sealed rows and before the
	// Maintainer is in the registry.
	afterCatchUp func(namespace string)

	// janitorStop/janitorDone are the idle-close goroutine's stop signal and
	// exit confirmation (nil when the janitor was never started — a
	// negative IndexIdleClose). See startIndexJanitor/stopIndexJanitor.
	janitorStop chan struct{}
	janitorDone chan struct{}

	// pendingBuilds lists the namespaces with a background build in
	// progress, so a restart resumes them (index_resume.go).
	pendingBuilds *pendingBuilds

	// idleCloses counts every store the janitor has closed for idleness,
	// answered by Engine.IndexIdleCloses (RFC-0018 §12, index_idle_closes).
	idleCloses atomic.Int64
}

// openIndex is the registry's entry for one namespace's open Maintainer:
// the Maintainer itself, when it was last used, and the lock that makes
// "using it" and "closing it" mutually exclusive.
//
// Why this lock exists, beside the Maintainer's own: the Maintainer
// guards its OWN write path (a worker's apply vs Close, RFC-0018 §8) but
// deliberately never takes it for a read (pointIndex.Lookup calls settle
// then reads the store directly — see maintainer.go's settle doc
// comment). That is fine as long as nothing can close the store out from
// under a read in progress, which used to be true only because closes
// were rare (a declaration change, a delete, a truncate) and every one of
// them ran under the namespace's write lock — a lock IndexOf never took,
// so even that was closer to lucky timing than a guarantee. The idle
// janitor makes closes routine, so this lock makes the guarantee real: a
// use (the tap, through acquireOpenIndex/acquireIfOpen, or a caller
// holding the index.Index IndexOf handed it) holds the read side for as
// long as it touches the Maintainer; a close takes the write side first.
// closeIndexes waits for it — a declaration change or a delete must
// happen, not merely happen eventually; the janitor only TryLocks, since
// it has its own schedule and a busy namespace is tried again next wake.
//
// closed is set under the write side by whoever closes this entry, and
// checked by every acquirer under the read side: it is what lets a caller
// who already had a pointer to this entry (a sync.Map Load that raced a
// close) notice and retry instead of using a Maintainer that Close() has
// just run out from under it. The entry leaves the registry only once
// Close has finished — see closeEntryLocked for why that ordering is not
// optional.
type openIndex struct {
	maintainer index.Maintainer
	useLock    sync.RWMutex
	closed     bool // guarded by useLock

	// lastUseNanos is a Unix-nanosecond timestamp of this namespace's most
	// recent use (see acquireOpenIndex/acquireIfOpen). The two REPORTERS
	// never stamp it — IndexStates, which takes no lock at all, and
	// IndexStoreMetrics, which holds the entry but goes through
	// holdOpenEntry rather than acquireIfOpen precisely so it does not: a
	// heartbeat asks IndexStates for every namespace on every beat, and
	// reporting on a store must not keep an untouched store's clock
	// running, or the janitor would never see anything idle.
	lastUseNanos atomic.Int64
}

func newOpenIndex(maintainer index.Maintainer) *openIndex {
	entry := &openIndex{maintainer: maintainer}
	entry.lastUseNanos.Store(time.Now().UnixNano())
	return entry
}

// acquireOpenIndex/acquireIfOpen/IndexOf answer the engine's shared
// noopRelease (budget.go) on every path that never took the use lock (no
// declarations, an error, nothing open), so a call site can
// unconditionally call or defer it.

func (e *Engine) indexDirectory(namespace string) string {
	return filepath.Join(e.config.LocalPath, namespace, "index")
}

// SetIndexes declares the indexes of a namespace, replacing any earlier
// declaration. The namespace's Maintainer is reopened with the new
// declaration, then the definitions are persisted. The reopen leaves an
// unchanged index as it was and fills a new one (or one whose definition
// changed, which includes a raised Generation: the rebuild) from position
// zero. A small backlog is filled before this returns; a large one is
// filled by a throttled background build (pkg/index build.go) and the
// index reports "building" until it reaches the head. It takes the
// namespace write lock, so no append runs while the declaration changes,
// but it does not hold it for a large backfill.
//
//	namespace   the namespace the indexes are declared on.
//	definitions the full declaration; an empty slice drops every index.
func (e *Engine) SetIndexes(ctx context.Context, namespace string, definitions []index.Definition) error {
	if err := ValidateNamespace(namespace); err != nil {
		return err
	}

	done, err := e.enter()
	if err != nil {
		return err
	}

	defer done()
	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()

	// A declaration change closes the namespace's store and opens a new one
	// in its place, or removes the directory for a drop. The namespace write
	// lock alone does not make that atomic against a READ: a lookup takes no
	// namespace lock, so its first touch (acquireOpenIndex →
	// openMaintainerLocked) could open the same directory in the gap, or
	// while the directory goes. The namespace's open lock keeps that touch
	// out, because openMaintainerLocked holds it across its whole open. It
	// also makes a seal that commits during this open wait for the registry
	// store below, so its block reaches the new Maintainer (acquireForSeal).
	openLock := e.indexes.openLock(namespace)
	openLock.Lock()
	defer openLock.Unlock()

	// openMu is not held here: every first touch of every namespace takes it,
	// so a slow open below would stop them all. Only the registry store at the
	// end takes it. closeIndexes needs the open lock alone.
	e.closeIndexes(namespace)
	if len(definitions) == 0 {
		e.noteIndexBuilds(namespace, false)
		return os.RemoveAll(e.indexDirectory(namespace))
	}

	if err := os.MkdirAll(e.indexDirectory(namespace), 0o755); err != nil {
		return err
	}

	// Open first, persist second: a declaration that cannot be built (a
	// backfill that fails) must not become a declaration that fails every
	// later write. The earlier declaration, if any, stays on disk until
	// the new one has opened.
	maintainer, err := e.openDeclared(ctx, namespace, definitions)
	if err != nil {
		return err
	}

	encoded, err := json.MarshalIndent(definitions, "", "  ")
	if err != nil {
		maintainer.Close()
		return err
	}

	path := filepath.Join(e.indexDirectory(namespace), indexDefinitionsFile)
	if err := os.WriteFile(path+".tmp", encoded, 0o644); err != nil {
		maintainer.Close()
		return err
	}

	if err := os.Rename(path+".tmp", path); err != nil {
		maintainer.Close()
		return err
	}

	e.indexes.openMu.Lock()
	e.indexes.maintainers.Store(namespace, newOpenIndex(maintainer))
	e.indexes.openMu.Unlock()
	e.noteIndexBuilds(namespace, maintainer.Building())
	return nil
}

// openDeclared is openIndexes for a declaration, one at a time in the
// engine (see indexes.declaring). The caller holds the namespace lock and
// the namespace's open lock.
func (e *Engine) openDeclared(ctx context.Context, namespace string, definitions []index.Definition) (index.Maintainer, error) {
	e.indexes.declaring.Lock()
	defer e.indexes.declaring.Unlock()
	return e.openIndexes(ctx, namespace, definitions)
}

// IndexDefinitions answers what a namespace declares, or nil when it
// declares nothing.
func (e *Engine) IndexDefinitions(namespace string) ([]index.Definition, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	encoded, err := os.ReadFile(filepath.Join(e.indexDirectory(namespace), indexDefinitionsFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var definitions []index.Definition
	if err := json.Unmarshal(encoded, &definitions); err != nil {
		return nil, fmt.Errorf("index definitions of %s: %w", namespace, err)
	}

	return definitions, nil
}

// IndexOf answers the read port of one declared index, opening the
// namespace's indexes on first touch, plus a release the caller MUST call
// exactly once when it is done using the answer (a deferred call right
// after a successful IndexOf is the normal shape). The release is what
// keeps the idle janitor (or any other close) from closing the store
// while a Lookup, Range, or Nearest call the caller makes AFTER IndexOf
// returns is still reading it — IndexOf itself no longer touches the
// store once it hands the index.Index back, so nothing here would
// otherwise stop a close from running concurrently with that later call.
// release is always non-nil, including on an error, so a call site can
// unconditionally call or defer it. Assert PointIndex, RangeIndex, or
// VectorIndex on the result as the declared type allows.
func (e *Engine) IndexOf(ctx context.Context, namespace, name string) (index.Index, func(), error) {
	done, err := e.enter()
	if err != nil {
		return nil, noopRelease, err
	}

	defer done()
	maintainer, release, err := e.acquireOpenIndex(ctx, namespace)
	if err != nil {
		return nil, noopRelease, err
	}

	if maintainer == nil {
		release()
		return nil, noopRelease, fmt.Errorf("%w: %s on %s", ErrNoIndex, name, namespace)
	}

	found, ok := maintainer.Index(name)
	if !ok {
		release()
		return nil, noopRelease, fmt.Errorf("%w: %s on %s", ErrNoIndex, name, namespace)
	}

	return found, release, nil
}

// IndexStates answers what the heartbeat reports for a namespace: per
// index, its state and the position it is built through. It reports only
// indexes that are open; it never opens them, because a heartbeat across
// a member's namespaces must not replay every one of them, and it never
// touches lastUseNanos: it is asked for EVERY namespace on EVERY
// heartbeat, so counting it as a use would keep an idle store's clock
// running forever and the janitor would never find anything to close.
// Nil when the namespace has no open indexes.
//
// It is also the ONE reader that takes no use lock, so that a heartbeat
// over every namespace never waits on a close. That is safe for exactly
// what States reads and nothing more: each index's own atomic mark, over
// a slice and a map that pkg/index writes once while opening and never
// touches again. A reader that needed anything else — the store's own
// counters, say — would have to hold the entry; IndexStoreMetrics does,
// for that reason.
func (e *Engine) IndexStates(ctx context.Context, namespace string) (map[string]index.State, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	done, err := e.enter()
	if err != nil {
		return nil, err
	}

	defer done()
	open, found := e.indexes.maintainers.Load(namespace)
	if !found {
		return nil, nil
	}

	return open.(*openIndex).maintainer.States(), nil
}

// IndexStoreMetrics answers what a namespace's index store reports about
// its own flushes, compactions, and write stalls. Like IndexStates it only
// reports an already-open namespace, never opens one, and never counts as
// a use — it does not stamp lastUseNanos, so asking a member what its
// stores are doing cannot keep the janitor from closing them. It is for
// diagnosing a slow append path: a non-zero stall count says the tap
// waited on the store.
//
// Unlike IndexStates it DOES hold the entry while it reads, and therefore
// waits out a close in progress on that namespace. It has to: the answer
// comes from Pebble's own DB.Metrics(), which races DB.Close() inside
// Pebble's file cache — a real data race, caught by -race against the
// idle janitor, not a theoretical one. Holding the read side is cheap
// here in a way it would not be on the heartbeat's path: this is a
// diagnostic, asked for one namespace at a time.
func (e *Engine) IndexStoreMetrics(namespace string) (index.StoreMetrics, bool) {
	entry, found := e.holdOpenEntry(namespace)
	if !found {
		return index.StoreMetrics{}, false
	}

	defer entry.useLock.RUnlock()
	return entry.maintainer.StoreMetrics(), true
}

// IndexStoresOpen answers how many namespaces have an open index store
// right now (index_stores_open, RFC-0018 §12) — the operator-visible proof
// that the idle janitor is doing something: on a member with indexed
// namespaces it should fall towards the number actually in use as
// Config.IndexIdleClose passes, not sit at "every namespace ever touched".
func (e *Engine) IndexStoresOpen() int {
	count := 0
	e.indexes.maintainers.Range(func(_, _ any) bool {
		count++
		return true
	})

	return count
}

// IndexIdleCloses answers how many times the janitor has closed a store
// for idleness since this engine started (index_idle_closes, RFC-0018
// §12). A member whose indexed namespaces go idle but whose counter never
// rises means IndexIdleClose is negative (disabled) or nothing is idle.
func (e *Engine) IndexIdleCloses() int64 {
	return e.indexes.idleCloses.Load()
}

// acquireOpenIndex answers namespace's open Maintainer, opening it on
// first touch if it declares indexes, held for use: the caller MUST call
// the returned release exactly once when done touching the Maintainer,
// including when it answers (nil, noopRelease, nil) for a namespace that
// declares nothing. Every tap (Validate, OnAppend) goes through this, so
// the returned Maintainer is guaranteed usable until release runs — see
// openIndex's own doc comment for why that guarantee needs a lock at all.
//
// Opening replays rows from each index's mark, so the first touch after a
// restart (or after the janitor closed it) pays for whatever was
// unflushed at the last stop. Opening also reconciles an index that is
// AHEAD of its data, which a truncate or a whole-namespace archive leaves
// behind: postings past the head are cut, so the adopted rows at those
// positions are indexed when they arrive.
func (e *Engine) acquireOpenIndex(ctx context.Context, namespace string) (index.Maintainer, func(), error) {
	for {
		if maintainer, release, found := e.acquireIfOpen(namespace); found {
			return maintainer, release, nil
		}

		if _, known := e.indexes.undeclared.Load(namespace); known {
			return nil, noopRelease, nil
		}

		if err := e.openMaintainerLocked(ctx, namespace); err != nil {
			return nil, noopRelease, err
		}

		// Loop back: the entry is now installed (found next iteration),
		// recorded undeclared, or another opener already won the race —
		// every outcome is handled by trying again rather than by
		// threading a fourth return value through openMaintainerLocked.
	}
}

// acquireIfOpen answers namespace's ALREADY-open Maintainer, held for use,
// or found=false when nothing is open — it never opens one (OnSeal must
// not: see indexOnSeal's own comment). Like acquireOpenIndex, the caller
// releases exactly once when found is true. Being a USE, it stamps the
// idle clock, which is the one thing holdOpenEntry below does not do.
func (e *Engine) acquireIfOpen(namespace string) (index.Maintainer, func(), bool) {
	entry, found := e.holdOpenEntry(namespace)
	if !found {
		return nil, noopRelease, false
	}

	entry.lastUseNanos.Store(time.Now().UnixNano())
	return entry.maintainer, entry.useLock.RUnlock, true
}

// holdOpenEntry takes the read side of namespace's registry entry and
// answers it still held, or found=false when nothing is open. The caller
// RUnlocks it. It stamps nothing: a USE goes through acquireIfOpen, which
// stamps; a REPORT (IndexStoreMetrics) goes through this directly, since
// reporting must not keep an untouched store's idle clock running.
//
// The retry loop is what closes the one race a registry lookup alone
// cannot: a caller may already hold the *openIndex pointer from a Load
// that happened just before a close claimed it. Taking useLock.RLock()
// answers whether that close has happened (closed==true, guarded by the
// same lock) — if so, looking again answers correctly, finding either
// nothing (the close has finished and left the registry) or a freshly
// reopened entry.
func (e *Engine) holdOpenEntry(namespace string) (*openIndex, bool) {
	for {
		raw, found := e.indexes.maintainers.Load(namespace)
		if !found {
			return nil, false
		}

		entry := raw.(*openIndex)
		entry.useLock.RLock()
		if entry.closed {
			entry.useLock.RUnlock()
			continue
		}

		return entry, true
	}
}

// openMaintainerLocked opens namespace's declared indexes and installs
// them in the registry, under the namespace's open lock (openLock), so two
// callers racing to touch the same new namespace do not both pay for an
// Open. openMu guards only its registry looks and the store. Returns
// having done nothing (not an error) when another goroutine already won
// that race, or the namespace declares nothing — acquireOpenIndex's loop
// reads either outcome off the registry on its next pass.
func (e *Engine) openMaintainerLocked(ctx context.Context, namespace string) error {
	if e.indexes.known(namespace) {
		return nil
	}

	// Singleflight per namespace: a second first-touch of this namespace
	// waits for the first's open, then finds the registry filled. Other
	// namespaces are not behind this lock.
	nsMu := e.indexes.openLock(namespace)
	nsMu.Lock()
	defer nsMu.Unlock()
	if e.indexes.known(namespace) {
		return nil
	}

	definitions, err := e.IndexDefinitions(namespace)
	if err != nil {
		return err
	}

	if len(definitions) == 0 {
		e.indexes.openMu.Lock()
		e.indexes.undeclared.Store(namespace, struct{}{})
		e.indexes.openMu.Unlock()
		return nil
	}

	// A slot, or a refusal — never a wait: the append path is behind this.
	select {
	case e.indexes.openSlots <- struct{}{}:
	default:
		return ErrIndexOpenBusy
	}
	defer func() { <-e.indexes.openSlots }()

	if e.indexes.beforeOpen != nil {
		e.indexes.beforeOpen(namespace)
	}

	maintainer, err := e.openIndexes(ctx, namespace, definitions)
	if err != nil {
		return err
	}

	e.indexes.openMu.Lock()
	e.indexes.maintainers.Store(namespace, newOpenIndex(maintainer))
	e.indexes.openMu.Unlock()
	if maintainer.Building() {
		e.noteIndexBuilds(namespace, true)
	}

	return nil
}

// openLock answers namespace's open lock (see opening). Load first: most
// calls find the mutex, and LoadOrStore would allocate one each time.
func (x *indexes) openLock(namespace string) *sync.Mutex {
	if raw, found := x.opening.Load(namespace); found {
		return raw.(*sync.Mutex)
	}

	raw, _ := x.opening.LoadOrStore(namespace, &sync.Mutex{})
	return raw.(*sync.Mutex)
}

// known reports whether the registry already answers namespace — an open
// Maintainer, or the record that it declares nothing.
func (x *indexes) known(namespace string) bool {
	x.openMu.Lock()
	defer x.openMu.Unlock()
	if _, found := x.maintainers.Load(namespace); found {
		return true
	}

	_, undeclared := x.undeclared.Load(namespace)
	return undeclared
}

// openIndexes opens a namespace's indexes from a declaration, cuts any
// index that is ahead of the data, and gives a file-backed index the
// seals it missed. The caller decides whether to keep the result.
func (e *Engine) openIndexes(ctx context.Context, namespace string, definitions []index.Definition) (index.Maintainer, error) {
	options := index.Options{
		Cache:            e.indexes.cache,
		MemTableBytes:    e.config.IndexMemTableBytes,
		MaxQueuedRows:    e.config.IndexMaxQueuedRows,
		QueueLimit:       e.indexes.queueLimit,
		MaxRangePostings: e.config.IndexMaxRangePostings,
		SyncBuildRows:    e.config.IndexSyncBuildRows,
		BuildLimit:       e.indexes.buildLimit,
	}
	maintainer, err := index.Open(ctx, e.indexDirectory(namespace), definitions, rowScanner{engine: e, namespace: namespace}, options)
	if err != nil {
		return nil, fmt.Errorf("open indexes of %s: %w", namespace, err)
	}

	head, err := e.logicalRowCount(ctx, namespace)
	if err != nil {
		maintainer.Close()
		return nil, err
	}

	for name, state := range maintainer.States() {
		if state.BuiltThrough < head {
			continue
		}

		e.logger.Warn("index ahead of its data; cutting to the head",
			"namespace", namespace, "index", name, "built_through", state.BuiltThrough, "head", head)
		if err := maintainer.OnTruncate(ctx, head); err != nil {
			maintainer.Close()
			return nil, err
		}

		break
	}

	if err := e.catchUpSeals(ctx, namespace, maintainer); err != nil {
		maintainer.Close()
		return nil, err
	}

	if e.indexes.afterCatchUp != nil {
		e.indexes.afterCatchUp(namespace)
	}

	return maintainer, nil
}

// catchUpSeals tells a freshly opened Maintainer about every block that
// sealed past the lowest index mark, in row order. A file-backed index
// advances only at seal, and the seals for those blocks happened before
// this open, or never reached the index: after a crash between a seal
// and its sidecar, or when the index was declared over existing data.
// Replay has just put the rows in its tail; these calls move them to
// disk. Store-backed indexes ignore the calls.
func (e *Engine) catchUpSeals(ctx context.Context, namespace string, maintainer index.Maintainer) error {
	lowest, found := int64(-1), false
	for _, state := range maintainer.States() {
		if state.State == index.StateBuilding {
			continue // a background build writes its own files
		}

		if !found || state.BuiltThrough < lowest {
			lowest, found = state.BuiltThrough, true
		}
	}

	if !found {
		return nil
	}

	sealed, err := e.manifest.GetNamespaceRowCount(ctx, namespace)
	if err != nil {
		return err
	}

	if lowest+1 >= sealed {
		return nil
	}

	blocks, err := e.manifest.ListBlocksInRange(ctx, namespace, lowest+1, sealed-1)
	if err != nil {
		return err
	}

	sort.Slice(blocks, func(i, j int) bool { return blocks[i].RowStart < blocks[j].RowStart })
	for _, block := range blocks {
		if err := maintainer.OnSeal(ctx, block.RowStart, block.RowEnd); err != nil {
			return err
		}
	}

	return nil
}

// closeIndexes closes and forgets a namespace's Maintainer, if open, and
// forgets whether the namespace was undeclared, so the next touch looks
// at the disk again.
//
// It takes the write side of the entry's use lock and holds it across the
// close, which is what makes this call wait out any use already in
// progress — a tap mid-Validate/OnAppend/OnSeal, or a caller still holding
// a index.Index handle IndexOf gave it — rather than close under it (see
// openIndex's own doc comment). Every existing caller (SetIndexes,
// DeleteNamespace, truncate, and a worker's own failure) already runs
// under the namespace's write lock or reacts to a failure that must be
// dealt with now, so waiting here is correct; the janitor is the one
// caller for whom that is wrong, and it uses tryCloseIdleIndex instead,
// which TryLocks and skips a busy namespace rather than waiting for it.
func (e *Engine) closeIndexes(namespace string) {
	e.indexes.undeclared.Delete(namespace)
	raw, found := e.indexes.maintainers.Load(namespace)
	if !found {
		return
	}

	entry := raw.(*openIndex)
	entry.useLock.Lock()
	defer entry.useLock.Unlock()

	if entry.closed {
		return // another close won the lock first and finished the job
	}

	if err := e.closeEntryLocked(namespace, entry); err != nil {
		e.logger.Warn("index close failed", "namespace", namespace, "error", err)
	}
}

// closeEntryLocked closes entry's Maintainer and only THEN takes it out of
// the registry. The caller holds the write side of entry.useLock.
//
// The order is the whole point. A namespace's index directory carries a
// Pebble lock that is released at the end of Close, and the next acquirer
// opens that directory the instant the registry says nothing is open — so
// removing the entry first opens a window, as wide as a flush and close,
// in which an append or a lookup tries to open a second Pebble store on
// the same directory and fails with "lock held by current process". With
// the entry left in place under the write lock, that acquirer blocks on
// the read side instead, sees closed, looks again, and finds either
// nothing (the close is done; its own open is clean) or a fresh entry
// somebody else opened.
//
// The entry leaves the registry even when Close reports an error: a
// Maintainer whose close failed is not usable, and the next touch must
// open a fresh one.
func (e *Engine) closeEntryLocked(namespace string, entry *openIndex) error {
	entry.closed = true
	err := entry.maintainer.Close()
	e.indexes.maintainers.Delete(namespace)
	return err
}

// closeAllIndexes closes every open Maintainer and the shared cache, on
// engine shutdown. Called after stopIndexJanitor, so nothing else is
// closing a store concurrently; closeIndexes's own locking still applies,
// harmlessly, since nothing is using an index at shutdown either.
func (e *Engine) closeAllIndexes() {
	e.indexes.maintainers.Range(func(namespace, _ any) bool {
		e.closeIndexes(namespace.(string))
		return true
	})

	if e.indexes.cache != nil {
		e.indexes.cache.Close()
		e.indexes.cache = nil
	}
}

// indexValidate runs before the WAL append: the one place an index may
// refuse a write. Indexes that cannot be opened do not refuse anything;
// the failure is logged and the write goes on without the tap, so a
// broken index never makes a namespace unwritable. release runs before
// this returns either way, well before any caller could try to close the
// namespace's indexes over what Validate found.
func (e *Engine) indexValidate(ctx context.Context, namespace string, records []types.Record) error {
	maintainer, release, err := e.acquireOpenIndex(ctx, namespace)
	defer release() // on every path, error included: see IndexOf on why release is never nil
	if errors.Is(err, ErrIndexOpenBusy) {
		// The one open failure that IS a refusal: every opener slot is
		// taken, and the rule is refuse, never queue. The member turns it
		// into 503 + Retry-After; the next attempt finds a slot or the
		// store already open. A broken index still never refuses (below).
		return err
	}

	if err != nil {
		e.logIndexFailure("index open on validate", namespace, err)
		return nil
	}

	if maintainer == nil {
		return nil
	}

	return maintainer.Validate(records)
}

// indexOnAppend is the tap. An index failure never fails the append: the
// rows are durable, the Maintainer is closed so its marks stay where the
// store agrees with them, and the next touch reopens it and replays the
// gap — which is also why a row can never be lost to an idle close. The
// use lock already rules out a close running DURING this OnAppend, so the
// only ways to reach the repair below are an open that failed and a
// Maintainer that failed; either way the rows are durable before this
// runs, so the next acquireOpenIndex on this namespace opens a fresh
// Maintainer whose recovery replay starts from the last committed mark
// and picks the rows back up.
//
// release runs before closeIndexes, never after: closeIndexes takes the
// same entry's use lock for the write side, and this goroutine already
// holds the read side via acquireOpenIndex — calling closeIndexes first
// would deadlock against itself.
func (e *Engine) indexOnAppend(ctx context.Context, namespace string, rowStart int64, records []types.Record) {
	maintainer, release, err := e.acquireOpenIndex(ctx, namespace)
	if err != nil || maintainer == nil {
		release()
		e.logIndexFailure("index open on append", namespace, err)
		return
	}

	appendErr := maintainer.OnAppend(rowStart, records)
	release()

	if appendErr != nil {
		e.logIndexFailure("index append", namespace, appendErr)
		e.closeIndexes(namespace)
	}
}

// indexOnSeal tells the namespace's indexes a block is committed. It runs
// under the seal lock rather than the namespace write lock; the Maintainer
// serialises against the tap itself. Like OnAppend it must not open a
// namespace nobody has otherwise touched (acquireForSeal never does), and
// release must run before closeIndexes for the same reason OnAppend's
// must: closeIndexes blocks on the write side of a lock this goroutine
// already holds the read side of.
func (e *Engine) indexOnSeal(ctx context.Context, namespace string, rowStart, rowEnd int64) {
	maintainer, release, found := e.acquireForSeal(namespace)
	if !found {
		return
	}

	sealErr := maintainer.OnSeal(ctx, rowStart, rowEnd)
	release()

	if sealErr != nil && !errors.Is(sealErr, index.ErrClosed) {
		e.logIndexFailure("index seal", namespace, sealErr)
		e.closeIndexes(namespace)
	}
}

// acquireForSeal is acquireIfOpen for a block that is committed. An open
// of the namespace's indexes reads the sealed rows for its catch-up, and
// only after that puts the Maintainer in the registry. A seal that commits
// between the two finds nothing open, and nothing tells the index about its
// block later: a file-backed index gets no sidecar for it, and its mark
// stays below the sealed rows while it reports ready. So a seal that finds
// nothing open waits out an open in progress, under the open lock that the
// open holds across both steps, and looks again. When it still finds
// nothing, the next open reads this block in its catch-up.
//
// The seal lock comes before the open lock here, as in commitInstall, and
// no open takes a seal lock, so the wait cannot close a cycle.
//
// The cost: the seal waits for the whole open, which is one store open, a
// backfill of at most IndexSyncBuildRows rows and the catch-up (about 0.9 s
// at a 17,000-row backlog in a test). The default serial sealer has one
// goroutine for every namespace, so other namespaces seal inline for that
// time. With SealWorkers above one, the other workers go on sealing.
func (e *Engine) acquireForSeal(namespace string) (index.Maintainer, func(), bool) {
	if maintainer, release, found := e.acquireIfOpen(namespace); found {
		return maintainer, release, true
	}

	openLock := e.indexes.openLock(namespace)
	openLock.Lock()
	defer openLock.Unlock()
	return e.acquireIfOpen(namespace)
}

func (e *Engine) logIndexFailure(what, namespace string, err error) {
	if err == nil {
		return
	}

	e.logger.Error(what+" failed; the index falls behind and replay will repair it", "namespace", namespace, "error", err)
}

// rowScanner is the RowScanner the engine hands its indexes: Read, paged,
// without the closed-gate, because the caller already holds it.
type rowScanner struct {
	engine    *Engine
	namespace string
}

// scanRetries is how many times ScanFrom asks again when a page comes back
// empty with more rows promised. readRows can answer that during a seal,
// when a segment is retired between two of its steps; it is transient, and
// a scan that stopped there would leave the index behind with no error.
const scanRetries = 20

func (scanner rowScanner) ScanFrom(ctx context.Context, position int64, visit func(int64, types.Record) error) error {
	emptyPages := 0
	for {
		page, err := scanner.engine.readRows(ctx, scanner.namespace, position, recoveryPageRows)
		if err != nil {
			return err
		}

		for offset, record := range page.Records {
			if err := visit(position+int64(offset), record); err != nil {
				return err
			}
		}

		if !page.HasMore {
			return nil
		}

		if len(page.Records) == 0 {
			emptyPages++
			if emptyPages > scanRetries {
				return fmt.Errorf("scan of %s stalled at position %d with rows still promised", scanner.namespace, position)
			}

			time.Sleep(10 * time.Millisecond)
			continue
		}

		emptyPages = 0
		position = page.NextOffset
	}
}

// buildPageBytes bounds one page a background build reads (ScanPage), on
// top of its row limit: a build of a namespace with large rows must not
// take a large slice of the member's memory for one step.
const buildPageBytes = 16 << 20

// Extent answers the namespace's head (its row count) and how many of
// those rows are in committed blocks: index.ExtentScanner, which an index
// open uses to choose between an on-the-spot replay and a background
// build.
func (scanner rowScanner) Extent(ctx context.Context) (head, sealed int64, err error) {
	head, err = scanner.engine.logicalRowCount(ctx, scanner.namespace)
	if err != nil {
		return 0, 0, err
	}

	sealed, err = scanner.engine.manifest.GetNamespaceRowCount(ctx, scanner.namespace)
	if err != nil {
		return 0, 0, err
	}

	return head, sealed, nil
}

// ScanPage visits at most limit rows from position, reading pages no
// larger than limit rows or buildPageBytes: index.PageScanner, the read a
// background build steps through. It ends early, without an error, at the
// head.
func (scanner rowScanner) ScanPage(ctx context.Context, position int64, limit int, visit func(int64, types.Record) error) error {
	emptyPages := 0
	for remaining := int64(limit); remaining > 0; {
		page, err := scanner.engine.readRowsBounded(ctx, scanner.namespace, position, min(remaining, recoveryPageRows), buildPageBytes)
		if err != nil {
			return err
		}

		for offset, record := range page.Records {
			if err := visit(position+int64(offset), record); err != nil {
				return err
			}
		}

		if !page.HasMore {
			return nil
		}

		if len(page.Records) == 0 {
			emptyPages++
			if emptyPages > scanRetries {
				return fmt.Errorf("scan of %s stalled at position %d with rows still promised", scanner.namespace, position)
			}

			time.Sleep(10 * time.Millisecond)
			continue
		}

		emptyPages = 0
		remaining -= int64(len(page.Records))
		position = page.NextOffset
	}

	return nil
}

// newIndexBuildLimit answers the engine-wide background build throttle
// from its Config (IndexBuildConcurrency, IndexBuildRowsPerSecond).
func newIndexBuildLimit(config Config) *index.BuildLimit {
	concurrency := config.IndexBuildConcurrency
	if concurrency <= 0 {
		concurrency = DefaultIndexBuildConcurrency
	}

	rate := config.IndexBuildRowsPerSecond
	if rate == 0 {
		rate = DefaultIndexBuildRowsPerSecond
	}

	return index.NewBuildLimit(concurrency, rate)
}

// ---- idle close (RFC-0018 §12) ------------------------------------------

// indexIdleClose answers the janitor's TTL: Config.IndexIdleClose, with
// zero resolved to DefaultIndexIdleClose. A zero-value Config must not
// silently mean "never" — the same convention node.Config.FeedIdleEvict
// uses — so unlike Config's other "0 ⇒ default/disabled" knobs, zero here
// means "unset" and a negative value is what disables the janitor.
func (e *Engine) indexIdleClose() time.Duration {
	if e.config.IndexIdleClose == 0 {
		return DefaultIndexIdleClose
	}

	return e.config.IndexIdleClose
}

// startIndexJanitor launches the background goroutine that closes an
// index store nobody has used in indexIdleClose(), freeing the Pebble
// memtable, cache handle, goroutines and file descriptors it holds — the
// whole measured cost of an idle indexed namespace (RFC-0018 §12). A
// negative TTL disables it outright: the goroutine is never started, the
// same shape startWALSweeper uses for SegmentMaxAge<=0, so stopIndexJanitor
// has one no-op-safe case to handle rather than a goroutine that runs and
// immediately returns.
func (e *Engine) startIndexJanitor() {
	ttl := e.indexIdleClose()
	if ttl < 0 {
		return
	}

	period := ttl / 4
	if period < time.Second {
		period = time.Second
	}

	e.indexes.janitorStop = make(chan struct{})
	e.indexes.janitorDone = make(chan struct{})
	go func() {
		defer close(e.indexes.janitorDone)
		ticker := time.NewTicker(period)
		defer ticker.Stop()

		for {
			select {
			case <-e.indexes.janitorStop:
				return
			case <-ticker.C:
				e.closeIdleIndexes(ttl)
				e.sweepFinishedBuilds()
			}
		}
	}()
}

// stopIndexJanitor stops the background goroutine and waits for it to
// exit. No-op if the janitor was never started (a negative TTL).
func (e *Engine) stopIndexJanitor() {
	if e.indexes.janitorStop == nil {
		return
	}

	close(e.indexes.janitorStop)
	<-e.indexes.janitorDone
	e.indexes.janitorStop = nil
}

// closeIdleIndexes closes every open index store whose last use is older
// than ttl. It snapshots the idle set with a lock-free Range and only then
// tries each one, so building the list never holds up a use; a namespace
// that stops being idle between the snapshot and the try is caught by
// tryCloseIdleIndex's own re-check under the lock.
func (e *Engine) closeIdleIndexes(ttl time.Duration) {
	deadline := time.Now().Add(-ttl).UnixNano()

	var idle []string
	e.indexes.maintainers.Range(func(key, value any) bool {
		if value.(*openIndex).lastUseNanos.Load() <= deadline {
			idle = append(idle, key.(string))
		}

		return true
	})

	for _, namespace := range idle {
		e.tryCloseIdleIndex(namespace, deadline)
	}
}

// tryCloseIdleIndex closes namespace's index store if it is still idle,
// TryLocking the entry's use lock rather than waiting for it: the janitor
// has its own schedule and nowhere else to be, so a namespace mid-append
// or mid-lookup right now is simply tried again next wake, exactly as
// idle as it would have been then. Re-checks lastUseNanos under the lock,
// since closeIdleIndexes's snapshot and this call are not atomic with each
// other — a use that started and finished in between must not be closed
// out from under the row it just indexed.
//
// A use stamps lastUseNanos when it ACQUIRES, not when it releases, so a
// use that runs longer than the TTL — a vector search over a large tail,
// say — leaves a stamp that already looks idle while it is still running.
// That is safe (its read lock is held, so TryLock fails for as long as it
// runs) and it means the store is closed on the first wake AFTER such a
// use ends rather than a TTL later, which is the right answer: by then
// nothing is using it.
func (e *Engine) tryCloseIdleIndex(namespace string, deadline int64) {
	raw, found := e.indexes.maintainers.Load(namespace)
	if !found {
		return
	}

	entry := raw.(*openIndex)
	if !entry.useLock.TryLock() {
		return
	}

	defer entry.useLock.Unlock()
	if entry.closed || entry.lastUseNanos.Load() > deadline {
		return
	}

	// A store with a background build is not idle: closing it would stop
	// the build until the namespace's next touch, which may never come.
	if entry.maintainer.Building() {
		return
	}

	if err := e.closeEntryLocked(namespace, entry); err != nil {
		e.logger.Warn("index idle close failed", "namespace", namespace, "error", err)
		return
	}

	e.indexes.idleCloses.Add(1)
}
