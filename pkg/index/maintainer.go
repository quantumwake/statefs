package index

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/quantumwake/statefs/pkg/types"
)

// storeDirectory is where the Pebble store lives under the namespace's
// index directory. The underscore keeps it out of the index names.
const storeDirectory = "_store"

// recoveryBatchRows is how many replayed rows share one batch during Open.
// Each batch also carries the markers, so a crash mid-recovery loses at
// most this many rows of work, and they are replayed again.
const recoveryBatchRows = 1024

// ErrClosed is answered by every call on a closed Maintainer.
var ErrClosed = errors.New("index: maintainer is closed")

// ErrBehind is answered by OnAppend when a batch starts past what an index
// has seen: rows arrived that the index was never offered (a failed batch,
// a bootstrap that installed blocks, a replay that stopped short). The
// index must not advance over them, so the call refuses; the engine closes
// the Maintainer and the next open replays from the mark.
var ErrBehind = errors.New("index: behind the rows; replay needed")

// builtIndex is what the Maintainer asks of one index, whatever its type.
// The Maintainer owns the batches and the markers; an index owns how it
// stores postings and when it becomes durable. Two shapes are expected:
//
//   - A store-backed type (hash, btree) adds its entries to the batch it is
//     handed and is durable when the batch flushes, so its mark advances
//     with every batch.
//   - A file-backed type (vector, RFC-0016 §6) keeps its unsealed rows in
//     memory and writes an immutable file per sealed block, so its mark
//     advances only at onSeal. Replay from that mark refills its memory.
//
// Either way the mark is the marker entry in the store, written by the
// Maintainer in the same batch as the work it describes.
type builtIndex interface {
	Index

	// validate may refuse a record before anything is durable, and it is
	// the one place that may change one (a declared column canonicalised
	// in place).
	validate(record types.Record) error

	// onRow indexes one row at position, which is above the index's mark.
	// batch is the store batch this row rides in; a file-backed type may
	// ignore it. onRow only reads the record.
	onRow(batch *pebble.Batch, position int64, record types.Record) error

	// expectsNext is the position the index expects to be offered next:
	// one past the last row it has seen, durable or not. A batch that
	// starts later than this has a gap in front of it.
	expectsNext() int64

	// markAfterRows answers the position the index is built through once a
	// batch carrying rows through lastPosition applies. A store-backed
	// type answers lastPosition; a file-backed type answers its current
	// mark, because its memory is not durable. Never below the current
	// mark.
	markAfterRows(lastPosition int64) int64

	// onSeal is told the block covering [rowStart, rowEnd] is committed,
	// and answers the mark after whatever it did about that.
	onSeal(ctx context.Context, rowStart, rowEnd int64) (int64, error)

	// onTruncate removes every posting at or above fork, durable or in
	// memory, adding store deletions to batch, and answers the mark after
	// the cut. Called for every index on every truncate.
	onTruncate(ctx context.Context, batch *pebble.Batch, fork int64) (int64, error)

	// builtThrough and setBuiltThrough are the in-memory copy of the mark,
	// moved by the Maintainer only after the batch that wrote the marker
	// applied.
	builtThrough() int64
	setBuiltThrough(position int64)

	// setSettle hands the index the Maintainer's settle, which its read
	// ports call first so a read never runs ahead of the apply queue.
	setSettle(settle func() error)

	// drop removes everything the index holds outside the store's
	// postings and marker: a file-backed type deletes its directory.
	drop() error

	// close releases what the index holds in memory.
	close() error

	// setBuilding, isBuilding and setBuildError are a background build's
	// hold on the index (build.go). Every type gets them from buildStatus.
	setBuilding(on bool)
	isBuilding() bool
	setBuildError(err error)
}

// indexWorker is the apply queue and worker for one declared index (RFC-0018
// §8): its own backlog of batches, drained and merged into one Pebble batch
// per wake, with that index's marker written once at the end. Pebble
// accepts concurrent Apply calls and every index writes its own key range
// and its own marker, so one worker per index never touches another's
// entries and the three point indexes of a typical namespace apply on
// three cores instead of one.
//
// queue is guarded by the Maintainer's queueMu, the same lock every
// worker's queue shares; it is cheap to hold (append or drain a slice) and
// is never held while a worker applies to the store.
type indexWorker struct {
	name  string
	index builtIndex

	queue []queuedBatch

	// failed is set by this worker the first time its own apply fails.
	// Once true, the worker drops everything offered to it from then on:
	// it drains its queue without touching the store, so the batches it
	// cannot apply still count down for the indexes that can.
	failed atomic.Bool

	done chan struct{}
}

// queuedBatch is one appended batch waiting for one index's worker.
// records is the engine's own slice, shared with the memtable, the other
// indexes' workers, and read only by all of them.
type queuedBatch struct {
	firstPosition int64
	records       []types.Record

	// countdown is shared by every index's copy of this batch: the
	// namespace's queued-rows bound and the member's QueueLimit count the
	// batch's rows once, released when the last index has applied its
	// copy, whichever worker that turns out to be.
	countdown *batchCountdown
}

// batchCountdown releases one appended batch's rows from the namespace and
// member bounds exactly once, when every index offered the batch has
// applied its copy (or dropped it, having failed).
type batchCountdown struct {
	remaining  atomic.Int32
	maintainer *maintainer
	rows       int
}

// arrive is called by a worker once it is done with its copy of the batch,
// applied or dropped. The last arrival releases the batch's rows.
//
// The member's limit is given back before the namespace's count, so that
// whoever sees releasedRows move sees the rows released from both bounds:
// a settle waits on releasedRows and a test may look at Held right after
// it. Neither lock is ever held while the other is taken.
func (countdown *batchCountdown) arrive() {
	if countdown.remaining.Add(-1) != 0 {
		return
	}

	maintainer := countdown.maintainer
	if maintainer.queueLimit != nil {
		maintainer.queueLimit.release(countdown.rows)
	}

	maintainer.queueMu.Lock()
	maintainer.releasedRows += int64(countdown.rows)
	maintainer.queueCond.Broadcast()
	maintainer.queueMu.Unlock()
}

// maintainer is the Maintainer of one namespace: its store and every
// declared index over it.
type maintainer struct {
	// mutex is the namespace-level RWMutex of RFC-0018 §8: a worker holds
	// the read side while it applies its drained batch to the store, so
	// every index's worker may apply at once. OnSeal, OnTruncate, and
	// Close take the write side, which waits for every in-flight apply,
	// and then drain every worker's queue inline themselves before
	// acting.
	//
	// settle deliberately does not take it: see settle.
	//
	// The engine already holds the namespace write lock around OnAppend
	// and OnTruncate, but OnSeal arrives under the seal lock instead, so
	// the Maintainer serialises the three itself.
	mutex sync.RWMutex

	directory string
	store     *store
	indexes   map[string]builtIndex
	closed    bool

	// order is the declared order of the indexes, so that every cross-index
	// operation (Validate, OnSeal, OnTruncate, a settle's inline drain)
	// walks them the same way.
	order   []string
	workers map[string]*indexWorker

	// queueMu guards the two row counters, queuedThrough, failed,
	// stopping, and every worker's own queue. It is the innermost lock
	// (RFC-0018 §8) and is never held while a worker applies to the store.
	queueMu   sync.Mutex
	queueCond *sync.Cond

	// acceptedRows is what OnAppend has queued and releasedRows what every
	// index has finished with, both counted from the open and never reset.
	// Their difference is what the queues hold, which the namespace's
	// bound caps; releasedRows reaching what acceptedRows stood at is
	// exactly what a settle waits for, and because both only ever rise,
	// that wait cannot be extended by appends that arrive during it.
	acceptedRows  int64
	releasedRows  int64
	maxQueuedRows int
	queueLimit    *QueueLimit // member-wide, may be nil

	// queuedThrough is the last position accepted into the queue or
	// applied, the contiguity mark for OnAppend.
	queuedThrough int64

	// failed is the first error any worker met. Once set, every append
	// and every read answers it, so the engine closes the Maintainer and
	// the next open replays from the marks, which never moved past what
	// applied.
	failed error

	started  bool
	stopping bool

	// truncations counts every OnTruncate. A background build reads its
	// rows without a lock and applies them under the read side of mutex;
	// if this moved in between, the rows it read may be cut, and it reads
	// them again (build.go).
	truncations atomic.Int64

	// buildCancel stops every background build and buildDone counts the
	// ones still running; Close cancels and waits before it touches the
	// store. buildLimit is the member-wide throttle every build shares.
	buildCancel context.CancelFunc
	buildDone   sync.WaitGroup
	buildLimit  *BuildLimit
}

// Open opens one namespace's indexes under directory (<namespace>/index:
// the store at _store, a file-backed index's files under its own name),
// adopts whatever is there, and brings every declared index up to the
// head by replaying rows from its mark through scanner. An index declared
// for the first time has no mark and is backfilled from position zero by
// the same replay.
//
// Each index's definition is kept beside its marker. A declaration that
// differs from what the store was built with, or a name no longer
// declared, has its postings, marker, and files dropped before anything
// else happens, so a re-declared name never answers from the old column.
//
// An index whose backlog (the rows between its mark and the head) is
// larger than Options.SyncBuildRows is not replayed here. It is marked
// building and filled by a background build (build.go) that reads in
// small, throttled steps and takes no lock the append path waits on for
// longer than one step. Until that build reaches the head the index
// reports StateBuilding and refuses reads. Every other index is ready
// when Open returns, as before. A scanner that cannot say where the head
// is (it is not an ExtentScanner) gets the old behaviour: every index is
// replayed here.
func Open(ctx context.Context, directory string, definitions []Definition, scanner RowScanner, options Options) (Maintainer, error) {
	for _, definition := range definitions {
		if err := validateDefinition(definition); err != nil {
			return nil, err
		}
	}

	store, err := openStore(filepath.Join(directory, storeDirectory), options)
	if err != nil {
		return nil, err
	}

	maintainer := &maintainer{
		directory:     directory,
		store:         store,
		indexes:       map[string]builtIndex{},
		workers:       map[string]*indexWorker{},
		maxQueuedRows: options.MaxQueuedRows,
		queueLimit:    options.QueueLimit,
		queuedThrough: -1,
	}
	maintainer.queueCond = sync.NewCond(&maintainer.queueMu)
	if maintainer.maxQueuedRows <= 0 {
		maintainer.maxQueuedRows = DefaultMaxQueuedRows
	}

	if err := maintainer.reconcileDefinitions(definitions); err != nil {
		store.close()
		return nil, err
	}

	if err := maintainer.buildIndexes(definitions); err != nil {
		maintainer.Close()
		return nil, err
	}

	if err := maintainer.planBuilds(ctx, scanner, options); err != nil {
		maintainer.Close()
		return nil, err
	}

	if err := maintainer.recover(ctx, scanner); err != nil {
		maintainer.Close()
		return nil, err
	}

	maintainer.startWorkers()
	maintainer.startBuilds(scanner, options)
	return maintainer, nil
}

// buildIndexes constructs one index per declaration, in declared order.
// The caller closes the Maintainer on a failure, which is why a half-built
// one has to survive a Close: no worker exists yet.
func (maintainer *maintainer) buildIndexes(definitions []Definition) error {
	for _, definition := range definitions {
		if _, duplicate := maintainer.indexes[definition.Name]; duplicate {
			return fmt.Errorf("index %q: declared twice", definition.Name)
		}

		index, err := maintainer.build(definition)
		if err != nil {
			return err
		}

		maintainer.indexes[definition.Name] = index
		maintainer.order = append(maintainer.order, definition.Name)
	}

	return nil
}

// startWorkers hands every index the settle its read ports call, records
// where the queue stands after recovery, and starts one apply worker per
// index. Nothing can reach the Maintainer yet: Open has not returned it,
// so this needs no lock beyond the one started is written under.
func (maintainer *maintainer) startWorkers() {
	for _, name := range maintainer.order {
		maintainer.indexes[name].setSettle(maintainer.settle)
		if maintainer.indexes[name].isBuilding() {
			continue // its build sets the queue mark when it goes live
		}

		if next := maintainer.indexes[name].expectsNext(); next-1 > maintainer.queuedThrough {
			maintainer.queuedThrough = next - 1
		}
	}

	maintainer.queueMu.Lock()
	maintainer.started = true
	maintainer.queueMu.Unlock()

	for _, name := range maintainer.order {
		worker := &indexWorker{name: name, index: maintainer.indexes[name], done: make(chan struct{})}
		maintainer.workers[name] = worker
		go maintainer.work(worker)
	}
}

func (maintainer *maintainer) workerStarted() bool {
	maintainer.queueMu.Lock()
	defer maintainer.queueMu.Unlock()

	return maintainer.started
}

// work is one index's apply worker: it sleeps until its queue holds a
// batch, applies everything queued for it under the read side of mutex,
// and stops when Close says so and its queue is empty. Every worker shares
// queueCond, so a wake checks only its own queue before going back to
// sleep.
func (maintainer *maintainer) work(worker *indexWorker) {
	defer close(worker.done)
	for {
		maintainer.queueMu.Lock()
		for len(worker.queue) == 0 && !maintainer.stopping {
			maintainer.queueCond.Wait()
		}

		// The wait ends for one of two reasons: a batch was queued, or
		// Close wants the worker gone. A stopping Maintainer whose queue
		// still holds batches applies them before the worker leaves, so a
		// clean close leaves nothing to replay.
		done := len(worker.queue) == 0
		maintainer.queueMu.Unlock()
		if done {
			return
		}

		maintainer.mutex.RLock()
		maintainer.applyWorker(worker)
		maintainer.mutex.RUnlock()
	}
}

// applyWorker drains one worker's queue and, if there is anything in it,
// applies it as one Pebble batch (or drops it, once the worker has
// failed), then lets every drained batch count down. The caller holds at
// least the read side of mutex.
func (maintainer *maintainer) applyWorker(worker *indexWorker) {
	maintainer.queueMu.Lock()
	drained := worker.queue
	worker.queue = nil
	maintainer.queueMu.Unlock()

	if len(drained) == 0 {
		return
	}

	if !worker.failed.Load() {
		if err := maintainer.applyDrained(worker, drained); err != nil {
			worker.failed.Store(true)
			maintainer.recordFailure(err)
		}
	}

	for _, pending := range drained {
		pending.countdown.arrive()
	}
}

// applyDrained writes every drained batch's rows for one index into a
// single Pebble batch, writes that index's marker once at the end if it
// moved, and applies the batch. The mark moves in memory only after the
// batch applied, so a failure leaves it where the store still agrees with
// it. The caller holds at least the read side of mutex.
func (maintainer *maintainer) applyDrained(worker *indexWorker, drained []queuedBatch) error {
	batch := maintainer.store.db.NewBatch()
	defer batch.Close()

	lastPosition, err := writeDrainedRows(batch, worker.index, drained)
	if err != nil {
		return err
	}

	mark := worker.index.markAfterRows(lastPosition)
	if mark != worker.index.builtThrough() {
		if err := setMark(batch, worker.name, mark); err != nil {
			return err
		}
	}

	// A file-backed index writes nothing to the store and its mark moves
	// only at a seal, so its batch is empty on every drain: there is
	// nothing to apply and nothing to move. An empty batch also means no
	// marker was written, so the mark cannot have changed.
	if batch.Empty() {
		return nil
	}

	if err := maintainer.store.apply(batch); err != nil {
		return err
	}

	worker.index.setBuiltThrough(mark)
	return nil
}

// writeDrainedRows offers every row of every drained batch to one index,
// skipping what that index has already been offered (the overshoot a
// replay leaves behind), and answers the last position the drained batches
// cover, which is where the index stands once the batch applies.
//
// What the index expects is read once rather than once per row: nothing
// moves it while this runs, because only a batch that has applied moves a
// mark and this batch has not applied yet.
func writeDrainedRows(batch *pebble.Batch, index builtIndex, drained []queuedBatch) (int64, error) {
	expectsNext := index.expectsNext()
	lastPosition := int64(-1)
	for _, pending := range drained {
		for offset, record := range pending.records {
			position := pending.firstPosition + int64(offset)
			if position < expectsNext {
				continue
			}

			if err := index.onRow(batch, position, record); err != nil {
				return 0, err
			}
		}

		if end := pending.firstPosition + int64(len(pending.records)) - 1; end > lastPosition {
			lastPosition = end
		}
	}

	return lastPosition, nil
}

// drainAllInline applies every worker's queue inline, one after another.
// The caller holds the write side of mutex, so no worker goroutine can be
// concurrently applying, which is what lets this run without the read
// side.
//
// An index declared but not yet given a worker has nothing queued: Open
// builds every index before it starts any worker, and fails by closing
// the half-built Maintainer, which arrives here.
func (maintainer *maintainer) drainAllInline() {
	for _, name := range maintainer.order {
		worker, running := maintainer.workers[name]
		if !running {
			continue
		}

		maintainer.applyWorker(worker)
	}
}

// recordFailure keeps the first error any worker meets: later ones are the
// same overload seen twice and add nothing.
func (maintainer *maintainer) recordFailure(err error) {
	maintainer.queueMu.Lock()
	defer maintainer.queueMu.Unlock()

	if maintainer.failed == nil {
		maintainer.failed = err
	}

	maintainer.queueCond.Broadcast()
}

// settle brings the store current with every append accepted before the
// call, or answers why it cannot. Every read port calls it first, which is
// what makes a client's own append findable when the call returns.
//
// It waits for the workers rather than draining their queues itself. The
// obvious reading of RFC-0018 §8 — take the write side and drain inline —
// is correct but slow: Go's RWMutex hands a waiting writer the lock ahead
// of any new reader, so a settle arriving while the workers are busy parks
// every one of them and then applies every index on the reader's own
// goroutine, one after another. That is the parallel apply undone for the
// duration of a read.
//
// Waiting on releasedRows is the same guarantee: a batch's rows are
// released only once every index has applied its copy, so releasedRows
// reaching what acceptedRows stood at on entry means every append accepted
// before this call is in the store, and appends accepted during the wait
// cannot extend it. Only a Maintainer on its way out falls back to the
// write side, because then the workers may already be gone.
func (maintainer *maintainer) settle() error {
	maintainer.queueMu.Lock()
	target := maintainer.acceptedRows
	for maintainer.releasedRows < target && !maintainer.stopping {
		maintainer.queueCond.Wait()
	}

	// A failed worker drains and counts down without applying, so the
	// wait above ends whatever happened; the failure is answered after it,
	// once every index that could apply has.
	stopping, failure := maintainer.stopping, maintainer.failed
	maintainer.queueMu.Unlock()

	if stopping {
		return maintainer.settleInline()
	}

	return failure
}

// settleInline finishes a settle the workers cannot: the Maintainer is
// stopping, so a worker may already have exited with its queue drained by
// Close, or may be about to. It takes the write side, which excludes every
// worker, and applies whatever is left itself.
func (maintainer *maintainer) settleInline() error {
	maintainer.mutex.Lock()
	defer maintainer.mutex.Unlock()

	if maintainer.closed {
		return ErrClosed
	}

	maintainer.drainAllInline()
	return maintainer.failure()
}

// failure answers the first worker error, if any.
func (maintainer *maintainer) failure() error {
	maintainer.queueMu.Lock()
	defer maintainer.queueMu.Unlock()

	return maintainer.failed
}

// reconcileDefinitions drops every index whose stored definition differs
// from its declaration or that is no longer declared, and records the
// declarations that stand.
func (maintainer *maintainer) reconcileDefinitions(definitions []Definition) error {
	stored, err := maintainer.store.definitions()
	if err != nil {
		return err
	}

	declared := make(map[string][]byte, len(definitions))
	for _, definition := range definitions {
		encoded, err := json.Marshal(definition)
		if err != nil {
			return err
		}

		declared[definition.Name] = encoded
	}

	batch := maintainer.store.db.NewBatch()
	defer batch.Close()

	for name, previous := range stored {
		current, stillDeclared := declared[name]
		if stillDeclared && bytes.Equal(previous, current) {
			continue
		}

		if err := maintainer.dropIndex(batch, name); err != nil {
			return err
		}
	}

	for name, encoded := range declared {
		if bytes.Equal(stored[name], encoded) {
			continue
		}

		if err := batch.Set(definitionKey(name), encoded, nil); err != nil {
			return err
		}
	}

	return maintainer.store.apply(batch)
}

// dropIndex removes an index's postings, marker, definition, and files.
func (maintainer *maintainer) dropIndex(batch *pebble.Batch, name string) error {
	prefix := indexPrefix(name)
	if err := batch.DeleteRange(prefix, upperBound(prefix), nil); err != nil {
		return err
	}

	if err := batch.Delete(markerKey(name), nil); err != nil {
		return err
	}

	if err := batch.Delete(definitionKey(name), nil); err != nil {
		return err
	}

	return os.RemoveAll(filepath.Join(maintainer.directory, name))
}

// build constructs the index for one declaration. validateDefinition has
// already refused the types not built yet.
func (maintainer *maintainer) build(definition Definition) (builtIndex, error) {
	switch definition.Type {
	case "hash", "btree":
		return newPointIndex(definition, maintainer.store)
	case "vector":
		return newVectorIndex(definition, filepath.Join(maintainer.directory, definition.Name))
	}

	return nil, fmt.Errorf("index %q: type %q: %w", definition.Name, definition.Type, ErrUnsupportedType)
}

// recover replays rows from the lowest mark among the indexes. An index
// already past a replayed position ignores it, so replaying from the
// lowest mark is correct for all of them at once.
func (maintainer *maintainer) recover(ctx context.Context, scanner RowScanner) error {
	if len(maintainer.order) == 0 {
		return nil
	}

	maintainer.mutex.Lock()
	defer maintainer.mutex.Unlock()

	replayFrom, found := int64(-1), false
	for _, name := range maintainer.order {
		if maintainer.indexes[name].isBuilding() {
			continue // a background build fills it (build.go)
		}

		if mark := maintainer.indexes[name].builtThrough(); !found || mark < replayFrom {
			replayFrom, found = mark, true
		}
	}

	if !found {
		return nil
	}

	batch := maintainer.store.db.NewBatch()
	defer func() { batch.Close() }()
	rowsInBatch := 0
	lastPosition := int64(-1)

	flush := func() error {
		if rowsInBatch == 0 {
			return nil
		}

		if err := maintainer.commitRows(batch, lastPosition); err != nil {
			return err
		}

		batch.Close()
		batch = maintainer.store.db.NewBatch()
		rowsInBatch = 0
		return nil
	}

	visit := func(position int64, record types.Record) error {
		if err := maintainer.addRow(batch, position, record); err != nil {
			return err
		}

		lastPosition = position
		rowsInBatch++
		if rowsInBatch < recoveryBatchRows {
			return nil
		}

		return flush()
	}

	if err := scanner.ScanFrom(ctx, replayFrom+1, visit); err != nil {
		return fmt.Errorf("index recovery: %w", err)
	}

	return flush()
}

// Validate asks every index, in declared order, and refuses the batch on
// the first refusal. It takes the read side of mutex: it neither touches
// the apply queue nor changes what the store holds, so it may run beside a
// worker's apply.
func (maintainer *maintainer) Validate(records []types.Record) error {
	maintainer.mutex.RLock()
	defer maintainer.mutex.RUnlock()

	if maintainer.closed {
		return ErrClosed
	}

	for _, name := range maintainer.order {
		index := maintainer.indexes[name]
		for offset, record := range records {
			if err := index.validate(record); err != nil {
				return fmt.Errorf("index %q refuses record %d: %w", name, offset, err)
			}
		}
	}

	return nil
}

// OnAppend accepts one appended batch and hands the same records to every
// index's own worker queue, then returns. Each worker applies its own
// queue on its own goroutine, as one store batch with its marker advanced
// in it; until then the rows are findable because every read applies the
// queue first. This is what keeps the index off the append path: an
// append pays an enqueue, and only a sustained overload of the workers
// makes it wait.
//
// A batch that starts past what has been accepted is refused with
// ErrBehind: rows the indexes were never offered lie in front of it, and
// accepting it would let the marks advance over them for good.
func (maintainer *maintainer) OnAppend(firstPosition int64, records []types.Record) error {
	if len(records) == 0 || len(maintainer.order) == 0 {
		return nil
	}

	maintainer.queueMu.Lock()
	defer maintainer.queueMu.Unlock()

	// stopping is the guard rather than closed: Close sets it first, under
	// this lock, and closed is set under mutex instead, where an append
	// would be racing to read it.
	if err := maintainer.refusal(); err != nil {
		return err
	}

	lastPosition := firstPosition + int64(len(records)) - 1
	if maintainer.liveCount() == 0 {
		// Every index is still building: nothing takes the rows from the
		// queue, and each build reads them from the engine instead. The
		// mark only records how far the appends have reached.
		maintainer.queuedThrough = max(maintainer.queuedThrough, lastPosition)
		return nil
	}

	if firstPosition > maintainer.queuedThrough+1 {
		return fmt.Errorf("%w: the indexes expect position %d, the batch starts at %d", ErrBehind, maintainer.queuedThrough+1, firstPosition)
	}

	if lastPosition <= maintainer.queuedThrough {
		return nil // every row already accepted: a replay that overshot
	}

	if err := maintainer.reserve(len(records)); err != nil {
		return err
	}

	maintainer.enqueue(firstPosition, records)
	maintainer.queuedThrough = lastPosition
	return nil
}

// refusal answers why an append cannot be accepted: a worker's first
// failure, or a Maintainer on its way out. The caller holds queueMu.
func (maintainer *maintainer) refusal() error {
	if maintainer.failed != nil {
		return maintainer.failed
	}

	if maintainer.stopping {
		return ErrClosed
	}

	return nil
}

// queuedRows is what the workers still hold: accepted less released, both
// of which only rise. The caller holds queueMu.
func (maintainer *maintainer) queuedRows() int64 {
	return maintainer.acceptedRows - maintainer.releasedRows
}

// reserve takes room for one batch in both bounds, waiting for it:
// past the namespace's bound an append waits for its own workers, past the
// member's it waits for every namespace's. The caller holds queueMu, which
// this releases while it waits and holds again on return.
func (maintainer *maintainer) reserve(rows int) error {
	for maintainer.queuedRows() >= int64(maintainer.maxQueuedRows) && maintainer.failed == nil && !maintainer.stopping {
		maintainer.queueCond.Wait()
	}

	if err := maintainer.refusal(); err != nil {
		return err
	}

	if maintainer.queueLimit == nil {
		return nil
	}

	// The member's limit is taken without queueMu held, since another
	// namespace's worker must be able to release it meanwhile.
	maintainer.queueMu.Unlock()
	maintainer.queueLimit.acquire(rows)
	maintainer.queueMu.Lock()

	if err := maintainer.refusal(); err != nil {
		maintainer.queueLimit.release(rows)
		return err
	}

	return nil
}

// enqueue hands one accepted batch to every index's worker and wakes them.
// Every worker gets the same records and the same countdown: the bounds
// count a batch's rows once however many indexes are declared, and the
// last worker to finish with it gives them back. The caller holds queueMu
// and has already reserved the rows.
func (maintainer *maintainer) enqueue(firstPosition int64, records []types.Record) {
	countdown := &batchCountdown{maintainer: maintainer, rows: len(records)}
	countdown.remaining.Store(int32(maintainer.liveCount()))
	queued := queuedBatch{firstPosition: firstPosition, records: records, countdown: countdown}
	for _, name := range maintainer.order {
		if maintainer.indexes[name].isBuilding() {
			continue // its build reads these rows from the engine
		}

		worker := maintainer.workers[name]
		worker.queue = append(worker.queue, queued)
	}

	maintainer.acceptedRows += int64(len(records))
	maintainer.queueCond.Broadcast()
}

// addRow offers one row to every index not already built past it. It is
// used only by recover, before any worker exists: recovery runs on the
// Maintainer's own goroutine with the store batch it is replaying into.
func (maintainer *maintainer) addRow(batch *pebble.Batch, position int64, record types.Record) error {
	for _, name := range maintainer.order {
		index := maintainer.indexes[name]
		if index.isBuilding() || position < index.expectsNext() {
			continue
		}

		if err := index.onRow(batch, position, record); err != nil {
			return err
		}
	}

	return nil
}

// commitRows asks each index where it stands after rows through
// lastPosition, writes the markers that moved, applies the batch, and only
// then moves the in-memory marks, so a failed apply leaves the marks where
// the store's contents still agree with them. Used only by recover, which
// works across every index in one shared batch.
func (maintainer *maintainer) commitRows(batch *pebble.Batch, lastPosition int64) error {
	marks := make(map[string]int64, len(maintainer.order))
	for _, name := range maintainer.order {
		if maintainer.indexes[name].isBuilding() {
			continue // recover did not offer it these rows
		}

		marks[name] = maintainer.indexes[name].markAfterRows(lastPosition)
	}

	return maintainer.commitMarks(batch, marks)
}

// commitMarks writes every mark that differs from the index's current one
// into batch, applies it, and moves the marks.
func (maintainer *maintainer) commitMarks(batch *pebble.Batch, marks map[string]int64) error {
	moved := make([]string, 0, len(marks))
	for _, name := range maintainer.order {
		mark, present := marks[name]
		if !present || mark == maintainer.indexes[name].builtThrough() {
			continue
		}

		if err := setMark(batch, name, mark); err != nil {
			return err
		}

		moved = append(moved, name)
	}

	if err := maintainer.store.apply(batch); err != nil {
		return err
	}

	for _, name := range moved {
		maintainer.indexes[name].setBuiltThrough(marks[name])
	}

	return nil
}

// OnSeal tells every index the block covering [rowStart, rowEnd] is
// committed, and records whatever marks moved because of it.
func (maintainer *maintainer) OnSeal(ctx context.Context, rowStart, rowEnd int64) error {
	maintainer.mutex.Lock()
	defer maintainer.mutex.Unlock()

	if maintainer.closed {
		return ErrClosed
	}

	// The block's rows may still be queued; a file-backed index writes
	// its sidecar from what the tap has offered it.
	maintainer.drainAllInline()
	if err := maintainer.failure(); err != nil {
		return err
	}

	marks := make(map[string]int64, len(maintainer.order))
	for _, name := range maintainer.order {
		if maintainer.indexes[name].isBuilding() {
			continue // its build writes its own files as it goes
		}

		mark, err := maintainer.indexes[name].onSeal(ctx, rowStart, rowEnd)
		if err != nil {
			return err
		}

		marks[name] = mark
	}

	batch := maintainer.store.db.NewBatch()
	defer batch.Close()
	return maintainer.commitMarks(batch, marks)
}

// OnTruncate cuts every index back below fork in one batch, so the store
// never claims rows it no longer holds. Every index is asked, whatever its
// mark: an index whose durable mark is below the fork may still hold rows
// above it in memory.
func (maintainer *maintainer) OnTruncate(ctx context.Context, fork int64) error {
	maintainer.mutex.Lock()
	defer maintainer.mutex.Unlock()

	if maintainer.closed {
		return ErrClosed
	}

	maintainer.drainAllInline()
	if err := maintainer.failure(); err != nil {
		return err
	}

	maintainer.truncations.Add(1)
	batch := maintainer.store.db.NewBatch()
	defer batch.Close()
	marks := make(map[string]int64, len(maintainer.order))
	for _, name := range maintainer.order {
		mark, err := maintainer.indexes[name].onTruncate(ctx, batch, fork)
		if err != nil {
			return err
		}

		marks[name] = mark
	}

	if err := maintainer.commitMarks(batch, marks); err != nil {
		return err
	}

	maintainer.queueMu.Lock()
	if maintainer.queuedThrough >= fork {
		maintainer.queuedThrough = fork - 1
	}

	maintainer.queueMu.Unlock()
	return nil
}

// StoreMetrics answers the store's own counters, for a report that needs
// to know whether the appender is waiting on flushes and compactions.
func (maintainer *maintainer) StoreMetrics() StoreMetrics {
	return maintainer.store.metrics()
}

func (maintainer *maintainer) Index(name string) (Index, bool) {
	index, found := maintainer.indexes[name]
	return index, found
}

func (maintainer *maintainer) States() map[string]State {
	states := make(map[string]State, len(maintainer.order))
	for _, name := range maintainer.order {
		states[name] = maintainer.indexes[name].State()
	}

	return states
}

// Close is idempotent: an unload that runs twice must not fail the second
// time. Every worker stops, draining what is left of its queue; every
// index releases its memory; then the store flushes and closes. Every
// later call answers ErrClosed.
func (maintainer *maintainer) Close() error {
	maintainer.queueMu.Lock()
	maintainer.stopping = true
	maintainer.queueCond.Broadcast()
	maintainer.queueMu.Unlock()

	// A background build is stopped before anything else: it takes the
	// same locks as a worker and must not touch a store being closed. Its
	// mark is durable after every step, so the next Open goes on from it.
	maintainer.stopBuilds()

	// Every worker drains what is queued before it exits, so a clean
	// close leaves nothing to replay. A Maintainer that never started its
	// workers (Open failed part way) has nothing to wait for; one that
	// already closed them waits on closed channels, so a second Close
	// still cannot reach the store while a worker is applying to it.
	if maintainer.workerStarted() {
		for _, worker := range maintainer.workers {
			<-worker.done
		}
	}

	maintainer.mutex.Lock()
	defer maintainer.mutex.Unlock()

	if maintainer.closed {
		return nil
	}

	maintainer.drainAllInline()
	maintainer.closed = true
	for _, name := range maintainer.order {
		if err := maintainer.indexes[name].close(); err != nil {
			return err
		}
	}

	return maintainer.store.close()
}
