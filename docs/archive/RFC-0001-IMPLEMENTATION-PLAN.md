# RFC-0001 Implementation Plan & Checklist

> **ARCHIVED — historical record.** Phases A/B/C all shipped; this was the delivery
> plan/checklist, not a live roadmap. Kept for provenance. Current design lives in
> [../rfcs/engine/RFC-0001-active-segment-wal.md](../rfcs/engine/RFC-0001-active-segment-wal.md); the shipped
> state and remaining gaps are in an internal gap list.

Tracks the build-out of the active-segment WAL to the **final** RFC design
(`RFC-0001-active-segment-wal.md`). Driven phased / behavior-first. Each phase is
test-gated (unit + performance), reviewed, and committed before the next.

**Legend:** `[ ]` todo · `[~]` in progress · `[x]` done · `[!]` blocked/risk

**Baseline (commit `43b5f6e`, pre-evolution design — already on `main`):**
`pkg/wal` codec+writer+replay, `segment.go` memtable, `wal_engine.go` (per-ns
mutex + **synchronous** rotate-under-lock, single active segment), `engine.go`
WAL hooks, 19 WAL tests green. This plan evolves that to the final RFC.

---

## Phase A — Non-blocking rotation (freeze + async seal + nsView/RCU)

Goal: appends never stall on a Parquet seal; reads stay correct across a
multi-segment unsealed tail. Single in-order per-namespace sealer (RFC Q6).

### Design / code
- [x] A1. `nsView` immutable snapshot `{pending []*segment, active *segment}` + per-ns `atomic.Pointer` for lock-free reads (§6.8)
- [x] A2. `segment.state` (ACTIVE → SEALING) + freeze-on-rotate (immutable once frozen)
- [x] A3. Lazy rotate under the ns lock: freeze active → append to `pending`, open new active, publish view (O(1), no Parquet under lock) (§6.3)
- [x] A4. Engine-wide **single sealer goroutine** + work channel; seals `pending` FIFO → `WriteBlock`→`InsertBlock`→remove from view→retire WAL (in-order commit; watermark = `pending[0].rowStart`)
- [x] A5. `MaxPendingSegments` backpressure: at the cap, rotate **blocks** on a per-handle cond until the sealer drains (chosen over inline-seal to avoid lock-order issues)
- [x] A6. `Read` via view snapshot: `[0,watermark)`→manifest blocks; `[watermark,total)`→pending+active memtables; total = `active.rowStart+active.rowCount` (§6.4)
- [x] A7. `MaterializeLocal` R3: temp-Parquet of all memtable-backed segments (pending+active)
- [x] A8. Multi-WAL crash recovery: rebuild N pending + 1 active per ns, enqueue pending for sealing (§6.7)
- [x] A9. Close/Delete/Snapshot(forceRotate)/age-sweeper hooks updated for the pending list
- [x] A10. Config: `MaxPendingSegments` (+ `AppendQueueDepth` reserved)

### Tests
- [x] A-T1. Async rotation: `TestWALRotationIsAsync` — rows readable from memtable while seal pending (gated)
- [x] A-T2. Multi-pending: `TestWALMultiPendingReadAcrossSegments` — 5 SEALING segments at once
- [x] A-T3. Read spans sealed + multiple pending + active, contiguous gap-free indices (same test + boundary tests)
- [x] A-T4. Backpressure: `TestWALBackpressureBlocksAtCap` — rotating Append blocks at cap, resumes on drain
- [x] A-T5. Recovery rebuilds multiple WALs: `TestWALRecoveryMultipleWALs` (+ skip-unreadable, empty-WAL)
- [x] A-T6. Concurrent reads during continuous append + rotation (race detector) — `TestWALConcurrentReadDuringAppend`
- [x] A-T7. Existing 19 WAL tests still green (async-aware) under `-race`
- [x] A-P1. **Perf:** `BenchmarkWALAppendWithRotation` — append fsync-bound (~5.4ms `always`), seal off the append path
- [x] A-P2. **Perf:** `BenchmarkWALReadTail` — ~9µs/1000-row tail read
- [x] A-T+. Fault injection: `TestWALSealRetryThenSucceed`, `TestWALSealPermanentFailureStaysReadable`

### Review / quality
- [x] A-R1. Review (concurrency + RFC-fidelity/coverage) — two passes; found a CRITICAL FIFO-order bug + 3 MAJOR
- [x] A-R2. Addressed all findings: head-driven FIFO sealer (fixes hole/rowcount/recovery), inline backpressure + inline forceRotate (no hangs); added P1/P2/P6/C1/C2/P7 tests; re-ran `-race`
- [x] A-R3. Coverage: WAL-file funcs avg ~92%, `pkg/wal` 84.1% (remaining = syscall-level I/O error returns); race-clean
- [x] A-S. Phase A summary written (see "Phase summaries" below)
- [x] A-CI. GitHub Actions `ci.yml` (build/vet/lint/race/coverage→Codecov) + README badges

---

## Phase B — WAL-floor memory safety (no swap)

Goal: bound resident memory explicitly; serve below-floor rows by `pread`.

### Design / code
- [x] B1. `pkg/wal` sparse offset index (`row→byte` per `WALIndexStride`) — built by OpenReader's one-pass scan (8-byte frame headers only)
- [x] B2. `pkg/wal` positional reader: `Reader.ReadAt(from,n)` → checkpoint seek + forward decode (`pread` + CRC + TLV); concurrent-safe
- [x] B3. Segment read source: resident memtable vs WAL `pread` by `MemtableMode` (`readRange`/`snapshotRecords` evicted-aware, RLock held through the pread)
- [x] B4. Eviction (`enforceFloor`): evict newest frozen segments to `pread` when Σ resident > `InMemTailMaxBytes`; active stays resident (bounded by `MaxRowsPerFile`/`MemtableMaxBytes`)
- [x] B5. Config: `MemtableMode` (`memory`|`wal-floor`), `InMemTailMaxBytes`, `WALIndexStride` (default `memory` = zero behavior change). _(Used Bytes-only floor; `InMemTailMaxRows` folded into the byte floor.)_
- [x] B6. WAL fd lifecycle: reader opened on eviction, closed on retire (`retireHead`) / delete; bounded by pending count

### Tests
- [x] B-T1. `wal-floor` vs `memory` identical rows: `TestWALFloorMatchesMemoryMode`
- [x] B-T2. Floor below tail → eviction → pread reads: `TestWALFloorEvictsAndReadsViaPread` (spans resident+evicted)
- [x] B-T3. Offset index rebuilt on recovery + pread: `TestWALFloorRecovery`; reader unit `TestReaderReadAt`/`TornTail`/`DefaultStride`
- [x] B-T4. Resident bytes ≤ floor asserted in `TestWALFloorEvictsAndReadsViaPread`
- [x] B-T+. Concurrent read+evict+seal (use-after-close): `TestWALFloorConcurrentReadEvictSeal` (race-clean)
- [x] B-P1. **Perf:** `BenchmarkWALFloorPreadRead` — ~345µs / 200 rows from a 5000-row evicted segment
- [~] B-P2. Memory ceiling under load — asserted via the resident≤floor test (no separate RSS harness)

### Review / quality
- [x] B-R1. Review — found 1 CRITICAL (nil-panic on stale evicted ref) + 1 MAJOR (fd leak on evict-vs-retire); index/WALSync/lock-order/GC categories clean
- [x] B-R2. Addressed: `evicted ⇒ reader != nil` invariant, `retired` guard, `Read` re-resolve, deterministic + concurrent tests; coverage segment+floor funcs ~96%, `pkg/wal` 84.0%; race-clean
- [x] B-S. Phase B summary (below)

---

## Phase C — Metrics + config finalize (temp-Parquet cache deferred per RFC)

### Design / code
- [defer] C1. Temp-Parquet cache for frozen segments — **explicitly a "future optimization" in RFC §6.5** (the per-query-regenerate baseline is correct and shipped in A/B). Deferred: it adds a temp-file-vs-retire refcount race for marginal gain. Tracked as future work.
- [x] C2. EWMA 1m/5m/15m CPU + memory gauges (§6.15) — `metrics.go` `ewma3`, sampled every 10s by a background goroutine; CPU via `Getrusage` (fraction-of-core), Mem = resident unsealed-tail bytes
- [x] C3. WAL gauges/counters: resident bytes, pending/active counts, fsync p50/p99 (fixed-bucket histogram), seal/sealFail/append/row/eviction counters, recovery time+rows. Exposed via `Engine.Metrics() WALMetrics`. _(per-pread-rate folded into eviction count; per-ns CPU attribution deferred — process-wide CPU)_
- [x] C4. `InMemTailMaxRows` config (row companion to the byte floor); defaults validated

### Tests
- [defer] C-T1. (temp-Parquet cache deferred)
- [x] C-T2. EWMA math: `TestEWMA3` (seed/decay/convergence) + `TestMetricsSampleUpdatesEWMA` (CPU-fraction); `TestLatencyHistQuantile`/`OversizeBucket`
- [x] C-T3. Metrics exposed + sane: `TestEngineMetrics` (counters/gauges under activity), `TestMetricsDisabledWhenWALOff` (zero value)
- [defer] C-P1. (cache deferred)
- [~] C-R1. Review running; coverage metrics.go funcs ~91%
- [x] C-S. Phase C summary (below)

---

## Cross-cutting
- [x] X1. `go vet` + race detector clean across all phases (full `-short -race` suite green)
- [x] X2. Update RFC-0001 status → "Implemented (phased A/B/C)" with commit refs
- [x] X3. Coverage: `pkg/wal` ~84%, storage WAL-file funcs ~92–96%, metrics ~91% (residual = syscall-level I/O error returns)

---

## Phase summaries

### Phase A — Non-blocking rotation ✅

**What changed**
- New `pkg/storage/wal_view.go`: `nsView` immutable RCU snapshot `{pending []*segment, active *segment}` per namespace via `atomic.Pointer`; per-namespace `nsHandle{view, viewMu, sealMu}`; the single engine-wide **head-driven sealer** (`startSealer`/`drainSeals`/`sealHead`/`sealSegmentToBlock`/`retireHead`).
- `segment.go`: added `state` (ACTIVE→SEALING) + `freeze()` (freeze-on-rotate; frozen ⇒ immutable, lock-free).
- `wal_engine.go`: `appendWAL` (WAL+memtable under ns lock), `rotate` (freeze + open new active + publish + nudge async sealer; **inline synchronous backpressure** at `MaxPendingSegments`), `forceRotate`/`sealAllSegments` (inline FIFO seal), multi-WAL `recoverWAL`, age sweeper → async rotate.
- `engine.go`: `Read` unions sealed blocks (`[0,watermark)`) + pending/active memtables via the view snapshot; `MaterializeLocal` R3 over all unsealed segments; `logicalRowCount` from the view; sealer lifecycle in `New`/`Close`; `Delete` closes all segs.
- `config.go`: `MaxPendingSegments` (+ `AppendQueueDepth` reserved).
- CI: `.github/workflows/ci.yml` + README badges.

**Tests performed & results** — all green under `-race`; `go vet`/`gofmt` clean.
- Behavior: async (non-stalling) rotation; ≥5 concurrent SEALING segments + reads spanning sealed/pending/active (contiguous, gap-free); `MaxPendingSegments` inline backpressure blocks then resumes; multi-WAL recovery rebuilds N pending + 1 active (asserts shape: active.rowStart, 2 contiguous blocks); skip-unreadable / empty-WAL recovery; rotation-deferred-on-open-failure; fault injection (seal retry-then-succeed, permanent-failure-stays-readable); pure `nsView` units; `walSync` off/interval; `forceRotate` edge cases; codec type-fidelity + Replay corruption/oversize.
- Perf: `BenchmarkWALAppendWithRotation` — appends are **fsync-bound** (~5.4ms/op at `WALSync=always`), Parquet seal **off** the append path; `BenchmarkWALReadTail` ~9µs/1000-row tail read.
- Coverage: `pkg/wal` 84.1%; WAL-file funcs avg ~92%.

**Review → fixes (the critical part)**
- Two review passes found a **CRITICAL** bug: the retry path re-enqueued failed seals at the channel tail, breaking FIFO → out-of-order retire stranded a committed block above the watermark (**invisible rows**), corrupted `GetNamespaceRowCount`, and made recovery **delete an uncommitted WAL as stale (data loss)**; plus **MAJOR** unbounded-wait hangs in `forceRotate` and backpressure.
- Fixed by the **head-driven FIFO sealer** (always seal/commit/retire `pending[0]`; `sealMu` serializes; `cond` removed) + **inline** backpressure/forceRotate (no hangs; `forceRotate` errors instead of blocking). Re-reviewed: no races, no lock-order cycles, no lost wakeups; frozen-segment immutability verified.

**Open gaps / risks**
- Under a *persistent* seal failure (e.g. disk full), `rotate` backpressure logs and proceeds over the cap (rows stay durable in the WAL) — memory bound is best-effort in that degraded state. Phase B's WAL-floor will bound resident memory regardless.
- Remaining uncovered lines are syscall-level I/O error returns (MkdirAll/fsync/Remove/WriteBlock/InsertBlock) — not worth fault-seaming.
- `AppendQueueDepth` is reserved (no channel/actor write path yet — the per-ns mutex serializes writes; deferred per the chosen phasing).

**Next:** Phase B — WAL-floor (sparse offset index + `pread` + eviction + `MemtableMode`).

---

### Phase B — WAL-floor memory control ✅

**What changed**
- `pkg/wal/reader.go` (new): `Reader` — positional, `pread`-based access to a frozen WAL. `OpenReader` scans once (8-byte frame headers only) to build a sparse `row→byte` offset index (one checkpoint / `WALIndexStride` records, ~8 KB per M rows) and count intact records; `ReadAt(from,n)` seeks to the nearest checkpoint and decodes forward (CRC + TLV). Concurrent `ReadAt` safe (pread, no shared offset).
- `segment.go`: `evict()` / `isEvicted()` / `closeReader()`; `readRange` + `snapshotRecords` serve an evicted segment from the WAL via `pread` (now return an error), holding the `RLock` through the pread. Invariant **`evicted ⇒ reader != nil`** + a `retired` flag.
- `wal_engine.go`: `enforceFloor` — when `MemtableMode=="wal-floor"` and Σ resident pending+active bytes exceed `InMemTailMaxBytes`, evict the newest frozen segments to `pread` (keep the FIFO head + active resident). Called after append and on recovery. The sealer seals an evicted segment by `pread`'ing it back.
- `engine.go`: `Read` re-resolves (bounded) when a segment retires under it; `MaterializeLocal` snapshots evicted segments via `pread` (R3 bounded-staleness documented).
- `config.go`: `MemtableMode` (`memory`|`wal-floor`), `InMemTailMaxBytes`, `WALIndexStride` (default `memory` ⇒ zero behavior change). _`InMemTailMaxRows` folded into the byte floor (memory is bytes); C4 can add it for strict parity._

**Tests / results** — race-clean; `vet`/`gofmt` clean. Reader unit (ranges/checkpoints/torn-tail/default-stride/bad-CRC); `wal-floor` evicts + reads span resident+evicted contiguously; `wal-floor` == `memory` identical rows; recovery rebuilds the index + serves evicted via `pread`; deterministic stale-read-after-retire (no panic) + evict-after-retire (no leak); concurrent read+evict+seal (race-clean, count=5). Bench: `pread` read ~345µs / 200 rows from a 5000-row evicted segment. Coverage: segment+floor funcs ~96%, `pkg/wal` 84.0%.

**Review → fixes** — found a **CRITICAL** nil-panic (stale `evicted`+nil-`reader` ref during concurrent read/seal/materialize) and a **MAJOR** fd leak (evict racing retire). Both fixed via the `evicted ⇒ reader != nil` invariant + `retired` guard + `Read` re-resolve. Reviewer confirmed clean: offset-index math, `WALSync != always` readability, lock-order/deadlock, GC/memory.

**Open gaps / risks**
- `MaterializeLocal` R3: a segment sealing *during* one call may be momentarily absent from the temp-Parquet tail (durable committed block; next query sees it). Bounded-staleness per §6.5 — never panics/dupes/loses durable data.
- Index itself is resident `[]int64` (sparse, tiny); spilling it to disk (LRU + index range files) is a documented **future** improvement (RFC §6.13).
- `InMemTailMaxRows` was added after Phase B as a row-count companion to the byte floor (`enforceFloor` evicts when either floor is exceeded, `wal_engine.go:154`); the byte floor remains the primary memory bound.
- Reader error paths (open/stat/decode mid-read) are the residual uncovered lines.

**Next:** Phase C — temp-Parquet cache for frozen segments + EWMA 1m/5m/15m metrics + config-parity finalize.

---

### Phase C — Metrics + config finalize ✅

**What changed**
- `metrics.go` (new): `Engine.Metrics() WALMetrics` snapshot. **EWMA 1m/5m/15m** of CPU (process-wide via `syscall.Getrusage`, fraction-of-core) and resident unsealed-tail memory — the Unix load-average model (`avg += (sample-avg)·(1-e^(-Δ/τ))`, τ=60/300/900s), sampled by a 10s background goroutine. **fsync-latency histogram** (fixed log2 buckets) → approx p50/p99. **Counters**: appends, rows, seals, sealFailures, evictions, recovered rows + recovery nanos. **Gauges**: resident bytes, pending/active segment counts.
- Wiring: `appendWAL` (fsync latency + append/row counts), `sealHead` (seals/fails), `enforceFloor` (evictions), `recoverWAL` (recovered rows + duration); sampler lifecycle in `New`/`Close`; zero value when WAL disabled.
- `config.go`: `InMemTailMaxRows` (row companion to the byte floor; `enforceFloor` evicts when either trips). Removed dead code (`mFsync`, leftover `recovered` struct).

**Tests / results** — race-clean; `vet`/`gofmt` clean. `TestEWMA3` (seed/decay/convergence), `TestMetricsSampleUpdatesEWMA` (CPU-fraction), `TestLatencyHistQuantile`/`OversizeBucket`, `TestEngineMetrics` (counters/gauges under activity), `TestMetricsDisabledWhenWALOff`. Coverage: `metrics.go` funcs ~91%.

**Deferred (per RFC §6.5)** — the **temp-Parquet cache (C1)** is explicitly a "future optimization" in the RFC; the correct per-query-regenerate baseline ships in A/B. It would add a temp-file-vs-retire refcount race for marginal gain, so it's tracked as future work, alongside the §6.13 "spill the offset index to disk" idea.

**Open gaps / risks** — per-namespace CPU attribution is process-wide (true per-ns CPU needs per-goroutine accounting); `Getrusage` is unix-only (statefs targets linux/k8s + darwin); EWMA gauges need ≥1 sampler tick (10s) to populate. None affect correctness.

**Status:** RFC-0001 implemented across Phases A (non-blocking rotation), B (WAL-floor), C (metrics). C1 temp-Parquet cache deferred as an RFC-noted future optimization.

---
