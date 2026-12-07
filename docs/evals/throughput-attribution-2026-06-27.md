# Throughput attribution — measured (2026-06-27)

Executes the [RFC-0002](../rfcs/engine/RFC-0002-throughput-architecture.md) Appendix-B plan: isolate what actually causes the multi-namespace append degradation, using in-memory / discard doubles injected through the `newEngineWithDeps` seam. **Result: the RFC's central hypothesis is wrong on this box — the single-connection SQLite manifest (ceiling #2) is _not_ the multi-namespace bottleneck.**

- **Env:** Apple M3 Max (12P+4E = 16 logical), 128 GiB, macOS, APFS SSD, Go 1.25. `WALSync=off` (the ceiling mode). Harness: `pkg/engine/bench_attribution_test.go` (`BenchmarkManifestAttribution`, `BenchmarkAttribCliff`, `BenchmarkAttribScaling`); run via `make perftest-manifest`. Numbers below are medians (count=2–3, `benchtime=1s`); the full per-run `go test -bench` output is preserved in throughput-attribution-2026-06-27-raw.txt.
- **Workload:** the production multi-namespace pattern — N concurrent writers, one namespace each, batched `Append` of 100 × 512 B rows. Same shape as `BenchmarkAppendConcurrency`.

> ⚠️ **Platform caveat (load-bearing):** the dominant effect below is a **WAL-write serialization on APFS-macOS**, which is known to serialize concurrent small appends on its per-volume metadata journal. **These numbers must be re-run on the Linux k8s-PVC production target before any production conclusion** — the *relative* attribution (manifest vs tier vs seal vs append-path) is the portable signal; the absolute cliff is partly a macOS artifact.

## 1. The 2×2 — manifest and sealed-block I/O are not the cliff

`BenchmarkManifestAttribution`, rows/s, `{manifest}×{tier}`:

| N namespaces | null mf / null tier | **real mf** / null tier | null mf / **real tier** | real / real |
|---:|---:|---:|---:|---:|
| 1 | 500k | 521k | 333k | 325k |
| 8 | 503k | 498k | 347k | 346k |
| 32 | 149k | 146k | 150k | 150k |
| 64 | 110k | 101k | 102k | 102k |

- **The cliff (8→32→64) is identical in all four columns**, including `null/null` (no SQLite, no sealed-block I/O). So the degradation is **neither ceiling #2 (manifest) nor the sealed-Parquet half of #3.**
- **Manifest contribution ≈ 0** at every N (`real mf` ≈ `null mf`). Nulling SQLite entirely does not move throughput. **R1/R2 would not have helped the cliff.**
- **Sealed-block write** costs ~32% at low N (500k→340k) and is negligible at high N. R5 (fewer/larger files) is a low-N polish, not a cliff fix.

## 2. The discriminator — not the sealer, not rotation (at high N)

`BenchmarkAttribCliff`, null/null, rows/s:

| MaxRowsPerFile | SealWorkers | N=8 | N=64 |
|---:|---:|---:|---:|
| 5,000 | 1 (serial) | 450k | 95k |
| 5,000 | 16 (pool) | 462k | 88k |
| 50,000 | 1 | 815k | 100k |
| 50,000 | 16 | 885k | 100k |

- **Serial vs pool sealer: no difference** anywhere → the sealer is not the bottleneck. (Confirms the perf-doc A/B — but the cause is *not* the manifest, which is nulled here.)
- **10× fewer rotations: ~1.9× at N=8, ~0 at N=64.** WAL-segment create + header-fsync + seal frequency is a real *low-concurrency* cost; at high concurrency it's invisible.

## 3. The cause — a shared serial resource on the WAL write path

`BenchmarkAttribScaling`, null/null, rotation removed (`MaxRowsPerFile=5M`), serial sealer:

| N | 1 | 2 | 4 | 8 | 16 | 32 | 64 | 128 |
|---|--:|--:|--:|--:|--:|--:|--:|--:|
| rows/s | 1.25M | 1.58M | **1.73M** | 1.05M | 449k | 184k | 105k | 58k |

- **Peaks at N=4, then falls ≈ 1/N** (halves per doubling). Pure CPU-core saturation would *plateau* near GOMAXPROCS (16) — instead it peaks at 4 and degrades inverse-linearly. That is the signature of a **single shared serial section** each append must pass.
- With manifest, tier, sealer, and rotation all removed, the only shared OS resource left on the append hot path is the **WAL `write()` to the local filesystem.** In `off` mode every `Append` flushes the WAL buffer (a `write()` that grows the file → an APFS metadata-journal transaction → serialized per volume). Per-append latency rises ~750× from N=1 (~80 µs) to N=64 (~61 ms) — a filesystem-lock convoy, not scheduler time-slicing.

## 3a. `always` mode — the fsync ceiling (this is the one R3 attacks)

The same 2×2 re-run with `WALSync=always` (rows/s, medians):

| N | null/null | real mf / null tier | null mf / real tier | real / real |
|---:|---:|---:|---:|---:|
| 1 | 17.6k | 16.8k | 17.2k | 16.7k |
| 8 | 22.0k | 19.6k | 21.9k | 20.8k |
| 32 | 18.5k | 20.3k | 17.9k | 18.0k |
| 64 | 18.0k | 17.3k | 16.7k | 15.7k |

- **Everything collapses to ~17–21k rows/s — flat across all four cells AND flat across N (1→64).** That is ~192 fsync/s = exactly `1 / 5.2 ms` (the perf-doc fsync latency). In `always` mode the fsync *is* the ceiling; manifest, tier, and concurrency are all irrelevant.
- **It does not scale with N:** 64 namespaces each fsyncing their own WAL file do **not** overlap — APFS serializes the device flushes, so aggregate stays pinned at the single-fsync rate.
- **This is precisely the regime R3 (group-commit fsync) targets**, and the crossover `R > f` is satisfied at N≥8 (demand ≫ 192/s). Group-committing the serialized per-namespace fsyncs into ~one device flush per round is what lifts the flatline. **R3 is doable on macOS** (group-commit semantics = plain fsync); only io_uring (R4, efficient submission) is Linux-only. *Magnitude is APFS-specific* — the perf-doc's Linux-ish `always` numbers rose slightly with N (9→12 MB/s = partial overlap), so a prod-storage re-measure is required for the real R3 win.

**Symmetry:** APFS serializes concurrent durability ops per volume either way — in `off` it's the `write()`/journal (→ R7), in `always` it's the `fsync` (→ R3). Same mechanism, two sync levels.

## 4. Verdict & revised recommendations

**Attribution (this box, `off` mode):**

| Suspected ceiling | RFC claim | Measured |
|---|---|---|
| #2 single-conn SQLite manifest | dominant multi-ns ceiling | **not a factor** (nulling it = ~0 change) |
| #3 sealed-Parquet small-file I/O | co-contributor | ~32% at low N, ~0 at the cliff |
| serial sealer encode | red herring (parked) | confirmed not it (pool = no gain) |
| WAL-segment rotation freq | — | real **low-N** cost (~1.9×), ~0 at cliff |
| **WAL `write()` → filesystem** | not called out | **the dominant high-concurrency cliff** (≈1/N, FS journal convoy) |

**What this changes in [RFC-0002](../rfcs/engine/RFC-0002-throughput-architecture.md):**

- **Deprioritize R1/R2 (manifest).** They optimize a stage that isn't the bottleneck here. Keep only as low-N polish, and only if a Linux run resurrects the manifest as a factor.
- **New R7 — cut WAL `write()` frequency.** In `off`/`interval` mode, stop flushing the WAL buffer on *every* `Append`; flush on rotation or every K appends / T interval (trades a sliver of process-crash durability — *not* power-loss durability, which `off` already forgoes — for far fewer FS transactions). This directly attacks the measured cliff. Gate: `WALFlushEvery` / reuse `WALSyncInterval` semantics. Group-commit (R3) on the *flush* (not just fsync) generalizes this.
- **R5/bigger segments stays** as a real low-N lever (~1.9×), now measured.
- **Re-measure on prod-class storage (k8s network PVC) is the open #1 follow-up — explicitly deferred.** The cliff/flatline are APFS-journal artifacts; a GitHub-runner local SSD is equally unrepresentative (it would hide them). **Match the storage class, not the OS.** Decision (2026-06-27): for now, **a *relative* regression check only** (`benchstat` PR-vs-base on the same machine, scoped to the CPU/disk-bound `AppendThroughput`/`Compaction` benches). CI has no `perf` job; run the check by hand. That catches code regressions in the encode/WAL-codec/compaction paths; it does **not** size production and does **not** yield the R3/R7 magnitudes. Absolute sizing on a PVC-equivalent box (k8s Job on the real StorageClass, or a cloud VM with an attached block-storage volume) is **deferred** — the 2×2 + scaling harness (`make perftest-manifest`) ports as-is when it's run.
- **Horizontal scale (the cluster) remains the answer** for aggregate ingest — but for the *correct* reason (shared FS write path + syscall/scheduler convoy per node), not the manifest.

**Methodological win:** the perf doc and the internal gap list attributed the degradation to the single-connection manifest by *observing* the shared serial point, not isolating it. One day of harness turned an assumed 1.5–3× manifest win into a measured "manifest ≈ 0; the lever is the WAL write path" — exactly the failure mode Appendix B was written to prevent.
