# RFC-0018 — The index read surface, the query path, and the parallel apply

- **Status:** BUILT as of 2026-09-12. §2 (member endpoints, minus
  traverse), §3 (directory declarations and fan-out), §4 (the query
  filter and row-grain join), §5 (the SDKs), and §8 (the parallel apply)
  are built. §7's build order is done through step 4, pending a kind
  smoke. Step 5, traversal, is not built. §9's
  questions are resolved below, with what was built.
- **Amended:** 2026-09-13, §10 — the member-side pull of namespace
  settings (indexes, cordon, durability) on registration and on a
  heartbeat ack whose `settings_version` moved; closes the fan-out gap
  §3 left open. Registered as D15-10.
- **Amended:** 2026-09-14, §11 — `head` and `last_append_at` on namespace
  find, and `order=last_append`: the activity signal the footprint-capped
  heartbeat detail (§2's `Marks`/`Sizes`, capped at `MarksCap`) cannot
  provide. Registered as D15-11.
- **Rests on:** [RFC-0010](RFC-0010-indexes-and-native-query.md) §3 and
  §5 (E1 then a narrow E2; DuckDB stays the full-SQL surface),
  [RFC-0009](RFC-0009-query-engine-v2.md) §5 (the claims-gated member
  read surface survives), P14
  §3b (the `Pruner` and `Executor` ports), [P15](../../phases/P15-indexing.md)
  §5 (member control endpoints), [RFC-0016](RFC-0016-vector-search.md)
  §7.3 and §7.4 (ports, wire, traversal), and an application's requirements
  of 2026-09-05 (the shapes that must be index-served, and positions to rows
  without DuckDB).

## 0. What the record already decided

The question of how the indexes meet SQL, and whether reads go through DuckDB,
was asked and answered in RFC-0010 and confirmed by the product. The
decisions, so they are not re-derived:

| Decided | Where | What it says |
|---|---|---|
| E1 then a narrow E2; E3 (a native engine) only if the fast-path grammar ends up covering everything | RFC-0010 §5 | DuckDB stays the full-SQL surface. Indexes first **prune** what DuckDB reads (E1). A thin native path serves the shapes that never need SQL (E2). |
| What E2 must cover | the application's requirements | Point lookup to rows, bitmap counts, threads by key in position order. The product needs no native executor beyond that. Time windows and everything else go to DuckDB. |
| Positions to rows without DuckDB | the application's requirements, RFC-0009 §5 | The gated member read surface answers a list of positions with rows. |
| Where the surface lives | RFC-0009 §5, P15 §5 | On the member, gated like scan, beside tail and non-tiered blocks. The query service is a consumer of it, as it already is for the tail. |
| Pruning is a port | P14 §3b | `Pruner` (predicates → block list) is pass-through today; index types narrow it. Only `TailSource` exists in code (`query/pkg/access/access.go`). |
| Cross-namespace | RFC-0010 §4, RFC-0016 §1.1 | Out of scope for SQL; a summary namespace and a plan composed one layer up. |

What is **not** on record and is decided here: the exact paths and
bodies, how a SQL query names the index filter it wants (§4), the SDK
surface (§5), and the order of building (§7).

## 1. The shape in one paragraph

Every index read is a call to the member that owns the namespace,
gated by the same read ticket as scan, answering positions. A second call
turns positions into rows. The query service keeps DuckDB and gains one
thing: it can be handed positions or a block list from an index and read
only those. The product calls the index endpoints directly for the
shapes that never need SQL. No member call spans two namespaces.

```mermaid
flowchart LR
    client["client / Python SDK / product"] -- "route(ns)" --> directory
    client -- "lookup / range / search / traverse<br/>(read ticket)" --> member["member<br/>/api/v1/index/{ns}/…"]
    client -- "rows?positions=…" --> member
    client -- "SQL + optional index filter" --> query["query service<br/>DuckDB"]
    query -- "postings, blocks" --> member
    query -- "tail, non-tiered blocks (P14)" --> member
    member --> engine["engine: pkg/index + blocks + tail"]
```

## 2. Member endpoints

Under the data plane, beside `GET /api/v1/state/{ns}`, gated by the same
read ticket, routed by the directory like every namespace call. P15 §5
and RFC-0016 §7.4 wrote these under `/admin/index/`; they move to
`/api/v1/index/` because they are tenant reads, not operator calls, and
the ticket that admits a scan admits them.

```
GET  /api/v1/index/{ns}                                → {"by_id": State, ...}
GET  /api/v1/index/{ns}/{name}/postings?key=<v>&kind=<string|number|bool>
                                                       → {"positions": [...]}
GET  /api/v1/index/{ns}/{name}/range?low=<v>&high=<v>&kind=<…>
                                                       → {"positions": [...]}
POST /api/v1/index/{ns}/{name}/search                  → {"hits": [{"position", "score"}, ...]}
     {"model": "…", "vector": [...], "k": 10, "filter": {"positions": [...]}}
POST /api/v1/index/{ns}/{name}/traverse                → {"visits": [{"position", "hop"}, ...]}
     {"seeds": [...], "hops": 2, "limit": 500, "relation": "…"}
GET  /api/v1/state/{ns}/rows?positions=4112,7,913     → {"rows": [{"position", "record"}, ...]}
```

Rules:

- `key`, `low`, `high` arrive as strings on the query line; `kind` says
  how to read them, because a number and a string are different keys.
  Omitted, `kind` is `string`.
- A posting list is paged when it is long: `?limit=` and a `next` cursor
  that is the last position returned, so a page is `positions > next`.
  Default 10,000.
- Refusals are `400` with a reason: unknown index, wrong kind, wrong
  model or dimensions, `k` not positive. An index not `ready` answers
  `409` with its state.
- `rows` answers in the order asked; a position past the head is
  omitted. It reads blocks and the tail through the engine's ordinary
  positional read, grouping positions by block so one block is read once.
- `State` per index is what the heartbeat reports (`built_through`,
  `state`, `epoch`), so a caller can tell an empty answer from an index
  that is behind.

## 3. Declarations

`POST /namespaces` and `PATCH /namespaces/{ns}/indexes` on the directory
carry `indexes` in the P15 §1 shape, validated there with the same rules
`pkg/index` applies (names, types, vector fields). The directory fans the
declaration to every member of the namespace's group on the same path
that carries cordon and durability, and each member calls
`Engine.SetIndexes`. Each member reports index state in its heartbeat;
the directory shows `ready` only when every member reports it at the
current epoch. Definitions do not travel over the replica feed.

## 4. How SQL meets the indexes (E1)

The query service binds DuckDB to `read_parquet([blocks], tail)` (P14
§1). Indexes narrow that in two grains.

**Block grain.** The `Pruner` port takes predicates and answers the
block list to bind. Zonemaps are the first pruner; a hash or btree index
prunes by mapping postings to the blocks that hold them, which is a
lookup on the block manifest by position range.

**Row grain.** For a selective filter, block pruning is not enough: a
user's 2,000 rows lie in 2,000 blocks of a large namespace. DuckDB can
join on position if the position exists: `read_parquet(...,
file_row_number=true)` gives each row's offset in its file, and the view
carries every block's `RowStart` (`query/pkg/access`), so
`position = RowStart + file_row_number`. The bound view then becomes
`rows JOIN postings USING (position)`, where `postings` is a DuckDB
table filled from the member's answer. DuckDB does the rest of the SQL.

**How the query names its filter.** The SQL wall today checks a leading
keyword (`query/pkg/query/validate.go`); it does not parse predicates. So
automatic pruning from `WHERE` is not available without a SQL parser,
and this RFC does not add one. Instead the request names the filter:

```json
POST /api/v1/query
{"namespace": "conv-123", "sql": "SELECT … FROM rows WHERE …",
 "filter": {"index": "by_tool", "key": "Bash"}}
```

`filter` is one of `{"index","key"}`, `{"index","low","high"}`, or
`{"index","vector","k","model"}`. The service resolves it to positions on
the member, prunes the block list to the blocks those positions touch,
and binds `rows` as the join above. The SQL sees only the filtered rows.
Without `filter`, the path is P14 as it is. A parser that derives the
filter from `WHERE` is a later addition that changes nothing on the wire.

Every response keeps the P14 honesty contract `as_of: {head, term}` and
adds `filtered_by: {index, built_through}` when a filter applied, so a
reader knows the index's horizon.

## 5. The SDKs

The Go client (`client/`) and the Python SDK
(`clients/python/statefs_client/client.py`) gain the same six calls,
routed through `route(ns)` like `scan` and carrying a read ticket:

```
lookup(ns, index, key)                      -> positions
range(ns, index, low, high)                 -> positions
search(ns, index, vector, k, filter=None)   -> hits
traverse(ns, index, seeds, hops, limit)     -> visits
rows(ns, positions)                         -> records
indexes(ns)                                 -> state per index
```

`query(ns, sql, filter=None)` gains the optional filter. `query_df` and
a new `rows_df` return frames. Declarations go through the existing
namespace calls (`create_namespace` with `indexes`, and a new
`set_indexes(ns, definitions)`).

## 6. What E2 is, and is not

E2, the native path that never touches DuckDB, is exactly §2: the index
endpoints plus `rows`. Bitmap counts join it when the bitmap type is
built (`GET /api/v1/index/{ns}/{name}/counts`). There is no native SQL
executor, and RFC-0010 §5's condition for revisiting that is unchanged.

## 7. Build order

1. Member endpoints §2 and `rows`, with the read ticket, and index state
   in the heartbeat. Kind smoke: declare through the library on a kind
   member, append, lookup, rows.
2. Directory declarations and fan-out §3. Kind smoke: declare through the
   directory, see every member report ready.
3. SDKs §5. The Python smoke joins the identity smoke's rig.
4. Query filter §4 with row-grain join. Benchmark: the application's
   shapes (§0) against DuckDB alone.
5. Traversal, when the first graph namespace exists (RFC-0016 §1.2).

## 8. The parallel apply (spec for `pkg/index`)

The apply queue (RFC-0016 §7.5) has one worker per namespace. At a
saturating append rate the four-index case reaches 219k rows/s against
407k plain, and the gap is that one goroutine. This spec puts one worker
per index and merges drained batches.

- **Queues.** `OnAppend` accepts a batch once, after the contiguity
  check against `queuedThrough`, and hands the same `pendingBatch`, a
  reference to the engine's read-only records, to every index's own
  queue. The per-namespace bound and the member-wide `QueueLimit` count
  a batch's rows once per namespace: acquired on enqueue, released when
  the **last** index has applied it (a countdown per batch).
- **Workers.** One goroutine per index. A worker drains its queue and
  applies everything drained as **one** Pebble batch for that index, its
  marker written once at the end at the last position applied. A vector
  index's worker appends to its tail under the tail lock. Pebble accepts
  concurrent `Apply`; each index writes its own key range and its own
  marker, so workers never touch each other's entries.
- **Marks.** Per index, monotonic, moved only after the index's batch
  applied, as today.
- **Locks.** A namespace-level `sync.RWMutex` replaces the single
  mutex: workers hold the read side while applying; `settle`, `OnSeal`,
  `OnTruncate`, and `Close` take the write side, which waits for every
  in-flight apply, then drain every queue inline before acting. `queueMu`
  stays the innermost lock and is never held while applying. Lock order:
  namespace RWMutex, then an index's tail lock, then `queueMu`.
- **Settle.** Read ports call `settle`, which takes the write side and
  drains every index's queue inline, so read-your-writes holds across
  all indexes at once.
- **Failure.** The first error from any worker is recorded; every later
  `OnAppend` and every `settle` answers it; the engine closes the
  Maintainer and the next open replays from the marks. A failed index
  drops its queue; the others finish theirs, and their marks are right.
- **Close.** Stop every worker, wait for each, drain what is left, close
  the store.
- **Oracles.** Postings from all indexes present and marks right after a
  settle; a worker failure on one index does not move another's marks;
  the concurrent-seal search test and the shared-limit test unchanged;
  race detector clean; the benchmark at 2M rows under `off` reports the
  four-index rate before and after, best of two, with the three point
  indexes alone as a second figure.
- **Expected.** The three point indexes apply on three cores, so the
  sustained rate with indexes approaches the plain rate on a machine
  with cores to spare; the vector tail append is cheap. If it does not,
  the measurement says where the next serial section is.
- **Measured 2026-09-12** (2M rows, 64 dims, `off`, best of two): all
  four indexes 213.6k → 219.8k rows/s; the three point indexes alone
  323.2k → 327.9k against 404.9k plain. About three percent, within
  noise. The workers do run in parallel; the serial section the
  measurement exposed is Pebble's commit pipeline, which allocates
  sequence numbers under one lock per `Apply`, and there are now three
  applies per drain instead of one. The split also shows the real cost:
  the point indexes cost twenty percent, the vector index the rest. Its
  `OnSeal` writes the sidecar and fsyncs the file and the directory
  while holding the namespace's write lock, every ten thousand rows, so
  the appliers wait behind two fsyncs per seal. Since sidecars are
  validated on open and a bad one is cut and replayed, a checksum in the
  header replaces the fsync on the write path (a size check alone cannot
  catch a right-sized file with zeroed blocks after a crash). That change
  follows this measurement.
- **Measured again after it, same conditions.** All four indexes 289.5k
  rows/s; the point indexes alone 327.5k; the vector index alone 340.7k;
  plain 405k. With the two syncs restored and the parallel apply kept,
  217.9k: the whole gain is the checksum replacing the fsync, and the
  point indexes measure the same with one worker and with three. The
  expectation above did not hold; the single apply goroutine was not the
  bottleneck. The parallel apply stays, corrected, because it is right
  by construction and costs nothing, but the lesson is recorded: measure
  the serial section before parallelising around it. `settle` as built
  waits on two monotone counters, rows accepted and rows released, rather
  than taking the write lock; the text above describes the first cut.

## 9. Questions for review, resolved

- **Q1.** Built under `/api/v1/index/` (`node/cmd/statefs-member/index_routes.go`),
  as proposed: tenant reads under the read ticket.
- **Q2.** Built as the explicit `filter` on the query request
  (`query/pkg/query/filter.go`), not a SQL parser. `validate.go`'s
  leading-keyword wall is unchanged.
- **Q3.** Built as proposed: 10,000 and `next` = the last position on the
  page. One refinement: `next` is non-null on every non-empty page, not
  only a full one, so a client stops on the first empty page rather than
  needing to compare the page length to the limit it asked for
  (`pageOfPositions`, `index_routes.go`).
- **Q4.** Built at `/api/v1/state/{ns}/rows`, beside scan, as proposed.
- **Q5.** The RWMutex per namespace was the first cut. As built, `settle`
  does not take a write lock at all: it waits on two monotone counters,
  rows accepted and rows released, incremented on enqueue and on the last
  index's apply of a batch (§8, "Measured again after it"). The
  per-index workers and the countdown per batch for the shared limit are
  built as spec'd.

## 10. Amendment — member-side pull of namespace settings (2026-09-13)

- **Decision:** Adopted 2026-09-13.
  The mechanism in §10.9 is the amendment's own default, built on under
  the spec-then-proceed rule; §10.13 lists what a different decision would change.
- **Build:** ✅ built in the same pull request as this section (§10.11 is
  the order).
- **Decisions:** D15-10.
- **Verified against:** commit `0dccaa4b`, 2026-09-13.

### 10.1 Summary

A member pulls the settings of every namespace pinned to its group from
the directory, on registration and whenever a heartbeat ack says the
group's settings changed, and applies them: cordon, durability floor, and
the index declaration. The push fan-out of §3 stays as the fast path; the
pull is what makes it converge when a push does not land. It wins because
the directory already holds the record and already answers every
heartbeat, so the cost in steady state is one integer per ack and the
cost of a change is one list per member of the group. What it costs is
one column on the group row, one route, one goroutine on the member, and
a full read of the group's pins per member per change.

### 10.2 Context

**The problem.** A member that is down, unreachable, or answers non-200
during a declaration's fan-out never learns of it. The pin row is written
before the fan-out and never rolled back (`cluster/pkg/api/indexes.go:141`
`handleNamespaceIndexes`, which calls `s.scopes.SetIndexes` and then
`declareIndexesOnMembers`); nothing retries, and no member asks what it
should hold. The gap is documented on `declareIndexesOnMembers` itself
(`cluster/pkg/api/indexes.go:244`, "The divergence gap (not closed
here)"), on the internal roadmap under the P15 remainder, and in the P15
status-as-built note. Cordon and durability have the same gap with a
weaker signal: `handleNamespaceCordon` records that "a member that
restarts mid-cordon re-learns nothing until the next fanout"
(`cluster/pkg/api/namespaces.go:685`), and `handleNamespaceDurability`
carries the "same restart caveat" (`:724`). The internal roadmap's P7 list has
carried "cordon+durability fanout re-push on register" since the sync
mode shipped.

**Decision (2026-09-13).** The member pulls its namespace settings on
registration and on each heartbeat. Indexes, cordon and durability then
converge even when a fan-out does not land. This amendment specifies the
design first; the build follows.

**As found in code (2026-09-13, `0dccaa4b`).**

- The push. `fanoutCordon` (`cluster/pkg/api/namespaces.go:819`) and
  `fanoutDurability` (`:759`) post to every live member's control URL and
  skip a member that is `DEAD` or has no control URL (`:836`, `:776`).
  `declareIndexesOnMembers` (`cluster/pkg/api/indexes.go:273`) does the
  same for a declaration and keeps every outcome, reported as
  `converged` on the PATCH response. At birth, `handleNamespaceCreate`
  sets durability and fans it out (`namespaces.go:357`) and declares
  indexes the same way (`:365`).
- The record. Every setting lives on the pin row
  (`statefs_cluster_namespace_pin`: `cordoned`, `durability`,
  `indexes_json`; `cluster/pkg/postgres/schema.sql:26`, `:27`, `:305`).
  `NamespaceMetaByNode` (`cluster/pkg/postgres/scopes.go:90`) already
  answers every pin of a group with all three. The writes are plain
  updates with no transaction: `SetCordon` (`:231`), `SetDurability`
  (`:248`), `SetIndexes` (`:277`).
- The heartbeat. `HeartbeatInstance` (`cluster/pkg/postgres/instances.go:82`)
  updates the instance row and then reads the group row for
  `current_term` (`:127`) to build the ack `{role, term}` (`:131`;
  `cluster.HeartbeatAck`, `cluster/pkg/cluster/types.go:187`). The
  member's `heartbeatLoop` (`node/loops.go:200`) sends one every
  `HeartbeatInterval` (default 2 s, `node/node.go:74`) and hands the ack
  to the conductor (`onAck`, `loops.go:91`). Registration is
  `Node.register` (`node.go:272`), called from `Start` (`:228`) and from
  `onReregister` (`loops.go:116`) when a heartbeat answers 404.
- The directory's member-facing routes are gated by the cluster token
  (`authorizeCluster`, `cluster/pkg/api/groups.go:440`, `:466`), which
  the member holds: the binary builds its directory client with the same
  token it gates `/admin/*` with (`node/cmd/statefs-member/main.go:183`).
  `GET /api/v1/cluster/groups/{id}/namespaces` (`groups.go:378`) is
  read-gated and answers names, sizes, and identity, not settings.
- Member-side state. Cordon and the sync floor are two `sync.Map`s local
  to the binary's `apiHandler` (`main.go:345`, `:350`), written by
  `POST /admin/cordon/{ns}` (`:558`) and `POST /admin/durability/{ns}`
  (`:503`) and read on append (`:353`, `:379`); `node.Node` knows nothing
  of either. Indexes go through `registerDeclarationRoutes` (`:606`) to
  `engine.SetIndexes` (`pkg/engine/index.go:69`), which takes the
  namespace write lock (`:77`), closes the open maintainer (`:80`), and
  reopens it, so calling it with an unchanged declaration is not free.
  `IndexDefinitions` (`:121`) reads `_definitions.json` and opens
  nothing; `IndexStates` (`:171`) reports only open indexes.
- Two facts that bound what the pull can promise. The heartbeat's index
  detail is capped to `MarksCap` namespaces by footprint
  (`node/loops.go:346`), so a declared namespace outside the cap reads as
  silent on the record whatever the member holds. And every index reports
  epoch 1 (`pkg/index/point.go:49`, `pkg/index/vector_index.go:233`), so
  the record's "same, highest epoch" rule (`foldIndexReports`,
  `cluster/pkg/api/indexes.go:459`) can never observe a stale-epoch
  member. Both predate this amendment and are recorded in §10.13.

**Already decided.**

- D15-1: an index is a cache of the rows; nothing about it travels
  between members. The pull carries declarations, never index bytes.
- §3 of this RFC: declarations go through the directory and are stored
  wholesale; the member's `_definitions.json` is what the last push left.
- PERMISSIONS §0: declaring an index is lifecycle, the same rule as
  cordon and durability; the pull changes no permission, because the
  member reads the record with the cluster token it already holds.
- "The directory is never a data hop" and "the directory is belief,
  engines are truth": settings are the one thing the
  directory is the authority on, and they are exactly what a member may
  ask it for.

**Vocabulary.**

- **settings version** — a per-group counter on the directory's group
  row, advanced by every settings write to any namespace pinned to the
  group; carried in every heartbeat ack; the member's cue to pull.
- **settings pull** — the member's read of every pinned namespace's
  cordon, durability, and index declaration, followed by applying each.

### 10.3 Goals and non-goals

**Goals**

- A member that missed a push holds the directory's settings within one
  heartbeat interval plus the time to apply them, with no operator
  action, whenever the directory is reachable.
- A member joining or restarting after a declaration reports the index
  `ready` without a PATCH being re-issued.
- The steady-state cost is bounded by one integer per heartbeat ack.
- The same setter applies a pushed setting and a pulled one.

**Non-goals**

- Reconciling a deleted namespace (a pin that is gone). The delete
  fan-out (`DELETE /admin/namespace/{ns}`) stays as it is; the member-side
  tombstone is the internal roadmap's "member delete-tombstones" item.
- Carrying scope, display name, tenant, or owner to the member. The
  member never uses them.
- A delta pull (`?since=`). §10.13 Q1 names the trigger.
- Replacing the push. It stays as the fast path; the pull is the
  reconcile.

### 10.4 Invariants and failure modes

**Invariants**

- **I-1** The pin row is the record. A member converges on it without an
  operator action whenever the directory is reachable, in bounded time.
- **I-2** A settings version observed in an ack implies every settings
  write with a lower version has committed. The bump takes the group
  row's lock in the same statement as the pin write, so bumps within a
  group are serialised and gapless.
- **I-3** A pull's version is read before its rows, never after, so a pull
  never claims a version its rows do not carry. An under-claim (a write
  committing between the two reads) costs one extra pull on the next ack,
  never a missed change.
- **I-4** The pull destroys nothing. It cordons, sets floors, and
  declares; it never deletes a namespace and never drops rows. Dropping
  an index is a declaration change, exactly as it is on the push.
- **I-5** Applying the same settings twice is a no-op: the index
  declaration is compared with `IndexDefinitions` before `SetIndexes` is
  called; cordon and floor setters are idempotent.
- **I-6** The heartbeat goroutine never waits on a pull. A pull runs on
  its own goroutine, so a long backfill cannot delay a heartbeat and
  expire the lease (D4-12 is untouched).
- **I-7** Nothing travels over the feed. Definitions reach a member only
  from the directory, as §3 already says.

**Scenarios**

- **S1 — a member is down during a declaration.** A PATCH lands while
  member B is down; the push to B fails; `converged: false`. B comes back,
  registers, and the registration kicks a pull: B declares the indexes,
  backfills, and its next heartbeat reports them `ready`. I-1.
- **S2 — a member is up but the push did not land.** A network blip fails
  the POST to B; the pin row carries version 7; B last applied 6. B's next
  ack says 7, B pulls, applies, records 7. Converged within one heartbeat
  plus the apply. I-1, I-2.
- **S3 — a pull and a push race.** B's pull reads the group at version 5
  (namespace X cordoned). Before B applies it, an operator uncordons X
  (version 6) and that push lands on B. B then applies the stale pull and
  cordons X again. B's next ack says 6, not 5: B pulls again and
  uncordons. Wrong for at most one heartbeat interval. The reverse (the
  stale pull uncordons what a fresh push cordoned) admits writes on B for
  the same bound, which is the window the directory-side 423 refusal
  already backstops today (`handleNamespaceCordon`,
  `cluster/pkg/api/namespaces.go:685`). I-2 bounds it; nothing in the
  data path changes.
- **S4 — a declaration the member refuses.** The pull hands
  `SetIndexes` a declaration the member's `index.Open` refuses (a type
  this build does not know: version skew, or a corrupt row). It is
  logged with the reason and the namespace is skipped; the version is
  still recorded as applied, because the refusal is deterministic for
  that declaration and retrying it every heartbeat would only repeat the
  log line. The record shows the member silent on that index, as it does
  today after a refused push. The next settings change anywhere in the
  group retries it. §10.13 Q5.
- **S5 — the directory is unreachable.** No acks, so no pulls. The lease
  measures the silence as it does today. The first ack after the outage
  carries the current version; if it moved, the pull follows.
- **S6 — one change, many members.** An operator cordons one namespace in
  a group of N pins and M members. The version moves once; each of the M
  members pulls all N settings once and applies the one that changed
  (I-5 makes the other N-1 free). Cost M × N per change; see §10.8.
- **S7 — a restart with a stale on-disk declaration.** B restarts with a
  `_definitions.json` from before a PATCH it missed. Registration pulls;
  the declarations differ; `SetIndexes` replaces the declaration, keeping
  an unchanged index's store as it was and backfilling a new one. I-4.
- **S8 — an older directory.** A member built with this amendment talks
  to a directory without it: every ack carries version 0 and the settings
  route answers 404. The first pull after registration is refused; the
  member records 0 as applied and logs once. It does not retry every
  heartbeat.

### 10.5 Options considered

#### Option A — a settings version in the heartbeat ack, a full pull on change and on registration

The group row gains `settings_version`; every settings write bumps it
under the row's lock; the ack carries it; the member pulls the group's
settings when the ack's version differs from what it last applied, and on
every registration.

- **For:** zero steady-state cost beyond one integer already on a message
  that is already sent; the record is read only when it changed; the
  directory keeps no per-member delivery state; registration covers a
  restart with a stale disk.
- **Against:** one column on the group row; every member of the group
  reads every pin of the group on any change; the version must be bumped
  in every settings write path, including birth.
- **Cost:** the column, three bumping writes, one route, one client
  method, one loop and two setters on the node; a full read of the
  group's pins per member per change.

#### Option B — a full pull on every heartbeat, no version

The member calls the settings route every heartbeat and applies what it
gets.

- **For:** no schema change; nothing to keep consistent between a counter
  and the rows.
- **Against:** pins × members rows every heartbeat interval, whether or
  not anything changed. At the sizes RFC-0016 §1 names (a million
  namespaces on a cluster) it is a standing load on the directory's
  Postgres for nothing.
- **Cost:** none to build beyond A's route and loop; unbounded to run.

#### Option C — the settings inside the ack — rejected

The heartbeat ack carries the group's settings. Either every ack carries
the whole list (Option B's cost on a message that must stay small) or the
ack carries a version and the list only on change, which is Option A with
the list moved onto the ack. Nothing gained; rejected.

#### Option D — a directory-side retry backlog — rejected

The directory records every push that did not land and retries it. It
would hold delivery state per member on the directory, which is belief
and not truth, and would have to persist it across directory restarts.
It also does not cover S7: a member restarting with a stale
`_definitions.json` missed nothing that was undelivered; it simply came
back with old state. The pull covers both cases with one mechanism.

#### Option E — the status quo, an operator re-issues the PATCH — rejected

Rejected by the decision above; recorded so it is not proposed again.

#### Comparison

| | A version in the ack, pull on change | B pull every heartbeat | D directory retries |
|---|---|---|---|
| steady-state cost | one integer per ack | pins × members per interval | none |
| cost per change | pins × members, once | included above | one POST per failed member, retried |
| covers a restart with stale disk (S7) | yes, on registration | yes | no |
| directory state added | one counter per group | none | a backlog per member |
| schema change | one column | none | a table |
| converges without the directory reaching the member | yes | yes | no |

#### Prior art

- **Kubernetes** informers list once with a `resourceVersion`, watch from
  it, and re-list on a lost watch. Our ack is the watch; the version is
  what it carries; the pull is the re-list on a mismatch.
- **Consul** blocking queries return a `ModifyIndex` and block until it
  moves; a client that reconnects compares indexes and re-reads. The same
  compare-then-read shape, with our heartbeat as the clock.
- **Kafka** pushes metadata from the controller with an epoch; a broker
  that sees an older epoch than it holds discards the update, one that
  sees a newer one applies it. Our version guards the same way on the
  member (§10.9.4), with the pull as the fetch.

### 10.6 Cross-cutting considerations

- **Durability and recovery:** none on the data path. A setting is
  durable on the directory's Postgres, as today. The member's copy is a
  cache rebuilt on registration and refreshed on change; a crash loses
  nothing that a registration does not restore.
- **Replication and consistency:** none. The feed, marks, fencing, and
  forks are untouched; definitions never travel over the feed (§3, I-7).
  Cordon and the durability floor converge across a group's members
  within one heartbeat plus the apply, where today they converge only if
  every push lands.
- **Compatibility:** additive. A new column with a default on
  `statefs_cluster_node`; a new field on the ack, ignored by a member
  that does not know it; a new route. A new member against an old
  directory costs one refused call per registration (S8). Rollback
  leaves the column in place and unused. Version skew between members is
  the same as today: each applies what it can (S4).
- **Security and tenancy:** the settings route is gated by the cluster
  token like register and heartbeat (`authorizeCluster`) and answers
  namespace, cordon, durability, and indexes only: no scope, tenant, or
  owner. No new credential; no tenant wall crossed, because a member is
  operator plane already.
- **Operability:** every pull logs the version it applied, the count of
  namespaces, and the count refused; a refused declaration logs its
  reason at warn. `converged` on the PATCH response stays and becomes
  transient. The member's `Status` reports the applied version, and
  `GET /status` on the binary shows it. An operator whose namespace
  stays not-ready looks at the member's log for the refusal.
- **Performance and resources:** steady state, one integer per ack and a
  compare. Per change, one `NamespaceMetaByNode` read per member of the
  group and one response of about 150 bytes per pin, then an apply that
  reads one small file per declared namespace (`IndexDefinitions`) and
  calls `SetIndexes` only where the declaration differs, which is the
  same backfill the push already pays. The measurement to take: the pull
  and apply time for a group at 10,000 pins on the kind rig, recorded in
  §10.13 Q1 as the trigger for a delta pull.

### 10.7 Rationale

The insight is that the fan-out was built as a push because the record
lives on the directory, but a push only ever proves delivery to the
members it reached, and the two failures that matter (a member absent at
the moment of the push, and a member returning with old state on disk)
are both invisible to a pusher. The member is the one party that always
knows when it needs the record: at registration, and whenever the record
moved. The heartbeat already carries a message from the directory to the
member every two seconds; putting a version on it turns "did the record
move" into a compare, and a pull into something that happens only when
the answer is yes. The directory's counter is what makes that compare
exact (I-2), and it is the same trick the term already uses on the same
row: `current_term` is a per-group counter the ack carries so a deposed
primary learns its fate on the first heartbeat that gets through.

Assumptions that would change the answer: that settings change rarely
relative to the heartbeat (if they changed every second, Option B's cost
would be A's, and a delta pull would be the design); that a group's pin
count stays where a full list per change is affordable (Q1 names the
trigger and the refinement); and that the directory's Postgres remains
the one writer of settings (a second writer would need to bump the same
counter under the same lock).

### 10.8 Decision

Option A, by the decision in §10.2; the version-in-the-ack mechanism is
the amendment's default under the spec-then-proceed rule. Registered as
D15-10.

### 10.9 Design

#### 10.9.1 Shape — C0 → C4

**C0 — in one picture.** A setting is written at the directory; every
member of the namespace's group holds it soon after, whether or not the
push reached it.

```mermaid
flowchart TB
  in["a settings write<br/>cordon, durability, indexes"] --> dir["directory<br/>the pin row and a per-group version"]
  dir --> out["every member of the group<br/>holds the setting within one heartbeat"]
```

Omits: the data path, which is unchanged.

**C1 — context.** The actors are the operator or SDK that writes a
setting and the members that must hold it; the directory sits between
them with its Postgres.

```mermaid
flowchart TB
  operator["operator, SDK, console"] -->|"PATCH indexes, cordon, durability"| directory["directory"]
  directory --- postgres[("Postgres<br/>pin rows + group row")]
  directory -->|"push: POST /admin/* (fast path, may miss)"| member["member"]
  member -->|"heartbeat"| directory
  directory -->|"ack {role, term, settings_version}"| member
  member -->|"GET /groups/{id}/settings on mismatch and on registration"| directory
```

Omits: the query service and clients, which read indexes and are not
part of how a declaration reaches a member.

**C2 — containers.** The pieces this amendment touches and the flows
between them.

```mermaid
flowchart TB
  subgraph directory["directory (cluster/)"]
    api["api: PATCH .../indexes, .../cordon, .../durability<br/>POST .../instances/{id}/heartbeat<br/>GET .../groups/{id}/settings [new]"]
    store["postgres store<br/>SetCordon / SetDurability / SetIndexes bump the group row [changed]<br/>NamespaceSettingsByNode [new]<br/>HeartbeatInstance reads settings_version [changed]"]
    api --> store
  end
  subgraph member["member (node/ and the binary)"]
    binary["statefs-member binary<br/>/admin/cordon, /admin/durability, /admin/indexes<br/>append reads the node's cordon and floor [changed]"]
    node["node.Node<br/>heartbeatLoop compares the ack's version [changed]<br/>settingsLoop pulls and applies [new]<br/>SetCordon / SetDurability [new]"]
    engine["engine<br/>SetIndexes, IndexDefinitions"]
    binary --> node
    node --> engine
  end
  api -->|"push"| binary
  node -->|"heartbeat / pull"| api
```

Omits: the feed and the query service.

**C3 — components.** Inside the node.

```mermaid
flowchart TB
  register["register()<br/>node.go"] -->|"kick"| kick["settingsKick<br/>chan, buffer 1, coalescing"]
  heartbeat["heartbeatLoop<br/>ack.SettingsVersion != settingsApplied"] -->|"kick"| kick
  kick --> loop["settingsLoop<br/>own goroutine"]
  loop -->|"GET /groups/{id}/settings"| client["directory.Client.GroupSettings"]
  loop --> apply["applySettings<br/>per namespace: cordon, floor, indexes"]
  apply --> cordon["cordoned map"]
  apply --> floor["syncFloor map"]
  apply --> compare["IndexDefinitions equal?"]
  compare -->|"differs"| set["engine.SetIndexes"]
  apply --> applied["settingsApplied = version"]
```

Omits: the conductor, which never sees settings; the push routes, which
call the same setters.

**C4 — code.** The one path the decision turns on: a heartbeat ack whose
version moved, and the bump that makes the version exact.

```mermaid
sequenceDiagram
  participant O as operator
  participant D as directory api
  participant P as postgres
  participant M as member heartbeatLoop
  participant S as member settingsLoop
  participant E as engine
  O->>D: PATCH /namespaces/x/indexes
  D->>P: one statement: lock group row, settings_version = v+1, update pin x
  Note over P: the row lock serialises bumps in the group (I-2)
  D-->>O: converged: false (push to member B failed)
  M->>D: POST /instances/B/heartbeat
  D->>P: update instance row, then read current_term and settings_version
  D-->>M: ack {role, term, settings_version: v+1}
  M->>S: kick (v+1 != applied)
  S->>D: GET /groups/g/settings
  D->>P: read settings_version first, then every pin of g (I-3)
  D-->>S: {settings_version: v+1, namespaces: [...]}
  S->>E: IndexDefinitions(x) ... differs ... SetIndexes(x, decl)
  S->>S: settingsApplied = v+1
```

Omits: cordon and floor, which are map writes on the same pass.

#### 10.9.2 Data and formats

**Directory.** One column:

```sql
ALTER TABLE statefs_cluster_node ADD COLUMN IF NOT EXISTS settings_version BIGINT NOT NULL DEFAULT 0;
```

Every settings write is one statement that locks and bumps the group row
and updates the pin; `SetCordon` is the shape, `SetDurability` and
`SetIndexes` are the same with their own column:

```sql
WITH bumped AS (
  UPDATE statefs_cluster_node
     SET settings_version = settings_version + 1
   WHERE node_id = (SELECT node_id FROM statefs_cluster_namespace_pin WHERE namespace = $1)
  RETURNING node_id)
UPDATE statefs_cluster_namespace_pin
   SET cordoned = $2
 WHERE namespace = $1 AND node_id IN (SELECT node_id FROM bumped)
```

The pin update's row count still answers "not pinned" (zero rows) for
the 404. Birth goes through the same three writers
(`handleNamespaceCreate` calls `SetDurability` and `SetIndexes`), so a
namespace born with indexes bumps the version; a namespace born with no
settings needs nothing on the member and bumps nothing.

**Wire.** The ack:

```json
{"role": "REPLICA", "term": 3, "settings_version": 12}
```

The settings route, gated by the cluster token:

```
GET /api/v1/cluster/groups/{id}/settings
→ {"node_id": "g", "settings_version": 12,
   "namespaces": [
     {"namespace": "x", "cordoned": false, "durability": "async",
      "indexes": [{"name": "by_user", "type": "hash", "column": "user"}]},
     {"namespace": "y", "cordoned": true, "durability": "sync", "indexes": null}
   ]}
```

`indexes` keeps the three states of the record (`null` never declared,
`[]` declared then dropped, a list); the member treats the first two the
same. The index definition on the wire is `cluster.IndexDefinition`,
byte-identical to `pkg/index.Definition` as `indexes_mirror_test.go`
pins; the member converts field by field, never by importing the
cluster type into the engine.

**Member.** `node.Node` gains the applied version (`-1` until the first
successful pull), the last pull's outcome for `Status`, and owns the
cordon and sync-floor maps that were local to the binary.

#### 10.9.3 Ports and contracts (normative)

- `postgres.Store.NamespaceSettingsByNode(ctx, nodeID) (version int64, settings []cluster.NamespaceSettings, err)`
  MUST read `settings_version` before it reads the pins (I-3).
- `SetCordon`, `SetDurability`, `SetIndexes` MUST bump the group's
  `settings_version` in the same statement as the pin write (I-2). A
  future writer of any settings column MUST do the same.
- `HeartbeatInstance` MUST return the group's current `settings_version`
  in the ack.
- `GET /api/v1/cluster/groups/{id}/settings` MUST be gated by
  `authorizeCluster` and MUST answer only namespace, cordoned,
  durability, and indexes per pin.
- `directory.Client.GroupSettings(ctx, nodeID) (cluster.GroupSettings, error)`
  MUST map 404 to `ErrNotFound` so a member can recognise an older
  directory (S8).
- `node.Node.SetCordon(namespace, cordoned)`, `Cordoned(namespace)`,
  `SetDurability(namespace, mode)`, `SyncFloor(namespace)` are the
  member's one setter and reader for each; the binary's `/admin/*` routes
  and its append route MUST use them, and the pull MUST use the same.
- The pull MUST compare the pulled declaration with `IndexDefinitions`
  and call `SetIndexes` only on a difference (I-5). It MUST NOT delete a
  namespace or touch a namespace the pull does not name (I-4).
- The pull MUST run on its own goroutine, kicked by registration and by
  an ack whose version differs from the applied one; the heartbeat loop
  MUST NOT wait on it (I-6). Kicks coalesce: at most one pull is pending.
- A refused declaration MUST be logged with its reason and skipped; the
  pass MUST still record the version as applied (S4).

#### 10.9.4 State and concurrency

- `settingsApplied` is an atomic on the node, `-1` at construction and on
  every `register`. The heartbeat loop reads it and the ack's version and
  kicks on inequality; only the settings loop writes it.
- The settings loop holds no lock across the pull. Cordon and floor are
  `sync.Map` writes; the declaration goes through `SetIndexes`, which
  takes the engine's namespace write lock as it does for the push. Two
  writers of the same setter (a push and a pull) are serialised per key
  by the map and per namespace by the engine; the stale-snapshot case is
  S3 and is bounded by one heartbeat.
- The version guard on the member is monotone in effect but not
  enforced as a rule: a pull answering a lower version than applied
  (possible only if the group row were reset) is applied and recorded,
  because the record is the truth whatever number it carries.
- Lock order: nothing new. The settings loop takes no node lock; the
  engine's namespace lock is taken inside `SetIndexes` as today.

### 10.10 Test plan

- **Oracles:**
  - `TestSettingsPullConvergesWithoutFanout` (`node/`): the rig's members
    advertise an unreachable control URL, so every push fails; a
    namespace is created and cordoned and its indexes declared through
    the directory; a member started after the declaration holds the
    declaration and the cordon; a change while both members run
    converges within a few heartbeats. Skips without the compose
    Postgres like the rest of `node/`.
  - `TestSettingsVersionBumpsPerGroup` (`cluster/pkg/postgres`): three
    settings writes advance the group's version by three, a write to an
    unpinned namespace advances nothing and answers not-pinned, and
    `NamespaceSettingsByNode` answers the version and the rows.
  - `TestHeartbeatAckCarriesSettingsVersion` (`node/directory`): the ack
    after a settings write carries the moved version.
  - `TestGroupSettingsRouteRequiresClusterToken` (`cluster/pkg/api`): the
    route refuses without the token and answers settings only.
  - `TestApplySettingsIsIdempotent` (`node/`): the same settings applied
    twice leave the declaration, cordon, and floor as they were; a changed
    declaration replaces; a null and an empty declaration both mean none.
- **Drills:** the index kind smoke unchanged (13 oracles), and a
  kind drill for this amendment (5 oracles; the smoke script is not in
  this repository): scale the namespace's
  group to one replica, declare and cordon while the second member is
  gone and assert both pushes failed to reach it, scale back, and assert
  `index_state` `ready` on every member and a 423 on append without a
  second PATCH. Deleting the pod is not an outage: the StatefulSet
  recreates it within seconds and the push reaches the replacement,
  which is why the drill scales instead. Passed 2026-09-13 on the kind
  rig rebuilt from this branch.
- **Gate:** none: not a phase exit. Closes the P15 remainder's fan-out
  divergence item and the P7 re-push item.

### 10.11 Delivery

1. Store: the column, the three bumping writes, `NamespaceSettingsByNode`,
   the version in `HeartbeatInstance`'s ack. Oracle: the store test.
2. Directory: the settings route, `cluster.GroupSettings` and
   `cluster.NamespaceSettings`, `HeartbeatAck.SettingsVersion`, the client
   method. Oracles: the api and client tests.
3. Node: cordon and floor move onto `Node`; the settings loop; the binary's
   routes call the node. Oracle: the node tests.
4. Kind: rebuild the three images from the branch, roll, run the index
   smoke, the pull drill, and the identity smoke.
5. Register: the decision record (D15-10, the P15 remainder, the P7 item,
   the RFC row), the P15 status note, ARCHITECTURE's declarations
   paragraph, the usage docs, and the code comment on
   `declareIndexesOnMembers`.

### 10.12 Consequences

- `converged: false` on a PATCH becomes transient: it still says the push
  missed, and the pull is what closes it.
- The push and the pull are two writers of the same member state; the
  design keeps them on one setter each, and a stale pull is wrong for at
  most one heartbeat (S3).
- The group row gains a counter every settings write must bump; a writer
  that forgets it breaks I-2 silently. The store test guards the three
  that exist.
- A settings change costs every member of the group a read of every pin
  in the group. Affordable at today's sizes; Q1 names the refinement.
- The member owns its cordon and floor state instead of the binary, so a
  second binary composed over `node.Node` gets both for free.

### 10.13 Open questions

- **Q1.** A delta pull. Store the bumped version on the pin row as well
  and let the route take `?since=<version>`, answering only pins changed
  after it; registration passes 0. Trigger: a measured pull and apply
  time at a group's real pin count that shows on the member.
- **Q2.** The heartbeat's index detail is capped at `MarksCap` namespaces
  by footprint (`node/loops.go:346`), so a declared namespace outside the
  cap reads as silent and its record never shows `ready`, whatever this
  pull does. Pre-existing. Either the index detail leaves the cap (it is
  small per namespace) or the record's readiness rule learns the cap.
- **Q3.** Deletion: a pin that is gone is not reconciled by the pull
  (I-4), and unpinning does not bump the group's version either, so a
  member keeps a deleted namespace's cordon, floor, and declaration in
  memory until the next settings write anywhere in the group; the delete
  fan-out is what clears them today. The member delete-tombstone item
  covers the rest.
- **Q4.** Every index reports epoch 1 (`pkg/index/point.go:49`,
  `pkg/index/vector_index.go:233`), so a re-declaration that changes an
  index's definition under the same name is indistinguishable from the
  old one on the record. Pre-existing. A definition hash as the epoch
  would make the record's rule mean something.
- **Q5.** A refused declaration is retried on the next settings change
  anywhere in the group, not on a timer (S4). If a refusal turns out to
  be transient in practice (a disk full during backfill), a bounded retry
  belongs here.
- **Q6.** Should the settings route also answer the group's `current_term`
  so the pull is one call short at registration? No need is known; noted
  so it is not re-asked.

### 10.14 Future work

- The delta pull (Q1), tracked here; revisit at the measured trigger.
- A member-side tombstone for deleted namespaces, tracked as open work;
  revisit with the P7 quarantine listing.

## 11. Amendment — last append on find (2026-09-14)

- **Decision:** Adopted 2026-09-14. The field names and
  semantics — `appended`/`appended_overflow`
  on the heartbeat, `head`/`last_append_at` on the pin, `order=last_append`
  on find — were fixed as final before this build started.
- **Build:** ✅ built in the same pull request as this section (§11.11 is
  the order).
- **Decisions:** D15-11.
- **Verified against:** branch `cluster/delta-14-last-append`, off main
  at `8b984906`, 2026-09-14.

### 11.1 Summary

Every heartbeat now carries `appended`: the namespaces whose head rose
since this member last reported one, capped, the biggest rises winning
the cap's slots (a JSON object carries no order — rise-descending selects
what fits, it is not a promise about the wire). The
directory folds a rise into the pin's `head` and `last_append_at`
(`RecordAppends`) — monotone, heartbeat-granular, and touched only by an
ACCEPTED heartbeat. `GET /api/v1/cluster/namespaces` — both the `?q=`
display-name search and the `?scope=` containment search — answers `head`
and `last_append_at` on every row and accepts `order=last_append`: newest
activity first, a namespace that has never been stamped last.

### 11.2 Context

**The request.** An agent dashboard needs `last_append_at`
and `head` on namespace find, with `order=last_append`. The existing
heartbeat marks cannot carry this: a member sends per-namespace marks only
for the 64 largest namespaces by footprint (`node/loops.go:381-395`,
`MarksCap`), so a small, busy agent session would never be stamped.
Activity needs its own signal.

The request fixed the wire field names and the store method's shape, and
named the kind oracle a passing build must satisfy — append to a small
namespace among many large ones and see it sort first under
`order=last_append` within two heartbeats.

**The problem.** Namespace find (`?q=`, `?scope=`) answers placement and
identity but carries no activity signal at all — no way to tell a session
that is being written to right now from one that has sat untouched for a
month, short of scanning every namespace's row count directly. The
existing per-member heartbeat detail cannot fill the gap: `Marks` and
`Sizes` are populated only for the top `MarksCap` (64) namespaces *by
footprint* —

```go
// The capped DETAIL list carries the top namespaces BY FOOTPRINT —
// lexical-first-N let junk names displace the namespaces that matter.
names := make([]string, 0, len(sizes))
for ns := range sizes {
    names = append(names, ns)
}

sort.Slice(names, func(i, j int) bool { return sizes[names[i]].TotalBytes > sizes[names[j]].TotalBytes })
for i, ns := range names {
    if i >= n.cfg.MarksCap {
        break
    }
    …
```

(`node/loops.go:381-395`) — so a namespace that is small but busy (an
agent's live session among a group's large archival namespaces) never
appears there, however active it is. This is the same cap RFC-0018 §10.13
Q2 already named as pre-existing and out of scope for the settings pull;
this is the first amendment that has to route AROUND it rather than
live with it, because the whole point here is to surface exactly the
namespace the cap would hide.

**As found in code (2026-09-14, `8b984906`).** Before this amendment:
`cluster.Heartbeat` (`cluster/pkg/cluster/types.go`) carries `Marks` and
`Sizes` but nothing keyed to activity; `statefs_cluster_namespace_pin`
(`cluster/pkg/postgres/schema.sql`) carries placement and settings columns
but no head or timestamp; `NamespaceMeta` (`cluster/pkg/postgres/scopes.go`)
and `FindByName`/`FindByScope` answer identity and settings, ordered only
by `pinned_at` (birth time, never activity); `findByName`
(`cluster/pkg/api/namespaces.go:720`) and `handleNamespaceFind` read no
`order` parameter at all.

**Already decided.**

- The directory's rules: "the directory is never a data hop" and "the
  directory is belief, engines are truth" — the directory may only ever
  learn of an append from a member telling it, never by watching the
  data path itself.
- RFC-0020 §6.3, I-2/D4-12: the heartbeat is the one channel a member and
  the directory already share on a bounded interval; a new signal rides
  it rather than opening a second one.
- RFC-0018 §10's I-6: nothing the heartbeat carries may cost the
  heartbeat loop a wait — `appendedSince`'s whole cost is one pass over a
  map already built for `Sizes`.

**No separate decision needed.** This adds
fields (`appended`, `head`, `last_append_at`) and an `order` option to an
existing route; it removes nothing, changes no default behavior (`order`
absent is byte-identical to today), and opens no new credential or scope.
The amendment proceeds under the same spec-then-proceed rule §10 used.

**Vocabulary.**

- **appended** — a heartbeat's `namespace -> new head` map: every
  namespace this member currently holds whose head rose since the last
  heartbeat that reported one for it.
- **last append** — the pin's `head`/`last_append_at` pair: the highest
  head `RecordAppends` has ever applied, and the receive time of the
  heartbeat that applied it.

### 11.3 Goals and non-goals

**Goals**

- A namespace's recent write activity is discoverable through namespace
  find, regardless of its size relative to the rest of its group.
- The signal costs nothing on the append path — it rides the heartbeat
  the member already sends.
- `head`/`last_append_at` and `order=last_append` behave identically on
  `?q=` and `?scope=` — one mechanism, two entry points.

**Non-goals**

- Exact append-time precision. `last_append_at` is heartbeat-granular
  (the default interval, 2s) — the time the directory LEARNED of the
  rise, never the append's own wall-clock instant. Good enough for
  "working / idle / offline" and recency order; §11.6 says so plainly.
- A push notification or event-stream API for appends. Namespace find is
  a poll; this amendment does not add a subscribe path.
- Reconciling a namespace that moves groups mid-flight beyond "the new
  owner's row is stamped starting from its own next heartbeat" (S4
  below) — the pin's `node_id` is already the source of truth for
  ownership; this amendment does not change how a move happens.

### 11.4 Invariants and failure modes

**Invariants**

- **I-1** Never on the append path. `Node.Append`/`AppendDurable` do not
  touch `reportedHeads` or the wire; the signal is built once per
  heartbeat, from the same sizing pass `Sizes` already pays for.
- **I-2** Heartbeat-granular. `last_append_at` is the directory's own
  receive-time stamp for the heartbeat that carried the rise
  (`cluster.HeartbeatObservation.ReceivedAt`), never the member's `SentAt`
  and never a fresh clock read at a different point in the handler.
- **I-3** Monotone head, with one correction. `RecordAppends`'s
  `a.head > p.head` guard means head only ever RISES from a rise; a
  stale, reordered, or duplicate report can never lower it that way, nor
  refresh `last_append_at` for a head that did not move. Amended by
  review finding 4 (2026-09-14): a report from the group's own PRIMARY
  whose head is BELOW the stored one is the one deliberate exception —
  it lowers `head` to correct a stale high-water mark (a repin to a
  lower-headed node, or a fork-truncating failover) without touching
  `last_append_at`, since a lowering is a correction, never activity. A
  REPLICA's lower report is still always a no-op — see S4/S6 below.
- **I-4** Stale or rejected heartbeats never stamp. `RecordAppends` runs
  only after `HeartbeatInstance` itself accepts the heartbeat (not on
  `ErrStaleHeartbeat`, not on an unknown/dead instance) — a heartbeat
  that never happened, as far as the directory is concerned, appends
  nothing.
- **I-5** A namespace's pin is scoped to its owner. `RecordAppends` filters
  on `node_id`, so a report naming a group that does not currently own a
  namespace can never stamp it (guards a stale report from a namespace's
  PREVIOUS owner racing the new one's first heartbeat).
- **I-6** No overflow is lost. A namespace whose rise does not fit
  `AppendedCap` this beat keeps its un-advanced baseline, so its full
  rise (not merely the increment since this beat) is still there —
  competing again — on the next one.

**Scenarios**

- **S1 — a small namespace among many large ones.** Five namespaces of
  thousands of rows and one of a single row share a group. The one-row
  namespace never appears in `Marks`/`Sizes` if the group's namespace
  count exceeds `MarksCap`, but its every append (even the first) is a
  rise from its own zero baseline, so it always appears in `Appended`
  and its pin is always stamped. `order=last_append` sorts it to the top
  the moment it is more recently active than the rest. I-1, kind oracle.
- **S2 — overflow past 512.** A member holding more than `AppendedCap`
  risen namespaces in one beat sends the top 512 by rise size and
  `appended_overflow` counts the rest; those namespaces' `reportedHeads`
  baseline does not advance, so their full rise is still there — and now
  competing among fewer candidates — on the next beat. Bounded to at
  most `ceil(N / AppendedCap)` heartbeats to drain a burst across N risen
  namespaces. I-6.
- **S3 — a recreated namespace.** A namespace is deleted and reborn under
  the same name with FEWER rows than its prior high-water mark. The
  member's own `reportedHeads` resets silently (node/loops.go
  `appendedSince`) — no false "append" for the drop. The pin's stored
  `head`, however, is a SEPARATE high-water mark on the directory: a
  RISE never lowers it (I-3), so a recreated namespace's pin keeps its
  prior head and `last_append_at` until a genuine rise past that old
  value reports again — UNLESS the recreation went through an actual
  unpin/repin (§11.13 Q3's own note on what "recreate" usually means in
  practice), in which case S4 below applies instead.
- **S4 — a namespace repinned to another node (review finding 4,
  2026-09-14).** An operator (or D4-11 promotion follow-up) repoints a
  namespace's pin to a new group, possibly one whose own head is LOWER
  than what the pin had climbed to under the old owner. `Repin` sets
  `head` to NULL — "unknown" — and never touches `last_append_at` (a move
  is not an append), so the new owner's very first non-empty report is
  ADOPTED at whatever head it carries, with no stamp, rather than either
  sitting silent until activity climbs back past a stale mark that no
  longer describes anything live (no reset at all) or reading as a rise
  from zero and marking an idle namespace "active now" at the instant of
  the move (round two of review finding 4: a reset to 0). The OLD group's members stop reporting the namespace
  (gone from `ListNamespaces`, forgotten from all three of the member's maps — `reportedHeads`, `sampledHeads`, `roseAtBeat`); a
  heartbeat from the old group naming it, in flight during the move, is
  refused by I-5's `node_id` filter regardless. The NEW group's members
  start from their own `reportedHeads` baseline of zero for it, same as
  any namespace they have never reported before.
- **S5 — two directory replicas.** Both run `RecordAppends` against the
  same Postgres; the `a.head > p.head` guard (and, since review finding
  4, the primary-only lowering branch) is the same compare-and-swap
  every other pin write in this codebase uses (`bumpGroupAndSetPin`, the
  settings writers) — whichever replica's heartbeat lands last wins the
  row for whichever change it is applying, and a report that does not
  qualify (a lower-or-equal rise, or a non-primary's lower report) from
  either replica is a no-op. No replica-local state is needed, the same
  reason RFC-0020 amendment §14's OOM baseline reads the row rather than
  memory. Review finding 1 additionally requires both replicas to build
  `RecordAppends`'s `names`/`heads` arrays in the SAME (sorted) order —
  see §11.9.4 — so that when a group's primary and its replicas report
  the same risen namespaces to different directory replicas at once, the
  two UPDATEs cannot deadlock each other over row-lock order.
- **S6 — a fork-truncating failover (review finding 4, 2026-09-14).** A
  primary fails; the new primary's own head, after truncating to the
  fork point RFC-0003's reconciliation policy resolves to, is LOWER than
  what the pin recorded for the old primary. The new primary's next
  heartbeat reports this (now genuinely lower) head; because its role is
  PRIMARY, `RecordAppends` lowers the stored `head` to match rather than
  leaving it stuck above the truncated, live truth (I-3's amendment). A
  REPLICA of the same group reporting a head that merely lags mid-catch-up
  — an ordinary, temporary condition, not a truncation — must never
  trigger the same lowering, which is exactly why the exception is
  PRIMARY-only.

### 11.5 Options considered

#### Option A — a member-reported `appended` map on the heartbeat, folded by the directory (chosen)

Described in §11.1. **For:** rides the existing 2s channel; costs the
append path nothing; degrades gracefully (a namespace that overflows the
cap this beat is caught on a later one, never lost). **Against:** a
second per-namespace map on the wire, on top of `Marks`/`Sizes`; a second
cap to reason about (`AppendedCap` beside `MarksCap`). **Cost:** two
wire fields, one Node field (`reportedHeads`), one store method, two
pin columns, one index, one query parameter, two store methods'
`order` argument.

#### Option B — reuse `Marks`/`Sizes` directly — rejected

Compute `head`/`last_append_at` from the existing capped detail. Rejected
for exactly the problem statement's own reason: the cap is BY FOOTPRINT,
so the namespace this amendment exists to surface is precisely the one
`Marks`/`Sizes` never carries.

#### Option C — a member push per append — rejected

Have `Node.Append` (or `AppendDurable`) fire a lightweight notification to
the directory synchronously or on a background queue per append.
Rejected: it puts bookkeeping — however small — on the append path,
which RFC-0005 §11 and RFC-0020's own I-2 both treat as sacred ground
(durability and the write door's admission decision are the only things
allowed there). A namespace under heavy append load would multiply this
into the busiest possible path at the busiest possible moment — the
opposite of where a cheap, bounded, once-per-heartbeat signal belongs.

#### Option D — the directory derives activity from the replication feed — rejected

Have the directory (or a directory-adjacent watcher) tap the feed
followers already consume and derive `head` from the WAL stream directly.
Rejected: the directory is not on the data path ("the directory is
never a data hop") — it does not dial a member's feed
endpoint today for any reason, and this would be the first. It would also
duplicate exactly the information a heartbeat already carries for free
(the engine's own head, `NamespaceSize.Rows`), for a much larger
implementation (feed client, per-follower state, a new failure mode
where the directory's OWN reachability to a member's feed port — never
required for anything else — gates whether activity is seen at all).

#### Comparison

| | A: heartbeat `appended` | B: reuse Marks/Sizes | C: push per append | D: read the feed |
|---|---|---|---|---|
| surfaces a small namespace among large ones | yes | no (the whole problem) | yes | yes |
| append-path cost | none | none | one call per append | none |
| new directory-side reachability | none (existing heartbeat) | none | none (member-initiated) | a feed dial per group |
| wire/schema cost | 2 fields, 2 columns, 1 index | none | one new route | none |
| Rejected because | — | cap defeats the purpose | append-path sanctity | directory not on data path |

### 11.6 Cross-cutting considerations

- **Durability and recovery:** none on the data path. `head`/
  `last_append_at` are derived, best-effort telemetry — a directory
  restart loses nothing durable (the pin row is Postgres, already
  durable); a member restart resets `reportedHeads` to empty, so its
  first heartbeat after restart reports every currently-held namespace's
  FULL head as a "rise" (harmless: `RecordAppends`'s `a.head > p.head`
  guard is a no-op wherever the pin's stored head is already at or above
  it).
- **Replication and consistency:** none touched. The feed, marks, terms,
  and forks are exactly as before; `Appended` rides the same message as
  `Marks`/`Sizes` without changing what either means.
- **Compatibility:** additive throughout. New heartbeat fields
  (`omitempty`), new pin columns (`DEFAULT 0` / nullable), a new response
  field on find (`head` always present at 0, `last_append_at` `omitempty`),
  a new query parameter defaulting to today's behavior. An old member
  talking to a new directory sends no `appended` — its namespaces simply
  never get stamped, same as before this amendment. A new member talking
  to an old directory has its `appended` field silently ignored (unknown
  JSON field) — no error, no degradation elsewhere.
- **Security and tenancy:** no new credential, scope, or route. `?q=`'s
  D-A10 viewer narrowing and `?scope=`'s existing scope containment apply
  BEFORE `order` runs (a filter-then-order composition, same as
  limit/offset already worked in §10's amendment) — a namespace invisible
  to a caller stays invisible regardless of how recently it was appended
  to.
- **Operability:** `appended_overflow` on the wire is the one thing worth
  watching — a group whose overflow is persistently nonzero has more
  activity per beat than `AppendedCap` can carry, which is the operator's
  cue to consider raising it (a config knob, not a code change).
- **Performance and resources:** §11.12 below.

### 11.7 Rationale

The heartbeat already carries a per-namespace footprint summary capped by
size; the insight here is that "big" and "active" are different axes, and
conflating them (reusing the cap that answers "big") silently drops the
exact case the product asked for. Making activity its own, separately
capped channel keeps the existing cap's contract intact (nothing about
`Marks`/`Sizes`' footprint-ordering changes) while giving activity a
cap of its own that can be sized independently — 512 is eight times
`MarksCap`'s 64, cheap in bytes (§11.12), and generous enough that a
realistic beat's actual rise count rarely nears it.

The other structural choice — comparing against a baseline the MEMBER
keeps (`reportedHeads`), rather than a baseline the DIRECTORY derives from
its own previous heartbeat — mirrors RFC-0020 amendment §14's own finding
6 in spirit but inverts WHERE the compare happens: RFC-0020's rise
(OOM kills) is compared on the directory, against the ROW, because two
directory replicas must see the same answer regardless of which one a
report lands on. This amendment's rise (row counts) is compared on the MEMBER,
against its own map, because only the reporting member ever writes that
namespace's `Sizes.Rows` — there is no cross-replica race to guard
against on the compare itself, only on the WRITE (S5), which the
`a.head > p.head` guard already covers independently.

Assumptions that would change the answer: that most namespaces are quiet
most heartbeats (if every namespace rose every beat, `AppendedCap` would
need to scale with namespace count, which it does not today); that 512
namespaces' worth of `{name: int64}` pairs (§11.12) stays negligible
against the heartbeat's other content (`Sizes`, `Indexes`, `Resources`);
and that heartbeat-granularity is an acceptable precision for "recent
activity" (an exact-time requirement would need a different mechanism
entirely, probably an event stream, which is out of scope here).

### 11.8 Decision

Option A, by the request in §11.2; registered as
D15-11.

### 11.9 Design

#### 11.9.1 Shape — C0 → C4

**C0 — in one picture.** A member's own row counts, carried on the
heartbeat it already sends, become an activity signal namespace find can
sort by.

```mermaid
flowchart TB
  in["a namespace's head rises<br/>an ordinary append, nothing special"] --> mem["the member's next heartbeat<br/>reports the rise in appended"]
  mem --> dir["directory<br/>stamps head and last_append_at on the pin"]
  dir --> out["namespace find<br/>order=last_append sorts by it"]
```

Omits: the data path itself, unchanged; the settings pull, unaffected.

**C1 — context.** The actors are the member reporting its own state and
the caller of namespace find reading it back.

```mermaid
flowchart TB
  writer["a caller appending rows"] -->|"ordinary append"| member["member"]
  member -->|"heartbeat: appended, appended_overflow"| directory["directory"]
  directory --- postgres[("Postgres<br/>pin rows: head, last_append_at")]
  reader["console, SDK, a caller"] -->|"GET namespaces?q= or scope=&order=last_append"| directory
  directory -->|"head, last_append_at per row"| reader
```

Omits: the append's own response path and every other heartbeat field.

**C2 — containers.** The pieces this amendment touches.

```mermaid
flowchart TB
  subgraph member["member (node/)"]
    loops["loops.go buildHeartbeat<br/>appendedSince [new]"]
    nodestate["Node.reportedHeads [new]<br/>heartbeat-loop-only map"]
    loops --> nodestate
  end
  subgraph directory["directory (cluster/)"]
    api["api: POST instances/id/heartbeat [changed]<br/>GET namespaces q= / scope= [changed]"]
    store["postgres store<br/>RecordAppends [new]<br/>FindByName / FindByScope order [changed]"]
    api --> store
  end
  loops -->|"heartbeat"| api
```

Omits: the feed, the settings pull, the query service — none touched.

**C3 — components.** Inside `buildHeartbeat`.

```mermaid
flowchart TB
  sizing["the uncapped sizing pass<br/>NamespaceSize per namespace"] --> since["appendedSince<br/>compare against reportedHeads"]
  since --> rises["rises: head above the stored baseline"]
  since --> resets["a fallen head resets its baseline silently"]
  since --> forgets["a namespace no longer held is dropped"]
  rises --> sort["sort by rise size descending"]
  sort --> cap["cap at AppendedCap"]
  cap --> sent["Appended: sent, baseline advances"]
  cap --> overflow["AppendedOverflow: not sent, baseline unchanged"]
```

Omits: the capped-by-footprint `Marks`/`Sizes` loop, unchanged and
running in parallel over the same sizing pass.

**C4 — code.** The path from one append to one sorted find result.

```mermaid
sequenceDiagram
  participant W as writer
  participant M as member
  participant D as directory api
  participant P as postgres
  participant R as reader
  W->>M: append rows to a small namespace
  M->>M: buildHeartbeat: head rose above reportedHeads baseline
  M->>D: heartbeat appended small-ns to new head
  D->>P: HeartbeatInstance accepts the beat
  D->>P: RecordAppends nodeID appended ReceivedAt
  Note over P: head = GREATEST kept only where reported head is higher
  D-->>M: ack role term settings_version
  R->>D: GET namespaces q= order=last_append
  D->>P: SELECT ordered by last_append_at desc nulls last then namespace
  D-->>R: small namespace first head and last_append_at set
```

Omits: `Marks`/`Sizes`, the settings ack fields, and the viewer narrowing
that still applies before ordering.

#### 11.9.2 Data and formats

**Wire — heartbeat (`cluster.Heartbeat`):**

```json
{"appended": {"agent-session-9f2": 2, "agent-session-01a": 41},
 "appended_overflow": 0}
```

**Directory — schema:**

```sql
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS head BIGINT NOT NULL DEFAULT 0;
ALTER TABLE statefs_cluster_namespace_pin ADD COLUMN IF NOT EXISTS last_append_at TIMESTAMPTZ;
```

Review finding 3 (2026-09-14): the build's original schema also created
`idx_pin_tenant_last_append (tenant_id, last_append_at DESC NULLS LAST)`.
Dropped — see §11.12 for why and for the measured numbers this leaves
`order=last_append` with.

**Directory — the stamp**, one statement per heartbeat:

```sql
UPDATE statefs_cluster_namespace_pin p
   SET head = a.head,
       last_append_at = CASE WHEN a.head > p.head THEN $3 ELSE p.last_append_at END
  FROM unnest($1::text[], $2::bigint[]) AS a(ns, head)
 WHERE p.namespace = a.ns AND p.node_id = $4
   AND (a.head > p.head OR (a.head < p.head AND $5 = 'PRIMARY'))
```

Review finding 4 (2026-09-14) added the `$5` role parameter and the lower
branch — see §11.9.3's amended `RecordAppends` rule. Review finding 1
(2026-09-14) added a step before this statement: `$1`/`$2` are built from
the appended map SORTED by namespace, never straight off Go's own
(randomized) map iteration — see §11.9.4's amended concurrency note.

**Wire — namespace find** (`?q=` and `?scope=` both):

```json
{"count": 2, "namespaces": [
  {"namespace": "agent-session-9f2", "head": 2,
   "last_append_at": "2026-09-14T18:04:02Z", "…": "…"},
  {"namespace": "archive-2025", "head": 0, "…": "…"}
]}
```

`head` carries no `omitempty` (0 is a real, meaningful answer — "never
reported"); `last_append_at` is `omitempty` (absent, never `null`, for a
namespace that has never been stamped).

#### 11.9.3 Ports and contracts (normative)

- `cluster.Heartbeat` gains `Appended map[string]int64 json:"appended,omitempty"`
  and `AppendedOverflow int64 json:"appended_overflow,omitempty"`.
- `cluster.HeartbeatObservation` gains `ReceivedAt time.Time` — the exact
  stamp `HeartbeatInstance` already computes for `last_heartbeat`;
  `RecordAppends` MUST use this value, never a fresh read of the clock.
- `node.Node.buildHeartbeat` MUST build `Appended` from the SAME sizing
  pass that builds `Sizes` (no second `NamespaceSize` call), and MUST run
  `appendedSince` on the heartbeat loop's own goroutine only —
  `reportedHeads` carries no lock (documented on the field).
- `appendedSince` MUST NOT report a namespace whose head has not risen
  above `reportedHeads`'s stored value; MUST reset (never report) a
  namespace whose head fell below it; MUST forget a namespace no longer
  in the engine's own namespace LIST — never one merely missing from the
  sizing pass, since `buildHeartbeat` skips a namespace whose
  `NamespaceSize` read failed and a transient read failure is not a
  deletion (forgetting on that would re-report the namespace's whole head
  as a rise next beat, burning cap slots and inflating
  `appended_overflow`, the one number §11.6 asks operators to watch);
  MUST advance `reportedHeads` only for a namespace actually placed in
  the returned map (not one counted in `AppendedOverflow`); and MUST rank
  rises by OBSERVED MOVEMENT first — a namespace whose head rose since
  this member's own PREVIOUS SAMPLE (`sampledHeads`) outranks one that is
  merely standing above what was last SENT — then, within a tier, by how
  many beats the rise has gone unreported (`roseAtBeat`) DESCENDING, then
  by size DESCENDING, with ties broken by namespace.

  Amended by review finding 2 (2026-09-14) and its round-two correction:
  an empty `reportedHeads` after a restart makes every held namespace's
  FULL head look like a rise, and rise-size-only ordering let a one-time
  backlog of large, newly-discovered namespaces delay a small,
  continuously busy namespace by `N/AppendedCap` beats every time
  (measured: 5,000 idle namespaces plus one small busy session, first
  reported on beat 10). The first correction tiered on "already reported
  before" and did NOT fix it: after a real restart that map is empty, so
  every namespace is a first sighting and the tier says nothing — and it
  introduced the opposite starvation, since while more than `AppendedCap`
  known namespaces rise every beat a namespace never reported before
  never won a slot at all (measured: unreported after 60 beats behind 600
  busy ones). Ranking on what the member itself OBSERVED fixes both: a
  restart's first beat has no previous sample, so it is a pure backlog
  drain ordered by size, and from the second beat genuine activity is the
  only moving namespace and leads the beat whatever the backlog behind it
  (measured: reported on beat 2). Ageing inside a tier is what removes
  the starvation — a rise that keeps losing climbs to the front of its
  tier (measured: a new namespace behind 600 continuously busy ones is
  reported on beat 3). Which namespaces win the last cap slots still
  never depends on map iteration order (the original property), and now
  depends on neither the size of the restart backlog nor how many
  namespaces are busy. Low note (c) of the round-two re-read, worth
  stating plainly rather than leaving for someone to measure: the
  reserved drain slots go to the oldest waiting rises and, within one
  age, by rise SIZE, so a SMALL append made just before a restart — on a
  namespace that then goes quiet — drains LAST. Measured: beat 10 on an
  idle member, beat 62 (about two minutes at a 2s interval) behind 600
  continuously busy namespaces. It is bounded and never lost, but it is
  not prompt, and the shape that produces it is a member restarting with
  a large held set, which `appended_overflow` already reports.
- `postgres.Store.RecordAppends(ctx, nodeID string, role cluster.Role, appended map[string]int64, at time.Time) error`
  MUST no-op on an empty map; MUST touch only pins whose `node_id` is
  `nodeID`; MUST advance `head`/`last_append_at` together only where the
  reported head exceeds the pin's stored head (I-3). Amended by review
  finding 4 (2026-09-14): a report whose head is BELOW the stored one is
  no longer always a no-op — when `role` is the reporting instance's
  current PRIMARY (the heartbeat ack's own role — no second lookup),
  `head` is lowered to the reported value WITHOUT touching
  `last_append_at` (a lowering corrects a stale high-water mark left by a
  repin to a lower-headed node, or a fork-truncating failover's new
  primary; it is not itself an append). A REPLICA's lower report MUST
  remain a no-op — a replica may legitimately lag the primary
  mid-catch-up, and that lag must never be read as the primary's own
  truncation. Known and accepted (review round two, 2026-09-14): a
  PRIMARY's beat delayed behind a replica's newer report lowers `head`,
  and the next beat raises it again and stamps `last_append_at` — at most
  one beat of flap, and only while the namespace is genuinely active. The
  alternative (a term or sequence fence on the lowering) buys a
  correctness margin the activity signal does not need: it is telemetry,
  the flap is bounded by one heartbeat interval, and no reader acts on a
  single beat's value. Amended by review finding 1 (2026-09-14): the `names`/`heads`
  arrays passed to the UPDATE below MUST be built from `appended` SORTED
  by namespace, never from raw map iteration — see §11.9.4.
- `cluster/pkg/api.handleInstanceHeartbeat` MUST call `RecordAppends` only
  after `HeartbeatInstance` itself accepts the heartbeat (I-4), using
  `observed.ReceivedAt` and the heartbeat ack's own `Role` (review finding
  4 — the role `RecordAppends` needs to decide a lowering is exactly what
  the SAME `HeartbeatInstance` call already answered); a `RecordAppends`
  error MUST be logged and MUST NOT fail the heartbeat (best effort —
  telemetry, not the durability path, the same posture RFC-0020's own
  resource-event handling takes).
- `postgres.Store.Repin` (operator recovery / D4-11 promotion follow-up)
  MUST set a moved namespace's `head` to NULL and MUST leave
  `last_append_at` untouched — amended by review finding 4 (2026-09-14)
  and its round-two correction: without a reset, a repin to a node whose
  own head is lower than the pin's stale high-water mark would leave
  `RecordAppends`'s `a.head > p.head` guard refusing every report until
  real activity climbed back past it, hiding the new owner's activity
  indefinitely; but resetting to 0, as the first correction did, makes
  the new owner's first report a rise FROM ZERO, so a namespace idle for
  months reads as "active now" at the instant of an operator repin. NULL
  is the third state both rules need — "head unknown" — and
  `RecordAppends` MUST adopt the first PRIMARY report against a NULL head
  at whatever value it carries WITHOUT stamping `last_append_at`, and MUST
  ignore a REPLICA's report while the head is NULL (low note (a) of the
  round-two re-read: a replica of the new group can report first while
  still catching up, and adopting its lagging head would put the pin below
  the live truth — the primary's next report would then read as a rise and
  stamp "now" for rows that predate the move). Until the primary reports,
  the head stays unknown, which is the honest answer. A fresh
  pin still starts at 0, never NULL, so a genuinely new namespace's first
  append is still stamped as the activity it is. On the wire an unknown
  head carries NO `head` key at all (low note (b) of the round-two
  re-read): `head: 0` means "never reported a rise", a number means the
  reported head, and the absent key means "unknown, since a repin".
  Reading `head: 0` beside an old `last_append_at` would otherwise say a
  namespace with real history is empty.
- `postgres.NamespaceMeta` gains `Head *int64 json:"head,omitempty"` and
  `LastAppendAt *time.Time json:"last_append_at,omitempty"`; every scan of
  the struct (`pinColumns`, `FindByName`'s own explicit column list) MUST
  read both.
- `FindByName`/`FindByScope` gain an `order string` parameter: `""` keeps
  each store's historic ordering (`pinned_at DESC`); `"last_append"`
  orders by `last_append_at DESC NULLS LAST, namespace`. Any other value
  is the API layer's job to refuse (400) BEFORE either store method runs
  — neither store method itself validates `order`, the same division of
  labor `SetDurability`'s mode validation does not repeat itself.
- `findOrderFromQuery` (`cluster/pkg/api/namespaces.go`) is the ONE place
  that reads and validates `?order=` for both `handleNamespaceFind`'s
  `?scope=` path and `findByName`'s `?q=` path — a value other than `""`
  or `"last_append"` answers 400 naming both accepted values.
- The D-A10 viewer narrowing (`?q=`) and the scope containment filter
  (`?scope=`) apply BEFORE `order` — ordering never widens or narrows what
  a caller may see, only the sequence of what it already could.

#### 11.9.4 State and concurrency

- `Node.reportedHeads` is written and read ONLY by the heartbeat loop's
  goroutine (`heartbeatLoop` -> `buildHeartbeat` -> `appendedSince`,
  `node/loops.go`) — no lock, the same single-goroutine invariant
  `settingsReport`'s own fields already rely on for a different piece of
  member state.
- `RecordAppends`'s guard (`a.head > p.head`) is the whole concurrency
  story on the directory side for a RISE: two heartbeats for the same
  namespace (a retry, or two directory replicas) commute to the same
  final row regardless of arrival order, because a lower-or-equal report
  from a non-PRIMARY is unconditionally a no-op. Review finding 4
  (2026-09-14) adds one more commuting case: a PRIMARY's lower report
  also commutes — whichever of a rise or a primary's lowering lands last
  wins the row, and applying either twice is idempotent (the WHERE clause
  is false the second time either way).
- Lock order: nothing new. `RecordAppends` takes no row lock beyond the
  UPDATE's own (no `bumpGroupAndSetPin`-style CTE, because this is not a
  settings write and bumps no group version). Review finding 1
  (2026-09-14): the UPDATE's nested-loop plan takes each `unnest()` row's
  pin lock in ARRAY order, so two callers reporting the SAME set of risen
  namespaces (a group's primary and its replicas heartbeating together)
  who built `names`/`heads` off Go's own randomized map iteration could
  lock the same rows in different orders and deadlock each other —
  measured on a real rig: 6 writers x 100 rounds x 512 entries produced
  597 deadlocks in 600 calls; a deadlocked call is not merely slow, it
  stalls that heartbeat's ack for the deadlock timeout and loses the
  beat's stamps for good, since `node.reportedHeads` has already advanced
  and the member never re-sends them. `RecordAppends` now sorts the
  appended pairs by namespace before building `names`/`heads`, giving
  every caller the SAME lock order regardless of map iteration — measured
  0 deadlocks across the same shape.

### 11.10 Test plan

- **Oracles (`node/`, `appended_test.go`):**
  `TestAppendedSince_RisesReported`, `TestAppendedSince_UnchangedNotReported`,
  `TestAppendedSince_CapAndOverflowCarriesToNextBeat`,
  `TestAppendedSince_RecreateResetsBaseline`,
  `TestAppendedSince_DeletedForgotten` — each named for the invariant or
  scenario in §11.4 it proves, driven through `buildHeartbeat` against a
  real (temp-dir) engine, appending real rows. Two more call
  `appendedSince` directly, for the two states a real engine cannot be
  made to show on demand: `TestAppendedSince_SizingFailureKeepsBaseline`
  (held but unsized — a failed `NamespaceSize` read must not forget the
  baseline) and `TestAppendedSince_TieBreakIsDeterministic` (two equal
  rises competing for one cap slot resolve by name, the same way every
  run). Review finding 2 (2026-09-14, round two) adds two
  that pre-seed NOTHING, because a restarted process never has a seeded
  map: `TestAppendedSince_RestartBacklogNeverDelaysRealActivity` (5,000
  idle namespaces plus one busy one, from a cold start — beat 1 drains
  the backlog by size, beat 2 reports the busy namespace, which is the
  only one that MOVED) and `TestAppendedSince_NewNamespaceNeverStarves`
  (a namespace first seen behind 600 continuously busy ones is reported
  within a few beats, because ageing lifts it inside its tier).
- **Oracles (`cluster/pkg/postgres`, `appended_test.go`):**
  `TestRecordAppends_StampsOnRise`, `TestRecordAppends_IgnoresEqualOrLower`,
  `TestRecordAppends_IgnoresOtherNode`, `TestRecordAppends_IdempotentOnRepeat`,
  `TestFindByName_OrderLastAppend` (composes with the D-A10 viewer
  narrowing — a stranger's namespace, even the most recently stamped of
  all, stays excluded from a narrowed viewer's ordered result),
  `TestFindByScope_OrderLastAppend`. Against the compose Postgres
  (`TEST_PG_DSN`, 127.0.0.1:5566), skipping without it. The 2026-09-14
  review adds five more, against the same database: finding 1's
  `TestRecordAppends_ConcurrentSameNamespacesNoDeadlock` (several
  goroutines report the same 220+ namespaces concurrently through many
  rounds of rising heads — reliably reproduces `pq: deadlock detected`
  without the sorted-array fix, in well under a second with it); finding
  4's `TestRepin_ClearsHead`, `TestRecordAppends_PrimaryLowersStaleHead`,
  `TestRecordAppends_ReplicaCannotLowerStaleHead`, and
  `TestRecordAppends_RiseAfterLoweringStampsAgain`; and finding 5's
  `TestNamespaceMeta_LastAppendAtWireShape`, which marshals `NamespaceMeta`
  directly and asserts against the raw JSON bytes (a never-stamped
  namespace carries no `last_append_at` key at all; a stamped one carries
  an RFC3339 string) — the prior oracles all decode into a typed
  `*time.Time` field, which cannot tell "absent" apart from "present and
  null." Round two of the review adds
  `TestNamespaceMeta_LastAppendAtReadBackIsUTC`, which writes a stamp from
  a non-UTC zone and reads it BACK through Postgres: the wire-shape test
  marshals a struct built in Go, so it never exercises `scanPin`'s
  normalisation, and lib/pq scans a `TIMESTAMPTZ` in the session's own
  location. `TestRepin_ClearsHead` likewise grows the adoption case — the
  first report after a repin lands its head with no stamp, and the rise
  after THAT stamps.
- **Oracles (`cluster/pkg/api`, `appended_test.go`):**
  `TestFindByName_OrderLastAppend`, `TestFindByName_OrderBogusIs400`,
  `TestFindByScope_OrderLastAppend` (both the ordering and its own 400),
  `TestInstanceHeartbeat_RecordsAppends` (the call happens with the right
  `nodeID`/map/`ReceivedAt` on an accepted heartbeat, never on a rejected
  one, and a `RecordAppends` failure never fails the ack).
- **Drill:** a kind drill (the smoke script is not in this repository):
  five 2,000-row namespaces and one 1-row namespace share a scope tag;
  after the first heartbeat pass stamps every namespace's head, one more
  row lands on the small namespace alone; within three heartbeats it
  sorts first under `order=last_append` on BOTH `?q=` (through the
  operator's `?tenant=` path and a tenant bearer, asserted to agree) and
  `?scope=`, with `head=2` and no other namespace stamped later. The
  tenant and all six namespaces are torn down through `atexit`, so a
  failing oracle leaves the rig as clean as a passing one; `KEEP=1` keeps
  them for inspection. What the rig does NOT prove is the `MarksCap`
  bypass — six namespaces is far under the cap of 64, so the small one
  would appear in this rig's `Marks`/`Sizes` too; that `Appended` rides
  the uncapped sizing pass is the `node/` oracles' claim, not the drill's.
- **Gate:** none — not a phase exit. Closes the "no activity signal on
  find" gap §11.2 names.

### 11.11 Delivery

1. Wire: `cluster.Heartbeat.Appended`/`AppendedOverflow`,
   `cluster.HeartbeatObservation.ReceivedAt`. Oracle: compiles; exercised
   by every test below.
2. Member: `node.Node.reportedHeads`, `Config.AppendedCap` (default 512),
   `buildHeartbeat`/`appendedSince` (`node/loops.go`). Oracle: the `node/`
   test file.
3. Store: the two pin columns and the index (`schema.sql`), `RecordAppends`
   (`cluster/pkg/postgres/scopes.go`), `HeartbeatInstance` returning
   `ReceivedAt` (`instances.go`). Oracle: the `cluster/pkg/postgres` test
   file.
4. Find: `NamespaceMeta.Head`/`LastAppendAt`, `pinColumns` and every scan
   site, `FindByName`/`FindByScope`'s `order` parameter
   (`namespaceFindOrderBy`). Oracle: the same `cluster/pkg/postgres` file.
5. API: `InstanceStore.RecordAppends`, `handleInstanceHeartbeat`'s call,
   `ScopeStore.FindByScope`/`IdentityStore.FindByName`'s `order`,
   `findOrderFromQuery`, `handleNamespaceFind`/`findByName` wiring.
   Oracle: the `cluster/pkg/api` test file.
6. Kind: rebuild the images from the branch, roll, run the last-append
   drill alongside the existing index and settings-pull smokes.
7. Register: the decision record (D15-11, the P15 status line, the RFC
   table row), the glossary entry "last append", this section.

### 11.12 Consequences

- Wire bytes: `AppendedCap` namespaces of `{"<namespace>": <head>}` at
  roughly 40 bytes apiece (a realistic namespace id plus the JSON
  punctuation and an int64) is about 20 KB at the cap, worst case, once
  per heartbeat interval per member — comparable to `Sizes`/`Indexes`'s
  own worst case at the same cap, and small next to a 2s interval's
  ordinary HTTP overhead.
- Directory cost: one additional `UPDATE ... FROM unnest(...)` per
  heartbeat (a no-op statement when `Appended` is empty, which most beats
  from a quiet member will be) — one statement regardless of how many
  namespaces it touches, not one per namespace.
- **Review finding 3 (2026-09-14), superseding the two bullets this
  replaces below the line:** the build shipped with
  `idx_pin_tenant_last_append (tenant_id, last_append_at DESC NULLS
  LAST)`. Measured on a real rig: 21,925 stamp UPDATEs, 0 of them HOT —
  the index made EVERY stamp rewrite all five of the pin's indexes (this
  table's PK, `idx_pin_node`, `idx_pin_scope`'s GIN, and
  `idx_pin_tenant_display`, on top of this one), for an order neither
  find path actually got to use: `EXPLAIN` on `?q=` showed it using only
  the `(tenant_id)` prefix and still sorting the result — the planner
  never trusted the `last_append_at DESC NULLS LAST` ordering enough to
  skip the sort — and `?scope=`'s containment search has no tenant
  predicate, so it never touched a tenant-keyed index at all (§11.12's
  own last bullet, below, already said as much for `?scope=`). Dropped —
  `DROP INDEX IF EXISTS`, so an already-migrated database loses it too.
  With no indexed column changing on a stamp, the UPDATE is now
  HOT-eligible (Postgres can update the row in its own page without
  touching any index at all, given free space on the page — the ordinary
  HOT condition, not something this amendment guarantees on its own).
  `order=last_append` is served by a plain sort over the (already
  tenant- or scope-narrowed) result set instead; measured on 300k pins:
  6ms for one agent's own scope, 28ms for a broad scope, 29ms for `?q=`,
  and 22ms for `?q=` at `offset=5000` — all well inside the read surface's
  existing latency budget, and all cheaper than the non-HOT rewrite cost
  the index was imposing on every stamp.
- A namespace's `head` is now a SEPARATE fact from `sizes[ns].Rows` on
  the owning member's own most recent heartbeat — the two will usually
  agree but the pin's `head` can lag by up to `AppendedCap`'s overflow
  window (S2) under a very large simultaneous burst. Never wrong,
  sometimes stale by a beat or two.
- `?q=`'s `limit`/`offset` paging is unchanged, but under
  `order=last_append` the sort key MOVES between pages: a namespace
  stamped by a heartbeat that lands mid-pagination can migrate from page
  two to page one, so a client walking every page may see it twice or not
  at all. That is inherent to offset paging over a live-updating key, not
  new to this amendment (`pinned_at` was simply static enough never to
  show it); a client that needs a stable walk should page with
  `order` absent. §11.13 Q3's `?since=` would be the cursor answer if one
  is ever asked for.
- (Superseded by review finding 3 above: there is no longer a
  `last_append_at`-keyed index at all — `order=last_append` is a sort on
  both `?q=` and `?scope=` now, not an index scan on either.)

### 11.13 Open questions

- **Q1.** S3's asymmetry: a recreated namespace's `head`/`last_append_at`
  survive a delete+rebirth under the same name (the pin row is not
  torn down and recreated the way `reportedHeads` is). Verdict: leave as
  is — an unpin/repin (the actual mechanism a "recreate" is, since
  `DELETE /admin/namespace/{ns}` unpins) already resets scope, cordon,
  durability and indexes to nothing (RFC-0018 §10.13 Q3's own
  "deletion is not reconciled" note), so `head` following the SAME rule
  (only a genuine higher rise moves it — or, since review finding 4
  amended `Repin` itself, is set to NULL — "unknown" — by the move) is consistent with
  how every other pin field already behaves across a rebirth, not a new
  inconsistency this amendment introduces.
- **Q2.** Should `AppendedCap` scale with a group's total namespace count
  the way nothing here currently does? No evidence yet that 512 is too
  small at the sizes RFC-0016 §1 names; revisit if `appended_overflow`
  is observed nonzero in a deployment (§11.6, Operability).
- **Q3.** A delta pull analog for find (RFC-0018 §10.13 Q1 asked the same
  question for settings): `?since=<last_append_at>` on find, answering
  only namespaces stamped after it. No client has asked for it; the
  console's "last activity" column (mentioned as optional in the request)
  is the only named consumer so far and a full list re-sorted by
  `order=last_append` is enough for it.
- **Q4.** Precision beyond heartbeat-granularity (an exact per-append
  timestamp) is explicitly out of scope (§11.3) — noted here so it is not
  re-asked as a defect. An exact-time need would be a different feature
  (an event stream), not a refinement of this one.

## 12. Amendment — idle close of index stores (2026-09-20)

**Status: built** (`Config.IndexIdleClose`, default 10 minutes, in
`pkg/engine/config.go`).

### 12.1 Summary

Every namespace with a declared index opens a Pebble store on first touch
(`pkg/engine/index.go`, `maintainerFor` before this amendment and
`acquireOpenIndex` after it) and, until this amendment, never
closed it again short of a declaration change, a delete, or a truncate.
This adds a background janitor that closes a store nobody has used in
`Config.IndexIdleClose`, freeing its Pebble memtable, goroutines, and open
files; a later append or lookup reopens it and replays from its mark,
exactly as the first open after a restart does. The namespace HANDLE
itself — memtable, WAL descriptor, replication floor — is deliberately
**not** touched: it is the other half of the internal gap list's
Operability row, and it stays open by design (§12.4).

### 12.2 The measured cost

Per namespace, one member, 2026-09-20 (`pkg/engine/index_idle_budget_test.go`,
this test's own `-v` output, darwin/arm64):

| shape | heap | goroutines | fds |
|---|---:|---:|---:|
| no index | ~6,150 bytes | 0 | ~1 |
| one hash | ~274,500 bytes | 23 | 9 |
| one btree | ~274,000 bytes | 23 | 9 |
| one vector | ~274,200 bytes | 23 | 9 |
| three (hash+btree+vector) | ~276,000 bytes | 25 | 9 |

A namespace with one index costs about the same as one with three: the
cost is almost entirely the ONE Pebble store a namespace opens, shared by
every index declared on it (`_store` under `<namespace>/index/`), not the
indexes themselves. At 10,000 indexed namespaces this is roughly 2.6 GiB
of heap, 230,000 goroutines, and 90,000 open files, held for the member's
whole life regardless of how many of those namespaces anyone has touched
recently — the number this change measures and bounds.

**Reading the fd column** (the one number two measurements of this change
disagreed on, 8 against 9): the 9 above is what an indexed namespace holds
in total, and **8 of them are the index store**. The ninth is the
namespace's own open WAL segment, which the "no index" row shows a plain
namespace paying too — so "8 fds per index store" and "9 fds per indexed
namespace" are the same measurement counted from different baselines. The
one this amendment frees is the 8; after an idle close an indexed
namespace falls back to the plain namespace's 1, which
`TestIndexIdleCloseResourceBudget` asserts directly against the plain
ceiling rather than against a number written down here.

### 12.2.1 What a reopen costs — the operator-visible side of the default

Freeing the store is not free to take back. Measured 2026-09-20 on
darwin/arm64 (Apple M3 Max, APFS), over 300 appends each preceded by a
close, against the same append with the store already open
(`BenchmarkIndexAppendAfterIdleClose` / `BenchmarkIndexAppendSteadyState`
in `pkg/engine/index_idle_budget_test.go`):

| | p50 | p99 |
|---|---:|---:|
| append after an idle close | ~45 ms | ~69 ms |
| append, store already open | ~4.7 ms | ~9.4 ms |

So **the first append or read of a namespace after its store was idle-closed
pays roughly 30–45 ms extra**. A one-off measurement beside those
benchmarks (not committed; same machine, 100 samples of the close and the
reopen timed separately) split it as ~10 ms for the janitor's close and
~30 ms p50 for the reopen at 10 rows against ~34 ms p50 at 2,000 rows —
near-identical, which says the cost is the **Pebble open**, several
fsyncs, and not the replay: a clean close leaves the mark current, so
there is almost nothing to replay. A namespace far behind its mark (a
store left by a kill rather than a close) would add replay on top.

Two consequences an operator should know before tuning the default down:

- The reopen happens **inside the append, under the namespace write
  lock** (the tap runs under it, `pkg/engine/append.go` /
  `wal_engine.go`), so a burst of appends to a just-closed namespace
  queues behind ONE reopen and the rest are ordinary appends. A read
  (`IndexOf`) pays the same reopen without holding that lock.
- The janitor's own close holds the namespace's use lock for its ~10 ms,
  so an append or lookup that arrives exactly then waits for it rather
  than failing (§12.3).

At the 10-minute default this is a few tens of milliseconds on the first
request after ten idle minutes, which is the trade the default is chosen
for. A TTL of seconds would put it on the ordinary path.

### 12.3 The mechanism, and the invariant it holds

**The invariant:** a close must never make an in-flight append fail or
lose its index update, and must never make an in-flight lookup, range, or
search return a wrong or empty answer or a "closed store" error.

**What excluded a close from a concurrent use before this amendment:**
`closeIndexes` (the one function every closer — `SetIndexes`,
`DeleteNamespace`, truncate — calls) ran under the namespace's write lock,
and every tap call (`Validate`/`OnAppend`) ran under the same lock, so a
declaration change or a delete could never race an append. But
`Engine.IndexOf` never took that lock, and its caller (a `Lookup`,
`Range`, or `Nearest` call in `node/cmd/statefs-member/index_routes.go`)
runs AFTER `IndexOf` returns — so a declaration change or a delete could
already race a read in progress, closing the Pebble store while a caller
still held a live `index.Index` pointing at it. This was a latent bug
before this amendment (rare: only a declaration change or a delete could
trigger it), and the idle janitor would have turned it into a routine one
by making closes frequent.

**The fix — `openIndex.useLock`, a `sync.RWMutex` per namespace's registry
entry (`pkg/engine/index.go`):** every USE holds the read side for its
duration — the tap, through `acquireOpenIndex`/`acquireIfOpen`, and a
caller holding the `index.Index` `IndexOf` handed it, released by a
`release func()` `IndexOf` now returns alongside it. Every CLOSE takes the
write side first: `closeIndexes` (used by every existing closer, plus a
worker's own failure) blocks for it — those closes must happen, not
merely happen eventually — while the janitor `TryLock`s and skips a busy
namespace, since it has its own schedule and nowhere else to be.

`IndexOf`'s signature changed to `(index.Index, func(), error)` to carry
this — the release is what keeps a close from running while a caller's
`Lookup`/`Range`/`Nearest` call, which happens after `IndexOf` returns, is
still reading. Every call site changed with it: the three
`node/cmd/statefs-member/index_routes.go` handlers, the engine's own
tests, `demos/index-bench`.

**A close keeps its registry entry until `Close()` has finished
(`closeEntryLocked`).** The lock alone is not enough. A namespace's index
directory carries a **Pebble directory lock**, released at the very end of
`Close`, and the next acquirer opens that directory the instant the
registry says nothing is open — so a close that removed its entry FIRST
and closed afterwards left a window, as wide as a flush and a close
(~10 ms, §12.2.1), in which an append or a lookup tried to open a second
Pebble store on the same directory and got
`lock held by current process`. A lookup answers that as a 500; an append
swallows it (the tap is skipped and the row waits for the next open's
replay). Both close and janitor therefore hold the write side ACROSS
`Close` and delete the entry only after it returns: a racing acquirer
blocks on the read side, sees `closed`, looks again, and finds either
nothing (and opens cleanly) or a fresh entry.
`TestIndexIdleCloseNeverFailsAConcurrentReopen` is the regression test;
it reproduced the fault dozens of times per second before the fix.

**`SetIndexes` holds `openMu` across its own close-and-reopen.** A
declaration change closes the store and opens a new one in its place, and
the namespace write lock it holds does not exclude a READ, which takes no
namespace lock — so a lookup's first touch could land between the two and
both opens would fail on the same directory lock. This was a latent bug
before this amendment, on the same footing as the read-vs-close one above;
`openMu` (the lock `openMaintainerLocked` already takes to open) held
across the pair makes it atomic against that touch.
`TestSetIndexesNeverFailsAConcurrentOpen` is its regression test.

**Lock order.** Only two orders exist, and neither closes a cycle:

    namespace write lock → openMu → (open/replay: takes no further lock)
    namespace write lock / seal lock → useLock

`openMu` and `useLock` are never held at the same time by the same
goroutine in the other order: `acquireOpenIndex` calls
`openMaintainerLocked` only when it holds no `useLock`, and
`openMaintainerLocked` installs a fresh entry without locking it. The
index replay that runs under `openMu` reads rows through `readRows`, which
takes no namespace lock (it resolves a view), which is also why the tap
may open a store while holding the namespace write lock at all. The
janitor takes `useLock` only with `TryLock` and holds nothing else, so it
can never be the one waiting in a cycle. `compactGate`, `sealMu`,
`viewMu` and `closeMu` are never taken under `useLock` or `openMu`.

**Why the append tap needed no further protection:** with the lock held
across the whole use, no close can run concurrently with an `OnAppend`, so
the `index.ErrClosed` tolerance `indexOnAppend`/`indexOnSeal` already
carried (D15-4) is now a backstop rather than the mechanism. It still
earns its place: the tap also skips when the OPEN itself fails, and the
repair for both is the same — the row is durable before the tap runs, so
the next touch's replay from the last committed mark picks it up. Only
`indexValidate`, whose error DOES propagate up and refuse the append,
could have turned a routine idle close into a spurious write failure;
`acquireOpenIndex` closes that gap too, uniformly, so the invariant is one
sentence to state rather than three different arguments for three call
sites.

**Why an append can never lose its index update to a racing close:** an
append is itself a use — `indexOnAppend` calls `acquireOpenIndex`, which
reopens a closed/absent store before offering it anything, exactly as a
restart's first touch does. The row is already durable in the WAL/parquet
before the tap runs (D15-3), so if this exact call loses the race with a
close (answers `ErrClosed`), the update is deferred, not lost: the next
touch's recovery replay starts from the last committed mark and picks the
row back up.

### 12.4 What is NOT done, and why

The namespace handle (`nsHandle`: memtable, WAL descriptor) is not
unloaded. It buys about 0.3 KiB, and it is where the namespace's
**replication floor** and **retained WAL segments** live
(`Engine.SetReplicationFloor`/`ReplicationFloor`,
`pkg/engine/replica_retention.go`) — unloading it would have to answer
what happens to a floor a still-registered replica depends on and how the
next touch re-establishes it without a follower reading
`ErrBelowWatermark` and demanding a bootstrap, for a return of 0.3 KiB per
namespace. That trade was never worth designing for; the entire measured
cost (262 KiB+, 23+ goroutines, 8+ fds) was the index store, which this
amendment closes.

### 12.5 Decision

Registered as
D15-12.

### 12.6 Test plan

- `pkg/engine/index_idle_budget_test.go`
  (`TestIndexIdleCloseResourceBudget`) — the standing regression
  budget: per-namespace heap/goroutines/fds for no-index, hash, btree,
  vector, and three-together, ceilinged at roughly 2x measured; then a
  short `IndexIdleClose`, a wait for the janitor, and an assertion that
  the indexed namespaces' cost falls to the plain ceiling and
  `index_stores_open` reaches 0, followed by one touch reopening exactly
  one store with a correct answer.
- `pkg/engine/index_idle_budget_test.go` also carries
  `TestIndexJanitorLifecycle` (a negative TTL starts no goroutine; `Close`
  stops AND joins the janitor, and leaves no goroutine behind) and the two
  reopen-cost benchmarks of §12.2.1, which CI does not run.
- `pkg/engine/index_idle_hammer_test.go` (`-race`):
  `TestIndexIdleCloseHammer` — several goroutines appending and looking up
  on a handful of indexed namespaces while the janitor closes them over
  and over across alternating burst/quiet windows; asserts no error from
  any append or lookup, every lookup's answer correct for the rows
  acknowledged before it started, and the final index contents match the
  rows. Beside it, three tests that drive `closeIdleIndexes` — the body of
  one janitor tick — in a tight loop, because the janitor's own wake
  period is floored at a second and can never land inside a
  close-and-reopen: `TestIndexIdleCloseNeverFailsAConcurrentReopen` (no
  append or lookup fails, and every acknowledged row is findable
  afterwards), `TestSetIndexesNeverFailsAConcurrentOpen`, and
  `TestIndexReportersSurviveAnIdleClose` (§12.7 Q2).
- `node/index_idle_replica_test.go`
  (`TestReplicaIndexIdleCloseAndReopen`) — an indexed namespace
  replicated to a follower, both members' stores idle-closed, and a new
  append reaching the follower whose index reopens and answers correctly.
- `node/cmd/statefs-member/index_idle_close_test.go` — `INDEX_IDLE_CLOSE`
  env-parsing, in the same shape as `FEED_IDLE_EVICT`'s own test.

### 12.7 Open questions

- **Q1.** The engine-side namespace-handle unload this amendment
  deliberately leaves undone (§12.4) stays open on the internal roadmap
  and the internal gap list's Operability row —
  no new design is proposed here beyond recording why it was not worth
  one at this cost.
- **Q2 — closed, not open.** `IndexStoreMetrics` and `IndexStates` do not
  take `useLock` and do not count as a use, matching their existing
  "diagnostic, already-open only, never opens" contract — deliberately: a
  heartbeat asks `IndexStates` for EVERY namespace every couple of
  seconds, so taking the lock would make a heartbeat wait on a close, and
  stamping a use would keep every open store's idle clock running and the
  janitor would never find anything to close. That means both may read a
  Maintainer a close has just finished with, which is safe for what they
  read: `States` answers from each index's own atomic mark over a map
  written once at `Open` and never mutated after, and `StoreMetrics` from
  Pebble's own `DB.Metrics()`, which is guarded by Pebble's mutex and
  answers stale counters after a close rather than panicking (checked
  directly on pebble v2.1.7, and under `-race` in
  `TestIndexReportersSurviveAnIdleClose`, which runs both against a store
  being closed and reopened continuously).
