# P15 — Indexing: WAL-fed, replicated by determinism

> ## Status as built (2026-09-12)
>
> The engine side exists. Read this note before the spec below, because
> the 2026-09-09 decisions (D15-1…D15-7)
> changed parts of it.
>
> **Built**
>
> - `pkg/index`: one store per namespace under
>   `<LocalPath>/<namespace>/index/`: `_store/` (Pebble), `_definitions.json`,
>   and `<indexName>/` for a type that keeps files of its own.
> - Types `hash` and `btree`, which are **one structure**: order-preserving
>   keys of index name, value, and position in the store (`point.go`,
>   `encoding.go`). The declared type records intent.
> - Type `vector`: exact search, one sidecar of raw float32 per sealed
>   block plus an in-memory tail ([RFC-0016](../rfcs/cluster/RFC-0016-vector-search.md)
>   §6, proposal A; `vector_index.go`, `vector.go`). A native
>   `types.ColumnTypeVector` carries `[]float32` through WAL, memtable,
>   parquet and the replica feed.
> - The engine seam, `pkg/engine/index.go`: `SetIndexes`,
>   `IndexDefinitions`, `IndexOf`, `IndexStates`. `Validate` before the
>   WAL append and the tap after the fsync (`wal_engine.go`), `OnSeal`
>   after the block commit (`wal_view.go`), close on `TruncateToFork` and
>   `DeleteNamespace`. The non-WAL `Append` path taps too.
> - Recovery, backfill and rebuild as one mechanism: replay from a
>   per-index marker through a `RowScanner`, catch-up seals for
>   file-backed types, and an index ahead of its data cut on open.
> - A benchmark and a smoke run: [`demos/index-bench`](../../demos/index-bench),
>   `make bench-index`, `make smoke-index`; numbers in
>   [evals/performance.md](../evals/performance.md#indexes-appended-and-queried-2026-09-11).
> - The read surface, the declaration path, and the query path
>   ([RFC-0018](../rfcs/cluster/RFC-0018-index-read-surface-and-query-path.md),
>   2026-09-12): member routes under `/api/v1/index/{ns}/…` and
>   `GET /api/v1/state/{ns}/rows` under the read ticket (this supersedes
>   the `/admin/index/…` shape in §5); `indexes` on the namespace record
>   at birth and `PATCH /api/v1/cluster/namespaces/{ns}/indexes`, fanned
>   out to members and aggregated from heartbeats into `index_state`
>   (§1 as designed); an index filter on the query request that DuckDB
>   joins on position; six calls in the Go and Python SDKs; a kind smoke,
>   `make smoke-index-kind`, thirteen oracles passing.
> - The member-side pull (RFC-0018 §10, D15-10, 2026-09-13): a member
>   reconciles its group's index declarations, cordon, and durability
>   floor on registration and whenever the heartbeat ack's
>   `settings_version` moved (`node/settings.go`), so a declaration
>   whose fan-out missed a member still reaches it. The heartbeat-ack
>   carry §1 names is that version, not the settings themselves.
>
> **Not built**
>
> - `bitmap` and `zonemap` (§1, §3). Declaring either is refused with
>   `index.ErrUnsupportedType`. Bitmap counts (§5) with them.
> - Traversal for graph search (RFC-0016 §1.2), and a SQL parser that
>   derives the filter from `WHERE`; the request names it.
> - A CLI for indexes.
> - Index tiering ([RFC-0017](../rfcs/cluster/RFC-0017-index-tiering.md)):
>   index files stay local.
>
> **Where the spec is superseded**
>
> - **§2 and §3, the segment format.** There are no hand-rolled
>   `seg-<rowStart>-<rowEnd>` files for the store-backed types and no
>   epoch directories; the store is Pebble, with its own write-ahead log
>   switched off (D15-2). Postings-are-positions and the position-range
>   keying of the vector sidecars are unchanged.
> - **§6, the parity oracle.** There is no cross-member index parity
>   check. The oracles are WAL parity plus live-equals-rebuilt on one
>   member (D15-5), because an index is a cache of the rows and asserting
>   member-to-member index equality would assert nothing the WAL does not
>   already assert.
> - **§7, the build order.** Hash, btree and vector shipped first;
>   zonemaps are not started.
> - **§8 Q2 is answered**: the tap is synchronous and runs after the
>   fsync (D15-3). **§8 Q5 is answered** by D15-2: blooms and segment
>   merging are Pebble's job now, not ours.

- **Status:** **ADOPTED 2026-08-16** with defaults pinned: index defs DIRECTORY-ONLY v1
  (WAL-recorded schema events revisited with offline-rebuild demand);
  tap SYNCHRONOUS on the append path (async + bounded-lag is the
  recorded escape hatch if btree cost shows up in append p99);
  top-level scalar columns v1 (dotted paths fast-follow); bitmap
  downgrade threshold 1,024 (tunable per index later); segment blooms
  deferred until block counts justify. Build order: P14 S1 first;
  P15 S1 (zonemaps) feeds P14 S5.
- Design authority: [RFC-0010](../rfcs/cluster/RFC-0010-indexes-and-native-query.md)
  D1 (adopted direction). Consumers: P14
  pruning (S5) first; the E2 fast-path executor is a LATER decision.
- Invariant carried throughout: **an index is a deterministic function of
  the WAL** — replicas converge on identical index state exactly as they
  converge on data. No index bytes
  ever cross the wire between members.

## 1. Declaration (directory)

The namespace record grows `indexes` (beside scope/durability):

```json
{"indexes": [
  {"name": "by_user",   "type": "hash",   "column": "user"},
  {"name": "by_seq",    "type": "btree",  "column": "seq"},
  {"name": "by_region", "type": "bitmap", "column": "region"}
]}
```

- `POST /namespaces` accepts it at birth; `PATCH /namespaces/{ns}/indexes`
  adds/drops later (bearer plane rules from the auth arc apply).
- Postgres: `indexes_json JSONB` on the pin row; fanout to members rides
  the SAME path as cordon/durability (fanout + heartbeat-ack carry).
- Per-member index STATE is reported in the heartbeat like sizes:
  `{"by_user": {"state": "building", "built_through": 412000, "epoch": 3}}`.
  The directory aggregates; a query-side consumer treats an index as
  usable only when the member it reads from reports `ready` at the
  current epoch. `zonemap` is implicit, always on, and has no state.

## 2. Member-side architecture

New engine-side package `pkg/index`:

```
Maintainer            — owns all indexes of one namespace
  OnAppend(batch)     — WAL-tap hook (same call site that feeds the feed)
  OnSeal(blockID)     — flush in-memory deltas → immutable segment files
  OnTruncate(pos)     — drop segments/tail entries past the fork position
  Lookup/Range/Bitmap — read API (serves the member control endpoints)
```

- **Tap point:** the engine's append path already forks WAL→memtable→feed;
  the Maintainer is the third consumer, synchronous with the append
  (indexes are then exactly as durable as the WAL replay makes them:
  crash = rebuild the tail delta by replaying the WAL tail on boot, the
  same recovery the memtable does).
- **Layout** (beside the data, inside the namespace dir):

```
<ns>/index/<name>/epoch-<e>/
  seg-<rowStart>-<rowEnd>.<type>   # immutable; keyed by POSITION RANGE
  (tail lives in memory; rebuilt from WAL tail on boot)
```

- **Segments are keyed by POSITION RANGE, never block ID** (review,
  2026-08-16: "block ids are constantly changing, it must be against
  ranges"). Positions are the system invariant; block boundaries are
  member-local storage layout that COMPACTION rewrites over time (and
  possibly divergently across members). A block-ID→range mapping is
  derived per member from its local manifest; compaction rebuilds the
  MAPPING, never the index.
- Range segments seal-aligned at creation keep the good properties:
  `OnTruncate` is still a file delete (ranges past the fork), backfill
  is still parallel + resumable per range.
- `OnCompact(oldBlocks, newBlocks)` is a REMAP hook — no index bytes
  change, because the positions didn't.
- Live queries are untouched by compaction: a pinned view keeps serving
  its cached (old-boundary) blocks; future queries resolve the new
  blocks for the same ranges.
- **Considered and rejected**: writing compaction markers into the WAL
  to force index block-id updates — it would re-couple the replicated
  log to a member-LOCAL storage decision (each member may compact
  differently/never), exactly the coupling position-keying dissolves.
  ("maybe unnecessary complexity" — agreed; recorded so it stays
  un-relitigated.)

## 3. Per-type formats (v1)

Positions are engine row positions (the replication currency). Postings
are delta-varint-encoded position lists.

| Type | Segment format | Read path |
|---|---|---|
| `zonemap` | per column: `min,max,count,nulls` appended to the block's manifest entry (sidecar JSON in v1) | P14 pruner filters the block list — no per-row work |
| `hash` | sorted array of `(h64(value) → postings offset)` + postings heap + footer; collisions resolved by storing the raw value with postings | point `=`: binary-search each live segment (segments are per-block, so "each" is bounded by block count; merged bloom filter per segment skips most) |
| `bitmap` | one roaring bitmap per distinct value, dictionary in footer; guard: if distinct(col) exceeds 1,024 the seal DOWNGRADES the segment to hash format and reports it (honest, not silent) | `=`/`IN`: OR the per-segment bitmaps; also answers `count(*) GROUP BY col` without touching data |
| `btree` | v1 = sorted runs: `(value, position)` pairs sorted by value, one run per segment; NO in-place tree | range: binary search + merge across runs (bounded by segment count); compaction is a recorded FUTURE (not v1) |

## 4. Backfill / rebuild (index added after data)

Per member, independently (determinism replaces coordination):

1. Directory PATCH lands → member sees the new definition (epoch e).
2. Walk sealed blocks OLDEST→NEWEST (local file or tier read — the same
   block reader P10 bootstrap uses), building `seg-<blockID>` per block.
   Idempotent + resumable: a segment file's existence IS the checkpoint.
3. Replay the WAL tail into the in-memory delta.
4. Report `ready@e` in the heartbeat. Writes were NEVER paused — appends
   during backfill hit `OnAppend` normally; the seam is position-based so
   a block sealed mid-backfill is just one more segment to build.
5. **Rebuild** = same flow at epoch e+1; the old epoch dir is deleted
   after `ready@e+1`. **Drop** = delete the index dir + directory record.

## 5. Read surface (v1: member control endpoints)

```
GET /admin/index/{ns}/{name}/postings?value=…      → positions (paged)
GET /admin/index/{ns}/{name}/range?from=…&to=…     → positions (paged)
GET /admin/index/{ns}/{name}/bitmap-counts          → value→count map
```

Consumed by the P14 pruner (block-list narrowing → later row-range
reads). The E2 fast-path (serving whole queries from indexes) is a
separate, later decision — nothing here presupposes it.

## 6. Determinism oracles + drills (each slice ships with these)

- **Parity oracle (CONTENT, not files):** two engines replay the same
  WAL → identical value→postings content per index. File-level equality
  is NOT asserted (compaction may re-block members differently; the
  index's determinism is positional, not layout). Run inside the
  failover drill: after switchover + rejoin, content parity across all
  three members.
- **Truncate oracle:** build → fork → `OnTruncate` → parity with an
  engine that never saw the forked suffix.
- **Backfill oracle:** backfill-with-concurrent-appends equals
  index-from-birth (same WAL) byte-for-byte.
- **Downgrade oracle:** bitmap over a high-cardinality column reports the
  downgrade and still answers correctly via hash format.
- **Pruning property test (with P14 S5):** for randomized data +
  predicates, the pruned block set is a superset of blocks containing
  matches (never drops a hit); results byte-equal the unpruned query.

## 7. Build slices

- **S1 zonemaps** — manifest sidecar at seal + backfill walker; feeds
  P14 S5. Smallest slice, benefits every query, no new query API.
- **S2 hash** — Maintainer skeleton + tap + seal/truncate + postings +
  control endpoints + parity/truncate/backfill oracles.
- **S3 bitmap** (+ downgrade guard) — unlocks GROUP-BY counts.
- **S4 btree** (sorted runs) — range predicates.
- **S5 directory/console surface** — declare at create, PATCH add/drop,
  heartbeat states, console badge per namespace, notebook example.
- (E2 fast-path: separate go/no-go after S1–S3 land and P14 numbers are
  in — per RFC-0010 §5.)

## 8. Open questions for this review

1. **Index defs in the WAL too?** v1 says directory-only (matches
   cordon/durability). WAL-recorded schema events would make a namespace
   self-describing for offline rebuild — worth it now or later?
2. **Synchronous tap vs async consumer:** spec says synchronous with
   append (index lag = 0, cost on the write path — small: in-memory delta
   append). Acceptable, or do heavy indexes (btree) justify an async
   consumer with a bounded lag reported in heartbeats?
3. **Nested/JSON columns:** v1 indexes top-level scalar columns only;
   dotted paths (`attrs.ab_test`) as a fast-follow?
4. **The bitmap cardinality guard at 1,024** — right threshold?
5. **Segment blooms** (hash read amplification): in S2 or deferred until
   block counts justify them?
