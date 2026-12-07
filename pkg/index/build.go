package index

// build.go — the background build: how an index declared over rows that
// already exist is filled without stopping the namespace.
//
// # The problem it removes
//
// Open used to replay every row from an index's mark to the head before it
// returned, and the engine calls Open under the namespace write lock. An
// index declared over a million existing rows held every append to that
// namespace for the whole replay, and the request that declared it (ten
// seconds at the directory) was cancelled long before the replay ended.
//
// # What happens now
//
// Open replays an index on the spot only when its backlog is small
// (Options.SyncBuildRows). A larger backlog makes the index BUILDING: it
// is declared, it validates new rows, and it refuses reads (StateBuilding),
// but the apply queue does not feed it. A build goroutine fills it from
// the engine instead, in steps of at most buildStepRows rows:
//
//  1. read the next step's rows through the scanner, holding no lock;
//  2. wait for the member-wide pace (BuildLimit), so that every build on
//     the member together reads no faster than the configured rate;
//  3. apply the rows and the new mark in one store batch, under the READ
//     side of the Maintainer's mutex, exactly like an apply worker.
//
// When a step comes back short, the build is near the head and tries to go
// LIVE: under the write side of mutex and the queue lock (so no append and
// no seal can move in between), it reads whatever is left, applies it, and
// clears the building flag. From then on the apply queue feeds the index
// like any other. Appends wait for the queue lock only for that last read.
//
// A vector index writes one file per step (onSeal over the step's rows),
// and only over SEALED rows, so its memory holds one step at a time; it
// goes live once every sealed row is in a file, taking the unsealed tail
// into memory as its tap would have.
//
// # Refuse, never queue
//
// Nothing here holds a request. A build waits for a BuildLimit slot, but a
// waiting build holds no rows and no lock; the member's memory is bounded
// by the slots times one step. The append path never waits for a build
// beyond the short go-live read.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// DefaultSyncBuildRows is the largest backlog Open replays before it
// returns. Above it the index builds in the background.
const DefaultSyncBuildRows = 16384

// buildStepRows is how many rows one background step reads and applies.
// A variable so a test can make steps small.
var buildStepRows = 4096

// buildVectorStepBytes bounds the vector memory of one step: a vector
// index's step holds every row of the step in memory until its file is
// written.
const buildVectorStepBytes = 16 << 20

// goLiveStoreRows is the most rows a store-backed index reads under the
// locks when it goes live. More than that means the head moved on; the
// rows are applied as a normal step and the build tries again.
const goLiveStoreRows = 4096

// goLiveVectorRows is the most rows a vector index takes into memory when
// it goes live: the unsealed tail, which is a block or two (the engine's
// default block is 50,000 rows).
const goLiveVectorRows = 131072

// buildRetryDelay is how long a build waits after a failed step.
var buildRetryDelay = time.Second

// errStopScan ends a scan that has read enough rows.
var errStopScan = errors.New("index: scan stopped")

// errNotYet is a go-live that cannot happen now and is not a failure: a
// vector index whose unsealed tail is longer than goLiveVectorRows waits
// for a seal. The build sleeps buildRetryDelay and tries again, so it
// never spins on the locks.
var errNotYet = errors.New("index: not ready to go live yet")

// buildStatus is what a background build tells the index's own State:
// whether it is still building, and the last error of a step. It is
// embedded in every index type.
type buildStatus struct {
	building  atomic.Bool
	lastError atomic.Pointer[string]
}

func (status *buildStatus) setBuilding(on bool) {
	status.building.Store(on)
	if !on {
		status.lastError.Store(nil)
	}
}

func (status *buildStatus) isBuilding() bool {
	return status.building.Load()
}

func (status *buildStatus) setBuildError(err error) {
	if err == nil {
		status.lastError.Store(nil)
		return
	}

	text := err.Error()
	status.lastError.Store(&text)
}

// state is the State an index of definition reports for its mark. The
// epoch is the definition's generation plus one: a rebuild raises it, so
// the directory can tell a member's report about the rebuilt index from a
// report about the one it replaced (cluster/pkg/api indexReportOf). A
// definition that was never rebuilt reports epoch 1, as before.
func (status *buildStatus) state(definition Definition, mark int64) State {
	epoch := definition.Generation + 1
	if !status.building.Load() {
		return State{State: StateReady, BuiltThrough: mark, Epoch: epoch}
	}

	state := State{State: StateBuilding, BuiltThrough: mark, Epoch: epoch}
	if text := status.lastError.Load(); text != nil {
		state.Error = *text
	}

	return state
}

// BuildLimit is the member-wide throttle on background builds: how many
// may run at once, and how many rows per second they may read together.
// One is shared by every namespace's Maintainer (Options.BuildLimit).
type BuildLimit struct {
	slots chan struct{}

	// rowsPerSecond is the shared pace; zero or less is no pace.
	rowsPerSecond int

	paceMu sync.Mutex
	next   time.Time
}

// NewBuildLimit answers a limit of concurrency builds at once (at least
// one) reading rowsPerSecond rows per second together (zero or less: no
// pace).
func NewBuildLimit(concurrency, rowsPerSecond int) *BuildLimit {
	if concurrency < 1 {
		concurrency = 1
	}

	return &BuildLimit{slots: make(chan struct{}, concurrency), rowsPerSecond: rowsPerSecond}
}

// acquire waits for a build slot or for ctx to end. A nil limit has
// unlimited slots.
func (limit *BuildLimit) acquire(ctx context.Context) error {
	if limit == nil {
		return nil
	}

	select {
	case limit.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (limit *BuildLimit) release() {
	if limit == nil {
		return
	}

	<-limit.slots
}

// pace waits until rows more rows may be read under the shared rate. The
// reservations are made in order, so builds share the rate fairly rather
// than the first one taking it all.
func (limit *BuildLimit) pace(ctx context.Context, rows int) error {
	if limit == nil || limit.rowsPerSecond <= 0 || rows <= 0 {
		return nil
	}

	limit.paceMu.Lock()
	now := time.Now()
	if limit.next.Before(now) {
		limit.next = now
	}

	wait := limit.next.Sub(now)
	limit.next = limit.next.Add(time.Duration(rows) * time.Second / time.Duration(limit.rowsPerSecond))
	limit.paceMu.Unlock()

	return sleepContext(ctx, wait)
}

// sleepContext sleeps for d or until ctx ends.
func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}

	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// scannedRow is one row a build step read.
type scannedRow struct {
	position int64
	record   types.Record
}

// builder is one index's background build.
type builder struct {
	maintainer *maintainer
	name       string
	index      builtIndex
	scanner    RowScanner

	// fileBacked is true for a vector index: it writes a file per step
	// and only over sealed rows.
	fileBacked bool
	stepRows   int
}

// Building reports whether any index of the namespace is still being
// built in the background. The engine's idle janitor does not close a
// store that is building: the build would stop until the next touch.
func (maintainer *maintainer) Building() bool {
	for _, name := range maintainer.order {
		if maintainer.indexes[name].isBuilding() {
			return true
		}
	}

	return false
}

// liveCount is how many indexes the apply queue feeds: every index that is
// not building. The caller holds queueMu, the lock the flag is cleared
// under.
func (maintainer *maintainer) liveCount() int {
	live := 0
	for _, name := range maintainer.order {
		if !maintainer.indexes[name].isBuilding() {
			live++
		}
	}

	return live
}

// planBuilds marks building every index whose backlog is too large to
// replay inside Open. Nothing is marked when the scanner cannot tell where
// the head is.
func (maintainer *maintainer) planBuilds(ctx context.Context, scanner RowScanner, options Options) error {
	extent, ok := scanner.(ExtentScanner)
	if !ok || len(maintainer.order) == 0 {
		return nil
	}

	head, sealed, err := extent.Extent(ctx)
	if err != nil {
		return fmt.Errorf("index build plan: %w", err)
	}

	threshold := int64(options.SyncBuildRows)
	if options.SyncBuildRows == 0 {
		threshold = DefaultSyncBuildRows
	}

	if threshold < 0 {
		threshold = 0
	}

	for _, name := range maintainer.order {
		index := maintainer.indexes[name]
		if backlogOf(index, head, sealed) > threshold {
			index.setBuilding(true)
		}
	}

	return nil
}

// backlogOf is how many rows an index would replay before it is current.
// A vector index counts only SEALED rows: its mark moves only at a seal,
// so the unsealed tail is always replayed into its memory on open, which
// is its steady state and not a backlog. Counting the tail would make a
// ready vector index "building" on every reopen of a busy namespace.
func backlogOf(index builtIndex, head, sealed int64) int64 {
	if _, isVector := index.(*vectorIndex); isVector {
		return sealed - index.expectsNext()
	}

	return head - index.expectsNext()
}

// startBuilds starts one build goroutine per building index. Each owns a
// context that stopBuilds cancels.
func (maintainer *maintainer) startBuilds(scanner RowScanner, options Options) {
	maintainer.buildLimit = options.BuildLimit
	ctx, cancel := context.WithCancel(context.Background())
	maintainer.buildCancel = cancel
	for _, name := range maintainer.order {
		index := maintainer.indexes[name]
		if !index.isBuilding() {
			continue
		}

		build := &builder{maintainer: maintainer, name: name, index: index, scanner: scanner, stepRows: buildStepRows}
		if vector, isVector := index.(*vectorIndex); isVector {
			build.fileBacked = true
			build.stepRows = vectorStepRows(vector.definition.Dimensions)
		}

		maintainer.buildDone.Add(1)
		go build.run(ctx)
	}
}

// vectorStepRows keeps one vector step inside buildVectorStepBytes.
func vectorStepRows(dimensions int) int {
	rows := buildVectorStepBytes / max(1, dimensions*4)
	return max(64, min(rows, buildStepRows))
}

// stopBuilds cancels every build and waits for it to return.
func (maintainer *maintainer) stopBuilds() {
	if maintainer.buildCancel != nil {
		maintainer.buildCancel()
	}

	maintainer.buildDone.Wait()
}

// run is one build: take a slot, then step until the index is live or
// the Maintainer stops. A failed step is recorded on the index (its State
// carries the error) and tried again after buildRetryDelay.
func (build *builder) run(ctx context.Context) {
	defer build.maintainer.buildDone.Done()
	if err := build.maintainer.buildLimit.acquire(ctx); err != nil {
		return
	}

	defer build.maintainer.buildLimit.release()
	for ctx.Err() == nil {
		live, err := build.step(ctx)
		if ctx.Err() != nil {
			return
		}

		if err != nil {
			if !errors.Is(err, errNotYet) {
				build.index.setBuildError(err)
			}

			if sleepContext(ctx, buildRetryDelay) != nil {
				return
			}

			continue
		}

		build.index.setBuildError(nil)
		if live {
			return
		}
	}
}

// step reads and applies one step of rows, or goes live when the build
// has reached the head. It answers true once the index is live.
func (build *builder) step(ctx context.Context) (bool, error) {
	next := build.index.expectsNext()
	truncations := build.maintainer.truncations.Load()
	limit := build.stepRows
	if build.fileBacked {
		sealed, err := build.sealed(ctx)
		if err != nil {
			return false, err
		}

		if next >= sealed {
			return build.goLive(ctx)
		}

		limit = int(min(int64(limit), sealed-next))
	}

	rows, err := build.read(ctx, next, limit)
	if err != nil {
		return false, err
	}

	if len(rows) == 0 {
		return build.goLive(ctx)
	}

	if err := build.maintainer.buildLimit.pace(ctx, len(rows)); err != nil {
		return false, err
	}

	if err := build.applyStep(ctx, next, truncations, rows); err != nil {
		return false, err
	}

	if len(rows) < limit && !build.fileBacked {
		return build.goLive(ctx)
	}

	return false, nil
}

// sealed answers how many of the namespace's rows are in committed blocks.
// A scanner that cannot say makes every row count as sealed: the build
// then writes files right up to the head, which is correct, only more
// files than a block-aligned build would write.
func (build *builder) sealed(ctx context.Context) (int64, error) {
	extent, ok := build.scanner.(ExtentScanner)
	if !ok {
		return 1<<62 - 1, nil
	}

	_, sealed, err := extent.Extent(ctx)
	return sealed, err
}

// read answers at most limit rows from position, through the scanner's
// paged read when it has one.
func (build *builder) read(ctx context.Context, position int64, limit int) ([]scannedRow, error) {
	rows := make([]scannedRow, 0, min(limit, 1024))
	visit := func(at int64, record types.Record) error {
		rows = append(rows, scannedRow{position: at, record: record})
		if len(rows) >= limit {
			return errStopScan
		}

		return nil
	}

	var err error
	if paged, ok := build.scanner.(PageScanner); ok {
		err = paged.ScanPage(ctx, position, limit, visit)
	} else {
		err = build.scanner.ScanFrom(ctx, position, visit)
	}

	if err != nil && !errors.Is(err, errStopScan) {
		return nil, fmt.Errorf("index %q build: read from %d: %w", build.name, position, err)
	}

	return rows, nil
}

// applyStep applies one step's rows under the read side of mutex, the
// same side an apply worker holds. Rows read before a truncate, or from a
// position the index has since moved past, are dropped: the next step
// reads again from where the index stands.
func (build *builder) applyStep(ctx context.Context, next, truncations int64, rows []scannedRow) error {
	maintainer := build.maintainer
	maintainer.mutex.RLock()
	defer maintainer.mutex.RUnlock()

	if maintainer.closed {
		return ErrClosed
	}

	if maintainer.truncations.Load() != truncations || build.index.expectsNext() != next {
		return nil
	}

	return build.applyLocked(ctx, rows, build.fileBacked)
}

// applyLocked offers rows to the index and writes its new mark in the same
// store batch. seal writes a vector index's file for the rows (its mark
// moves only then); a store-backed index's mark moves with the batch. The
// caller holds mutex, either side.
func (build *builder) applyLocked(ctx context.Context, rows []scannedRow, seal bool) error {
	store := build.maintainer.store
	batch := store.db.NewBatch()
	defer batch.Close()

	expects := build.index.expectsNext()
	last := int64(-1)
	for _, row := range rows {
		if row.position < expects {
			continue
		}

		if err := build.index.onRow(batch, row.position, row.record); err != nil {
			return err
		}

		last = row.position
	}

	if last < 0 {
		return nil
	}

	mark := build.index.markAfterRows(last)
	if seal {
		sealedMark, err := build.index.onSeal(ctx, build.index.builtThrough()+1, last)
		if err != nil {
			return err
		}

		mark = sealedMark
	}

	if mark != build.index.builtThrough() || seal {
		if err := setMark(batch, build.name, mark); err != nil {
			return err
		}
	}

	if !batch.Empty() {
		if err := store.apply(batch); err != nil {
			return err
		}
	}

	build.index.setBuiltThrough(mark)
	return nil
}

// goLive hands the index to the apply queue once nothing is left to read.
// It holds the write side of mutex (no worker, seal or truncate runs) and
// queueMu (no append is accepted) while it reads the rows appended since
// the last step, so the queue's next batch starts where the build ended.
// It answers false, with no error, when the head has moved on too far for
// that: the build goes on stepping.
func (build *builder) goLive(ctx context.Context) (bool, error) {
	maintainer := build.maintainer
	maintainer.mutex.Lock()
	defer maintainer.mutex.Unlock()

	if maintainer.closed {
		return false, ErrClosed
	}

	maintainer.queueMu.Lock()
	defer maintainer.queueMu.Unlock()

	if maintainer.stopping {
		return false, ErrClosed
	}

	next := build.index.expectsNext()
	limit := goLiveStoreRows
	if build.fileBacked {
		sealed, err := build.sealed(ctx)
		if err != nil {
			return false, err
		}

		if sealed > next {
			return false, nil // a block sealed since the last step: write its file first
		}

		limit = goLiveVectorRows
	}

	rows, err := build.read(ctx, next, limit)
	if err != nil {
		return false, err
	}

	if len(rows) >= limit {
		if build.fileBacked {
			return false, errNotYet // an unsealed tail this long seals soon; try again then
		}

		return false, build.applyLocked(ctx, rows, false)
	}

	if err := build.applyLocked(ctx, rows, false); err != nil {
		return false, err
	}

	if maintainer.liveCount() == 0 {
		// The first index to go live sets where the queue starts. The
		// read above covered every row any append has offered (an append
		// offers rows after they are readable, and none can be offered
		// while queueMu is held), so the index expects the next one.
		maintainer.queuedThrough = max(maintainer.queuedThrough, build.index.expectsNext()-1)
	}

	build.index.setBuilding(false)
	return true, nil
}
