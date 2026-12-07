# statefs — Performance Results

Performance depends entirely on **where it runs** and **what class of work** is measured, so results are split by category and always stamped with the environment. Two classes:

- **Local / CPU + disk bound** — append, seal, read, compaction, the memtable/pread tail. Governed by CPU, memory bandwidth, and local disk (fsync). Reproducible on any machine via `make perftest`.
- **Network bound** — the S3 path: materialize (cold-block staging), offload, snapshot. Dominated by per-object RTT and bandwidth, so **absolute numbers are environment-specific**; the durable signal is the *ratio* (e.g. parallel vs serial prefetch). Run via `make perftest-s3` against MinIO; a real-S3-cluster live test is a separate milestone (see below).

> These are micro-benchmarks (`go test -bench`), not a load/soak test. Treat them as relative signals and per-environment baselines, not SLAs. Re-run per release; the raw output lands in `bench-results/` (git-ignored) — curated numbers below.

## Metrics summary

**Env A (local):** Apple M3 Max (12P+4E), 128 GiB, macOS 15.5 arm64, Go 1.25.0, APFS SSD. **Env B (S3):** MinIO on CI runner — AMD EPYC 7763, 2 vCPU, localhost. Captured 2026-06-25/26, `make perftest` (count=3 medians). Append rows = 100×512 B batches; "wps" = rows/s.

**Operation latency** — Env A

| Operation | Latency | Bound by |
|---|---:|---|
| WAL tail read (from memtable) | 4.0 µs | CPU |
| WAL floor read (200 rows, evicted → `pread`) | 368 µs | disk read |
| WAL append + rotation (`WALSync=always`) | 5.2 ms | fsync |
| Materialize prefetch — model 8×2 ms, serial | 19.6 ms | latency (serial) |
| Materialize prefetch — model 8×2 ms, parallel(8) | 3.3 ms | ~6.0× vs serial |
| S3 cold prefetch — MinIO 8×256 KiB, serial *(Env B)* | 12.3 ms | RTT+BW |
| S3 cold prefetch — MinIO 8×256 KiB, parallel(8) *(Env B)* | 9.7 ms | ~1.3× (RTT≈0, 2 vCPU) |

**Append throughput — single namespace** (per-state ceiling) — Env A

| `WALSync` | wps (rows/s) | MB/s | Durability |
|---|---:|---:|---|
| `always` | 19 k | 9.6 | fsync per ack |
| `interval` | 503 k | 258 | fsync ≤ 1 s |
| `off` | 512 k | 262 | OS page cache |

**Append throughput — total across N namespaces** (high-concurrency; `WALSync` × N) — Env A

| Namespaces | `off` MB/s | `off` wps | `always` MB/s | `always` wps |
|---:|---:|---:|---:|---:|
| 1 | 170 | 332 k | 9.2 | 18 k |
| 8 | **173** | **339 k** | 11.5 | 22 k |
| 32 | 81 | 159 k | 12.5 | 24 k |
| 64 | 122 | 238 k | 11.5 | 22 k |

*Peaks at 1–8 namespaces; does not scale with concurrency — ceiling is the single-connection manifest (`InsertBlock` serialization) + small-file I/O, not the sealer (confirmed by A/B: 1 vs 16 sealer workers identical).*

**Compaction throughput** (merge N blocks → 1) — Env A

| Chunks × rows | Total rows | rows/s | ms/merge |
|---|---:|---:|---:|
| 10 × 1 k | 10 k | 0.76 M | 13.2 |
| 50 × 1 k | 50 k | 1.35 M | 37.0 |
| 100 × 1 k | 100 k | 1.54 M | 64.4 |
| 10 × 10 k | 100 k | **1.83 M** | 54.6 |

## How to reproduce

```bash
make perftest                      # local CPU/disk benchmarks → bench-results/perf_<ts>.txt
make perftest BENCHTIME=5s BENCHCOUNT=3   # longer/repeated for stability

# Network-bound, against MinIO (run by hand):
docker run -d --name minio -p 9000:9000 -e MINIO_ROOT_USER=minioadmin -e MINIO_ROOT_PASSWORD=minioadmin minio/minio:latest server /data
docker run --rm --network host -e MC_HOST_local=http://minioadmin:minioadmin@localhost:9000 minio/mc:latest mb -p local/statefs
AWS_ACCESS_KEY_ID=minioadmin AWS_SECRET_ACCESS_KEY=minioadmin \
AWS_ENDPOINT_URL=http://localhost:9000 AWS_BUCKET_NAME=statefs AWS_REGION=us-east-1 \
  make perftest-s3                 # → bench-results/perf_s3_<ts>.txt
```

---

## Local / CPU + disk bound

**Environment:** Apple M3 Max (12 performance + 4 efficiency cores), 128 GiB RAM, macOS 15.5 (arm64), Go 1.25.0, APFS SSD. `make perftest BENCHCOUNT=3` (`-benchmem -benchtime=2s`, 3 runs); values below are medians. Captured 2026-06-25. **All numbers in this "Local" section are Apple Silicon (local dev box);** the only non-Apple result in this doc is the MinIO S3 row further down, which runs on the AMD-based CI runner.

### Append / read / tail (WAL enabled)

| Benchmark | What it measures | Result |
|---|---|---|
| `BenchmarkWALReadTail` | Read served from the in-memory memtable (no Parquet decode) | **~4.0 µs/op**, 3 allocs |
| `BenchmarkWALFloorPreadRead` | Read 200 rows from a WAL-floor *evicted* segment via positional `pread` | **~368 µs/op** |
| `BenchmarkWALAppendWithRotation` | Append + rotation, `WALSync=always` (fsync before ack) | **~5.2 ms/op** (fsync jitter: 5.1–6.9 across runs) |

The append number is **fsync-bound** (durability cost of `WALSync=always`), not CPU — it reflects the local disk's sync latency and will differ on other storage. The tail read (µs) vs evicted pread (sub-ms) shows the WAL-floor trade: bounded memory costs a positional read on cold rows.

### Compaction — vs chunk quantity and size

A high rate of appends builds N blocks of R rows each; one `Compact` merges them. Throughput rises as fixed per-merge overhead (manifest transaction, Parquet footer, profiling sample) amortizes over more rows; for equal total rows, **fewer/larger chunks beat more/smaller chunks** (fewer per-block reads + manifest ops).

| Chunks × rows | Total rows | Time/merge | Throughput |
|---|---|---|---|
| 10 × 1,000 | 10,000 | 13.2 ms | **0.76 M rows/s** (overhead-dominated) |
| 50 × 1,000 | 50,000 | 37.0 ms | **1.35 M rows/s** |
| 100 × 1,000 | 100,000 | 64.4 ms | **1.54 M rows/s** |
| 10 × 10,000 | 100,000 | 54.6 ms | **1.83 M rows/s** |

Reading the two 100k-row rows: 10 large chunks (**1.83 M/s**) compact **~19% faster** than 100 small chunks (1.54 M/s) — quantity of chunks costs more than size, which is the argument for compaction itself (collapse many small blocks early).

### Append throughput (WAL ingest)

Sustained write throughput through the WAL (append → memtable → rotate → background seal), reported as **rows/s ("wps")** and **MB/s** of logical input (batched appends of 100 rows × 512 B = a "state record"). The dominant lever is `WALSync` (durability vs speed).

**Per-state ceiling — single namespace** (one writer; 10k-row segments; the default rotation became 50k on 2026-09-13, measured 1.7x for a single writer):

| `WALSync` | Durability | Throughput | rows/s |
|---|---|---|---|
| `always` | fsync before every ack | **9.6 MB/s** | ~19 k |
| `interval` | fsync every `WALSyncInterval` (default 1 s) | **258 MB/s** | ~503 k |
| `off` | rely on the OS page cache | **262 MB/s** | ~512 k |

The fsync in `always` costs **~27×** throughput — the price of per-append durability. `interval` recovers nearly all of it while bounding loss to one interval.

**Total throughput — N namespaces in parallel** (the real high-concurrency pattern; 5k-row segments, `MaxPendingSegments=16`; `benchtime=3s`):

| Namespaces | `off` MB/s | `off` rows/s | `always` MB/s | `always` rows/s |
|---:|---:|---:|---:|---:|
| 1 | 170 | 332 k | 9.2 | 18 k |
| 8 | **173** | **339 k** | 11.5 | 22 k |
| 32 | 81 | 159 k | 12.5 | 24 k |
| 64 | 122 | 238 k | 11.5 | 22 k |

**The key finding — total throughput does _not_ scale with concurrency.** In `off` mode it peaks at **1–8 namespaces (~170 MB/s)** and then **degrades** (≈80–120 MB/s at 32–64; the exact ordering is run-noisy, but there is clearly no positive scaling). Per-namespace appends are independent (own lock, own WAL), but every seal commits a block through the **single-connection SQLite manifest** (`SetMaxOpenConns(1)` — every `InsertBlock`, and every manifest read, serializes there), on top of small-file I/O for the many sealed Parquet/WAL files. That shared, serial stage is the ceiling: past a handful of busy namespaces it saturates and backpressure (inline seals under the write lock) drags the appenders down.

Note what is **not** the bottleneck: the background sealer goroutine. An A/B (`BenchmarkAppendConcurrency`, single sealer vs a 16-worker pool — see `pkg/engine/sealer.go`) showed **no difference** at any concurrency level. More sealer workers just queue at the same one manifest connection, so parallelizing the seal *encode* doesn't help — the lever is the manifest (batch `InsertBlock`s, or relax the single connection), or the cluster (shard namespaces across nodes).

In `always` mode throughput instead *rises* slightly (9 → 12 MB/s) because parallel fsyncs to different WAL files overlap, then flattens — but it's ~15× lower in absolute terms.

This is the empirical case for **single-node-by-design + horizontal scale via the cluster**: you raise *total* ingest by **sharding namespaces across more statefs-nodes**, not by piling more concurrent namespaces onto one node's shared sealer/manifest. (Intra-node headroom, if ever needed, would mean parallelizing the sealer and relaxing the single-conn manifest — explicitly out of scope today; see an internal gap list.)

---

## Network bound (S3)

### Materialize cold-block prefetch — the parallel win (modeled)

`BenchmarkMaterializePrefetchModel` isolates the *algorithmic* effect of bounded-parallel prefetch without a real backend: an in-process tier injects a fixed **2 ms per-block** "network" delay, the disk cache is disabled so every call re-fetches all 8 blocks (always cold), and the only variable is `MaterializePrefetchConcurrency`.

| Mode | Concurrency | 8 cold blocks @ 2 ms | vs serial |
|---|---|---|---|
| serial | 1 | **19.6 ms/op** | 1× |
| parallel | 8 | **3.26 ms/op** | **~6.0× faster** |

Serial pays the sum of the per-block latencies; parallel pays ~one latency plus overhead. The ~6.0× (vs an 8× ideal) is staging/scheduler overhead. This ratio is the portable signal; the absolute ms scales with real per-object latency.

### Real S3 / MinIO

`BenchmarkS3ColdPrefetch` (build tag `integration`) runs the same serial-vs-parallel staging against a **real S3 API** (256 KiB blocks) so both RTT *and* bandwidth participate. Run it with `make perftest-s3`.

| Benchmark | Environment | serial (8×256 KiB) | parallel | ratio |
|---|---|---|---|---|
| `BenchmarkS3ColdPrefetch` | MinIO on CI runner (AMD EPYC 7763, **2 vCPU**, localhost) | **12.3 ms/op** | **9.7 ms/op** | **~1.3×** |
| `BenchmarkS3ColdPrefetch` | **real S3 cluster (live test)** | _pending milestone_ | | |

CI does not run this. Run it by hand with `make perftest-s3` against any S3 endpoint. Captured 2026-06-25.

> **Why only ~1.3× here, when the model shows ~6×?** This is the key lesson, not a disappointment. MinIO-on-localhost has near-zero RTT, and the CI runner has only **2 vCPUs** — so 8 concurrent fetches contend for 2 cores and the work is **CPU/bandwidth-bound, not RTT-bound**. Parallel prefetch hides *latency*; when there's almost no latency to hide (and no spare cores), it barely helps. On a **real S3 cluster** with real wide-area RTT (≈10–50 ms/object) and real cores, the picture flips toward the model's ~6× — which is exactly why that live test is the one that matters for production sizing, and why it's a **separate, planned milestone**. The localhost number is a floor, not a forecast.

---

## Indexes: appended and queried (2026-09-11)

What indexes cost on the append path and what they answer. Run with
`make bench-index` ([`demos/index-bench`](../../demos/index-bench)), which
checks **every** answer against what the data generator knows to be true
and fails the run on any discrepancy.

**Conditions.** Measured 2026-09-11 on a developer laptop. 2,000,000
rows, 64-dimension vectors, 1,000-row batches. Four indexes on the
indexed engine: a hash on `id`, a hash on `user`, a btree on `seq`, and a
vector index on `embedding`. This environment is not the Env A box
stamped in the sections above, and none of those earlier tables are
affected: they measure 100-row batches of 512-byte rows with no vectors,
which remains valid for their conditions.

**Append, rows/s by `WALSync` mode**

`plain` is an engine with no indexes; `indexed` is the same rows with the
four indexes above; `replicated` is the indexed engine as a primary
feeding a replica over gRPC, measured at the primary.

| `WALSync` | plain | indexed | replicated (primary) | indexed cost |
|---|---:|---:|---:|---:|
| `always` | 83.9 k | 83.6 k | 56.2 k | none measurable |
| `interval` | 392.6 k | 168.9 k | 111.9 k | ~2.3× |
| `off` | 401.3 k | 167.9 k | 109.1 k | ~2.4× |

Under `always` the fsync dominates and the indexes are free. Lift the
fsync and, as first built, they cost roughly 2.3×. Two changes followed
the same day, both measured at 2M rows under `off`, best of two:

| step | plain | indexed | append p50 (indexed) | store activity |
|---|---:|---:|---:|---|
| as first built | 401.3 k | 167.9 k | 2.3 ms | 1 stall, 18 compactions writing 257 MB for 55 MB held |
| L0 thresholds 4→16 and 12→48; postings added index by index | 394 k | 197 k | 1.62 ms | 0 stalls, 3 compactions, 34 MB |
| Pebble apply moved to a worker per namespace; reads drain the queue first | 406.9 k | 219.2 k | 1.07 ms | same |
| One worker per index instead of one per namespace (RFC-0018 §8) | 404.9 k | 219.8 k | not recorded this run | same; the three point indexes alone measured 327.9 k |
| Sidecar CRC-32C checksum replaces the fsync-of-file-and-directory on every vector seal | 405 k | 289.5 k | not recorded this run | point indexes alone 327.5 k, vector index alone 340.7 k |

The move to one worker per index did not move the rate: 219.8k against
219.2k is noise. The serial section was Pebble's own commit pipeline,
which allocates a sequence number under one lock per `Apply`, not the
single goroutine the first plan blamed. What did move the rate was the
checksum: the vector index's `OnSeal` held the namespace's write lock
across two fsyncs (the sidecar file and its directory) every ten
thousand rows, and replacing that pair with a checksum checked on open
is the whole gain, 219.8k to 289.5k. The parallel apply stays because it
is right by construction and costs nothing, not because it was the fix
the measurement was looking for.

L0 is Pebble's first on-disk level: a flushed memtable lands there as
one sorted file, and L0 files may overlap in key range, so compaction
merges them into the base level. An append batch scatters postings
across the whole key range, every L0 file overlaps every other, and the
default threshold of four L0 files rewrote the base level after every
four flushes. Sixteen files per rewrite cuts that work five-fold at the
price of read amplification while they are outstanding: lookup p50 6.2
to 7.6 µs at the worst moment, twenty L0 files uncompacted.

With the apply on a worker, an append pays an enqueue until the queue is
full. The benchmark saturates it, so the rate converges to one goroutine
applying three sorted inserts per row plus the vector tail, measured at
743 ns per row for the whole tap. Two bounds throttle the append past
that: rows queued per namespace (16,384) and rows held across every
namespace on the member (262,144). One worker per index followed
(RFC-0018 §8) and measured flat against this baseline; what actually
closed most of the remaining gap to plain was a checksum replacing an
fsync pair on the vector index's seal, not the extra parallelism. See
the table below.

**Query latency**

| Query | Shape | p50 |
|---|---|---:|
| Lookup by `id` (hash) | one posting | 6–8 µs |
| Lookup by `user` (hash) | 2,000 postings | 119 µs |
| Range on `seq` (btree) | 1,000 rows | 56 µs |
| Nearest, `k` = 10 (vector, exact) | 2 M × 64 dimensions | ~250 ms |

Nearest is an exact scan of every sidecar, which is what proposal A is
(RFC-0016 §6); the approximate store for large namespaces is
[RFC-0016](../rfcs/cluster/RFC-0016-vector-search.md) B, not built.

**Replication**

Replica lag after the last append: **51 ms** under `always`, **107 ms**
under `off`. Zero discrepancies across the run; primary and replica
answered identically, and each built its own indexes from the feed.

## Comparison: statefs vs FrostDB

[FrostDB](https://github.com/polarsignals/frostdb) is the closest Go analog (embeddable columnar on Parquet). Same workload (1M × ~512 B), median of 3, Env A.

| System / mode | append rows/s | append MB/s | Parquet blocks | durable |
|---|---:|---:|:---:|:---:|
| **statefs — one block** (`off`) | **707 k** | **346** | 1 | yes |
| statefs — rolling (`off`) | 864 k | 422 | 20 | yes |
| statefs — `always` | 18 k | 9 | 20 | yes (fsync) |
| **FrostDB — durable** (fs+WAL) | **812 k** | **397** | 1 | yes |
| FrostDB — in-memory | 6.2 M | 3,016 | 0 | no (RAM) |

**Apple-to-apple** (matched cadence — both seal one durable Parquet block): FrostDB 812 k vs statefs 707 k = **~1.15×**. In its natural **rolling** cadence statefs (864 k) **beats** FrostDB-durable, because rolling seals overlap with append. So statefs's durable columnar ingest is **on par** with the closest Go analog, while bounding memory and keeping the tail queryable. FrostDB's in-memory row is the RAM ceiling, not a durable comparison. (Numbers swing ±15–30% run-to-run; treat the ratio as the signal.)

Harness (isolated module, zero impact on statefs's deps): `bench/compare/`. Run: `cd bench/compare && go test -run TestCompare -count=1 -v -timeout 30m .`

---

## Notes & follow-ups

- **No CI regression gate yet.** These benchmarks are reproducible but not yet compared against a committed baseline in CI (assessment gap D4). Wiring `make perftest` into CI with `benchstat` against a baseline is the next step to catch regressions automatically.
- Numbers are single-box, point-in-time. For cross-run comparison use `BENCHCOUNT=5` + `benchstat`.
- The append fsync cost (`WALSync=always`) can be traded for throughput with `WALSync=interval`/`off` (weaker durability) — not benchmarked here.
