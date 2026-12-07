> **Naming note (2026-08-01):** written before the `pkg/storage` → `pkg/engine`
> package rename; file paths and symbol prefixes in this document map 1:1 onto
> today's `pkg/engine` (e.g. `storage.Engine` is now `engine.Engine`).

# RFC-0001 — Concurrency & Features Audit

A point-by-point verification of the active-segment WAL: every concurrency
mechanism and feature, each with what it does, why it's needed, a short code
example, and how it's verified. Companion to
[RFC-0001-active-segment-wal.md](RFC-0001-active-segment-wal.md) (design) and
[RFC-0001-IMPLEMENTATION-PLAN.md](../../archive/RFC-0001-IMPLEMENTATION-PLAN.md) (phased plan).

**Status:** all items verified — reviewed (two CRITICAL + several MAJOR
findings fixed), `-race`-clean, CI-green.
**Legend:** `[x]` verified · `[!]` deferred / known-bounded risk.

---

# A. Concurrency model

### A1 — Per-namespace write serialization  `[x]`

`appendWAL` holds the per-namespace mutex for the whole call, so there is exactly
**one writer per namespace**. This is what lets the global row index be assigned in
order with no cross-writer coordination.

```go
func (e *Engine) appendWAL(ctx, ns, records) (*AppendResult, error) {
    lock := e.getNamespaceLock(ns)
    lock.Lock()
    defer lock.Unlock()
    // open/locate active segment → append WAL → fsync → append memtable → maybe rotate
}
```

**Why:** the contiguous, gap-free per-namespace row index (RFC §4) depends on a
single serial writer. **File:** `pkg/storage/wal_engine.go`.

---

### A2 — Lock-free reads via `nsView` (RCU)  `[x]`

Each namespace's unsealed state is an **immutable** snapshot published through an
`atomic.Pointer`. Readers load a snapshot and serve from it; they never take the
write lock, so a read never blocks the writer (and vice-versa).

```go
type nsView struct {
    pending []*segment // frozen SEALING segments, FIFO by rowStart
    active  *segment   // the one writable segment
}
type nsHandle struct {
    view   atomic.Pointer[nsView]
    viewMu sync.Mutex // serializes pointer swaps
    sealMu sync.Mutex // serializes head seals
}

func (e *Engine) loadView(ns string) *nsView { return handle.view.Load() } // lock-free
```

**Why:** reads are hot and must not contend with appends/seals — classic RCU.
**File:** `pkg/storage/wal_view.go`.

---

### A3 — `viewMu` serializes view pointer swaps  `[x]`

Two goroutines publish a new view: the **appender** (on rotate) and the **sealer**
(on retire). `viewMu` is held only for the O(1) read-modify-`Store` — never across
WAL or Parquet I/O — so there is no lost update.

```go
func (h *nsHandle) publishView(mutate func(*nsView) *nsView) {
    h.viewMu.Lock()
    h.view.Store(mutate(h.view.Load()))
    h.viewMu.Unlock()
}
```

**Why:** RCU needs the read-modify-write of the pointer to be atomic across the two
publishers. **File:** `pkg/storage/wal_view.go`.

---

### A4 — `sealMu` serializes head seals  `[x]`

The async sealer, the inline backpressure path, and `forceRotate` can all try to
seal `pending[0]`. `sealMu` admits one at a time, and each re-reads `pending[0]`
under the lock, so a head another path already retired is simply skipped — never
double-sealed.

```go
func (e *Engine) sealHead(ctx, ns, h) (bool, error) {
    h.sealMu.Lock()
    defer h.sealMu.Unlock()
    v := h.view.Load()
    if v == nil || len(v.pending) == 0 { return false, nil } // nothing to seal
    head := v.pending[0]
    if err := e.sealSegmentToBlock(ctx, ns, head); err != nil { return false, err }
    e.retireHead(ns, h, head)
    return true, nil
}
```

**Why:** the sealer never holds the per-namespace **write** lock, so seal vs seal
needs its own serialization. **File:** `pkg/storage/wal_view.go`.

---

### A5 — `segment.mu` (RWMutex) guards the memtable  `[x]`

The **active** memtable is appended to under `Lock` while lock-free readers copy it
under `RLock`; without this they'd race on the `batches` slice. (It also guards the
eviction transition — see B5.)

```go
func (s *segment) append(recs []types.Record, payloadBytes int64) {
    s.mu.Lock()
    s.batches = append(s.batches, recs)
    s.rowCount += len(recs)
    s.memBytes += payloadBytes
    s.mu.Unlock()
}
```

**Why:** the appender mutates the memtable concurrently with snapshot reads / seals
/ materializes. **File:** `pkg/storage/segment.go`.

---

### A6 — Single FIFO sealer goroutine  `[x]`

One engine-wide goroutine drains one channel and, per nudge, seals a namespace's
pending list **head-first to empty**. One goroutine over one channel ⇒ per-namespace
**in-order** seal → `InsertBlock` → retire, so committed blocks always form a
contiguous prefix.

```go
func (e *Engine) drainSeals(ctx, ns, h) {
    attempts := 0
    for {
        progressed, err := e.sealHead(ctx, ns, h)
        if err != nil {                 // transient: retry the SAME head, bounded
            if attempts++; attempts >= maxSealAttempts { return }
            time.Sleep(2 * time.Millisecond); continue
        }
        if !progressed { return }        // pending empty
        attempts = 0
    }
}
```

**Why:** in-order commit is the foundation of the watermark + recovery correctness
(B1). **File:** `pkg/storage/wal_view.go`.

---

### A7 — Lock ordering — no cycle  `[x]`

The appender takes `appendLock` → then briefly `viewMu`. The sealer takes only
`viewMu` / `sealMu` and **never** `appendLock`. Because the sealer never reaches for
the write lock, there is no lock-order cycle and no deadlock — confirmed by review
and the race detector.

| Path | Locks taken |
|------|-------------|
| `appendWAL` / `rotate` | `appendLock`, then `viewMu` (O(1) publish) |
| sealer `sealHead` / `retireHead` | `sealMu`, then `viewMu` (never `appendLock`) |
| `Read` / `Metrics` | none (RCU) + `segment.mu.RLock` |

---

# B. Concurrency invariants (the subtle ones the reviews surfaced)

### B1 — FIFO seal / commit / retire  `[x]`  *(fixes a CRITICAL bug)*

`retireHead` drops **only** `pending[0]`. Combined with the single in-order sealer,
`InsertBlock` happens in row order, so the manifest is always a contiguous prefix
`[0, watermark)`.

```go
func (e *Engine) retireHead(ns string, h *nsHandle, head *segment) {
    h.viewMu.Lock()
    if old := h.view.Load(); old != nil && len(old.pending) > 0 && old.pending[0] == head {
        h.view.Store(&nsView{pending: append([]*segment{}, old.pending[1:]...), active: old.active})
    }
    h.viewMu.Unlock()
    head.closeReader(); _ = head.w.Close(); os.Remove(head.w.Path()) // retire the WAL
}
```

**The bug this fixed:** the earlier sealer re-enqueued a failed seal at the channel
*tail*, so a later segment could commit + retire before an earlier one. That
stranded a committed block **above** the watermark (reads only query the manifest
*below* it) → **invisible rows**; corrupted `GetNamespaceRowCount` (`MAX(row_end)+1`
assumes a contiguous prefix); and made recovery delete an uncommitted earlier WAL as
"stale" → **data loss**. Head-only retire makes all three impossible.

---

### B2 — Pointer-pinning / lazy rotation  `[x]`

One `Append`'s N rows always land in **one** segment under a contiguous
`[RowStart, RowEnd]`; the rotation swap happens *between* appends, never within one.
The new segment's `rowStart` is derived from the **finalized** count — the serial
writer guarantees no in-flight write to the old WAL could still move it.

```go
rowStart := active.rowStart + int64(active.rows()) // finalized (we are the only writer)
rowEnd   := rowStart + int64(len(records)) - 1
active.append(records, payloadBytes)
// ... only AFTER the append: if full, freeze + open new active + publish view
```

**Why:** deriving the boundary from a count an unfinished write could change would
gap/overlap the row index across the seal boundary.

---

### B3 — `MaxPendingSegments` backpressure (no hang)  `[x]`  *(fixes a MAJOR bug)*

At the cap, the rotating append seals the head **inline/synchronously** until the
backlog is under the cap — it does **not** wait on an unbounded `cond` (which was
removed). A persistent failure logs and proceeds (rows stay durable in the WAL);
it never deadlocks the namespace.

```go
if pendingLen >= e.maxPending() {
    for {
        v := h.view.Load()
        if v == nil || len(v.pending) < e.maxPending() { break }
        if progressed, err := e.sealHead(ctx, ns, h); err != nil || !progressed { break }
    }
}
```

**Why:** the old `cond.Wait` blocked the appender (holding the ns write lock) forever
if the sealer wedged. Inline seal bounds memory without that risk (RFC §6.3/E9).

---

### B4 — `forceRotate` (Snapshot) cannot hang  `[x]`  *(fixes a MAJOR bug)*

Snapshot's tail-seal runs **inline** under the write lock and returns an **error** on
persistent failure, instead of delegating to the async sealer and waiting on a `cond`
that a failed seal never signals.

```go
for {
    progressed, err := e.sealHead(ctx, ns, h)
    if err != nil { return fmt.Errorf("force rotate: seal: %w", err) }
    if !progressed { return nil } // tail fully sealed
}
```

---

### B5 — `evicted ⇒ reader != nil` invariant  `[x]`  *(fixes a CRITICAL bug)*

`evict` and `closeReader` update `evicted` and `reader` **together** under the lock.
So a reader holding a stale segment reference can never see `evicted==true` with a
`nil` reader (which would nil-panic). On retire, `closeReader` clears `evicted`, so a
stale read falls through to the (now-empty) resident path and re-resolves to the
committed block.

```go
func (s *segment) evict(r *wal.Reader) {
    s.mu.Lock()
    if s.retired { s.mu.Unlock(); _ = r.Close(); return } // B6
    s.batches = nil; s.memBytes = 0; s.evicted = true; s.reader = r
    s.mu.Unlock()
}
func (s *segment) closeReader() { // = retire
    s.mu.Lock()
    s.retired = true; r := s.reader; s.reader = nil; s.evicted = false
    s.mu.Unlock()
    if r != nil { _ = r.Close() }
}
```

**The bug this fixed:** `closeReader` used to null `reader` but leave `evicted=true`,
so a concurrent read/seal/materialize holding a stale reference would deref a nil
reader → panic.

---

### B6 — `retired` guard prevents an fd leak  `[x]`  *(fixes a MAJOR bug)*

`enforceFloor` opens a reader fd, then calls `evict`. If the sealer retired that
segment in between, `evict` would have assigned the fd to a segment in no view → a
**leaked fd**. The `retired` check (see B5's `evict`) closes the fd it opened and
no-ops instead.

---

### B7 — `Read` re-resolves on retire  `[x]`

If `segmentFor(cur)` returns a segment that is retired out from under the read, the
tail read comes back empty; rather than truncating, `Read` reloads the view (bounded
retries) and reads the now-committed block.

```go
tailRecords, err := seg.readRange(cur, remaining)
if err != nil { return nil, err }
if len(tailRecords) == 0 {
    if tailRetry < 8 { tailRetry++; continue } // segment sealed under us → re-resolve to the block
    break
}
tailRetry = 0
```

**File:** `pkg/storage/engine.go` `Read`.

---

### B8 — Frozen segments are immutable  `[x]`

After `freeze()` (state → SEALING), nothing mutates `batches`/`rowCount`. Only the
eviction state (`evicted`/`reader`/`retired`) changes, and always under the segment
lock. So the sealer and readers touch a frozen segment with only an `RLock`.

---

### B9 — RLock held *through* the pread  `[x]`

`readRange`/`snapshotRecords` keep the `RLock` for the whole call, including the WAL
`pread` of an evicted segment, so `closeReader` (write lock) waits for in-flight
reads — the pread can never hit a just-closed fd. Concurrent reads share the `RLock`.

```go
func (s *segment) readRange(offset, limit int64) ([]types.Record, error) {
    s.mu.RLock()
    defer s.mu.RUnlock()              // held across the pread below
    // ... compute local/end ...
    if s.evicted { return s.reader.ReadAt(local, end-local) } // pread under RLock
    // ... else copy from resident batches ...
}
```

---

### B10 — Shutdown ordering  `[x]`

`Close` stops the age sweeper, then the sealer (which **drains** its queue), then
synchronously seals any remaining active segments (no concurrent sealer ⇒ no
double-seal), then stops the metrics sampler. No goroutine leak.

```go
e.stopWALSweeper()
e.stopSealer()          // drains queued seals + exits the goroutine
e.sealAllSegments(ctx)  // seal remaining actives inline
e.stopMetrics()
```

---

### B11 — Metrics sampler lifecycle + race-safety  `[x]`

The sampler goroutine is started and stopped under the same `WALEnabled` flag;
`stopMetrics` is idempotent (nils `stop`, double-Close safe). The sampler reads the
RCU view and `RLock`-guarded `bytes()`; counters are atomics. Race-clean.

---

### B12 — `-race` clean  `[x]`

The full suite plus a targeted **concurrent read + evict + seal** stress test
(`-count=5`) pass under the detector; CI runs `-race` on pushes to main and when run by hand.

```go
// TestWALFloorConcurrentReadEvictSeal: 1 writer (rotation→eviction→seal→retire)
// + 4 readers asserting contiguous, gap-free rows — under -race.
```

---

# C. Features

### C1 — Group-commit / accumulate across appends  `[x]`

Rows buffer in the WAL + memtable across many `Append`s and seal into **one** Parquet
block per rotation (`MaxRowsPerFile` / `SegmentMaxBytes` / `SegmentMaxAge` /
`MemtableMaxBytes`), instead of one tiny block per call.

---

### C2 — Durable on return  `[x]`

Each `Append` fsyncs the WAL (per `WALSync`) before returning. Group-commit = one
buffered write + one fsync per batch.

```go
switch e.config.WALSync {
case "off":      return seg.w.Flush()             // OS-buffered
case "interval": /* Sync if interval elapsed, else Flush */
default:         return seg.w.Sync()              // "always": fsync per Append
}
```

---

### C3 — Non-blocking rotation  `[x]`

A full segment is frozen and sealed to Parquet by the background FIFO sealer, **off**
the append path. Benchmark: appends are fsync-bound (~5.4ms at `always`); the Parquet
seal is not in the path.

---

### C4 — Multi-segment unsealed tail, contiguous reads  `[x]`

`Read` unions sealed blocks `[0, watermark)` (manifest) with every unsealed segment's
memtable `[watermark, total)` from the view snapshot — contiguous, gap-free across the
seal boundary; the single in-order sealer keeps committed blocks a contiguous prefix.

---

### C5 — Crash recovery  `[x]`

Multiple WALs per namespace are replayed in FIFO row order: a torn tail is dropped by
CRC; a stale WAL (range already a committed block) is deleted; the highest-rowStart
survivor resumes as ACTIVE and earlier ones re-enqueue for sealing.

```go
if sealed > res.Header.RowStart { os.Remove(path); stale++; continue } // already a block
// else: rebuild memtable; highest rowStart = active; earlier = frozen pending
```

**Files:** `pkg/storage/wal_engine.go` `recoverWAL`; `pkg/wal/wal.go` `Replay`/`OpenForAppend`.

---

### C6 — WAL-floor memory control (no swap)  `[x]`

In `MemtableMode:"wal-floor"`, once Σ resident bytes exceed `InMemTailMaxBytes` (or
rows exceed `InMemTailMaxRows`), the coldest frozen segments are evicted to
WAL-backed `pread` reads via a sparse `row→byte` offset index (~8 KB / M rows). The
active stays resident; the sealer seals an evicted segment by pread'ing it back.

```go
// Reader.ReadAt: seek to the nearest checkpoint, decode forward (CRC + TLV).
cp := from / r.stride
off := r.offsets[cp]
// ... pread frames forward, skipping to `from`, returning n records ...
```

**Files:** `pkg/wal/reader.go`; `pkg/storage/segment.go`; `wal_engine.go` `enforceFloor`.

---

### C7 — DuckDB freshness (R3)  `[x]`

`MaterializeLocal` appends a throwaway Parquet snapshot of the unsealed tail
(`MaterializeIncludeTail`) so an external DuckDB sees the freshest rows alongside the
sealed block paths.

---

### C8 — Snapshot correctness  `[x]`

`forceRotate` seals the entire tail (inline, in order) before the snapshot copy set is
frozen, so the published set includes the latest rows.

---

### C9 — Metrics (§6.15)  `[x]`

`Engine.Metrics()` returns EWMA 1m/5m/15m CPU + resident memory (Unix load-average
model), fsync p50/p99 (fixed-bucket histogram), and seal/append/eviction/recovery
counters + live gauges.

```go
func (e *ewma3) update(sample, dtSec float64) { // load-average model, τ=60/300/900s
    e.v1  += (sample - e.v1)  * (1 - math.Exp(-dtSec/60))
    e.v5  += (sample - e.v5)  * (1 - math.Exp(-dtSec/300))
    e.v15 += (sample - e.v15) * (1 - math.Exp(-dtSec/900))
}
```

---

### C10 — Opt-in (zero behavior change)  `[x]`

`WALEnabled=false` ⇒ identical to the one-block-per-append path; the 19 pre-existing
WAL tests stayed green throughout the rework.

---

### C11 — CI / coverage  `[x]`

Full unit suite (race + coverage) against a Postgres service, on pushes to main
and by hand. There is no MinIO job: the `-tags=integration` S3 tests run by hand.
Coverage → a committed badge in `badges/`.
**File:** `.github/workflows/ci.yml`.

---

# D. Residual risks / deferred (documented — not gaps)

### D1 — Materialize R3 bounded-staleness  `[!]`

A segment sealing *during* one `MaterializeLocal` call may be momentarily absent from
the temp-Parquet tail (it is a durable committed block the next query lists). Never
panics, duplicates, or loses durable data — matches R3's freshness-with-bounded-
staleness contract (§6.5).

---

### D2 — Temp-Parquet cache (C1)  `[!]`

Deferred — explicitly a "future optimization" in RFC §6.5; adds a temp-file-vs-retire
refcount race for marginal gain over the correct per-query baseline.

---

### D3 — Offset-index spill-to-disk  `[!]`

Deferred future improvement (RFC §6.13); the sparse `[]int64` index is negligible at
realistic `MaxRowsPerFile`/stride.

---

### D4 — Per-namespace CPU attribution  `[!]`

The CPU metric is process-wide (`Getrusage`); true per-namespace attribution would
need per-goroutine accounting.

---

### D5 — Persistent seal failure (disk full)  `[!]`

Backpressure logs and proceeds over the cap (rows stay durable in the WAL); the memory
bound is best-effort in that degraded state. Phase B's WAL-floor still bounds resident
memory.

---

### D6 — `InMemTailMaxRows` vs the byte floor  `[!]`

`InMemTailMaxRows` is a row-count companion to the byte floor; the **byte** floor is
the primary memory bound (memory is fundamentally bytes).
