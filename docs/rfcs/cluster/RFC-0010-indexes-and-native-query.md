# RFC-0010 — Indexes on the WAL, and who executes SQL

- **Status:** DRAFT 2026-08-12. D1 (indexes) was adopted 2026-08-16 as
  phase [P15](../../phases/P15-indexing.md) and is built (`pkg/index`). Companion to
  [RFC-0009](RFC-0009-query-engine-v2.md) (materialization/caching/pinning
  — orthogonal and still slice 1) and [RFC-0008](RFC-0008-query-isolation.md)
  (isolation walls, unchanged here).

## 0. The problem

Queries depend on DuckDB. The proposal is native indexes in statefs, and
possibly a statefs query engine:

- The WAL updates the indexes live. The WAL is replicated, so the indexes
  follow it.
- A namespace declares its indexes in the directory: hash on a string
  column, btree, bitmap.
- An index added to existing data is built from the sealed Parquet files,
  then the remaining WAL.
- The query planner decides when to use an index.
- A full query engine (ranking, partitioning) is complex, and queries
  across namespaces are not supported.

The choice has alternatives, so this RFC lays them out.

## 1. Two decisions, not one

**D1 — the INDEX subsystem** (statefs-native, valuable regardless of D2):
indexes are deterministic WAL consumers, so replication is free — every
member replays the same WAL, so every member converges on the same index,
exactly like the data. The
directory holds index DEFINITIONS on the namespace record (like scope and
durability floor today).

**D2 — the SQL EXECUTOR**: who turns SQL into results — DuckDB (today),
a native engine, or a hybrid. D1 feeds whichever D2 we pick.

Keeping these separate is the design's load-bearing move: the index
subsystem is a safe, incremental, statefs-shaped investment; the executor
choice is the expensive fork and can be deferred behind it.

## 2. D1 — index subsystem design sketch

### Definition (directory)

`POST /api/v1/cluster/namespaces` grows an `indexes` list on the record:

```json
{"scope": {...}, "indexes": [
  {"name": "by_user",   "type": "hash",   "column": "user"},
  {"name": "by_seq",    "type": "btree",  "column": "seq"},
  {"name": "by_region", "type": "bitmap", "column": "region"}
]}
```

The definition rides the same fanout paths as cordon/durability; members
learn it from the directory (heartbeat ack or fetch-on-append).

### Types and their jobs

| Type | Answers | Structure per member |
|---|---|---|
| `hash` | `col = 'x'` point lookups → row positions | on-disk hash map col-value → posting list of positions |
| `btree` | range predicates `col BETWEEN a AND b` → position ranges | ordered file (or LSM of sorted runs sealed like blocks) |
| `bitmap` | low-cardinality filters + fast `GROUP BY col` counts | per-value roaring bitmap over positions |
| `zonemap` (implicit, always on) | block/page pruning: min/max per column per sealed block | tiny; lives beside each Parquet block's manifest entry |

Positions are the engine's row positions — already the replication
currency (marks, lag, scans are positional), so postings are stable
across replicas and survive leadership changes.

### Live maintenance (the WAL tap)

The engine's append path already forks once (WAL → memtable, feed). The
index maintainer is a third deterministic consumer: on append, update
in-memory index deltas; on block SEAL, flush the delta segment beside the
block. An index is thus versioned exactly like the data: `(sealed
segments … , WAL-tail delta)`. Crash recovery = replay the tail, same as
the data. Fork truncation (RFC-0003) truncates index segments by the same
positions.

### Backfill (index added after data exists)

The path, as designed: walk the sealed Parquet blocks
(local or tier — the SAME read P10 bootstrap uses), build segments per
block, then replay the WAL tail; flip `state: building → ready` on the
directory record. Backfill runs on EACH member independently (no new
replication protocol — determinism does the work). A rebuild is the same
with a new epoch. Progress/state is reported in the heartbeat like sizes.

## 3. D2 — executor options

- **E0 — status quo**: DuckDB over full materialization. Measured: ~10s /
  100k rows / query, no reuse (RFC-0009 §1). Not a keeper.
- **E1 — DuckDB kept, indexes PRUNE**: the query service plans WHERE
  clauses against D1 (zonemaps/bitmaps/hash → which blocks + position
  ranges), materializes ONLY surviving ranges (Parquet-native per
  RFC-0009 O2), hands DuckDB the rest. Full SQL surface (windows,
  dense_rank, joins-within-namespace) for free; "optimizer" = block/range
  selection only — tractable.
- **E2 — hybrid fast-path**: E1, plus a native Go executor for the
  index-answerable shapes (point lookup, `filter+count/sum/avg`,
  `GROUP BY low-cardinality`) that never touches DuckDB. SQL parse →
  if the plan fits the fast-path grammar, serve from indexes directly;
  else fall through to E1. Interactive lookups become ms while full SQL
  stays complete.
- **E3 — full native engine**: parser, planner, cost model, vectorized
  executor, window functions, spill, types/nulls/collation. Total
  control, years of work, and the bells-and-whistles list (dense_rank,
  partitioning, correlated subqueries) is exactly the part users notice
  when it's missing or wrong.
- **E4 — different embedded engine** (e.g. Arrow/DataFusion): trades the
  CGO/DuckDB dependency for a Rust one, keeps all of E3's surface — but
  it's a lateral move; pruning (E1) is engine-agnostic anyway.

## 4. Worked scenarios (what each option does)

1. **`WHERE user = 'u-17'` over 10M rows**: E0 materializes 10M rows.
   E1: hash index → 2,000 positions → materialize ~2 blocks. E2: postings
   → engine reads 2,000 rows directly, no DuckDB. 
2. **`GROUP BY region, avg(metric_0)`**: E1: bitmap narrows nothing
   (all regions present) but zonemaps skip nothing either → full scan,
   same as today EXCEPT Parquet-native + cached (RFC-0009). E2 fast-path:
   bitmap counts answer `count(*) BY region` instantly; `avg` still needs
   the scan (until aggregate sketches — future).
3. **`dense_rank() OVER (PARTITION BY user ORDER BY ts)`**: only
   E1/E3/E4 serve it. E2 falls through to E1. This is the scenario that
   argues against E3-first: we'd be rebuilding this for years.
4. **Index added at 10M rows**: backfill walks sealed blocks (block-read
   rate ≈ bootstrap's 40.9M rows / 9.5s, not the JSON scan rate) + tail.
5. **Cross-namespace join**: OUT OF SCOPE here; recorded
   future in RFC-0008 (intra-tenant relax of wall 3).

## 5. Recommendation (to be compressed in review)

- **Adopt D1** as its own phase: zonemaps first (free pruning for every
  executor), then hash, bitmap, btree — directory-declared, WAL-fed,
  backfill as designed above.
- **Execute E1 → E2**: keep DuckDB as the full-SQL surface, put the
  native investment where statefs is genuinely different (WAL-live
  replicated indexes + pruning + fast-path), not where it would be a
  worse re-implementation of a mature engine. Revisit E3 only if the
  fast-path grammar ends up covering ~all real workload — at which point
  DuckDB shrinks to a fallback we could drop.
- Sequence: RFC-0009 slice 1 (cache+pinning — ships now, independent) →
  D1 zonemaps + E1 pruning → hash/bitmap + E2 fast-path.

## 6. Open questions for review

- Index definitions: directory-only (fanout like cordon) or also in the
  WAL as schema records (self-describing namespaces, offline rebuild)?
- Posting-list storage: per-block segments (seal-aligned, truncation-safe)
  vs one LSM per index (compaction cost vs lookup cost)?
- Fast-path grammar boundary: what SQL shapes MUST be index-served for
  the product (customer notebooks: filters + counts + top-N?) — this
  decides how much E2 is worth.
- Btree v1: is a sorted-runs-on-seal design (merge on read) acceptable
  before compaction exists?
- Aggregate sketches (count/sum per block per column) as a fourth
  "index" type — cheap, answers dashboards without scans.
