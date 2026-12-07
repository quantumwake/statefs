> **Naming note (2026-08-01):** written before the `pkg/storage` → `pkg/engine`
> package rename; file paths and symbol prefixes in this document map 1:1 onto
> today's `pkg/engine` (e.g. `storage.Engine` is now `engine.Engine`).

# RFC-0002 — Throughput Architecture: gated performance fixes & their durability cost

**Status:** Draft / analysis. Only R5's byte target is built (`MaxBytesPerFile`, `pkg/compaction/compactor.go`); R1–R4 are not. Each proposal is a **gated, opt-in** feature (default off = zero behavior change), the same discipline the active-segment WAL (RFC-0001) shipped under.

> ⚠️ **MEASURED UPDATE (2026-06-27) — this RFC's central hypothesis did not survive isolation.** The Appendix-B harness was built and run ([evals/throughput-attribution-2026-06-27.md](../../evals/throughput-attribution-2026-06-27.md)). On Apple M3 Max / APFS, `off` mode: **the single-connection SQLite manifest (ceiling #2) is _not_ the multi-namespace bottleneck** — nulling it entirely changes throughput by ~0 at every concurrency. So **R1/R2 (the manifest fixes) are deprioritized.** The measured cliff is a **shared serial section on the WAL `write()` path** (throughput ≈ 1/N from a 4-writer peak; an APFS metadata-journal convoy) → see the new **R7** (cut WAL flush frequency) and the **#1 follow-up: re-measure on Linux/PVC**, since the cliff is partly a macOS-FS artifact. R3 (group-commit) and R5 (bigger segments / fewer files) survive; the manifest analysis below is retained for the Linux re-test but is **not** the lever on this box. Read the attribution doc before acting on §3.

**Premise (settled, not re-litigated here):** statefs's throughput ceilings are **I/O- and architecture-bound, not CPU-bound**. A rewrite in another language (Rust, C++, …) ports the bottleneck verbatim and moves nothing on the headline numbers. This was proven empirically — see [evals/performance.md](../../evals/performance.md) and the sealer A/B below. The wins live in **how we issue I/O** and **how we serialize metadata**, both language-agnostic. This RFC enumerates those wins, gates each, and states the **performance ↔ durability** trade for each precisely.

> Source of truth for current numbers: [evals/performance.md](../../evals/performance.md) (Env A = Apple M3 Max, APFS SSD). All "expected gain" figures below are **estimates to be measured**, not results.

---

## 0. TL;DR matrix

Default = the gate's default value. "Durability" = effect on the guarantee *"an acked `Append` survives power loss."* "Recovery" = effect on crash-recovery cost/complexity.

| # | Fix | Ceiling it attacks | Perf gain (est., to measure) | Durability impact | Recovery impact | Gate (default) | Risk | Linux-only |
|---|-----|--------------------|------------------------------|-------------------|-----------------|----------------|------|:---:|
| **R1** | Batch manifest commits (N seals → 1 txn) | #2 single-conn manifest | **1.5–3×** in the 32–64 ns degraded regime; removes the degradation cliff | **None** (WAL is the backstop) | Slightly more WAL replay; needs orphan-block cleanup | `ManifestCommitMode: per-seal \| batched` (`per-seal`) | Med | No |
| **R2** | Manifest read/write split or per-ns shard | #2 manifest (read-side & cross-ns) | Reads stop queueing behind seal writes; sharding removes cross-ns serialization | **None** | Cross-ns snapshot atomicity needs care (shard mode) | `ManifestConcurrency: single \| read-pool \| sharded` (`single`) | Med–High | No |
| **R3** | Group-commit the WAL fsync across namespaces | #1 fsync (multi-ns `always`) | **2–5×** on multi-ns `always` ingest; single-ns `always` **unchanged** | **None** — see §2 | None (same WAL format) | `WALGroupCommit: bool` + `WALGroupCommitWindow` (`false`) | Med | No (best on Linux) |
| **R4** | io_uring WAL write/seal I/O path | #1 syscall overhead + #3 small-file I/O | **10–30%** standalone; it's mainly the *substrate* that makes R3 cheap | **None** | None | `WALIOMode: sync \| uring` (`sync`) | Med | **Yes** |
| **R5** | Byte-target compaction + fewer/larger files | #3 small-file I/O (downstream) | Indirect: fewer files → fewer manifest rows, seals, S3 objects | **None** | None | `Compaction.MaxBytesPerFile` (`0` = off) | Low | No |
| **R6** | `WALSync=interval` (existing knob) | #1 fsync | **~27×** vs `always` single-ns (already measured) | **WEAKER** — bounded loss ≤ one interval | Replays last interval's WAL | `WALSync: always \| interval \| off` (`always`) | Low | No |
| — | Rust/native CPU rewrite; more sealer workers | (none of the ceilings) | **~0** end-to-end | None | None | — | — | — |

**The one row that trades durability is R6 — and it already exists.** R1–R5 are throughput/architecture changes that keep the durability guarantee intact. That distinction is the whole point of this document, so §2 proves it.

---

## 1. The three ceilings (recap, grounded)

From [evals/performance.md](../../evals/performance.md):

1. **Ceiling #1 — fsync latency.** `WALSync=always` single-namespace tops out at **~5.2 ms/op → ~19k rows/s (9.6 MB/s)**. This is the disk's sync latency, full stop. Multi-namespace `always` barely scales (9 → 12 MB/s) because each namespace fsyncs its *own* WAL file independently.
2. **Ceiling #2 — the single-connection SQLite manifest.** `SetMaxOpenConns(1)`. Every seal commits a block via `InsertBlock`, and every manifest read serializes on the same connection. Total `off`-mode throughput **peaks at 1–8 namespaces (~170 MB/s) then *degrades*** to ~80–120 MB/s at 32–64. This is the dominant multi-namespace ceiling.
3. **Ceiling #3 — small-file I/O.** Many sealed Parquet + WAL files = many `create`/`write`/`fsync`/`stat` syscalls.

**What is NOT a ceiling: sealer CPU.** `BenchmarkAppendConcurrency` with **1 sealer worker vs 16** showed **no difference** at any concurrency. More parallel encode just queues at the one manifest connection. This is why a faster *language* for the encoder buys nothing end-to-end — and why every fix below targets I/O or serialization, never CPU.

Mapping fixes → ceilings:

```
Ceiling #1 (fsync)      → R3 (group-commit fsync), R4 (io_uring), R6 (interval, durability-trading)
Ceiling #2 (manifest)   → R1 (batch commits), R2 (read split / shard)
Ceiling #3 (small file) → R4 (io_uring), R5 (byte-target compaction)
```

---

## 2. The fsync question, settled precisely

> *The claim under test: fsync ensures the disk has written the block, and batching fsync would leave the write in the page cache.*

This is the crux, and the second half is **not** what happens. The three primitives:

| Call | Where the data lands | Survives power loss? |
|------|----------------------|:--------------------:|
| `write(2)` | OS **page cache** (kernel RAM) | ❌ |
| `fsync` / `fdatasync(2)` | page cache **flushed to the device**, *plus* a device cache-flush / FUA so it's on stable media | ✅ |

**Group commit (R3) is not "fsync later." It is "fsync once, for many writers, then ack them all."**

```
Per-append fsync (today, always mode):     Group commit (R3):
  append A → write → fsync → ack A           append A → write ─┐
  append B → write → fsync → ack B           append B → write ─┼─► ONE fsync ─► ack A,B,C
  append C → write → fsync → ack C           append C → write ─┘   (after it returns)
  = 3 device flushes                         = 1 device flush, 3 acks
```

The load-bearing rule: **no writer is acked until a completed fsync covers its bytes.** So every acked record is on stable media exactly as before. Group commit changes only:

- **how many device flushes** you pay (N → ~1 per batch window), and
- **when you ack** (a record waits up to one batch window for the shared flush).

It does **not** leave acked data in the page cache. The *only* configurations that do that are **`WALSync=off`** (never fsync) and **`WALSync=interval`** (fsync on a timer, ack before it lands) — those are **R6**, the one genuine durability trade, and they already exist.

**Why this is the multi-namespace lever, not a single-namespace one.** Within one namespace, appends are *serialized by the per-namespace write lock* (`getNamespaceLock`, `engine.go`) — there is only ever one append in flight, so there's nothing to batch; single-ns `always` stays pinned at ~5.2 ms/op. The opportunity is **across namespaces**: today N busy namespaces issue N independent `fdatasync`s on N WAL files. A shared committer collapses those into far fewer device flushes:

- **io_uring batched fsync (R4 substrate):** submit one `IORING_OP_FSYNC` SQE per dirty WAL fd in a single `io_uring_enter`, reap the completions. Each is a real `fdatasync` (real device flush) — **durability identical** — but it's one syscall and the kernel/device can coalesce the flushes.
- **`syncfs(2)`:** one syscall durably flushes *all* dirty data on the filesystem. Even stronger (flushes everything), at the cost of also flushing unrelated pages — good when many WALs share one fs, worse under noisy mixed I/O. A fallback when io_uring isn't available.

Net: **R3 raises multi-namespace `always` throughput several-fold with the exact same durability guarantee.** That is the "kernel model for the WAL" instinct, made precise.

### 2.1 The latency trade, and why the trigger auto-tunes itself

Group commit trades **latency for throughput** — but only the early-arriver's latency, only under contention, and **never durability**.

**The trade is load-dependent:**

- **Lone writer:** under the opportunistic leader/follower model it becomes leader and fsyncs *immediately* — **zero added latency.** (A *fixed-window* design would force it to idle-wait; this is why the window is the wrong primitive.)
- **Heavy load:** group commit *lowers* tail latency vs per-append fsync. Without it, the Nth queued writer waits for N serial fsyncs (~N × fsync_latency); with it, ~one. Worst-case added latency is bounded by **one fsync duration** (you just missed the leaving batch), never more.

**The trigger auto-tunes on inbound rate with no estimator.** The batch is "everyone who arrived while the previous flush was in flight," so the previous flush's duration *is* the window:

```
batch_size ≈ inbound_rate × fsync_duration
```

High rate → big batches → more amortization; low rate → batch of 1 → minimum latency. No rate measurement, no moving average to lag behind reality — the flush latency closes the control loop physically. An explicit rate-measuring trigger would be the same behavior with an estimator that can be wrong.

**The crossover condition — group commit only wins above the fsync rate.** Let `T_f` = fsync latency, `f = 1/T_f` the flushes/sec the device sustains (~200/s at `T_f`≈5 ms), and `R` = **aggregate** inbound append rate across all namespaces. Then batch/flush ≈ `R·T_f = R/f`, and the crossover is **`R > f`**:

| Regime | batch/flush | Effect |
|--------|-------------|--------|
| `R < f` (inbound slower than fsync) | `R/f < 1` | nothing queues during a flush → batch of 1 → **no amortization**. Group commit is a **no-op**; opportunistic model adds **zero** latency. |
| `R > f` (inbound faster than fsync) | `R/f > 1` | per-append fsync **cannot keep up** (queue grows unbounded); group commit packs `R/f` appends per flush, sustaining throughput `R` **up to the disk's bandwidth**. This is the win. |

So R3 does not raise throughput uniformly — it **raises the durable-ingest ceiling from `f` (~200 appends/s) to the disk's sustained write bandwidth**, and is **load-activated**: a no-op below crossover (where per-append fsync already keeps up at minimum latency), engaging exactly when per-append fsync would collapse. Gain at the ceiling ≈ `min(R/f, bandwidth / per_append_throughput)`.

**Read from the fsync side: slower storage benefits *more*.** `R > f` ⟺ `T_f > 1/R` — the **fsync latency must exceed the inter-arrival gap** for appends to pile up during a flush. So the payoff *scales with how bad your fsync is*: a fast NVMe (`T_f` tiny) finishes each flush before the next append arrives → batch of 1 → no help; a slow networked PVC (`T_f` large) accumulates fat batches → large win. R3 matters **more** for the k8s-PVC production target than for the M3 dev box — backwards from most optimizations.

**Auto-convergence (no setpoint).** Batch size converges to `R·T_f` with no controller, no measured rate, no tuned window — the flush latency *is* the feedback term, and the equilibrium is naturally stable: bigger batch → longer flush → throughput goes bandwidth-bound and self-limits; lower inbound → batch shrinks to 1 → latency drops. This same convergence is what R1 exploits on the manifest commit (§3, R1).

**This is why R3 is a multi-namespace fix.** A single namespace, serialized by its write lock at ~`T_f`/append, rarely exceeds `f` alone (that ceiling *is* the 19k-rows/s single-ns `always` number). But 32–64 busy namespaces in aggregate blow past `f` — precisely the degradation regime in [evals/performance.md](../../evals/performance.md), squarely above crossover.

**The one case for an explicit knob — high-latency storage.** On a slow/networked device (EBS, a PVC over the wire) where an fsync is expensive, deliberately delaying the leader a few µs before it flushes (Postgres `commit_delay`) batches even more per flush and pays off. On fast NVMe it is a pure pessimization. So: **opportunistic (zero delay) by default**; an optional deliberate-delay cap, gated off, justified only by a *measured* fsync latency on the target storage.

**Bounds that hold regardless:**
- **Max queued waiters / max batch bytes** — backpressure so a pathologically slow fsync can't grow an unbounded blocked-appender queue (and it ties into the resident-tail memory the WAL-floor already bounds).
- Statefs's **per-namespace single-writer lock** means at most one in-flight append *per namespace*, so the commit queue depth is bounded by **namespace count, not append count** — naturally capped.

---

## 3. Recommendations in detail

Each: *mechanism · perf · durability · recovery · gate · risk.*

### R1 — Batch manifest commits  ·  attacks ceiling #2  ·  biggest multi-ns win

- **The manifest is serialization-bound, not fsync-bound — a key distinction from R3.** It runs `journal_mode=WAL, synchronous=NORMAL`, which **does not fsync per commit** (SQLite only syncs at checkpoints; a power loss rolls the manifest back to the last checkpoint). statefs does this *deliberately*: **the manifest is not the durability layer — the statefs WAL is.** A lost manifest insert is reconstructable by WAL replay. This is exactly why the manifest still ceilings in WAL-`off` mode (no append-fsync left to blame) and why R1 is durability-free (there is no per-commit durability there to weaken). What actually funnels through the one connection: (1) every seal's `InsertBlock` **plus every `ListBlocks`/`GetNamespaceRowCount`/`ListBlocksInRange` read** from all namespaces, serialized on one mutex'd connection; (2) per-transaction + `database/sql`/modernc driver overhead; (3) spiky checkpoint fsyncs (autocheckpoint), not per-commit ones.
- **Mechanism:** a commit coalescer on the seal path accumulates up to `ManifestCommitMaxBatch` block-inserts (or `ManifestCommitWindow` elapsed) and commits them in **one** transaction — amortizing transaction overhead, connection round-trips, and checkpoint pressure (not fsync). Same **auto-convergence** as R3 (§2.1): batch ≈ `seal_rate × commit_time`, no tuning. **More batchable than the WAL:** the WAL is N separate files (cross-file batching needs io_uring/`syncfs`, R4), but the manifest is **one database** — a single transaction can `INSERT` blocks for *many namespaces at once*. The cross-namespace funnel that is a *liability* for serialization becomes an *asset* for batching. `ReplaceBlocks` (compaction's atomic swap) is unchanged — it stays its own transaction.
- **Perf (est.):** directly attacks the #2 ceiling. Should **remove the 32–64 ns degradation cliff** and lift the degraded regime an estimated **1.5–3×**; may also push the 1–8 ns peak higher. **Must be measured** via `BenchmarkAppendConcurrency` — and note the current benches don't cleanly separate manifest serialization from small-file I/O (ceiling #3, addressed by R5), which likely rides alongside.
- **Durability impact: NONE.** Two independent reasons: (a) the manifest is already non-durable-per-commit by design (above); (b) a block's *data* (the Parquet file) is fsync'd by `LocalStorage.Write` (`file.Sync()`) before the manifest is touched, and the **WAL is not retired until after the manifest commit** (RFC-0001 invariant: "blocks committed to manifest BEFORE WAL retired"). So a crash with a batch of inserts uncommitted leaves the rows in their WALs → **replay on restart**. No acked row is lost.
- **Recovery impact:** the window of "Parquet file on disk + rows in WAL, but not yet in manifest" grows from one seal to one batch. Two consequences to handle:
  1. **More WAL replay** on crash (bounded by the batch window).
  2. **Orphan Parquet files:** a sealed file may exist whose manifest insert never committed; replay re-seals those rows → a second file. The re-seal **must be idempotent** (key the sealed object by segment `rowStart`, which is deterministic — see `walFilePath`'s zero-padded row naming) and startup must **GC orphan compacted/blocks files not referenced by the manifest.**
  3. **Read visibility:** rows in a sealed-but-not-yet-committed segment must stay readable. They already are — the segment remains in the RCU `nsView` and `Read` serves it from the memtable/pread until the watermark advances. The gate **must keep the segment in the view until its manifest insert is durably committed**, not when the encode finishes.
- **Gate:** `ManifestCommitMode: per-seal | batched` (default `per-seal`); `ManifestCommitMaxBatch` (e.g. 64), `ManifestCommitWindow` (e.g. 5 ms).
- **Risk:** Med — the correctness surface is recovery (orphan GC + idempotent re-seal + view-visibility), all testable with the existing race/recovery harness.

### R2 — Relax the single manifest connection  ·  attacks ceiling #2 (read side & cross-ns)

- **Today:** `SetMaxOpenConns(1)` serializes *everything*, including read-only `ListBlocks`/`ListBlocksInRange`/`GetNamespaceRowCount` behind seal writes.
- **Mechanism — two independent options:**
  - **(a) read-pool:** keep one writer connection, add a pool of read-only connections. SQLite `journal_mode=WAL` already allows concurrent readers with a single writer, so `Read`/`Schema`/`Snapshot` planning stop queueing behind seal `InsertBlock`s. *Does not* speed up seal writes (SQLite stays single-writer) — it un-blocks the read path.
  - **(b) sharded manifest:** one SQLite file **per namespace**. Removes cross-namespace write serialization entirely (each namespace's seals commit independently) — directly dissolves ceiling #2's multi-ns degradation. Cost: `ListNamespaces` becomes a directory scan, and a **multi-namespace `Snapshot` loses single-transaction atomicity** across namespaces (snapshots are per-namespace copy-to-prefix anyway, so the blast radius is small, but it must be stated).
- **Perf (est.):** (a) removes read-vs-seal contention; (b) is the structural fix for the multi-ns cliff, complementary to R1 (R1 reduces *how often* you hit the connection; R2(b) removes the *shared* connection). Strongest combined with R1.
- **Durability impact: NONE** — same per-commit durability either way.
- **Recovery impact:** (b) means N manifest files to open/validate at startup; per-file `PRAGMA user_version` migration (the D6 gap in the assessment) becomes per-shard.
- **Gate:** `ManifestConcurrency: single | read-pool | sharded` (default `single`).
- **Risk:** Med (read-pool) – High (sharded, due to cross-ns atomicity + format-version sprawl). Recommend prototyping **read-pool first**; sharded only if R1 doesn't close the gap.

### R3 — Group-commit the WAL fsync across namespaces  ·  attacks ceiling #1

- **Today:** `walSync` (`wal_engine.go`) calls `wal.Writer.Sync()` per `Append` per namespace under `WALSync=always`. N busy namespaces = N independent device flushes.
- **Mechanism — opportunistic leader/follower, NOT a fixed timer.** Appenders write+flush their WAL bytes (no fsync) and join a commit queue. The first to arrive with no fsync in flight becomes the **leader** and fsyncs *immediately*; every appender that arrives while that fsync is in flight queues behind it; when the leader's fsync returns it acks the whole queued batch and the next waiter leads the next flush. The batch is the set of namespaces' WALs dirtied during the previous flush — **io_uring batched `fdatasync`** (R4) where available, else a loop of `fdatasync`, else `syncfs`. This is self-tuning (Postgres `WALWriteLock` / RocksDB write-batch leader): no window to tune. A fixed `WALGroupCommitWindow` is offered only as a fallback/cap. See §2 (durability) and §2.1 (the latency trade).
- **Perf (est.):** multi-namespace `always` ingest **2–5×** (collapses N flushes → ~1 per flush cycle, until the disk's sustained write *bandwidth* — not flush latency — becomes the floor). **Single-namespace `always` is unchanged** — one writer, nothing to batch; the 19k-rows/s single-ns number does not move.
- **Durability impact: NONE** (§2). What gives is **latency**, and only under contention: a record may wait up to **one fsync duration** to catch the next batch. Under the opportunistic model a *lone* writer adds **zero** wait (it leads and fsyncs at once); under heavy load group commit actually *lowers* tail latency vs per-append fsync (one shared flush instead of N serial ones). This is a latency↔throughput dial, **never** a durability one — see §2.1.
- **Recovery impact:** none — WAL on-disk format is unchanged; recovery already replays per-WAL to the first torn frame.
- **Gate:** `WALGroupCommit: bool` (default `false`); `WALGroupCommitWindow` (e.g. 1 ms), `WALGroupCommitMaxBatch` (e.g. 64).
- **Risk:** Med — new coordinator + waiter accounting; the durability proof is simple (ack strictly after a covering completed fsync) but must be enforced in code and tested with crash injection between flush-complete and ack.

### R4 — io_uring WAL write/seal I/O path  ·  attacks ceiling #1 (syscall) + #3 (small file)

- **Mechanism:** route WAL appends, fsyncs, and sealed-file writes through io_uring (e.g. via a Go io_uring binding, or `tokio-uring`/`glommio` if any component is ever extracted). Batches submissions, overlaps independent fsyncs, cuts per-op syscall overhead for the small-file storm.
- **Perf (est.):** **10–30%** standalone. Its real value is being the **substrate that makes R3's batched fsync a single `io_uring_enter`** rather than a fan-out of threads each parked in `fdatasync`.
- **Durability impact: NONE** — an io_uring `FSYNC`/`FDATASYNC` is the same device flush as the syscall.
- **Recovery impact:** none.
- **Gate:** `WALIOMode: sync | uring` (default `sync`). **Linux-only**; `uring` must transparently fall back to `sync` on macOS/dev and on kernels without the needed ops.
- **Risk:** Med — platform-specific, needs a clean capability probe + fallback so the dev/macOS path (the perf-doc's Env A) is untouched.

### R5 — Byte-target compaction & fewer/larger files  ·  attacks ceiling #3 (downstream)

- **Today:** compaction merges by **rows only** (`MaxRowsPerFile`, `maxBlocksPerBatch=100`); no byte target (the internal gap list's "Scalability" row). Many small sealed blocks stay many small blocks until enough accumulate.
- **Mechanism:** add `Compaction.MaxBytesPerFile` to `planMerge` so merged output is bounded by bytes *and* rows; tune compaction to collapse small blocks sooner. Fewer files ⇒ fewer manifest rows (eases #2), fewer seals, fewer S3 objects, fewer `stat`s on materialize.
- **Perf (est.):** indirect/low on raw ingest; meaningful on **read/materialize/snapshot** (fewer objects) and on manifest pressure (fewer rows).
- **Durability impact: NONE.**
- **Recovery impact:** none.
- **Gate:** `Compaction.MaxBytesPerFile` (default `0` = current row-only behavior).
- **Risk:** Low — self-contained in the compactor; also closes the "merged files unbounded in bytes" item on the internal gap list.

### R6 — `WALSync=interval` / `off` (existing — the only durability trade)

- **Already shipped** as a config knob. Documented here for completeness because it is **the** lever that actually trades durability, and it dwarfs the others in raw single-namespace throughput.
- **Perf (measured):** `interval` ≈ **258 MB/s** vs `always` ≈ **9.6 MB/s** single-ns — ~27×. `off` ≈ 262 MB/s.
- **Durability impact: WEAKER.** `interval` acks before the timed fsync ⇒ up to one interval of acked-but-unflushed rows can be lost on power failure. `off` relies entirely on the OS page cache. This is the genuine perf↔durability dial; R1–R5 exist precisely so you can gain throughput **without** reaching for it.
- **Guidance:** for workloads that can tolerate ≤ `WALSyncInterval` loss, this is the cheapest win available today and composes with R1–R5. For per-ack durability, keep `always` and lean on R3.

---

## 4. What explicitly does NOT help (so it isn't re-explored)

- **Rewriting the engine in Rust/C++ for speed.** The ceilings are fsync, the single-conn manifest, and small-file I/O — none CPU-bound. The sealer 1-vs-16-worker A/B (no difference) is the proof. A port reproduces every ceiling. *(Rust has narrow, real, non-throughput merits — no GC tail-latency jitter on fsync p99, tighter WAL-floor memory control — but those are not the throughput gains this effort is chartered to find.)*
- **More sealer workers / `poolSealer`.** Same A/B: parallel encode just queues at the one manifest connection. Stays opt-in for encode-dominated (very large segment) workloads only.
- **Parallelizing the Parquet encoder.** CPU path; off the critical path per the A/B.

---

## 5. Recommended sequencing

1. **R1 (batch manifest commits)** — highest perf/effort ratio; attacks the dominant multi-ns ceiling; zero durability cost. Measure with `BenchmarkAppendConcurrency` before/after.
2. **R3 (group-commit fsync)** — unlocks multi-ns `always` (the durable mode), zero durability cost. Pairs naturally with R1.
3. **R2(a) read-pool** — cheap, removes read-vs-seal contention. Escalate to **R2(b) sharded** only if R1+R3 don't close the 32–64 ns gap.
4. **R4 (io_uring)** — Linux-only substrate; do it alongside R3 so batched fsync is one syscall.
5. **R5 (byte-target compaction)** — independent, low-risk, also closes a standing item on the internal gap list.
6. **R6** — already available; the documented escape hatch when a workload can trade durability.

**Gating discipline (all of R1–R5):** every fix ships behind a config flag defaulting to **today's behavior**, validated in `Config.Validate()`, with a before/after `benchstat` run committed next to [evals/performance.md](../../evals/performance.md). No silent behavior change; opt-in only — same contract the WAL itself shipped under.

---

## 6. Cross-references

- Current numbers & methodology: [evals/performance.md](../../evals/performance.md), and an internal performance matrix
- The parked decision this RFC re-opens: an internal gap list — "Performance (spike)" sealer/manifest row, and "Scalability" single-conn + byte-target rows
- WAL design & invariants this builds on: [RFC-0001-active-segment-wal.md](RFC-0001-active-segment-wal.md), [RFC-0001-CONCURRENCY-AUDIT.md](RFC-0001-CONCURRENCY-AUDIT.md)
- Production-readiness context (D4 perf, no CI regression gate yet): an internal assessment (2026-06-27)

---

## Appendix A — Sharded manifest (R2 mode `sharded`): design & its one real cost

The structural fix for ceiling #2's cross-namespace write funnel: give each namespace its **own** SQLite file instead of one shared connection.

**Design**

- **Layout:** `manifest/<shardHash>/<namespace>.db`, one DB per namespace (hash subdir to avoid a directory with thousands of entries). Each holds only that namespace's `blocks` + `namespace_profiles`.
- **Per-shard single connection, unchanged invariants.** Each shard keeps `SetMaxOpenConns(1)` — the within-namespace single-writer model already exists (the per-namespace write lock), so sharding changes *nothing* about per-namespace correctness. It only removes the *cross*-namespace serialization: namespace A's `InsertBlock` and namespace B's `ListBlocks` now hit different files → **fully parallel**. Ceiling #2's funnel dissolves.
- **Namespace-local ops** (the hot ones) map 1:1 to a single shard: `InsertBlock`, `ReplaceBlocks`, `TombstoneBlocks`, `ListBlocks`, `ListBlocksInRange`, `GetNamespaceRowCount`, `UpsertProfile`, `GetProfile`. `ReplaceBlocks`'s atomic swap is already namespace-local → one shard transaction, atomicity preserved.
- **Cross-namespace ops** (rare) fan out: `ListNamespaces` → directory scan or a tiny top-level registry DB updated on namespace create/delete; `DeleteTombstoned(before)` → iterate shards (trivially parallel) instead of one global query.
- **Open-handle management:** N namespaces = N SQLite files. At high namespace counts bound this with an **LRU of open shard handles** (open-on-demand, close idle) so file descriptors don't grow unbounded. This is the main new operational surface.
- **Format versioning:** `PRAGMA user_version` becomes **per shard**; the migration runner (the assessment's D6 gap) must iterate shards. New on-disk-format work, but bounded.

**The one real cost — cross-namespace atomicity (and why it's small here)**

A monolithic manifest *could* offer a consistent cross-namespace cut; sharded cannot. But statefs **does not rely on one**: `SnapshotPlan`/`Snapshot` already read each namespace's blocks via **independent per-namespace `ListBlocks` calls**, not one transaction, and snapshot is copy-to-prefix per namespace — there is no invariant requiring a globally-consistent multi-namespace cut. So sharding does **not regress** snapshot semantics. The honest residual: a multi-namespace snapshot observes each namespace at a possibly-different instant (already true today between the per-namespace list calls). Acceptable and unchanged.

**Migration & gating**

- **Gate:** `ManifestConcurrency: single | read-pool | sharded` (default `single`).
- **Migration:** a one-time splitter (read monolith → write per-namespace shards), or lazy (create a shard on first append; migrate legacy namespaces on first access). Document as an explicit on-disk-format step (ties into the D6 migration runner).
- **Sequencing:** ship **read-pool first** — a small, reversible change (add read-only connections, route `Read`/`Schema`/`Snapshot`-planning reads off the writer; WAL mode already allows concurrent readers + one writer). Escalate to **sharded only if measurement shows cross-namespace *write* serialization is still the proven ceiling after R1**. R1 reduces how *often* you hit the connection; read-pool removes *reads* from the writer's queue; sharded removes the shared writer entirely — apply them in increasing-cost order and stop when the benchmark flattens.

---

## Appendix B — Measurement plan: attribute the degradation before writing code

The current benches **tangle** manifest-serialization and small-file I/O. No fix should be built until the degradation is *attributed*, so R1/R2/R5's gains are provable rather than asserted. The lever is **injectable seams** that null out one cost at a time.

**B.1 — The 2×2 attribution matrix.** Two test doubles behind the existing interfaces:

- `NullManifest` — implements `types.Manifest` in-memory (a `map`), no SQLite, no fsync, no shared connection.
- `NullTier` — implements `types.TierStorage` writing to `io.Discard` (no file create, no `fsync`, no `stat`).

Run `BenchmarkAppendConcurrency` at **N ∈ {1, 8, 32, 64}** namespaces across all four combinations:

| Manifest | Tier | Isolates |
|----------|------|----------|
| null | null | pure CPU + memtable ceiling (should scale with cores) |
| **real** | null | **manifest serialization cost** |
| null | **real** | **small-file I/O cost** |
| real | real | today's number (the tangled baseline) |

Reading it: if `null-manifest/real-tier` removes the 32→64 cliff, #3 dominates and **R5 is the lever**; if `real-manifest/null-tier` shows the cliff, #2 dominates and **R1/R2 are the levers**. This is the single most important experiment in this RFC.

**B.2 — R1 A/B.** `ManifestCommitMode ∈ {per-seal, batched}`, real/real, each N → the lift attributable to R1 alone.

**B.3 — Auto-convergence sweep.** `ManifestCommitMaxBatch ∈ {1, 8, 32, 128}` × `ManifestCommitWindow ∈ {0, 1ms, 5ms}` → locate the convergence knee; confirm observed `batch ≈ seal_rate × commit_time` (validates §2.1's model on the manifest path).

**B.4 — Metrics to capture** (beyond rows/s & MB/s): manifest transaction count, checkpoint count/bytes, file-create count, `fsync` count (instrumented counters and/or `dtrace`/`strace`), **append p50/p99 latency** (to catch R3/R1's latency trade), resident tail bytes.

**B.5 — Acceptance gates.**
- **R1 ships** iff: the 32→64 ns curve is flat-or-rising (cliff removed) **and** ≥ **1.5×** at N=64, **and** append p99 regresses by no more than one commit window, **and** the WAL recovery/race suite is green with the **new orphan-Parquet GC + idempotent re-seal** tests added.
- **R3 ships** iff: multi-ns `always` improves ≥ **2×** at N=32 with **zero** durability-suite regressions (crash-injection between flush-complete and ack proves no acked row is lost).
- All gates run under `benchstat` with `BENCHCOUNT=5`; wire `make perftest-manifest` analogous to `make perftest`, and commit the baseline so CI can regression-gate (closes the standing D4 "no regression gate" gap).

**B.6 — Why this ordering matters.** Building R1 before B.1 risks optimizing #2 when #3 is the actual cliff (or vice-versa). The 2×2 is ~a day of harness work and converts this entire RFC from "estimated 1.5–3×" into measured, attributable numbers — the difference between a plausible plan and a defensible one.

---

## Appendix C — Gating model: orthogonal, composable, measurable

**Design rule:** every lever is its **own** knob, defaulting to today's behavior, with **no coupling between knobs**. The benchmark harness (Appendix B) must be able to fix all-but-one and sweep it — so the gates have to be independent axes, not a bundled "fast mode." A combination that nulls a cost for *measurement* (e.g. `NullManifest`) must compose with every other knob too.

**C.1 — The full knob set** (all validated in `Config.Validate()`; defaults preserve current behavior exactly):

| Knob | Values (default **bold**) | Rec | Axis it isolates | Orthogonal to all others? |
|------|---------------------------|:---:|------------------|:-------------------------:|
| `ManifestCommitMode` | **`per-seal`** \| `batched` | R1 | manifest txn/serialization frequency | ✅ |
| `ManifestCommitMaxBatch` | int (**0**=driver default) | R1 | batch knee | ✅ |
| `ManifestCommitWindow` | dur (**0**=opportunistic) | R1 | batch knee | ✅ |
| `ManifestConcurrency` | **`single`** \| `read-pool` \| `sharded` | R2 | read-vs-write & cross-ns serialization | ✅ (see C.3) |
| `ManifestReadPoolSize` | int (**0**=n/a) | R2 | read parallelism | ✅ |
| `WALGroupCommit` | **`false`** \| `true` | R3 | cross-ns fsync batching | ✅ |
| `WALGroupCommitWindow` | dur (**0**=opportunistic) | R3 | latency↔batch | ✅ |
| `WALGroupCommitMaxBatch` | int (**0**=ns-count cap) | R3 | backpressure | ✅ |
| `WALGroupCommitMaxDelay` | dur (**0**=off; `commit_delay`) | R3 | slow-storage deliberate delay | ✅ |
| `WALIOMode` | **`sync`** \| `uring` | R4 | syscall/small-file overhead | ✅ (Linux; falls back to `sync`) |
| `Compaction.MaxBytesPerFile` | int64 (**0**=row-only) | R5 | small-file I/O | ✅ |
| `WALSync` | **`always`** \| `interval` \| `off` | R6 | durability↔fsync (existing) | ✅ |

All-defaults = **byte-for-byte today's engine.** Each row flips one path. `Validate()` rejects only genuinely-invalid *settings* (unknown enum, negative knob, `sharded` without a migration marker, `uring` on a non-Linux build) — it never forbids an orthogonal *combination*, so the sweep space is fully open.

**C.2 — Measurement seams (bench-only injection, not production config).** B.1's `NullManifest`/`NullTier` can't be config enums (they'd be footguns in prod). Inject them through **factory hooks** on `Config`, nil = build the real thing:

```
Config.ManifestFactory func(cfg Config) (types.Manifest, error)   // nil ⇒ SQLite per ManifestConcurrency
Config.LocalTierFactory func(cfg Config) (types.TierStorage, error) // nil ⇒ LocalStorage
```

`NewEngine` calls the factory when non-nil. Production never sets them (and `Validate()` can warn if they are); the bench harness sets them to `NullManifest`/`NullTier`. This keeps the 2×2 *inside* the normal construction path — the injected double composes with every C.1 knob, so e.g. `NullTier` + `ManifestCommitMode=batched` isolates R1's manifest effect with #3 removed.

**C.3 — The one interaction to measure, not assume.** `ManifestCommitMode` and `ManifestConcurrency` are independent *knobs* but **overlapping *fixes*** — both relieve the cross-namespace funnel (R1 by hitting the shared connection less often; R2-`sharded` by removing the shared connection). Under `sharded`, batching is necessarily **per-shard** (per-namespace), so R1's cross-namespace batching asset only exists in `single`/`read-pool`. The harness must therefore run the **full cross-product** `{single, read-pool, sharded} × {per-seal, batched}` (not just each alone) to see whether they're additive or substitutes — the answer decides whether sharded is worth its migration cost on top of R1.

**C.4 — Observability so a bench can confirm which path ran.** Extend `Metrics()` (`WALMetrics`) with counters per lever: `GroupCommitBatches` + `GroupCommitBatchedFsyncs` (R3), `ManifestCommitBatches` + `ManifestRowsPerCommit` p50/p99 (R1), `ManifestReadPoolWaits` (R2), `SealFileBytes` p50/p99 (R5). A run must be able to *prove* it exercised the batched path (e.g. mean manifest-rows-per-commit > 1), not just trust the flag — otherwise a mis-wired gate silently benchmarks the default.

**C.5 — Each Appendix-B cell as a concrete gate vector:**

| Experiment | `ManifestFactory` | `LocalTierFactory` | key knobs |
|------------|-------------------|--------------------|-----------|
| B.1 null/null | `NullManifest` | `NullTier` | all R-knobs default |
| B.1 real-manifest/null-tier | nil | `NullTier` | `ManifestConcurrency=single`, `ManifestCommitMode=per-seal` |
| B.1 null-manifest/real-tier | `NullManifest` | nil | `Compaction.MaxBytesPerFile=0` |
| B.1 real/real | nil | nil | all default |
| B.2 R1 A/B | nil | nil | `ManifestCommitMode ∈ {per-seal, batched}` |
| B.3 convergence | nil | nil | `ManifestCommitMaxBatch × ManifestCommitWindow` grid |
| C.3 interaction | nil | nil | `{single,read-pool,sharded} × {per-seal,batched}` |
| R3 durable-ingest | nil | nil | `WALSync=always`, `WALGroupCommit ∈ {false,true}` |

Because the axes are orthogonal, this is one parameterized benchmark (`BenchmarkAppendConcurrency` taking a `Config`), table-driven over the vectors above — not a dozen bespoke benches.
