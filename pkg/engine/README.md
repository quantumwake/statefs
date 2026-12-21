# The statefs engine

`engine.Engine` implements `types.Store`: append records to a namespace, read them back in pages, and stage a namespace as local Parquet files for DuckDB. Records are schemaless `map[string]any`; columns are discovered from the data. Blocks live on a local tier (any mounted disk) and, optionally, an S3-compatible tier, are tracked in a SQLite manifest, and are merged by a background compactor.

```go
cfg := engine.DefaultConfig()
eng, _ := engine.NewEngine(cfg, nil)
defer eng.Close()

eng.Append(ctx, "users", []types.Record{{"name": "alice", "age": int64(30)}})
result, _ := eng.Read(ctx, "users", 0, 100)

// Optional S3 tier and snapshot destination:
// eng.WithS3(tier.NewS3Storage(tier.S3Config{Client: c, Bucket: "b", Prefix: "statefs/"}))
// eng.WithSnapshotTier(tier.NewS3Storage(tier.S3Config{Client: c, Bucket: "b", Prefix: "snapshot/"}))
```

## Querying a namespace with DuckDB

`Read` is for pagination; for **analytical queries** use `MaterializeLocal`, which
resolves a namespace's blocks to local Parquet file paths (staging any S3-tier blocks
to disk and including the unsealed WAL tail), then hand those paths to DuckDB. `cleanup`
releases the staged files and is always non-nil.

```go
paths, cleanup, err := eng.MaterializeLocal(ctx, "users")
if err != nil { /* handle */ }
defer cleanup()

// Query the whole namespace as one table via DuckDB's read_parquet over the paths.
// Using github.com/marcboeker/go-duckdb (in-process; no server):
db, _ := sql.Open("duckdb", "")          // import _ "github.com/marcboeker/go-duckdb"
defer db.Close()
list := "['" + strings.Join(paths, "','") + "']" // ['/tmp/…/a.parquet','…']
var avg float64
db.QueryRowContext(ctx, "SELECT avg(age) FROM read_parquet("+list+")").Scan(&avg)
```

Or from the DuckDB CLI, pointed at the materialized files:

```sql
SELECT count(*), avg(age) FROM read_parquet(['/path/a.parquet', '/path/b.parquet']);
```

In a cluster this is driven by the query service ([`query/`](../../query), `POST /api/v1/query`):
it stages a namespace's blocks the same way, runs DuckDB over them, then releases them.
Columns are discovered from the data; no schema declaration is needed.

## Key configuration

Engine config — [`config.go`](config.go) (`engine.Config`, defaults from `DefaultConfig`):

| Field | Default | Meaning |
|-------|---------|---------|
| `LocalPath` | `./data/blocks` | Root dir for local Parquet blocks + WALs (any mounted block storage). |
| `ManifestPath` | `./data/statefs.db` | SQLite manifest path (`:memory:` for tests). |
| `FlushThreshold` | `1000` | With `WALEnabled`, the minimum buffered rows before an **age-triggered** rotation will seal a block (avoids near-zero-row Parquet blocks on an idle namespace). With `WriteBudgetBytes` set, small segments can seal early when 3/4 of it is held or an append was refused (`budget_relief.go`). Without the WAL, `Append` writes one block per call and this knob is unused. |
| `MaxRowsPerFile` | `50_000` | Hard cap on rows per Parquet file. |
| `MemCacheEnabled` | `false` | Opt-in in-memory block LRU (a small hot tier in front of the disk cache). Off by default — it holds whole blocks in RAM, an OOM risk for large states. |
| `MemCacheMaxSize` | `100` | In-memory LRU capacity — **count of blocks**. Only used when `MemCacheEnabled`. |
| `MemCacheTTL` | `5m` | TTL before an in-memory cached block expires. Only used when `MemCacheEnabled`. |
| `DiskCacheDisabled` | `false` | The disk read-through cache for S3 blocks is **on by default** (zero value = enabled); set true to disable it. Takes effect once an S3 tier is configured via `WithS3`. |
| `DiskCacheMinFreeBytes` | `0` | Absolute free-space floor (bytes) on the local filesystem; cached S3 blocks are evicted LRU-first while free space is below it. `0` disables the absolute floor. |
| `DiskCacheMinFreePercent` | `0` (→ `10`) | Free-space floor as a percent of the filesystem. The effective watermark is the larger of the two floors; when neither is set, `diskcache.New` falls back to **10%**. |
| `MaterializePrefetchConcurrency` | `8` | Max S3-tier blocks `MaterializeLocal` fetches to local disk in parallel. Overlaps cold-block download latency instead of paying the sum. `<= 0` falls back to 8. |
| `Compaction` | see below | Embedded compaction config. |

Compaction config — [`../compaction/compactor.go`](../compaction/compactor.go) (`compaction.Config`, defaults from `DefaultConfig`):

| Field | Default | Meaning |
|-------|---------|---------|
| `MaxRowsPerFile` | `500_000` | Row target for a merged file. |
| `MaxBytesPerFile` | `256 MiB` | Byte target for a merged file, in source block bytes; a batch closes at whichever target it reaches first. |
| `MinBlocksToCompact` | `5` | Min blocks before compaction triggers. |
| `MaxBlockAge` | `1h` | Forces compaction if any block is older, regardless of count (0 disables). |
| `TombstoneTTL` | `60s` | How long tombstoned blocks linger before deletion. |
| `OffloadToS3` | `false` | Write merged blocks to S3 (set true by `WithS3`). |
| `ProfileSampleMaxBytes` | `8 MiB` | Byte cap on the profiling sample held during a merge. |

A hard-coded `maxBlocksPerBatch = 100` ([compactor.go](../compaction/compactor.go)) additionally caps blocks per merge batch. Streaming writer flushes a row group every `defaultRowGroupSize = 5000` rows ([`pkg/parquet/streaming_writer.go`](../parquet/streaming_writer.go)).

## Active-segment WAL 

By default `Append` writes **one Parquet block per call** — fine when callers batch rows, but a storm of tiny files under high-frequency small appends (the pub/sub pattern). Set `WALEnabled: true` to turn on a per-namespace **active segment**: a durable write-ahead log + in-memory memtable that **accumulate rows across many `Append` calls** and **seal into one Parquet block per rotation** (at `MaxRowsPerFile` rows / `SegmentMaxBytes` bytes / `SegmentMaxAge`). Opt-in — zero behavior change when disabled.


- **Durable on return with `WALSync: "always"`** (the default) — each `Append` fsyncs the WAL before returning, no weaker than the one-block-per-append path. `interval`, `rotate` and `off` trade a loss window for speed: an acknowledged append can be lost on a crash (see the table below). Crash recovery replays uncommitted WALs and deletes a stale one, whose rows are all in committed blocks (a CRC-detected torn tail is dropped). A WAL file with no complete row is removed. One that cannot be read and can hold rows is kept and logged as an error, and its namespace refuses new rows with `ErrWALDamaged` until the file is moved away ([repair guide](../../docs/guides/damaged-wal-file.md)). One that was read in full and cannot be opened for more rows is not damaged: its rows seal from memory, and the next row goes into a new file.
- **Non-blocking rotation** — a full segment is frozen and sealed to Parquet by a single background **FIFO sealer**, off the append path, so appends never stall on the Parquet write. Reads union sealed blocks + every unsealed segment's memtable via a lock-free `nsView` (RCU) snapshot — contiguous, gap-free row indices across the seal boundary. `MaxPendingSegments` bounds the SEALING backlog (inline seal at the cap = backpressure).
- **After a failed WAL write or sync** the append is refused, and the file takes no more rows: the refused rows can be in it, and a later good fsync proves nothing about the earlier bytes. Memory holds exactly the acknowledged rows, so the segment seals from memory, and the namespace accepts its next append when that block is committed. A process that dies in between can bring the refused rows back as rows of an append in flight, never at the position of an acknowledged row. A retry of a refused append gives one copy, except after such a crash: then it can give two. An append with `X-Durability: sync` has a second step, `SyncNamespace`. When that step fails, the client also gets an error, but the member accepted the rows before it: they stay, and a retry gives two copies ([`wal_failed.go`](wal_failed.go)).
- **WAL-floor memory control (no swap)** — set `MemtableMode: "wal-floor"` to bound resident tail memory by `InMemTailMaxBytes`: the coldest frozen segments are evicted to **`pread`-from-WAL** reads via a sparse offset index (~8 KB per million rows), so memory stays bounded without relying on swap (k8s pods have none). Default `"memory"` keeps the tail resident.
- **DuckDB freshness** — `MaterializeLocal` appends a throwaway Parquet snapshot of the unsealed tail (`MaterializeIncludeTail`) so an external DuckDB sees the freshest rows.
- **Metrics** — `eng.Metrics()` returns EWMA 1m/5m/15m CPU + resident-memory (Unix load-average model), durability-step (fsync) p50/p99, and seal / append / eviction / recovery counters.

WAL config — [`config.go`](config.go) (all ignored unless `WALEnabled`):

| Field | Default | Meaning |
|-------|---------|---------|
| `WALEnabled` | `false` | Master switch for the active-segment WAL. |
| `WALSync` | `"always"` | Durability policy: `always` (fsync per `Append`), `interval` (fsync every `WALSyncInterval`), `rotate` (ride the page cache within a segment, fsync once at rotation — loss window = the active segment), `off` (OS-buffered, fastest/weakest). |
| `WALSyncInterval` | — | fsync cadence when `WALSync=="interval"`. |
| `SegmentMaxBytes` | `64 MiB` | Byte-based rotation threshold (0 disables). |
| `SegmentMaxAge` | `30s` | Age-based rotation so low-traffic namespaces still seal (0 disables). |
| `MemtableMaxBytes` | `128 MiB` | Early-rotate guard against large-cell OOM before the row cap (0 disables). |
| `MaxPendingSegments` | `4` | Cap on concurrent SEALING segments; at the cap a rotating `Append` seals the head inline (backpressure). |
| `MemtableMode` | `"memory"` | `memory` (all resident) or `wal-floor` (bound resident bytes, spill cold segments to `pread`). |
| `InMemTailMaxBytes` | `64 MiB` | Resident unsealed-tail byte floor under `wal-floor`. |
| `InMemTailMaxRows` | `0` | Optional row-count floor companion (0 ⇒ byte floor only). |
| `WALIndexStride` | `1024` | Sparse offset-index density (records per `row→byte` checkpoint). |
| `MaterializeIncludeTail` | `true` | Include the unsealed tail in `MaterializeLocal` for DuckDB freshness. |

```go
cfg := engine.DefaultConfig()
cfg.WALEnabled = true
cfg.MemtableMode = "wal-floor" // bound resident memory; spill cold segments to pread
eng, _ := engine.NewEngine(cfg, nil)
// ... many small Appends accumulate, then seal into one block per rotation ...
m := eng.Metrics() // EWMA CPU/mem, fsync p50/p99, seal/append counters
```
