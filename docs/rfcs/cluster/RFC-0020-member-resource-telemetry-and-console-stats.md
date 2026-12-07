# RFC-0020 — Member resource telemetry and the console's resource view

- **Decision:** Adopted 2026-09-13.
- **Build:** ✅ RELEASED in **v0.5.23** (2026-09-14) — both the original
  build (all seven slices of §10, merged as the change) and §14's amendment
  (pressure, throttling, steal, network, memory events, garbage
  collection, disk in-flight; the change: seven new readers in
  `pkg/resources`, eight new series on the existing sampler and history
  endpoint, memory events on the heartbeat handler through
  `cluster/pkg/api/resourceevents.go`, three member-table columns, one
  drawer tile pair, two connectivity charts and two roll-up tiles in
  `ui/`, and oracles D and E in the resource smoke test, which is not in
  this repository), drilled
  on kind at the v0.5.23 gate (`make smoke-resources-kind`, six oracles,
  on a rig whose members carry real cgroup limits from
  `deploy/charts/statefs/values-kind.yaml`).
  ✅ §15's amendment (network queues, drops, retransmits, connections) is
  RELEASED in **v0.5.24** (2026-09-14; the change merged as `55baade0`, the
  tag is the merge): five new readers in `pkg/resources` (`netstat.go`,
  `sockstat.go`, `tcpqueues.go`, `softnet.go`, and `network.go`
  extended), twenty-six new block fields, eight new series for
  twenty-three, a fifth `scopes` word (`pod`) that `network_bytes_s` moves
  onto, five member-table columns, one drawer tile, three connectivity
  charts and three roll-up tiles in `ui/`, and oracles F and G (reported
  as 7 and 8) in the resource smoke test. Reviewed on a real 6.12
  kernel in a second review (eight findings, then a re-read, then approval
  at `57e7c7f9`); the rules below carry the review's corrections inline.
  Drilled on kind (resource smoke 8 oracles) and read on an eight-member
  deployment: the history endpoint serves twenty-three metrics with
  twenty-three scopes, every one carrying points for all eight members.
- **Series:** cluster
- **Depends on:** D4-1
  (the heartbeat's capped per-namespace detail),
  D15-10
  (the settings pull and its heartbeat ack), P13
  (the telemetry Sink port and the in-memory adapter),
  [RFC-0019 §13](RFC-0019-applications-and-application-keys.md) (machines as
  cluster seats — why this adds no new static token)
- **Supersedes:** §1 (statistics) of an earlier internal console-metering
  design note, whose §2 shipped 2026-07-25 and whose §3 remains future
- **Decisions:** D-R1, D-R2, D-R3, D-R4, D-R5; D-R6, D-R7, D-R8, D-R9,
  D-R10 (§14, 2026-09-14); D-R11, D-R12, D-R13, D-R14 (§15, 2026-09-14)
- **Related:** [RFC-0018 §10](RFC-0018-index-read-surface-and-query-path.md)
  (the heartbeat shape this extends), [cluster/ARCHITECTURE-C4](../../cluster/ARCHITECTURE-C4.md)

## Summary

A member samples its own process and host resources — CPU, memory against
the cgroup limit, the data directory's disk, read and write bytes, and the
engine's fsync latency — on its own goroutine, and carries the last
published sample as an additive `resources` block on the heartbeat it
already sends every two seconds. The directory stores it beside the sizes
and marks it already stores, the existing telemetry sampler turns four
ratios into series on the history endpoint the console already polls, and
the console gains per-member CPU, memory and IO sparklines, a disk meter,
and a group roll-up. It wins over a Prometheus endpoint the operator
scrapes because statefs must show its own numbers on a bare rig with no
second system to run, and over a directory-side pull because that would
put the directory on a per-refresh call to every member. The cost is one
more block on a message that already carries far more than it, one
goroutine per member, and a promise that is load-bearing for everything
here: nothing about telemetry ever touches the append path or delays a
heartbeat.

**Amended 2026-09-14 (§14).** The same block, the same heartbeat and the
same sampler carry seven more groups of readings, because CPU percent alone
lies on Kubernetes: CPU throttling and pressure stall information, host-wide
steal time, network bytes and packets, cgroup memory events (which become
entries in the console's event feed rather than series), garbage-collection
pause and CPU share, and disk requests in flight for the data directory's
device. Eight more series, no new route, credential or poll.

**Amended again 2026-09-14 (§15).** The same block, the same heartbeat and
the same sampler carry the network's loss and backlog readings, because
bytes per second told us volume and never loss, backlog or queue depth: an
accept-queue overflow, a peer that had stopped reading, and segments
retransmitted under an unchanged byte rate were all invisible. Interface
drops, errors and fifo overruns off the line `/proc/net/dev` was already
parsing; the TCP counters and gauges of `/proc/net/netstat`,
`/proc/net/snmp` and `/proc/net/sockstat`; socket send and receive queue
bytes and connection states over the member's OWN sockets in
`/proc/net/tcp` and `/proc/net/tcp6`; and host-wide softnet backlog loss.
Eight more series for twenty-three, a fifth scope word (`pod`), still no
new route, credential or poll.

## 1. Context

**The problem.** statefs can say how much data a member holds and how far
behind it is, and nothing about what it costs to run. The directory's
`GET /api/v1/cluster/metrics` answers request latency, error rate and
uptime measured at the directory's own door
(`cluster/pkg/api/server.go:240`), and the telemetry sampler charts three
member series — `lag_rows`, `heartbeat_delay_ms`, `ingest_rows_s`
(`cluster/pkg/telemetry/telemetry.go:26-28`). None of those is a resource.

> **Read-rate addendum (2026-09-20).** `ingest_rows_s` also had no read-side
> counterpart: a member reported how fast it took writes and nothing about
> how fast it served reads (problem: reads per second were not visible).
> Two more member series now ride the same sampler tick and
> the same restart-clamp rule as `ingest_rows_s` — `read_requests_s`
> (successful client reads per second) and `read_rows_s` (rows those reads
> returned per second), both scope `"member"`. A "read" here is exactly one
> of the member's client-facing HTTP routes answering successfully — GET
> `/api/v1/state/{ns}`, `/api/v1/state/{ns}/rows`,
> `/api/v1/index/{ns}/{name}/postings`, and `/api/v1/index/{ns}/{name}/range`
> — counted once per request plus the rows the response actually carried (a
> limit=0 head probe counts as one request with zero rows); a refused or
> errored call, an internal engine read (an index scan, replication
> catch-up), and vector search are never counted. See `node.ReadMeter`
> (`node/readmeter.go`) and `cluster/pkg/telemetry/sampler.go`'s
> `sampleReads`.
An operator watching a member slow down cannot tell from the console
whether it is short of CPU, short of memory, or out of disk; the answer
lives only in `kubectl top` and the pod's own logs. Two places in the
console already reserve space for the answer and always render an em dash,
because nothing produces the numbers: the nodes table's `mem` and `go`
columns (`ui/src/App.jsx:44-45`) and the node-detail pane's `mem` and
`goroutines` rows (`ui/src/App.jsx:213-214`).

**The earlier requirement (2026-07-24), from the P5 demo review.**
The console requirements asked for statistics for everything in their §1
list, and for per-namespace sizes (their §2). The statistics were never built.

(That document's §1 list is the directory's groups,
members, primary, term and status; heartbeats with last-seen age, the seq
counter, the reported marks and the send-time delay.
Its §2, namespace sizes, was built the next day, 2026-07-25; its §3,
throughput control, is still future.)

**Problem (2026-09-13).** After v0.5.22, no spec existed for the
console's CPU, memory, I/O and statistics view.

**Decision (2026-09-13).** This document, in draft, was adopted for
implementation.

**As found in code (2026-09-13, `d6cec860`).**

- The engine already samples process CPU and keeps Unix-load-average EWMA
  gauges at 1m, 5m and 15m time constants, on a 10-second ticker in its
  own goroutine: `pkg/engine/metrics/metrics.go:19` (`SampleInterval`),
  `:166-190` (the sampler goroutine), `:212-236` (`sample`), `:267-278`
  (`processCPUNanos`, a `getrusage` of the whole process). It starts with
  the WAL (`pkg/engine/engine.go:194-195`) and is readable through
  `Engine.Metrics()` (`pkg/engine/metrics.go:47-53`). The same snapshot
  carries resident unsealed-tail bytes and the fsync histogram's count,
  p50 and p99 (`pkg/engine/metrics/metrics.go:30-48`). None of it leaves
  the process.
- A second collector exists in its own module, `stats/`
  (`github.com/quantumwake/statefs/stats`): it reads pid, goroutines, Go
  heap, garbage collections and process CPU percent
  (`stats/collector.go:207-239`, `:329-341`) and serves them over gRPC and
  over `GET /stats` and `GET /metrics` (`stats/http.go:11-20`). Its package
  doc states the cost contract this RFC inherits: "Capture is PULL-based:
  nothing here runs on the engine's append/read path"
  (`stats/collector.go:12-14`). It is used by one program:
  `demos/replication-demo/main.go:58`. No member, directory or query
  binary imports it.
- Outside those two, the member has no resource reader. `ReadMemStats`,
  `/proc`, cgroup paths, `expvar` and Prometheus do not appear anywhere in
  `node/`, `pkg/engine/`, `cluster/`, `replication/`, `query/` or `coord/`.
  The one filesystem reading in the tree is the block cache's free-space
  check, `syscall.Statfs`, and its comment records that it works on both
  Linux and macOS (`pkg/diskcache/diskcache.go:252-261`).
  `github.com/prometheus/procfs v0.10.1` is in `go.mod:58` as an indirect
  dependency of something else, imported by nothing here.
- The heartbeat is the member's one regular report. `cluster.Heartbeat`
  (`cluster/pkg/cluster/types.go:147-157`) carries `Marks`,
  `WrittenTotal`, `Seq`, `SentAt`, `Sizes`, `SizesTotal`,
  `NamespaceCount`, `Indexes` and `Maintenance`; the instance record
  (`:100-109`, `:123-145`) keeps the last of each, plus `CompactionInfo`
  and `TierInfo`. It is built by `node/loops.go:306-372` (`buildHeartbeat`)
  and sent every `HeartbeatInterval`, default two seconds
  (`node/node.go:71`, `:133-134`), by `heartbeatLoop`
  (`node/loops.go:202-263`). The per-namespace detail is capped at
  `MarksCap`, default 64, by footprint (`node/node.go:74`, `:145-146`;
  `node/loops.go:350-369`).
- The directory writes the heartbeat into one row with one statement
  (`cluster/pkg/postgres/instances.go:101-118`), into columns added by
  `ALTER TABLE ... ADD COLUMN IF NOT EXISTS`
  (`cluster/pkg/postgres/schema.sql:78-82`, `:329`) — the additive pattern
  `sizes_json`, `maintenance_json` and `indexes_json` all followed.
  `handleInstanceHeartbeat` gates on `authorizeCluster`
  (`cluster/pkg/api/groups.go:465-468`), the same credential a member
  already holds as `CLUSTER_TOKEN` (`node/cmd/statefs-member/main.go:73`).
- A self-report push route already exists and has no producer.
  `POST /api/v1/cluster/telemetry` takes `{node_id, telemetry}` with a
  free-form map (`cluster/pkg/api/server.go:152`, `:253-285`), keeps the
  latest per node (`cluster/pkg/api/nodetelemetry.go:11-46`) and folds it
  into `GET /api/v1/cluster/metrics` under `per_node[id].reported`
  (`:50-61`, `server.go:244-250`). The only callers in the tree are two
  tests (`cluster/pkg/api/server_test.go:289`,
  `cluster/pkg/api/admin_test.go:62`, `:68`); the console's dead `mem` and
  `go` columns read exactly this field. The route binds the report to a
  registered node and answers 404 otherwise (`server.go:274-282`).
- Telemetry history is the console's chart source. The sampler runs on the
  directory every two seconds, bucket-aligned, reading only the directory's
  own stores (`cluster/pkg/telemetry/sampler.go:25-42`, `:44-61`), and
  emits per-member samples to a `Sink` (`telemetry.go:49-53`). The
  in-memory sink keeps a ring per (metric, member), default 1800 points —
  an hour at two seconds (`telemetry.go:68-99`).
  `GET /api/v1/cluster/telemetry/history?window=&max=` answers every
  charted metric in one response, from a hard-coded list of the three
  metric names (`cluster/pkg/api/telemetryhistory.go:24-59`, the list at
  `:55`), capped at a one-hour window and 1000 points per series
  (`:40`, `:50`).
- The console reads those two routes and nothing else for health. The
  connectivity panel charts the three metrics as one aggregate line per
  group with a member-spread band, chips drilling to a member
  (`ui/src/components/ConnectivityPanel.jsx:16-27`). The groups panel's
  member table shows member, role, liveness, rows written, lag, size,
  heartbeat age and compaction
  (`ui/src/components/GroupsPanel.jsx:129-158`). The nodes table adds
  requests per second, error percent, p95, appends, mem, goroutines and
  heartbeat time (`ui/src/App.jsx:35-47`). The footer shows nodes, states,
  requests per second, error rate, p50, p95, p99 and uptime
  (`ui/src/App.jsx:472-481`).
- The component libraries the console is built from carry a sparkline and
  a line chart and no meter. `@quantumwake/terminal-ux-dashboard-components`
  0.1.29 exports `SparklineView` (`data: number[]`, height, color,
  showValue, format) and `LineView`, `BarView`, `MetricView` and others
  (`ui/node_modules/@quantumwake/terminal-ux-dashboard-components/dist/index.d.ts:368-381`,
  `:678`). `@quantumwake/terminal-ux-components` 0.3.10 exports 30-odd
  terminal primitives and no chart, gauge, meter or progress bar (its
  export list, `dist/index.d.ts:484`; a case-insensitive search for gauge,
  meter and progressbar across both packages' type declarations returns
  nothing). Both are declared in `ui/package.json`.
- Members run as a StatefulSet with optional container resources
  (`deploy/charts/statefs-group/templates/group.yaml:31`, `:144-147`;
  `deploy/charts/statefs-group/values.yaml`, `resources: {}`). A
  deployment can set them, for example a member with a 2 GiB memory
  limit. Under such a limit "memory available" is a cgroup number, not a
  host number.
- The query service serves two routes, `GET /health` and
  `POST /api/v1/query` (`query/pkg/query/service.go:139-143`), and already
  holds `CLUSTER_TOKEN` for service-to-service introspection
  (`query/cmd/statefs-query/main.go:35`).
- `node/`, `cluster/` and `query/` are three modules that all require the
  root module `github.com/quantumwake/statefs` (`cluster/go.mod:11`,
  `:20`; `query/go.mod:7`, `:45`; `node/go.mod:13`), so a package in the
  root module's `pkg/` is importable by all three. The reverse is not
  true: `cluster/` cannot import `node/`.

**Already decided.**

- **D4-1** — per-namespace heartbeat detail is capped, with the aggregate
  uncapped. A resource block is per-member, not per-namespace, so it sits
  outside the cap and must not grow with the namespace count.
- **D15-10** — the heartbeat ack carries a settings version and a member
  pulls on a mismatch. The heartbeat's request and ack shapes are live
  contracts; anything added to them is additive or it breaks a rolling
  upgrade.
- **RFC-0019 §13** — machines (the query service, members) become cluster
  seats in place of the static tokens. This RFC introduces no credential,
  so it neither helps nor hinders that move.
- **P13** — the directory never writes telemetry into the cluster it
  manages (decided 2026-08-09, to avoid a circular dependency), and
  richer sinks plug in behind the `Sink` port. Resource samples are
  telemetry and obey the same rule.
- The core engine is a library, never a service. Nothing here gives the
  engine a network face.

**Vocabulary.**

- **resource sample** — one member's reading of its own process and host
  resources at one instant: CPU, memory, disk, input and output, and the
  engine's durability latency. Taken by a collector on its own goroutine,
  published whole, and read by whoever wants the latest.
- **cgroup limit** — the memory or CPU ceiling the container runtime
  imposes on a member, read from the cgroup v2 unified hierarchy
  (`memory.max`, `memory.current`, `cpu.max`). It is what "memory
  available" means in Kubernetes; the host's total memory is not.
- **absent reading** — a reading whose source does not exist on this
  platform (a cgroup file on macOS, `/proc/self/io` anywhere but Linux).
  It is reported as absent and named, never as zero.

## 2. Goals and non-goals

**Goals**

- Every member reports its own CPU, memory, disk and input/output use on a
  regular cadence, with no operator-run second system required.
- The console shows those numbers per member and per group, beside the
  statistics it already shows, using the same two routes it already polls.
- The numbers are honest on every platform the repo runs on: a macOS
  development rig reports what it can read and says what it cannot.
- The member's data path pays nothing. No append, read or query touches a
  collector, and no heartbeat waits for one.
- Nothing new is a credential, a route the operator must open, or a static
  token.

**Non-goals**

- **Alerting and thresholds.** One threshold is drawn on the disk meter
  because a meter without a mark answers "how much" and never "is this
  bad"; no rule fires, notifies or pages. Alerting belongs to whatever
  scrapes the exporter of §13, or to the operator's own monitoring.
- **Acting on the numbers.** No promotion, fencing, retention, placement or
  admission decision reads a resource sample. Memory-pressure throttling
  through the replication `Gate` is §3 of the same internal console
  design note, still future; see §13.
- **Per-namespace resource attribution.** A sample is per member. Which
  namespace consumed the CPU is not answerable from `getrusage` and is not
  attempted; per-namespace footprint is already answered by `Sizes`
  (that document's §2, built 2026-07-25).
- **Billing.** Storage metering is the sizes pipeline and is unchanged.
- **A Prometheus exporter in this build.** The collector is shaped so one
  can be added without a second sampler (§13), and it is not built here.
- **Query-service resources in this build.** The reason and what it needs
  are in §6.3 and Q7.
- **Persisting history across a directory restart.** The in-memory sink
  dies with the pod today (P13); adding resource metrics does not change
  that, and the durable sink stays P13's open item.

## 3. Options considered

### Option A — the member samples itself and the heartbeat carries a `Resources` block

Each member runs one collector goroutine. It reads process CPU (the
`getrusage` delta the engine already computes, `pkg/engine/metrics/metrics.go:267-278`),
Go heap and goroutine count, resident set size and the cgroup v2 memory
limit and current use, the data directory's total and free bytes by
`syscall.Statfs`, cumulative read and write bytes and operations from
`/proc/self/io`, the open file descriptor count, and the engine's fsync
count, p50 and p99. It publishes each sample whole through an atomic
pointer. `buildHeartbeat` reads the last published sample and adds it as an
additive `resources` field; the directory stores it in one more JSONB
column on the instance row, the telemetry sampler turns four ratios into
series, and the console reads the two routes it reads today.

- **For:** it works on a bare rig with nothing else installed, which is the
  case the console exists for; it reuses the one regular member-to-directory
  message, its credential, its cadence and its storage row; it is additive
  in every direction (an old member against a new directory and a new member
  against an old directory both keep working); the console needs no new
  route, and the two dead columns at `ui/src/App.jsx:44-45` finally have a
  producer; the cost is bounded and computable (§8).
- **Against:** the numbers are only as fresh as the heartbeat and only as
  rich as a compact block; an operator who already runs Prometheus gets
  nothing they can scrape; the heartbeat grows.
- **Cost:** one new root-module package with unit tests, one field on two
  wire structs, one column, four sampler metrics, a console pass, and a
  library meter primitive. No new route, credential or dependency.

### Option B — the member exposes a Prometheus `/metrics` endpoint and the console links out

Each member serves `/metrics` from the Go process and runtime collectors
plus engine counters. statefs draws nothing; the console links to whatever
Prometheus and Grafana the operator runs.

- **For:** it is what every database does, so an operator who already runs
  Prometheus gets a standard surface, retention, alerting and dashboards
  for free, and statefs writes none of those; the metric set can be far
  richer than a heartbeat block; the `stats` module is already most of the
  work (`stats/http.go:11-20` mounts at `/metrics` today).
- **Against:** statefs's own console shows nothing, which is the thing §1
  asks for; on a bare rig, a kind rig, or a laptop there is
  nothing to scrape, so the console is blank exactly where a developer
  needs it; the member gains a network face the ingress must route or
  deliberately not route, and a scrape endpoint on a data-plane port is a
  new surface to reason about; the operator gains a dependency they did
  not have.
- **Cost:** the endpoint is small; the operator's Prometheus, its storage,
  its dashboards and its access are not, and they are not ours to build.

### Option C — both, from one collector

Option A's heartbeat block, plus Option B's `/metrics` endpoint, both
reading one in-process collector so the two faces cannot disagree.

- **For:** it is the end state — the console answers on a bare rig and an
  operator with Prometheus scrapes the same numbers; one collector means
  one set of numbers, which is the property that matters most when someone
  compares a dashboard with a console at three in the morning; this is what
  CockroachDB does.
- **Against:** the exporter is a second surface to version, route and
  secure, and nothing has asked for it yet; building it now spends the
  design's attention on the half no one requested.
- **Cost:** Option A plus an exporter, its route, its exposure decision and
  its tests.

### Option D — the directory pulls stats from members when the console asks — rejected

No heartbeat change: on each console refresh the directory calls every
member for its current resources.

- **For:** the sample is as fresh as the question; the heartbeat is
  untouched.
- **Against:** it makes the directory call every member on a two-second
  console poll — members times pollers times two seconds — and the
  architecture's standing rule is that heavy or per-request traffic never
  flows through the directory (C4 §C2: "Heavy traffic never touches the
  directory"); a slow or dead member turns a console refresh into a timeout
  and the panel into a hang; it adds a directory-to-member control call
  where one does not exist for this purpose.
- **Cost:** a member-side stats route, a directory-side client with its
  timeouts, retries and partial-failure rendering, and a permanent
  per-refresh load on the directory that grows with both the member count
  and the number of open consoles.
- **Rejected** because the per-refresh fan-out is exactly the shape the
  directory is defined not to have, and the freshness it buys (two seconds)
  is the freshness the heartbeat already delivers.

### Option E — do nothing beyond what the heartbeat already carries — rejected

Rows, bytes, compaction and tier are the whole member story; resources stay
in `kubectl top`.

- **For:** no work, no wire change, no growth in the heartbeat.
- **Against:** it answers neither requirement in §1 (2026-07-24's
  statistics, 2026-09-13's console CPU, memory and I/O view); it leaves two
  columns in the shipped console rendering an em dash forever; and
  diagnosing a slow member stays a `kubectl` exercise for someone who has
  cluster access, which is not who the console is for.
- **Cost:** none to build, and a standing cost to operate — every
  investigation of a slow member starts outside the product.
- **Rejected** by both requirements in §1.

### Comparison

| | A — heartbeat block | B — Prometheus endpoint | C — both | D — directory pulls | E — nothing |
|---|---|---|---|---|---|
| Console shows resources on a bare rig | yes | no | yes | yes | no |
| Operator can scrape with existing tooling | no (until §13) | yes | yes | no | no |
| New operator dependency | none | Prometheus | none required | none | none |
| Directory traffic added | one field per existing beat | none | one field per existing beat | members × pollers per poll | none |
| New route or credential | none | one route per member | one route per member | none | none |
| Freshness | one heartbeat (2s) | scrape interval | both | on demand | — |
| Version skew | additive both ways | independent | additive both ways | new call to negotiate | — |
| Console work | sparklines, meter, roll-up | a link | same as A | same as A | none |
| Build size | one package, one field, one column | one endpoint | A plus the endpoint | a control call and its failure handling | none |

### Prior art

- **Prometheus `node_exporter` and the Go client's process and runtime
  collectors:** the standard shape — each process exposes a text endpoint,
  an external scraper owns retention, graphing and alerting. It implies
  that the metric set here (CPU seconds, resident and virtual bytes, open
  file descriptors, disk bytes free, read and write bytes) is the set
  people expect, which is why §6.2 names those and not a novel set. It also
  implies what Option B costs: the scraper is assumed present, and on a
  fresh rig it is not.
- **CockroachDB:** ships its own DB Console, which reads the node's
  internal metric registry and `crdb_internal` virtual tables, *and*
  exposes `/_status/vars` for Prometheus — both faces over one registry.
  That is exactly Option C, and it is the reason §13 keeps the exporter as
  the named next step rather than a different mechanism: one registry, two
  faces, never two collectors.
- **etcd:** exposes `/metrics` for Prometheus and ships no console of its
  own. It is Option B in its pure form, and etcd can afford it because an
  etcd operator is an infrastructure operator who already runs a scraper.
  statefs's console is aimed at someone who may not.
- **ClickHouse:** keeps `system.metrics` and `system.asynchronous_metrics`
  as queryable tables inside the database, with an optional Prometheus
  endpoint beside them. It shows that a database serving its own resource
  numbers from its own storage is ordinary. statefs deliberately does not
  take that step: P13 decided the directory must not write telemetry into
  the cluster it manages, so the in-memory sink, not a namespace, is where
  the series live.

## 4. Decision

**Option A: members sample their own resources and carry a compact
`Resources` block on the existing heartbeat**, with one collector in the
root module shaped so that Option C's `/metrics` face can be added later
without a second sampler. The directory keeps the latest block per instance
and feeds four ratios to the telemetry sampler, so the console's existing
history endpoint serves the series and the console reads the two routes it
reads today. Decided 2026-09-13. Registered
as D-R1 through D-R5.

The five decisions, stated plainly:

- **D-R1** — resources travel on the heartbeat, additively, not through a
  scrape endpoint (B), a per-refresh directory pull (D), or not at all (E).
- **D-R2** — one collector, in the root module at `pkg/resources`, sampling
  on its own goroutine and publishing whole samples through an atomic
  pointer; the heartbeat reads the last published sample and never samples
  inline.
- **D-R3** — an absent reading is reported absent and named, never as zero.
- **D-R4** — the four ratio metrics join the existing telemetry sampler and
  the existing history endpoint; the console's missing meter primitive is
  added to `@quantumwake/terminal-ux-components`, never hand-rolled in
  `ui/`.
- **D-R5** — the directory reports its own resources in the same shape on
  the metrics route it already serves; the query service waits for its
  cluster seat (RFC-0019 §13).

## 5. Rationale

The insight is that the expensive part of this problem is already solved
and unused. The engine has sampled process CPU on a ten-second ticker,
off the append path, since the WAL shipped
(`pkg/engine/metrics/metrics.go:166-190`, `:212-236`), and a second
collector in `stats/` reads goroutines, heap and CPU percent and serves
them over HTTP (`stats/collector.go:207-239`, `stats/http.go:11-20`) — for
one demo program. What is missing is not the ability to measure. What is
missing is a path from the member to the console. statefs has exactly one
such path that runs on its own, is already credentialed, already
rate-limited to two seconds, already stored per instance, and already
charted: the heartbeat. Every option that does not use it is proposing a
second path for data that fits on the first.

Judged against §7's invariants the options separate cleanly. I-1 (the
append path never pays) and I-2 (a heartbeat is never delayed) are
properties of *how* the sample is taken, not of where it goes, so every
option can satisfy them and none is chosen by them — which is why the
collector's shape (D-R2, a separate goroutine and an atomic publish) is a
decision in its own right rather than an implementation detail. I-4
(additive in both directions) is where D loses: a directory-to-member call
is a new contract to negotiate during a rolling upgrade, while a field with
`omitempty` on a message both sides already exchange is understood by
construction. I-5 (one collector, so the console and any exporter agree)
is what makes C the end state and B a dead end taken alone: two collectors
is two answers.

The tie between A and C is broken by what has been asked for. The requirements
named the console twice, in July and in September, and named Prometheus
never. C's extra half is an endpoint no one has requested, on a surface
(the member's data-plane port) whose exposure would have to be decided, and
it can be added at any time from the same collector at the cost of one
handler, because D-R2 puts the collector behind a port rather than inside
the heartbeat builder. Building A now and leaving C's second face to §13
costs nothing later and avoids deciding an exposure question no one has
asked.

The assumptions that would change this answer:

- **That a two-second heartbeat is fresh enough.** If someone needs
  sub-second resource resolution — profiling a stall rather than watching a
  member — a heartbeat block is the wrong instrument and the exporter of
  §13 (or a profile endpoint) is the right one.
- **That the block stays compact.** It is roughly twenty numbers (§8). If
  resource reporting ever grows per-namespace or per-index, D4-1's cap
  question returns and the block should move off the heartbeat rather than
  be capped.
- **That members run under a container runtime with cgroup v2.** On cgroup
  v1, or on a bare host, the memory limit is absent and the memory panel
  shows resident bytes without a ratio. The design degrades to that rather
  than guessing a limit.
- **That the directory's in-memory sink is where series live.** If P13's
  durable sink lands, these four metrics travel with the other three and
  nothing in this design changes.

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** A member measures itself and the number reaches
the operator's screen on the message the member already sends.

```mermaid
flowchart TB
  in["a member's own CPU, memory, disk, input and output"] --> hb["the heartbeat it already sends every two seconds"]
  hb --> out["the console: per-member sparklines, a disk meter, a group roll-up"]
```

Omits: everything about how the numbers are read, stored and charted — that
is C2 and C3. Omits the data path entirely, which this design does not
touch.

**C1 — context.** The actors are the operator at the console and the
members that measure themselves; the directory sits between them with its
Postgres and its in-memory history.

```mermaid
flowchart TB
  operator["operator at the console"] -->|"polls metrics and telemetry history"| directory["directory"]
  member["member"] -->|"heartbeat, now with a resources block"| directory
  directory -->|"ack {role, term, settings_version}"| member
  directory --- postgres[("Postgres<br/>instance rows")]
  directory --- sink[("in-memory telemetry sink<br/>rings per member per metric")]
  runtime["container runtime<br/>cgroup limits"] -.->|"read by the member about itself"| member
```

Omits: writers, readers and the query service, none of which participate in
how a member's resource reading reaches the console. Omits the S3 cold tier.

**C2 — containers.** The pieces this design touches and the flows between
them.

```mermaid
flowchart TB
  subgraph memberbox["member (node/ and its binary)"]
    collector["pkg/resources.Collector [new]<br/>own goroutine, atomic publish"]
    engine["pkg/engine<br/>Metrics(): CPU EWMA, fsync count and quantiles [built]"]
    node["node.Node<br/>buildHeartbeat reads Latest() [changed]"]
    engine --> collector
    collector --> node
  end
  subgraph directorybox["directory (cluster/)"]
    api["api: POST .../instances/{id}/heartbeat [changed]<br/>GET .../cluster/metrics [changed]<br/>GET .../cluster/telemetry/history [changed]"]
    store["postgres store<br/>HeartbeatInstance writes resources_json [changed]"]
    sampler["telemetry.Sampler [changed]<br/>four ratio metrics"]
    memsink["telemetry.MemorySink [built]"]
    api --> store
    store --> sampler
    sampler --> memsink
    memsink --> api
  end
  subgraph consolebox["console (ui/)"]
    panels["ConnectivityPanel, GroupsPanel, GroupInsights [changed]"]
    lib["terminal-ux-components: TerminalMeter [new, in the library]"]
    panels --> lib
  end
  node -->|"heartbeat with resources"| api
  api -->|"metrics + telemetry history"| panels
```

Omits: the settings pull, the feed, the follower supervisor and the
conductor — none of them sees a resource sample. Omits the query service,
which is Q7.

**C3 — components.** Inside the member, the one new part and what it reads.

```mermaid
flowchart TB
  ticker["sample ticker<br/>default 2s"] --> sample["Collector.sample()"]
  sample --> cpu["process CPU<br/>getrusage delta, and the engine's CPU EWMA"]
  sample --> mem["memory<br/>runtime heap, RSS, cgroup memory.max and memory.current"]
  sample --> fds["goroutines and open file descriptors"]
  sample --> io["input and output<br/>/proc/self/io cumulative bytes and operations"]
  sample --> disk["disk, every 15th tick<br/>syscall.Statfs on the data directory"]
  sample --> fsync["engine fsync count, p50, p99<br/>Engine.Metrics()"]
  sample --> publish["atomic.Pointer[Sample].Store"]
  publish --> latest["Latest() -- never blocks"]
  latest --> build["node.buildHeartbeat<br/>omits a sample older than staleAfter"]
  build --> beat["cluster.Heartbeat.Resources"]
```

Omits: the collector's platform probes, which decide once at construction
which sources exist and are then constant; and the error paths, which log
once per source and mark the reading absent.

**C4 — code.** The one path the decision turns on: a heartbeat that must go
out on time while a sample is being taken, or while the disk read is stuck.

```mermaid
sequenceDiagram
  participant T as collector ticker
  participant C as Collector
  participant D as data directory
  participant H as heartbeatLoop
  participant A as directory api
  T->>C: tick
  C->>D: statfs (may block on a stalled device)
  Note over C,D: the collector goroutine waits here -- nothing else does
  H->>C: Latest()
  C-->>H: the PREVIOUS sample, with its sampled_at
  Note over H: older than staleAfter, so the block is omitted
  H->>A: POST heartbeat {marks, sizes, indexes} -- on time, no resources
  A-->>H: ack {role, term, settings_version}
  D-->>C: statfs returns
  C->>C: publish the new sample
  H->>C: Latest() (next beat)
  C-->>H: the fresh sample
  H->>A: POST heartbeat {..., resources}
```

Omits: the settings pull the ack may kick, which is unchanged and runs on
its own goroutine (RFC-0018 §10).

### 6.2 Data and formats

**The sample.** One structure, in the root module, carried unchanged from
the collector to the wire to the instance row. Pointer fields are the
absent readings of D-R3: absent means the field is omitted, and `absent`
names why.

```go
// Resources is one member's last resource sample (RFC-0020 §6.2). A nil
// pointer field is an ABSENT reading -- a source this platform does not
// have -- named in Absent; it is never reported as zero.
type Resources struct {
    SampledAt time.Time `json:"sampled_at"`
    Platform  string    `json:"platform"`         // runtime.GOOS
    Absent    []string  `json:"absent,omitempty"` // source names with no reader here

    // CPU. PercentCore is the process's own CPU as a percentage of ONE
    // core (100 = one core saturated); PercentLimit is the same number
    // against the cgroup cpu.max quota, absent when there is no quota.
    CPUPercentCore  float64  `json:"cpu_percent_core"`
    CPUPercentLimit *float64 `json:"cpu_percent_limit,omitempty"`
    NumCPU          int      `json:"num_cpu"`

    // Memory. HeapAlloc and HeapSys come from the Go runtime;
    // ResidentBytes from the operating system; LimitBytes and UsedBytes
    // from the cgroup, which is what "available" means under Kubernetes.
    HeapAllocBytes      int64  `json:"heap_alloc_bytes"`
    HeapSysBytes        int64  `json:"heap_sys_bytes"`
    ResidentBytes       *int64 `json:"resident_bytes,omitempty"`
    MemoryLimitBytes    *int64 `json:"memory_limit_bytes,omitempty"`
    MemoryUsedBytes     *int64 `json:"memory_used_bytes,omitempty"`
    Goroutines          int    `json:"goroutines"`
    OpenFileDescriptors *int   `json:"open_file_descriptors,omitempty"`

    // The data directory's filesystem (blocks, WAL, manifest, indexes).
    DiskTotalBytes int64 `json:"disk_total_bytes"`
    DiskFreeBytes  int64 `json:"disk_free_bytes"`

    // Cumulative input and output for this process. Rates are derived by
    // the directory's sampler from consecutive reports, never here.
    ReadBytes  *int64 `json:"read_bytes,omitempty"`
    WriteBytes *int64 `json:"write_bytes,omitempty"`
    ReadOps    *int64 `json:"read_ops,omitempty"`
    WriteOps   *int64 `json:"write_ops,omitempty"`

    // The engine's durability step, straight from its own histogram.
    FsyncCount int64 `json:"fsync_count"`
    FsyncP50Ns int64 `json:"fsync_p50_ns"`
    FsyncP99Ns int64 `json:"fsync_p99_ns"`
}
```

Sources, per field group, and where each is absent:

| Group | Source | Absent on |
|---|---|---|
| CPU percent of a core | `syscall.Getrusage(RUSAGE_SELF)` delta over wall-clock delta, the shape at `pkg/engine/metrics/metrics.go:267-278` | nowhere |
| CPU percent of the limit | cgroup v2 `cpu.max` (quota and period) | no cgroup v2 (macOS, cgroup v1, bare host), or `max` |
| heap, goroutines, `NumCPU` | `runtime.ReadMemStats`, `runtime.NumGoroutine`, `runtime.NumCPU` | nowhere |
| resident bytes | `/proc/self/status` `VmRSS` | not Linux |
| memory limit and used | cgroup v2 `memory.max`, `memory.current` | no cgroup v2, or `max` |
| open file descriptors | count of `/proc/self/fd` | not Linux |
| disk total and free | `syscall.Statfs` on the data directory, the call at `pkg/diskcache/diskcache.go:252-261` | nowhere (Linux and macOS both) |
| read and write bytes and operations | `/proc/self/io` | not Linux |
| fsync count and quantiles | `Engine.Metrics()` (`pkg/engine/metrics/metrics.go:46-48`) | when the WAL is disabled (zero, and honest: there are no syncs) |

A macOS development rig therefore reports CPU percent of a core, the Go
heap, goroutines, `NumCPU`, disk total and free, and the engine's fsync
numbers, and reports `absent: ["resident_bytes", "cgroup_memory",
"cgroup_cpu", "proc_io", "open_file_descriptors"]`. It never reports a zero
it did not measure.

**The wire.** Two additive fields, both `omitempty`:

```go
// cluster/pkg/cluster/types.go
type Heartbeat struct {
    // ... as built ...
    Resources *Resources `json:"resources,omitempty"` // RFC-0020, D-R1
}

type Instance struct {
    // ... as built ...
    Resources *Resources `json:"resources,omitempty"` // last reported sample
}
```

**The directory's storage.** One column, in the pattern
`cluster/pkg/postgres/schema.sql:78-82` established for `sizes_json`,
`maintenance_json` and `indexes_json`:

```sql
ALTER TABLE statefs_cluster_node_instance
  ADD COLUMN IF NOT EXISTS resources_json JSONB;
```

written by the single existing statement in `HeartbeatInstance`
(`cluster/pkg/postgres/instances.go:101-118`), as one more assignment and
one more parameter. A heartbeat with no block writes SQL `NULL` and the
previous sample is replaced, matching how `maintenance_json` already
behaves: the report is the truth, and a member that has stopped reporting
must not leave a stale number looking current.

**The series.** Four metric names beside the three that exist
(`cluster/pkg/telemetry/telemetry.go:24-29`):

```go
const (
    MetricCPUPercent      = "cpu_percent"       // process CPU, percent of one core
    MetricMemoryUsedRatio = "memory_used_ratio" // cgroup used / cgroup limit, 0..1
    MetricDiskUsedRatio   = "disk_used_ratio"   // (total - free) / total, 0..1
    MetricIOBytesRate     = "io_bytes_s"        // (read + write) delta over the sample gap
)
```

Each is emitted per live member on the sampler's existing two-second tick,
from the instance row's last reported block. `memory_used_ratio` is emitted
only when a limit was reported; `io_bytes_s` only when the previous tick
also had a reading, exactly as `ingest_rows_s` already requires a previous
`written_total` (`cluster/pkg/telemetry/sampler.go:108-111`). A sample the
member stamped more than three sample intervals ago is not emitted, for the
same reason `heartbeat_delay_ms` refuses to re-emit a stale delay
(`sampler.go:97-106`): one bad reading must not be smeared across the gap.

**The console.** No new route. `GET /api/v1/cluster/telemetry/history`
answers the four new metrics alongside the three, by extending the
hard-coded list at `cluster/pkg/api/telemetryhistory.go:55`; the latest
block per member rides the group view the groups panel already fetches.
What is drawn:

| Where | What | Built from |
|---|---|---|
| ConnectivityPanel | three more charts — CPU percent, memory used ratio, input/output bytes per second — in the existing selection-driven shape (group aggregate line, member spread band, chips to drill) | `LineView`, already used there (`ui/src/components/ConnectivityPanel.jsx:3`) |
| GroupsPanel member table | a disk meter per member with a threshold mark, and CPU and memory columns | `TerminalMeter` (new, in the library), and the existing table |
| GroupInsights | a group roll-up: the worst member's CPU, the worst memory ratio, the least free disk | `BarView`, already used there (`ui/src/components/GroupInsights.jsx:2`) |
| Nodes table and node detail | the `mem` and `go` columns and rows that render an em dash today (`ui/src/App.jsx:44-45`, `:213-214`) finally have a producer | unchanged markup, fed from the block |
| Footer | nothing. The footer is cluster-wide request health; a per-member resource has no cluster-wide number that means anything | — |

An absent reading renders as an em dash with the reason on hover, never as
zero, never as a flat line at the bottom of a chart.

**The library addition.** Neither component package exports a gauge, meter
or progress primitive (§1). A disk reading is a bounded ratio against a
threshold, which is a meter and not a chart, so it belongs in the
primitives package: `TerminalMeter` in
`@quantumwake/terminal-ux-components`, taking a value in `0..1`, an
optional threshold, a formatted label and the theme's colors. It is built
and published there and consumed by `ui/`; it is not written in `ui/`.
Sparkline and line charts already exist in the dashboard package and
nothing is added there.

### 6.3 Ports and contracts (normative)

**The collector port**, `pkg/resources` in the root module — the one place
both `node/` and `cluster/` can import from (`cluster/go.mod:11`,
`node/go.mod:13`):

```go
// Package resources samples a process's own CPU, memory, disk and
// input/output use. Sampling runs on its own goroutine and publishes
// whole samples; nothing here runs on an append, read or query path.
package resources

// Collector is the port. Latest MUST NOT block and MUST NOT sample.
type Collector interface {
    Latest() (Resources, bool)
}

// New builds the process collector for one component.
//
//	dataDirectory -- the filesystem whose free space is reported
//	engineMetrics -- the engine's own snapshot, or nil for a component
//	                 with no engine (the directory)
func New(dataDirectory string, engineMetrics func() metrics.Snapshot) *ProcessCollector

// Run samples on interval until ctx ends. Call once, in a goroutine.
func (c *ProcessCollector) Run(ctx context.Context, interval time.Duration)
```

Normative rules:

- A collector MUST NOT be called from an append, read, query, seal,
  compaction or replication path. Its only caller is its own goroutine and
  whoever reads `Latest`.
- `Latest` MUST return the last published sample without blocking, without
  taking a lock that any sampling path holds, and without performing any
  system call. It is an `atomic.Pointer` load.
- A sampling error MUST NOT stop the loop. The failing reading becomes
  absent for that sample and the source is named in `Absent`; the error is
  logged at most once per source per process lifetime.
- A reading whose source does not exist on this platform MUST be omitted
  and MUST be named in `Absent`. A collector MUST NOT substitute zero for
  an absent reading.
- The disk reading MAY be taken at a lower cadence than the rest (default:
  every fifteenth sample), because free space changes slowly and `statfs`
  can block on a stalled device.

**The heartbeat contract** (extends RFC-0018 §10's, which extends D4-12's):

- A member MUST attach `resources` only from `Latest`, and MUST omit the
  block when `Latest` reports none or when `SampledAt` is older than
  `staleAfter` (default three sample intervals).
- `buildHeartbeat` MUST NOT wait on the collector. A heartbeat that would
  be late is a heartbeat that has to go out without the block: the lease is
  what a heartbeat is for (D4-12), and a resource number never outranks it.
- The directory MUST accept a heartbeat with no `resources` field, at any
  time, from any member, and MUST NOT treat its absence as a fault. A
  member on an older build never sends one.
- A member MUST tolerate a directory that ignores the field. The ack's
  shape is unchanged by this RFC.
- The block MUST be per member. Nothing in it is keyed by namespace, index
  or tenant, so D4-1's cap does not apply to it and its size MUST NOT grow
  with the namespace count. **As built (2026-09-14):** 543 bytes of JSON
  for a fully-populated Linux member, 340 for a macOS rig (five absent
  source names cost more than the readings they replace) — constant, per
  heartbeat, against a heartbeat whose capped per-namespace detail already
  runs to tens of kilobytes.

**The directory's own resources.** `GET /api/v1/cluster/metrics`
(`cluster/pkg/api/server.go:240-251`) gains one top-level key,
`directory.resources`, from a collector constructed with the directory's
own working directory and a nil engine hook. No new route, no new
credential, no change to `authorizeRead`.

**The query service.** Out of scope for this build, for a reason in the
code: the existing self-report route binds a report to a registered node
and answers 404 to anything else
(`cluster/pkg/api/server.go:274-282`), and the query service is not a
registered node. It holds `CLUSTER_TOKEN` already
(`query/cmd/statefs-query/main.go:35`), so what it needs is not a
credential but a reporting identity. Once machines hold cluster seats
(RFC-0019 §13), the query service SHOULD report the same `Resources` shape
through `POST /api/v1/cluster/telemetry`, with that route's registered-node
bind widened to "a registered node, or a cluster seat reporting about
itself". Until then it reports nothing and the console shows nothing for
it. See Q7.

### 6.4 State and concurrency

The collector owns three pieces of state and one of them is shared:

- `latest atomic.Pointer[Resources]` — the only shared state. One writer
  (the sampling goroutine, one `Store` per tick), any number of readers
  (`Latest`, one `Load`). No mutex, so a reader can never wait behind a
  sample, which is I-2.
- `lastCPU`, `lastWall`, `diskTick` — owned by the sampling goroutine
  alone, never read elsewhere. Cumulative input and output counters are
  reported raw; the rate is derived on the directory, which already holds
  the previous tick's values for `ingest_rows_s`
  (`cluster/pkg/telemetry/sampler.go:40-41`, `:108-111`).
- `absent []string` — computed once at construction by probing each source,
  then constant. A source that exists but fails transiently is marked
  absent for that sample only, in the sample, not in the constant list.

No lock in this design is taken by both a sampling path and a serving path,
so no lock order is introduced. The collector goroutine starts with the
member and stops with its context, like the engine's EWMA sampler
(`pkg/engine/metrics/metrics.go:166-190`) and the settings loop
(`node/settings.go`). The directory's telemetry sampler is unchanged in
structure: it reads instance rows on its existing tick and emits four more
samples per member (`cluster/pkg/telemetry/sampler.go:64-120`).

## 7. Invariants and failure modes

**Invariants**

- **I-1 — the data path never pays for telemetry.** No append, read, query,
  seal, compaction or replication call reads or writes a resource sample.
  The engine's own EWMA sampler already holds this property
  (`pkg/engine/metrics/metrics.go:212-236`) and the `stats` package states
  it as its contract (`stats/collector.go:12-14`); this design inherits it.
- **I-2 — a heartbeat is never delayed by a sample.** `buildHeartbeat`
  reads a published pointer and never waits on the collector; a heartbeat
  goes out on time with no block rather than late with one.
- **I-3 — an absent reading is absent, not zero.** A number that appears in
  a sample was measured. A source this platform does not have is named in
  `Absent`, omitted from the payload, and rendered as an em dash.
- **I-4 — the block is additive in both directions.** An old member against
  a new directory sends no block and is stored and charted as a member with
  no resource history; a new member against an old directory sends a field
  the old directory's decoder ignores. Neither is an error, and no upgrade
  or rollback order is required.
- **I-5 — one collector, one set of numbers.** Every face of these numbers
  — the console, the directory's metrics route, and any exporter added
  later — reads the same `pkg/resources` sample. Two collectors would be
  two answers to the same question.
- **I-6 — nothing depends on a resource sample for correctness.** No
  promotion, fencing, lease, retention floor, placement or write-admission
  decision reads one. A sample that is wrong, stale or missing degrades an
  operator's view and nothing else.

**Scenarios**

- **S1 — a member under memory pressure.** A member's cgroup use climbs
  toward `memory.max`; the engine's resident unsealed-tail bytes climb with
  it. Each sample carries `memory_used_bytes` and `memory_limit_bytes`;
  the directory's sampler emits `memory_used_ratio` and the console's
  memory chart rises toward 1.0 with the member's own line above its
  group's band. If the kernel then kills the process, the last sample
  before death is the last heartbeat's, the member goes SUSPECT and then
  DEAD on the existing reaper path, and the series simply stops — the
  sampler skips dead members already (`cluster/pkg/telemetry/sampler.go:88-91`).
  Holds **I-6**: nothing promoted or fenced because of the ratio; the
  existing liveness path did the work. Holds **I-1**: the appends that
  caused the pressure never touched the collector.
- **S2 — a full disk.** The data directory's free bytes fall to near zero.
  `disk_used_ratio` approaches 1.0, the console's meter crosses its
  threshold mark, and the member keeps behaving exactly as it does today —
  appends fail from the engine with the engine's own errors and the failure
  is visible in the events feed. The meter is a diagnosis aid, not a valve
  (§2, non-goals). Holds **I-6**. If `statfs` itself fails because the
  mount is gone, the disk fields become absent for that sample and the
  meter reads an em dash rather than a reassuring zero — holds **I-3**.
- **S3 — a member restarting.** The collector starts with the process; the
  first tick has no previous CPU reading, so `cpu_percent_core` is reported
  as zero for exactly one sample — this is a measured zero over a zero-width
  window, not an absent reading, and it is the same first-sample behaviour
  the engine's EWMA already has (`pkg/engine/metrics/metrics.go:171-172`
  seeds `lastCPUns` at construction). Cumulative input and output counters
  restart from the kernel's own per-process zero, so the directory's first
  derived rate after a restart would be negative; it is clamped to zero the
  way `ingest_rows_s` already clamps (`cluster/pkg/telemetry/sampler.go:109`).
  The member's history before the restart is still in the ring and still
  charted. Holds **I-3** and **I-4**.
- **S4 — a stale sample.** The collector goroutine is wedged, descheduled,
  or its ticker starved. `Latest` keeps returning the last sample; its
  `SampledAt` ages. Once it is older than `staleAfter` (three sample
  intervals) `buildHeartbeat` omits the block, the directory stores SQL
  `NULL`, and the sampler stops emitting for that member. The console's
  lines end rather than flatlining at the last value, which is the same
  rule `heartbeat_delay_ms` already follows (`sampler.go:97-100`). Holds
  **I-3**: a stale number is not presented as current.
- **S5 — a slow sampler.** `statfs` blocks on a stalled volume for tens of
  seconds. Only the collector goroutine waits. `buildHeartbeat` reads the
  previous sample without blocking, heartbeats continue at two seconds, the
  lease keeps renewing, and after `staleAfter` the block is simply omitted
  until the call returns. This is the path drawn at C4. Holds **I-2**,
  which is the invariant that makes the design safe to ship at all: a
  telemetry feature that can stall a lease renewal is a failover bug.
- **S6 — version skew during a rolling upgrade.** Half the members send a
  block and half do not; or every member sends one and the directory has
  not been upgraded. Both halves work: the field is `omitempty` on a
  JSON-decoded struct, the column is nullable, the sampler emits only for
  members that reported, and the console renders an em dash for the rest.
  No upgrade order is required in either direction. Holds **I-4**.
- **S7 — a macOS development rig.** `/proc` and the cgroup hierarchy do not
  exist. The collector probes once at construction, marks `proc_io`,
  `cgroup_memory`, `cgroup_cpu`, `resident_bytes` and
  `open_file_descriptors` absent, and reports CPU percent of a core, the Go
  heap, goroutines, disk total and free, and the engine's fsync numbers.
  The console shows those and an em dash for the rest, with the reason.
  Holds **I-3**: a developer is never shown a fabricated zero.

## 8. Cross-cutting considerations

- **Durability and recovery:** none, because nothing here is durable state.
  A resource sample is never written to the WAL, never replicated, never
  part of recovery. The directory's copy is the last report, overwritten by
  the next one; the series live in a ring that dies with the directory pod,
  which is P13's accepted position and is unchanged by adding four metrics
  to it.
- **Replication and consistency:** none, because no resource sample crosses
  a member boundary. The feed, marks, fencing and fork handling are
  untouched. A member's sample describes that member and travels only to
  the directory, on the control plane, where the architecture already
  permits seconds-cadence summaries (C4 §C2).
- **Compatibility:** additive on every surface. On the wire, one
  `omitempty` field on `Heartbeat` and one on `Instance`; on disk at the
  directory, one nullable column added by `ADD COLUMN IF NOT EXISTS`, the
  pattern `sizes_json`, `maintenance_json` and `indexes_json` already
  follow (`cluster/pkg/postgres/schema.sql:78-82`, `:329`). No on-disk
  engine format changes. An upgrade works in either order and a rollback
  leaves a column nothing reads (S6, I-4). The console degrades to em
  dashes against a directory that does not serve the new metrics — the
  history endpoint returns an empty series list for an unknown metric,
  which the panels already handle (`ConnectivityPanel.jsx:40-42` treats
  missing points as empty, never as iterable).
- **Security and tenancy:** no new credential, route or trust boundary. The
  block rides a route gated by `authorizeCluster`, which the member already
  passes with the token it already holds
  (`cluster/pkg/api/groups.go:466`, `node/cmd/statefs-member/main.go:73`),
  so RFC-0019 §13's "no new static tokens" is respected by adding nothing.
  The history and metrics routes are gated by `authorizeRead`
  (`cluster/pkg/api/telemetryhistory.go:25`,
  `cluster/pkg/api/server.go:241`), unchanged. Nothing in a resource sample
  is tenant data: it is per-process and per-host, and no namespace, tenant
  or row content appears in it, so nothing crosses a tenant wall. Two small
  disclosures are accepted deliberately and recorded: an operator-console
  reader learns the members' host shapes (core count, memory limit, disk
  size), and `open_file_descriptors` and `num_cpu` are mild fingerprinting
  of the deployment. Both are already visible to anyone who can read the
  console's node list, and neither is tenant-scoped.
- **Operability:** this *is* the operability change — the operator gains
  the four numbers they currently get only from `kubectl top`. What an
  operator does when the telemetry itself misbehaves: a missing block means
  the member's collector is stale or absent, which shows as a line that
  ends rather than a wrong number (S4); the member's `GET /status` route
  (`node/cmd/statefs-member/main.go:331-345`) is the place to add the last
  sample and its age for a direct check; sampling can be turned off by
  setting the interval to zero, which stops the goroutine and omits the
  block, and nothing else changes. Logs: one line per source that fails to
  probe at construction, and nothing per sample.
- **Performance and resources:** on the append path, zero, by I-1 — the
  collector is not called from it. On the member: one goroutine; per
  sample, one `getrusage`, one `ReadMemStats`, one `NumGoroutine`, three
  small `/proc` and cgroup file reads, one directory listing of
  `/proc/self/fd`, and one `statfs` every fifteenth sample. At the default
  two-second interval that is under ten syscalls a second on a process that
  is already doing an fsync per batch. `runtime.ReadMemStats` briefly stops
  the world, which the `stats` package already flags as its one real cost
  (`stats/collector.go:22-24`); at 0.5 Hz on a process with a small heap it
  is microseconds, and Q3 records the cheaper `runtime/metrics` path if it
  ever matters. On the wire: roughly twenty numbers, about 400 bytes of
  JSON, on a message whose capped per-namespace detail already carries up
  to 64 namespaces of marks, sizes and index state
  (`node/loops.go:350-369`) — a fraction of one percent at the cap, and the
  block does not grow with the namespace count. In the directory's Postgres:
  one JSONB column of the same order, written by the statement that already
  writes six others (`cluster/pkg/postgres/instances.go:101-118`) — no new
  round trip. In the directory's memory: four more rings per member at the
  sink's default 1800 points (`cluster/pkg/telemetry/telemetry.go:96-99`);
  a `Point` is a `time.Time` and a `float64`, so about 32 bytes, giving
  roughly 58 KB per series per metric and about 4 MB for an
  eighteen-member deployment — against the three existing metrics'
  roughly 3 MB. The measurement that will confirm all of this is
  the resource smoke test for correctness and, for cost, comparing the
  index benchmark's rows per second with the collector running and stopped
  (§9).

## 9. Test plan

- **Oracles:**
  - `TestCollectorReadsFakeProcAndCgroupTree` — the collector, rooted at a
    temporary directory holding a fabricated `proc/self/io`,
    `proc/self/status` and `sys/fs/cgroup/{memory.max,memory.current,cpu.max}`,
    reports exactly the numbers in those files. Proves the readers parse
    what Linux actually writes without needing Linux to run the test.
  - `TestAbsentSourceIsAbsentNotZero` — with the fake tree removed, every
    platform-specific field is nil and named in `Absent`, and no field is
    zero-valued in its place. Proves **I-3**.
  - `TestLatestNeverBlocks` — `Latest` returns while a sample is in flight
    behind a deliberately blocked disk reader, under `-race`. Proves
    **I-2**'s mechanism.
  - `TestBuildHeartbeatOmitsStaleResources` — a sample stamped older than
    `staleAfter` is omitted from the heartbeat and the beat still goes out.
    Proves **I-2** and **S4**.
  - `TestHeartbeatWithoutResourcesAccepted` — the directory stores a
    heartbeat with no block fine when nothing was stored yet (instance
    view reports no resources), and leaves a previously stored block
    untouched rather than NULLing it out when a later heartbeat carries
    none (`resources_json = COALESCE($12, t.resources_json)`, finding 6
    amendment — a momentarily-stale collector sample looks identical on
    the wire to a member that never sends the field, and blanking the
    baseline would make an OOM rise spanning the gap unreportable). Proves
    **I-4** and the S6 skew.
  - `TestResourcesHeartbeatRoundTrip` — a block survives member to wire to
    `resources_json` to the instance view unchanged, absent fields still
    absent.
  - `TestSamplerEmitsResourceMetrics` — the telemetry sampler emits
    `cpu_percent`, `memory_used_ratio`, `disk_used_ratio` and `io_bytes_s`
    for a member with a block, emits no `memory_used_ratio` for a member
    with no limit, emits no `io_bytes_s` on the first tick, and clamps a
    negative input/output delta to zero after a restart. Proves **S3**.
  - `TestTelemetryHistoryServesResourceMetrics` — the history response
    carries all seven metric keys.
- **Drills:**
  - The resource smoke test (not in this repository), run by
    `make smoke-resources-kind` against the kind rig in the shape of the
    settings-pull smoke test (its operator, API and assertion helpers, a clean `HOME`, the
    `directory.statefs.localhost` ingress): it reads
    `GET /api/v1/cluster/telemetry/history?window=5m` and asserts that
    within two heartbeat intervals of the first poll **every ACTIVE member
    of every group reports a non-zero `cpu_percent` and a non-zero memory
    reading**, that `disk_used_ratio` is strictly between 0 and 1 for each,
    that every member's sample is stamped within `staleAfter`, and that a
    member's block names no absent source that Linux has (the rig is
    Linux, so `absent` must be empty). It then scales one group to a single
    replica and asserts the departed member's series ends rather than
    flatlining, which is S4 on a live rig.
  - A console screenshot check, by the repo's existing practice of
    verifying the visual system by screenshot: the cluster tab at the kind
    rig showing the three new charts with data, the disk meter with its
    threshold, and at least one member row rendering an em dash for a
    deliberately absent reading.
  - Cost confirmation: `make bench-index` with the collector running and
    with its interval set to zero; the rows-per-second difference must be
    within the benchmark's own run-to-run noise. Recorded in the phase, not
    here.
- **Gate:** none — this is not a phase exit. The drill is the acceptance
  oracle for the slices in §10.

## 10. Delivery

Each step lands green before the next; nothing in a later step is needed to
make an earlier one useful. All seven are **merged, commit `c59f046a`,
released in v0.5.23 on 2026-09-14**; each step's
oracles are named below as they exist in the tree.

1. **The collector.** ✅ built. `pkg/resources` in the root module: the
   `Resources` structure, the platform probes, the sampling loop, the
   atomic publish, and the absent-source rule. Oracles:
   `TestCollectorReadsFakeProcAndCgroupTree`,
   `TestAbsentSourceIsAbsentNotZero`, `TestLatestNeverBlocks`,
   `TestFirstSampleReportsZeroCPUNotAbsent` (S3),
   `TestCPUPercentClampedToThePhysicalRange` (the reading stays inside
   `[0, 100*NumCPU]` whatever the two counters and the clock do),
   `TestDiskSampledOnCadenceThenCached` and
   `TestFailedDiskReadingIsAbsentUntilTheNextCadenceTick` (the cadence is
   counted in `statfs` CALLS, and a failed reading is not retried every
   tick — which would put a stalled device back on the sampling
   goroutine's path fifteen times as often as intended).
2. **The wire and the store.** ✅ built. `Resources` on
   `cluster.Heartbeat` and `cluster.Instance`; the `resources_json` column
   and its assignment in `HeartbeatInstance`; the member's collector
   goroutine started with the node and `buildHeartbeat` reading `Latest`
   through `Node.freshResources` with the staleness rule; `GET /status`
   carrying the sample (Q6). Oracles:
   `TestBuildHeartbeatOmitsStaleResources` and
   `TestBuildHeartbeatBeatsWithoutACollector` (node),
   `TestHeartbeatWithoutResourcesAccepted` and
   `TestResourcesHeartbeatRoundTrip` (cluster/pkg/postgres).
3. **The series.** ✅ built. The four metric names, the sampler's emission
   rules (limit-absent, first-tick, restart clamp, staleness), and the
   history endpoint's metric list. Oracles:
   `TestSampler_EmitsResourceMetrics` (the file's own naming convention,
   beside `TestSampler_EmitsLagDelayAndRate`),
   `TestTelemetryHistoryServesResourceMetrics`.
4. **The library primitive.** ✅ built. `TerminalMeter` in
   `@quantumwake/terminal-ux-components` 0.3.11, consumed through its
   public props (`value` omitted ⇒ an em dash and an empty bar, never 0);
   `ui/package.json` bumped to it. Nothing is hand-rolled in `ui/`.
5. **The console.** ✅ built. The three charts in ConnectivityPanel, the
   disk meter and the CPU and memory columns in the GroupsPanel member
   table, the group roll-up in GroupInsights, and the now-fed `mem` and
   `go` columns in the nodes table and node detail. Absent readings render
   as em dashes. Every reading rides `App`'s existing two-second refresh;
   the one exception is `io_bytes_s` in the group roll-up, a rate the
   directory derives and never puts on an instance, which the drawer polls
   from the history endpoint at that same two-second cadence and no
   faster. Oracle: the screenshot check, outstanding.
6. **The directory's own resources.** ✅ built. `directory.resources` on
   `GET /api/v1/cluster/metrics`, from the same collector with a nil
   engine hook, read out as the console footer's `directory` stat. Route
   and authorization unchanged (`authorizeRead`), so PERMISSIONS is
   untouched. Oracles: `TestClusterMetricsCarriesDirectoryResources`,
   `TestClusterMetricsOmitsDirectoryWithoutACollector`.
7. **The drill.** ✅ built, ⬜ not yet run. The resource smoke test
   and `make smoke-resources-kind`, plus the entry in `docs/README.md`'s
   Evidence list beside the two existing smokes. Its `absent` and
   `memory_used_ratio` oracles are HARD on a Linux member, which requires
   the rig's pods to carry real cgroup limits: the kind values
   (`deploy/charts/statefs/values-kind.yaml`) now set modest
   `resources.requests`/`resources.limits` for exactly that
   reason (other values files are untouched), so an existing kind rig must
   be `helm upgrade`d before the drill will pass.

## 11. Consequences

- **Easier:** diagnosing a slow or unhealthy member from the console alone,
  without cluster access; comparing members within a group, because the
  connectivity panel's aggregate-plus-spread shape shows an outlier member
  immediately; answering "is this member short of memory or short of disk"
  in one look; and, later, adding a Prometheus face, because the collector
  already exists and the exporter is a handler over it (§13).
- **Harder:** changing the `Resources` shape once members and a directory
  are deployed at different versions — the field is additive, but a *field*
  inside it that changes meaning is not, so new readings are new fields,
  never repurposed ones. Also harder: keeping the heartbeat small. This
  block is the first per-member payload that is not about data, and the
  next such request should be weighed against moving telemetry off the
  heartbeat entirely rather than adding a second block.
- **Accepted drawbacks:** resource numbers are only as fresh as a heartbeat
  and only as deep as twenty numbers, so a stall shorter than two seconds
  is invisible here; history still dies with the directory pod (P13); a
  macOS rig shows less than a Linux rig, deliberately; and the console now
  displays host facts (core count, memory limit, disk size) to anyone who
  can read it, which is recorded in §8 and accepted.
- **Ruled out by this decision:** making the console depend on an
  operator-run Prometheus (Option B), and putting the directory on a
  per-console-refresh call to every member (Option D) — the second
  permanently, because it contradicts the directory's defining property.

## 12. Open questions

Each verdict below is the recommendation this document carried into the
decision; the whole document was decided at once (2026-09-13), not line by
line, so each is marked as such. A verdict
that turns out wrong in the build is amended here as a new dated line, not
edited.

- **Q1.** What is the sample interval, and is it configurable?
  **Verdict (2026-09-13):** the heartbeat interval, default two seconds
  (`node/node.go:133-134`), configurable by one environment variable, with
  zero meaning "do not sample". Matching the heartbeat means every beat
  carries a fresh block and the history has no staircase; the cost at that
  rate is under ten syscalls a second (§8). The disk reading runs every
  fifteenth sample (thirty seconds). (recommended, adopted with the decision
  above)
  **Build note (2026-09-14):** the variable is `RESOURCE_SAMPLE_INTERVAL`
  on the member, carried as `node.Config.ResourceSampleInterval`. "Zero
  means do not sample" could not be literal there, because zero is also
  how an unset config field reads and the default must be the heartbeat
  interval; the member translates an operator's `0` into a negative
  duration, which `Collector.Run` returns on at once. The directory's own
  collector runs at a fixed two seconds, matching its telemetry sampler's
  tick.
- **Q2.** How long is a sample fresh enough to send?
  **Verdict (2026-09-13):** three sample intervals. Long enough that one
  missed tick does not blank the panel, short enough that a wedged
  collector shows as an ending line within ten seconds. (recommended,
  adopted with the decision above)
- **Q3.** `runtime.ReadMemStats` stops the world. Is that acceptable at
  0.5 Hz?
  **Verdict (2026-09-13):** yes, and it is what the `stats` package
  already does (`stats/collector.go:22-24`). If the benchmark in §9 shows
  any effect, move to `runtime/metrics`, which reads the same numbers
  without the stop-the-world, as a follow-up — the field set does not
  change. (recommended, adopted with the decision above)
- **Q4.** Should history retention for the four new metrics differ from the
  three existing ones?
  **Verdict (2026-09-13):** no. `MemorySink.Retain` is one number for every
  metric (`cluster/pkg/telemetry/telemetry.go:71-77`), the added cost is
  about 4 MB at eighteen members (§8), and a second retention knob would be
  a second thing to tune for no measured reason. Revisit if a durable sink
  lands (P13). (recommended, adopted with the decision above)
  **Build note (2026-09-14):** the number as built. `MemorySink.Retain`
  defaults to 1800 points and a `Point` is a `time.Time` plus a `float64`
  = 32 bytes, so 13 members x 7 metrics x 1800 x 32 B ~= 5.2 MB full, of
  which the four new metrics are ~3.0 MB. Same order as §8's estimate; the
  knob stays one number.
- **Q5.** Does the disk meter's threshold have a default, and what is it?
  **Verdict (2026-09-13):** yes, 85 percent used, drawn as a mark, firing
  nothing (§2 non-goals). It is a reading aid, and the number is a
  convention, not a policy; an operator who disagrees reads the ratio
  itself. (recommended, adopted with the decision above)
- **Q6.** Should the member's `GET /status` also serve the latest sample?
  **Verdict (2026-09-13):** yes, as part of slice 2 — it is one field on a
  route that already reports role, door, term, lease, sizes and compaction
  (`node/cmd/statefs-member/main.go:331-345`), and it is how an operator
  checks one member directly when the console disagrees with itself.
  (recommended, adopted with the decision above)
- **Q7.** When does the query service report its own resources?
  **Verdict (2026-09-13):** when it holds a cluster seat (RFC-0019 §13),
  not before. It already holds `CLUSTER_TOKEN`
  (`query/cmd/statefs-query/main.go:35`), but the existing self-report
  route binds a report to a registered node
  (`cluster/pkg/api/server.go:274-282`), and widening that bind to "or a
  cluster seat reporting about itself" is a door change that belongs with
  the seat work, not ahead of it. It uses the same `Resources` shape when
  it arrives. (recommended, adopted with the decision above)
- **Q8.** Should the unused `POST /api/v1/cluster/telemetry` route and its
  free-form map be retired now that the heartbeat carries the real thing?
  **Verdict (2026-09-13):** no, not in this build. It is the exact seam
  Q7 needs for the query service, and the console's `per_node[].reported`
  rendering (`ui/src/App.jsx:34`, `:44-45`) is its consumer. Revisit once
  Q7 lands and the map has a typed producer; retiring it before then
  removes the only path a non-node component has. (recommended, adopted
  with the decision above)
- **Q9.** Is `absent` a list of source names or a map of source to reason?
  **Verdict (2026-09-13):** a list of source names, with the reason
  implied by the platform (the block carries `platform`). A map of free
  text would be rendered by the console and is therefore a contract; a
  fixed vocabulary of source names is one it can translate. (recommended,
  adopted with the decision above)

## 13. Future work

- **The Prometheus face (Option C's second half)** — a `/metrics` handler
  over the same `pkg/resources` collector plus the engine's counters, so an
  operator who scrapes sees the numbers the console sees (I-5). Tracked
  here; revisit when an operator asks for a scrape endpoint, or when the
  first deployment runs a Prometheus. The exposure question — which port,
  and whether the ingress routes it — is decided then, not now.
- **Throughput control using these numbers** — §3 of the internal
  console-metering design note
  (quota, and a third input to the replication `Gate` beside replication
  lag and memtable pressure) is where memory-pressure-driven throttling
  would consume the memory readings this RFC makes available. It stays
  future and unscheduled; this RFC deliberately reads nothing back into a
  decision (I-6). Revisit when a quota policy object exists.
- **Durable telemetry history** — P13's open item, unchanged: the four new
  metrics travel with the three existing ones into whatever sink replaces
  the in-memory one, with no change here. Revisit when history surviving a
  directory restart is asked for.
- **`runtime/metrics` instead of `ReadMemStats`** — the same heap numbers
  without the stop-the-world pause (Q3). Revisit if the §9 cost
  confirmation shows any effect.
- **Per-namespace or per-index attribution** — not answerable from
  `getrusage` and out of scope (§2). Revisit only with a mechanism that can
  actually attribute, such as per-goroutine or per-request accounting.

## 14. Amendment — pressure, throttling, steal, network, memory events, garbage collection, disk in-flight (2026-09-14)

**Problem (2026-09-14).** The day after §10's seven slices were built,
the console the build produced showed disk I/O and network I/O, but not
the readings beyond them, such as disk queue length, CPU scheduling and
steal.

**Decision (2026-09-14).** Add the readings this section lists.

**The problem.** The block §6.2 shipped answers "how much is this member
using" and not "why is it slow", and on Kubernetes those are different
questions with different answers: a member pinned at its `cpu.max` quota
burns exactly its quota and no more, so `cpu_percent_core` reports a calm
number — 100 for a one-core limit — at the precise moment every request is
waiting, because the kernel is taking the process off the run queue for the
rest of each period and nothing in the sample says so. Throttling, run-queue
pressure and stolen time are the readings that separate "busy" from
"starved", and none of the three was collected. The second gap is the one
the problem names first: nothing in the block is about the network at all,
so a member slow because its replication feed is saturating the pod's
interface looks identical to a member that is merely idle, and the feed's
own byte counters live on the other side of the member boundary. The third
is what "disk queue length" has to become here: Linux exposes a queue depth
per *device*, in `/proc/diskstats`, never per container or per cgroup, so the
honest per-member equivalents are in-flight requests for the data
directory's device — labelled host-wide — and `io.pressure`, which is
per-cgroup and says how long this member's own tasks stalled waiting for
input and output. The fourth is a Go process's own stall source, garbage
collection, which the member can read exactly and no one outside it can.

**As found in code (2026-09-14, `02817368`).**

- The collector reads five sources and none of them is any of these.
  `probe` decides once at construction whether `sys/fs/cgroup/cpu.max`,
  `sys/fs/cgroup/memory.max` with `memory.current`, `proc/self/io`,
  `proc/self/status` and `proc/self/fd` exist
  (`pkg/resources/collector.go:84-92`), and `sample` calls exactly four
  readers plus the engine's fsync copy
  (`pkg/resources/collector.go:130-147`). Nothing in the tree reads
  `/proc/stat`, `/proc/net/dev`, `/proc/diskstats`, any cgroup
  `*.pressure` file, `cpu.stat`, `memory.events`, or `runtime/metrics`: a
  search for all seven across `pkg/`, `cluster/`, `node/`, `query/` and
  `stats/` returns nothing.
- The CPU reading that lies is `pkg/resources/cpu.go:17-59`.
  `CPUPercentCore` is a `getrusage` delta over the wall-clock gap
  (`:24-29`), and `CPUPercentLimit` is that same number divided by the
  quota read from `cpu.max` (`:57-58`). Both are honest about consumption
  and silent about whether the kernel refused to schedule the process:
  `cpu.stat`'s `nr_throttled` and `throttled_usec`, which sit in the same
  cgroup directory the limit is read from, are not opened.
- The absent-source vocabulary is a fixed list of six names
  (`pkg/resources/resources.go:13-20`), and D-R3's rule is enforced by
  construction: every reader appends its own source name to `absent`
  rather than writing a zero (`cpu.go:36`, `:43`, `:48`;
  `memory.go:30`, `:36`, `:45`, `:52`, `:57`; `io.go:21`, `:27`, `:36`,
  `:42`; `disk.go:31`, `:42`). New readings extend that vocabulary; they
  do not change the rule.
- The sampler derives every rate and ratio on the directory, from the
  member's raw cumulative counters, and already carries the two pieces of
  per-member previous-tick state that any new rate needs:
  `prevWritten` and `prevIOBytes`, keyed by the member's short id
  (`cluster/pkg/telemetry/sampler.go:48-50`), reset wholesale at the end
  of each tick (`:129-131`). The restart clamp is `max64(0, …)` on the
  delta (`:167`), the first-tick rule is the `ok` on the previous map
  (`:166`), and the staleness rule is one comparison against three sample
  intervals (`:144`, with `resourceStaleIntervals` at `:18`).
- The history endpoint answers a hard-coded list of seven metric names in
  one response (`cluster/pkg/api/telemetryhistory.go:55-58`), capped at a
  one-hour window (`:40`) and 1000 points per series (`:50`). Adding a
  series is adding a name to that list and a `Sample` to the tick.
- The event feed is a bounded ring of `{Time, Level, Node, Kind, Message}`
  with `Level` one of error, warn or info (`cluster/pkg/api/events.go:11-17`,
  the ring at `:19-35`, `add` at `:37-45`). `Server.RecordEvent` is
  exported for exactly this kind of producer — "so background loops (e.g.
  the reaper) can surface operational events to the console"
  (`cluster/pkg/api/server.go:730-734`) — and the console renders the feed
  with per-level colour and a node filter, with no per-kind knowledge at
  all (`ui/src/components/EventsPanel.jsx:4-5`, `:14-23`). A new kind of
  event therefore needs no console change.
- The sampler is constructed one line away from the server that owns the
  feed (`cluster/cmd/statefs-node-cluster/main.go:94-97`), so an emitter
  wired there needs no new dependency in either direction.
- The heartbeat's whole relationship with the collector is eleven lines
  that never wait and never sample (`node/loops.go:311-331`), called at
  `node/loops.go:379`. Nothing in this section changes it.
- The console's member table already ends its resource run at `disk`
  (`ui/src/components/GroupsPanel.jsx:201-203`); the drawer's header tiles
  are `mem` and `goroutines` (`ui/src/App.jsx:242-243`); the connectivity
  panel's chart list is six entries rendered in a three-column grid
  (`ui/src/components/ConnectivityPanel.jsx:37-44`, the grid at `:238-244`);
  the group roll-up is four tiles — max cpu, max memory, min disk free, io
  total (`ui/src/components/GroupInsights.jsx:98-137`).
- The drill's oracles are lettered, not numbered: A, A-prime, B and C
  (in the resource smoke test), so the two this amendment adds land
  as D and E.

### 14.1 Decisions — D-R6…D-R10

All decided 2026-09-14. Every one of them
rides the collector, the heartbeat block, the sampler, the history endpoint
and the console routes that §10 built. None adds a route, a credential, a
poll, or a second collector.

- **D-R6 — throttling, pressure and steal are read together, because
  separately none of them answers the question.** The member reports
  cgroup v2 `cpu.stat`'s `nr_periods`, `nr_throttled` and `throttled_usec`
  raw, the pressure object's `avg10` values (for the console's tiles) and
  cumulative `*_total_us` values (for the directory's sampler to derive a
  rate from — §14.6) from `cpu.pressure`, `memory.pressure` and
  `io.pressure`, and its host's steal percentage from `/proc/stat`.
  *Chosen over* reporting only the throttled counters (a member can be
  starved without being throttled — waiting behind other containers
  on the node, which is what `cpu_some_avg10` measures and the quota
  counters cannot see); over reporting only pressure (pressure does not say
  whether the ceiling is this member's own quota or the node's contention,
  which is exactly the difference between "raise the limit" and "move the
  container"); and over a per-core breakdown or the load average, both
  rejected in 14.2.
  **Amended 2026-09-14 (review fixes, second pass), two corrections to
  the build:** first, `cpu_throttled_ratio` is `nr_throttled`'s delta over
  `nr_periods`'s delta — enforcement periods throttled over periods
  elapsed — never `throttled_usec`'s delta over wall-clock time: the
  latter sums across every CPU a multi-core member has, so it routinely
  exceeds the wall-clock gap and pins the ratio at its 1.0 clamp instead of
  reading the true share (finding 1, caught on a live multi-core member).
  Second, every cgroup file `cpu.stat`, `cpu.pressure`, `memory.pressure`
  and `io.pressure` amend reads is opened under the member's OWN resolved
  cgroup leaf — `/proc/self/cgroup`'s unified (`0::`) line joined onto the
  cgroup mount — never the mount root directly: a mount that exposes the
  HOST's whole cgroup hierarchy rather than the member's own leaf (a
  hostPath mount, a privileged pod) otherwise makes every pressure and
  throttling reading the HOST's, not the member's. The resolved directory
  is trusted only when it carries a non-root marker (`memory.current`,
  `cpu.max` or `memory.events`); without one, both sources report absent
  (finding 2, caught on a live cgroup v2 kernel 6.12).
- **D-R7 — network bytes are read from `/proc/net/dev`, summed
  over every interface except `lo`, and reported raw.**
  **Amended 2026-09-14 (review fixes, third pass): bytes ONLY.** The
  original build also read and serialised `network_rx_packets` and
  `network_tx_packets`, and nothing ever consumed them — no series, no
  tile, no rule anywhere in this section says what a reader would do with
  a packet count that the byte counters beside it do not already answer.
  A field on the wire that nothing reads is a field that can drift wrong
  without anyone noticing, so the two were dropped rather than left
  pending a consumer that was never designed (finding 9 of the second
  review). *Chosen over*
  instrumenting the replication feed and the HTTP handlers (that counts
  what statefs sent, not what the pod's interface moved, so it would miss
  the cold-tier uploads, the Postgres traffic and the index fan-out, and it
  would put counters on the data path, which I-1 forbids); over per-
  interface reporting (the block must not grow with the pod's interface
  count, and a member with one interface is the deployed case); and over
  omitting the loopback exclusion (a member talking to a sidecar over
  `lo` would then chart as network-saturated when nothing left the pod —
  containers in a pod share one network namespace, so network scope is per
  pod, unlike the cgroup readings elsewhere in this section, which are per
  container).
- **D-R8 — memory events become events, not series.** An increase in
  `memory_oom_kills` between two stored heartbeats writes one entry into
  the existing event feed at level error. *Chosen over* charting either
  counter as a series (a step function on a line chart is the least
  readable form of a discrete event, and the operator's question is "when
  did this happen", which the event feed answers with a timestamp and a
  member); and over doing nothing with them (the whole point of reading
  `memory.events` is that it is the one reading that says something about
  the limit actually happened, rather than merely being approached).
  **Amended 2026-09-14 (review fixes, second pass): the warn event's
  trigger moved from `memory_limit_hits` to the new `memory_oom_events`
  counter, at most once per minute per member.** `memory.events`' `max`
  key rises whenever usage merely REACHES the cgroup limit, which reclaim
  succeeds at far more often than it fails — a storage member's page cache
  routinely sits at its ceiling in healthy steady state, so the original
  build's warn trigger fired continuously on members that were never
  actually in trouble (finding 3, caught on a live member). The fix reads
  `memory.events`' distinct `oom` key instead (reclaim FAILED and the
  kernel entered the OOM path, whether or not a kill followed) as
  `memory_oom_events`, and keeps `memory_limit_hits` as a reading only —
  no event derives from it. §14.6 has the full normative rule; the
  baseline that rise is measured against also moved, in the same fix — see
  D-R8's continuation below and finding 6.
  **Also amended 2026-09-14: the comparison baseline moved onto the
  instance row.** A deployment can run two directory replicas behind one
  Postgres store; the original build's baseline was a map in EACH
  replica's own process memory, so two replicas comparing the same
  member's rising counter could each independently treat it as a fresh
  "first" observation, depending on which replica a given heartbeat
  happened to land on (finding 6, caught on a live two-replica
  deployment). `HeartbeatInstance` now returns the instance's PREVIOUS
  `resources_json` — read back inside the SAME atomic statement that
  stores the new one, via a CTE that `SELECT`s the old row `FOR UPDATE`
  before the `UPDATE` applies, joined into the `UPDATE`'s own `FROM`
  clause (a scalar subquery in `RETURNING` was tried first and silently
  answered `NULL` against Postgres 16's planner for a `FOR UPDATE` CTE not
  otherwise joined into the statement — the join form is required, not
  stylistic preference) — so the directory compares against the ROW's own
  previous block rather than either replica's memory. What remains
  in-memory is only the OOM-events warn event's rate-limit clock, which is
  a much smaller and non-critical inconsistency if two replicas'
  clocks briefly disagree, unlike the comparison baseline itself.
- **D-R9 — garbage collection is read from `runtime/metrics`, not
  `ReadMemStats`.** `gc_pause_p99_ns` comes from the
  `/gc/pauses:seconds` histogram. *Chosen over*
  `MemStats.PauseNs` and `MemStats.GCCPUFraction` (the first is a 256-entry
  circular buffer whose p99 depends on how many collections happened to
  fit, the second is a lifetime average that never moves once a process has
  been up for a day — and Q3 already recorded `runtime/metrics` as the
  direction of travel); and over omitting garbage collection entirely (it
  is the one stall source inside a Go member that no external tool can
  attribute, and it is free to read).
  **Amended 2026-09-14 (review fixes, second pass): `gc_cpu_fraction` is
  renamed `gc_cpu_share`, and its denominator changes from
  `runtime/metrics`' own `/cpu/classes/total:cpu-seconds` to the PROCESS's
  own CPU-seconds delta (getrusage user+system, the same source
  `cpu_percent_core` reads).** `/cpu/classes/total:cpu-seconds` grows at
  GOMAXPROCS × wall clock, so on every multi-core member the original
  build's fraction UNDERSTATED GC's true share of the process's own CPU
  time — a member whose process used one real CPU-second in a gap, half of
  it in GC, reported roughly 6% on an 8-core member instead of the true
  50% (finding 7, caught by inspection against a live multi-core member).
  The field is renamed to force the corrected meaning onto anyone reading
  the JSON rather than silently changing what the same name means. Both GC
  fields also become POINTERS with `omitempty` (`gc_pause_p99_ns`,
  `gc_cpu_share`) — see the rollout note under §14.8's accepted drawbacks,
  now retracted: the collector on THIS build always fills both, but a
  member still on an older build sends neither key, and the sampler must
  chart no GC series for it rather than the false-zero flat line the
  original plain-field design produced (finding 9).
  **Also amended 2026-09-14 (review fixes, third pass): `gc_cpu_share`
  gains the console consumer it was missing.** As built it was computed,
  renamed, tested and serialised — and read by nothing: no series, no
  tile, no rule. The drawer's header now carries a `gc cpu share` tile
  beside `gc pause p99 (lifetime)` (§14.5's table), which is the reading's
  natural home: the pause p99 says how long one stop was, the share says
  how much of this process's own CPU collection is costing right now, and
  the pair is the whole of what a Go member can say about its own
  collector. The alternative was dropping the field the way D-R7's packet
  counts were dropped; it was rejected because unlike a packet count the
  share answers a question nothing else in the block answers, and finding
  7 had just corrected its denominator to make it answer that question
  honestly.
- **D-R10 — disk depth is in-flight requests plus busy time for the data
  directory's device, labelled host-wide.** `disk_in_flight` is field 9
  and `disk_io_time_ms` field 10 of the `/proc/diskstats` line whose
  major:minor matches `stat(dataDirectory).Dev`; both are absent when no
  line matches. *Chosen over* a per-container queue length (Linux does not expose
  one — 14.2), and over reporting the device's whole read/write counters
  (the member's own bytes are already in `/proc/self/io`, and the device
  totals would double-count them while adding four more fields).

### 14.2 Options considered, and the rejected ones

- **A per-core CPU breakdown** (`/proc/stat`'s `cpu0`, `cpu1`, … lines, or
  per-CPU cgroup accounting) — **rejected.** Inside a container those lines
  describe the *host's* cores, not the member's share of them, so a member
  with a 1-core quota on a 32-core node would report 32 columns of numbers
  it has no relationship to. It also breaks the one size property the block
  has: §6.3's contract is that the block does not grow with anything, and
  a per-core reading grows with the node the pod landed on. The reading
  that actually answers "is this member's CPU contended" without that
  problem is `cpu.pressure`, which is per-cgroup, and D-R6 takes it.
- **The load average** (`/proc/loadavg`, or the engine's own EWMA gauges at
  `pkg/engine/metrics/metrics.go:24-28`) — **rejected** for the member block.
  `/proc/loadavg` inside a container is the host's, so on a shared node it
  moves for reasons that have nothing to do with this member, and a reader
  who does not know that will draw exactly the wrong conclusion from it.
  The engine's EWMA gauges are a different number with the same name —
  they are this process's own CPU smoothed at three time constants — and
  publishing both under "load" would guarantee the confusion. Pressure
  replaces it honestly: `cpu_some_avg10` is a percentage of time this
  cgroup's tasks were runnable and not running, which is what a reader
  wants the load average to mean.
- **A per-container disk queue length** — **rejected, because it does not
  exist.** `/proc/diskstats` is per block device; `io.stat` in cgroup v2
  carries per-cgroup bytes and operations but no queue depth; and nothing
  in the kernel attributes in-flight requests to a cgroup. The honest
  equivalent is the pair D-R10 takes: in-flight for the device, labelled
  host-wide so no one reads it as this member's own, and `io_some_avg10`
  from `io.pressure`, which *is* per-cgroup and is the reading that says
  this member's tasks stalled on input and output.
- **A Prometheus node exporter beside each member**, which would supply
  steal, diskstats, pressure and network for free — **rejected**, for the
  reason §3 Option B was rejected and recorded in D-R1: it makes statefs's
  own console depend on an operator-run second system, so on a bare rig, a
  kind rig or a laptop the new columns would be blank exactly where a
  developer needs them. The node exporter is also the wrong scope — it
  reports the node, and every reading here except steal and diskstats is
  deliberately per container.
- **Charting `memory_oom_kills` as a series** — **rejected**, and the
  reasoning is D-R8's: a monotone step function is the least readable way
  to show a discrete event, and the event feed already carries a
  timestamp, a member and a level that the console already renders
  (`ui/src/components/EventsPanel.jsx:14-23`).
- **Deriving the throttled ratio on the member** — **rejected**, for
  consistency with §6.2's standing rule that cumulative counters are
  reported raw and every rate and ratio is derived by the directory's
  sampler from consecutive reports. One exception is taken, deliberately,
  and it is `cpu_steal_percent`: see Q16.

### 14.3 Invariants continued from §7

I-1 through I-6 hold unchanged and are not restated. What each one means
for the readings this section adds:

- **I-1 — the data path never pays.** Every new reading is a file read on
  the collector's own goroutine, in the same `sample` call as the existing
  five (`pkg/resources/collector.go:130-147`). Nothing about the network
  reading instruments the feed or a handler, which is the form D-R7
  rejected precisely because it would have put a counter on the data path.
- **I-2 — a heartbeat is never delayed.** Unchanged, and it is why the new
  readings go in the collector rather than in `buildHeartbeat`:
  `freshResources` stays one non-blocking pointer read with a staleness
  drop (`node/loops.go:311-331`). `/proc/diskstats` on a stalled device can
  block for the same reason `statfs` can, and it blocks the same goroutine
  and nothing else.
- **I-3 — absent is absent, never zero.** Six new source names join the
  vocabulary at `pkg/resources/resources.go:13-20`: `cgroup_cpu_stat`,
  `proc_stat`, `psi`, `cgroup_memory_events`, `proc_net_dev` and
  `diskstats`. A kernel that omits `cpu_full_avg10` omits that one key
  rather than reporting it as zero, and a data directory with no
  `/proc/diskstats` match names `diskstats` rather than reporting an
  in-flight depth of zero, which would read as a perfectly idle device.
- **I-4 — additive in both directions.** Every new field is `omitempty` on
  a struct both sides already exchange, inside a block that is already
  optional. A member on the §10 build sends the block without them and a
  directory on the §10 build ignores them.
- **I-7 (new) — a host-wide reading is labelled host-wide, everywhere it
  is shown.** `cpu_steal_percent`, `disk_in_flight` and `disk_io_time_ms`
  describe the node or a device on it, not this member's share of either.
  Two members on the same node will report the same steal and the same
  in-flight depth, and a reader who takes either as per-member will blame
  the wrong pod. The label belongs in the field's documentation comment,
  in the console column's caption, and in the roll-up tile, not only here.
- **The block stays per member and bounded.** D4-1's cap still does not
  apply, because nothing added is keyed by namespace, index or tenant, and
  nothing added grows with the namespace count, the core count, the
  interface count or the device count. That is what the per-core option in
  14.2 was rejected for.

### 14.4 Scenarios

Continuing §7's S1…S7.

- **S8 — a member throttled at its limit.** A pod with `cpu.max` set to
  one core saturates it. `cpu_percent_core` reads about 100 and stops
  rising — a modest-looking number, and the one §6.2 would have shown
  alone. `cpu_throttled_ns` climbs by a large fraction of each period, so
  the sampler's `cpu_throttled_ratio` rises toward the share of wall time
  the kernel spent refusing to schedule the process, and `pressure_cpu_some`
  rises with it. The console's `throttled` column and the worst-member
  throttled chart move while the CPU chart sits flat, which is the exact
  discrimination this amendment is for. Holds **I-6**: nothing reads the
  ratio back into a decision — no admission control, no promotion, no
  placement.
- **S9 — an OOM kill.** The member's cgroup `memory.events` `oom_kill`
  goes from 0 to 1. The next heartbeat carries `memory_oom_kills: 1`; the
  directory's heartbeat handler compares it against the 0 it held from
  this instance's PREVIOUS heartbeat and writes exactly one event, at
  level error, naming the member. The heartbeat after that compares 1
  against 1 and writes nothing, which is what "exactly one" means. The
  member's very first heartbeat writes nothing either, whatever it
  carries: a member that had already been OOM-killed before this directory
  ever heard from it was not killed during any window this directory
  observed. Holds **I-6**: the event is a report, and the member's
  liveness is still decided by the existing reaper path.
  **The case this does not catch,** recorded rather than papered over: a
  kill that takes the whole member process leaves nobody to read the
  counter, and the restarted container gets a fresh cgroup whose counter
  reads 0 — so that kill is reported by the existing SUSPECT-then-DEAD
  liveness path and by `memory_limit_hits` climbing beforehand, not by an
  OOM event. See Q17.
- **S10 — a kernel without `cpu_full_avg10`.** `cpu.pressure` on many
  kernels prints a `some` line and no `full` line for CPU, because full CPU
  stall is not a meaningful state for a cgroup with runnable tasks. The
  parser omits the `cpu_full_avg10` key from the `pressure` object and
  reports every key it did read. `psi` is *not* named in `absent`, because
  pressure was read — a missing key inside a present object is the finer
  grain of the same I-3 rule, and the console's memory and io pressure
  values are unaffected.
- **S11 — an overlay data directory with no diskstats match.** The data
  directory sits on an overlay filesystem, or a network mount, whose
  `stat().Dev` major:minor matches no line in `/proc/diskstats`. Both disk
  depth fields are omitted and `diskstats` is named in `absent`. The
  console's disk depth reads an em dash with the reason, `io_some_avg10`
  keeps answering the same question from the cgroup's side, and the disk
  *space* meter from §6.2 is untouched — it comes from `statfs`, which
  works on an overlay. Holds **I-3**.
- **S12 — a member restart.** `cpu_throttled_ns`, `network_rx_bytes`,
  `network_tx_bytes` and `disk_io_time_ms` all restart from a fresh
  counter — zero for the cgroup and interface counters, and for the device
  counters a value unrelated to the previous one, because a new container
  can land on a different node. Every derived series takes the same
  `max64(0, …)` restart clamp `ingest_rows_s` and `io_bytes_s` already
  take (`cluster/pkg/telemetry/sampler.go:121`, `:167`), so the first
  derived value after a restart is zero rather than a negative spike, and
  `gc_cpu_fraction` is zero on the member's own first sample for the same
  reason `cpu_percent_core` is (S3). Holds **I-3** and **I-4**.

### 14.5 C3 and C4 delta

C0, C1 and C2 are unchanged: no new actor, no new container, no new flow.
The delta is inside two of the boxes C2 already draws.

**C3 — inside the collector (delta only).** `sample` gains SEVEN readers
beside the five at `pkg/resources/collector.go:130-147`, and `probe` gains
SIX path checks beside the five at `:84-92` (the seventh reader, garbage
collection, has nothing to probe). Each reader is its own file in
`pkg/resources`, named for what it reads, and each one's scope — per container or
host-wide — is stated at the function that reads it:

| New reader | File | Reads | Scope | Probe | Absent name |
|---|---|---|---|---|---|
| throttling | `throttle.go` | cgroup v2 `cpu.stat` | per container | `sys/fs/cgroup/cpu.stat` exists | `cgroup_cpu_stat` |
| pressure | `pressure.go` | `cpu.pressure`, `memory.pressure`, `io.pressure` | per container | ALL THREE exist | `psi` |
| steal | `steal.go` | `/proc/stat` first `cpu` line | **host-wide** | `proc/stat` exists | `proc_stat` |
| memory events | `memoryevents.go` | cgroup v2 `memory.events` | per container | `sys/fs/cgroup/memory.events` exists | `cgroup_memory_events` |
| network | `network.go` | `/proc/net/dev` | per pod (containers in a pod share one network namespace) | `proc/net/dev` exists | `proc_net_dev` |
| disk depth | `diskstats.go` | `/proc/diskstats`, the line matching the data directory's device | **host-wide** | `proc/diskstats` exists | `diskstats` |
| garbage collection | `gc.go` | `runtime/metrics` | this process | none — always present | never absent |

The disk-depth reader resolves `stat(dataDirectory).Dev` ONCE per process
and caches it, rather than on every sample: a mounted volume's major:minor
cannot change under a running member, and `stat` on a stalled device blocks
for the same reason `statfs` does — which is why §6.3 put the disk-space
reading on a fifteen-tick cadence in the first place.

**C3 — inside the console (delta only).** No new route and no new poll;
every value below rides the group view and the history response the panels
already poll. One value — `cpu_throttled_ratio` — is a derived series, so
it can only come from the history endpoint, and the group drawer now has
two consumers of that endpoint (the member table and the roll-up) while the
groups panel mounts a member table per group. A poll per consumer would
therefore have been N polls, so the existing GroupInsights poll was lifted
into one shared module, `ui/src/telemetryLatest.js`: one 2s poll for the
whole console, reference-counted to the components subscribed to it, fanned
out as `{ metric: { group: { instance id: latest value } } }` — keyed by
the FULL instance id, which is the series identity (§14.6), and shortened
only for display. The poll COUNT is unchanged — one before, one after.

Two rules the shared module carries that a per-component poll did not have
to (review fixes, third pass). Its window is **10 seconds**, not the two
minutes the first build asked for: the sink thins a window to at most
`max` points on a stride anchored to absolute bucket time
(`MemorySink.thin`), so a 2m window capped at 5 points kept one bucket in
twelve — one point per ~24s, which made the "latest value" up to 24
seconds old on tiles refreshing every 2s. A 10s window is about five
buckets at the sample cadence, and a cap well above that makes thinning
short-circuit, so the last point really is the last tick. And the module's
snapshot is **cleared** — `null`, which every caller renders as an em dash
— when a poll fails and when the last subscriber unmounts, rather than
being held in module scope for the next component that mounts: a value
with no idea how old it is, rendered as this instant's reading, is the
fabricated-number failure I-3 exists to prevent, wearing a different hat.

| Where | Today | Delta |
|---|---|---|
| Member table (`ui/src/components/GroupsPanel.jsx:201-203`) | the resource run ends at `disk` | a "why is it slow" group after it: `throttled` (percent, one decimal, per container), `pressure c/m/i (cgroup)` (cpu, memory and io `some` values on one unwrapped line), `steal (host)` (percent, host-wide — I-7's label is in the column header, and the reason is in each cell's tooltip). Em dash when absent |
| Drawer header tiles (`ui/src/App.jsx:242-243`) | `mem`, `goroutines` | `gc pause p99 (lifetime)`, in milliseconds, and `gc cpu share`, as a percent, beside them. The pair is `gc_pause_p99_ns` and `gc_cpu_share`'s only consumer, and D-R9 requires them to have one. Em dash for a member whose block carries neither key (an older build — both fields are pointers, finding 9) |
| Connectivity charts (`ui/src/components/ConnectivityPanel.jsx:37-44`) | six entries, three per row (`:238-244`) | two more: network bytes per second (total, with the member spread band) and cpu throttled (worst member's ratio) |
| Group roll-up (`ui/src/components/GroupInsights.jsx:98-137`) | max cpu, max memory, min disk free, io total | max throttled and max io pressure, each naming the member that holds it and each labelled per-container (cgroup); both read the shared history poll and the instance block respectively, neither adds a fetch |
| Event feed (`ui/src/components/EventsPanel.jsx:14-23`) | renders whatever the feed carries, by level | nothing to change — OOM kills and limit hits arrive as ordinary events. Verify by screenshot rather than by assumption |

**C4 — the one new path: a memory event becomes a console event.** This is
the only place in the design where a reading turns into something other
than a point on a chart, so it is the path worth drawing. The edge is
detected on the HEARTBEAT HANDLER, not on the telemetry sampler's tick —
see the event rule in §14.6 for why.

```mermaid
sequenceDiagram
  participant K as kernel
  participant C as member collector
  participant H as heartbeat loop
  participant D as directory heartbeat handler
  participant R as resourceEventTracker
  participant E as event feed
  K->>C: memory.events oom_kill goes from 0 to 1
  C->>C: publish the sample carrying memory_oom_kills 1
  H->>D: POST .../instances/{id}/heartbeat with the block, oom kills 1
  Note over H,D: the heartbeat is unchanged -- one more number in a block it already carries
  D->>R: observe(instance, resources, now)
  R->>R: this instance's last-seen count was 0, this reading is 1
  R->>E: one event, level error, filed under the GROUP, naming the member
  D->>H: 200, the ack, whatever the tracker decided
  H->>D: next heartbeat, oom kills 1 again
  R->>R: equal, so no event -- a DECREASE is a fresh container cgroup, also no event
  Note over R: a FIRST reading for an instance never emits -- there is nothing to compare against
```

Omits: the limit-hit path, which is the same comparison at level warn with
a one-per-minute-per-member rate limit; the kill that takes the whole
process, which produces no event at all and is S9's recorded case; the
tracker's eviction (deregistration forgets a member, and a cap bounds the
map against members that die without deregistering); and everything else
the heartbeat carries.

### 14.6 Ports and contracts (normative)

**Amended 2026-09-14 (review fixes, second pass).** This section is
rewritten in place rather than appended-to: the build it originally
described shipped nine findings from an independent reviewer's read of the
live behaviour, several of which change the shape below. Where a rule
changed, the amendment is named inline; §14.1's D-R6/D-R8/D-R9 carry the
decision-level story.

**The block's new fields.** Appended to the `Resources` structure at
`pkg/resources/resources.go`. Every pointer field is an absent reading
under D-R3's rule; the two garbage-collection fields are filled by THIS
collector on every sample it takes, but are themselves pointers now (see
finding 9, below the struct) so that a member still running an OLDER
build — which sends neither key at all — charts no GC series rather than
a false zero.

```go
// Cumulative CPU throttling from cgroup v2 cpu.stat, read from the
// member's OWN resolved cgroup directory (finding 2): CPUPeriods is
// nr_periods, the enforcement periods elapsed; CPUThrottledPeriods is
// nr_throttled, how many of those the cgroup was throttled in -- the pair
// the sampler derives cpu_throttled_ratio from (finding 1). throttled_usec
// is read in microseconds and reported in nanoseconds, kept as a raw
// reading only -- the ratio is never derived from it (see below).
CPUPeriods          *int64 `json:"cpu_periods,omitempty"`
CPUThrottledPeriods *int64 `json:"cpu_throttled_periods,omitempty"`
CPUThrottledNs      *int64 `json:"cpu_throttled_ns,omitempty"`

// HOST-WIDE (I-7): the node's stolen time over this sample's gap, from
// /proc/stat's first cpu line. Two members on one node report the same
// number, and it is about the hypervisor, not about either of them.
// guest and guest_nice are excluded from the total jiffy count the ratio
// divides by -- the kernel already counts a guest VCPU's time inside user
// (or nice), so including them double-counts it and dilutes steal's true
// share (finding 8).
CPUStealPercent *float64 `json:"cpu_steal_percent,omitempty"`

// Pressure stall information, per container, read from the member's OWN
// resolved cgroup directory, never a bind-mounted host root (finding 2).
Pressure *Pressure `json:"pressure,omitempty"`

// Cumulative cgroup v2 memory.events counters (finding 3). MemoryOOMKills
// (oom_kill) is a task actually killed -- the unconditional ERROR event.
// MemoryOOMEvents (the distinct "oom" key) is usage reaching the limit
// with reclaim FAILING, whether or not a kill followed -- the
// rate-limited WARN event. MemoryLimitHits (max) is usage merely
// reaching the limit, which reclaim succeeds at far more often than it
// fails -- a reading only, no event derives from it.
MemoryOOMKills  *int64 `json:"memory_oom_kills,omitempty"`
MemoryOOMEvents *int64 `json:"memory_oom_events,omitempty"`
MemoryLimitHits *int64 `json:"memory_limit_hits,omitempty"`

// Cumulative /proc/net/dev BYTE totals, summed over every interface
// except lo. Raw counters -- the sampler derives the rate. Bytes only:
// the packet counts the original build also carried were consumed by
// nothing, and are gone (D-R7, amended).
NetworkRxBytes *int64 `json:"network_rx_bytes,omitempty"`
NetworkTxBytes *int64 `json:"network_tx_bytes,omitempty"`

// HOST-WIDE (I-7), for the data directory's own device only: requests in
// flight now, and cumulative milliseconds the device spent doing input
// and output. Absent when no /proc/diskstats line matches the device.
DiskInFlight  *int64 `json:"disk_in_flight,omitempty"`
DiskIOTimeMs  *int64 `json:"disk_io_time_ms,omitempty"`

// Garbage collection, from runtime/metrics (finding 9: pointers, not
// plain fields -- an OLD member's block sends neither key, and must chart
// no series, not a false zero; THIS collector always fills both).
// GCPauseP99Ns is the p99 of the /gc/pauses:seconds histogram over the
// PROCESS LIFETIME, not over the sample gap. GCCPUShare (renamed from
// GCCPUFraction/gc_cpu_fraction, finding 7) is GC's share of the
// PROCESS's own CPU -- getrusage user+system, not runtime/metrics' own
// /cpu/classes/total:cpu-seconds, whose GOMAXPROCS x wall-clock
// denominator understated the share on every multi-core member -- over
// the sample gap, and is 0 on the first sample.
GCPauseP99Ns *int64   `json:"gc_pause_p99_ns,omitempty"`
GCCPUShare   *float64 `json:"gc_cpu_share,omitempty"`
```

```go
// Pressure is one reading of cgroup v2's pressure stall information: the
// avg10 values from cpu.pressure, memory.pressure and io.pressure, as
// percentages, exactly as the kernel prints them, for the console's
// tiles -- AND the cumulative *_total_us counters (microseconds) the
// kernel also prints on every line, for the directory's sampler to derive
// the pressure_*_some SERIES from (finding 5: a delta of two total_us
// readings over the member's own SampledAt gap, never a delta of the
// kernel's own smoothed avg10, which is not a value two readings can be
// differenced to produce a rate from). cpu_full_avg10/cpu_full_total_us
// are pointers because "full" is the one line many kernels omit for CPU,
// and an omitted key is OMITTED, never zeroed (S10); the rest are always
// present together with Pressure itself.
type Pressure struct {
    CPUSomeAvg10   float64  `json:"cpu_some_avg10"`
    CPUSomeTotalUs int64    `json:"cpu_some_total_us"`
    CPUFullAvg10   *float64 `json:"cpu_full_avg10,omitempty"`
    CPUFullTotalUs *int64   `json:"cpu_full_total_us,omitempty"`

    MemorySomeAvg10   float64 `json:"memory_some_avg10"`
    MemorySomeTotalUs int64   `json:"memory_some_total_us"`
    MemoryFullAvg10   float64 `json:"memory_full_avg10"`
    MemoryFullTotalUs int64   `json:"memory_full_total_us"`

    IOSomeAvg10   float64 `json:"io_some_avg10"`
    IOSomeTotalUs int64   `json:"io_some_total_us"`
    IOFullAvg10   float64 `json:"io_full_avg10"`
    IOFullTotalUs int64   `json:"io_full_total_us"`
}
```

Normative rules for the readers, extending §6.3's:

- A reader MUST report cumulative counters raw. It MUST NOT derive a rate
  or a ratio on the member. The one exception is `cpu_steal_percent`,
  which MUST be derived on the member over its own sample gap, for the
  reason in Q16.
- The network reader MUST sum the receive and transmit BYTE counters over
  every interface in `/proc/net/dev` except `lo`, and MUST NOT report
  per-interface figures. It MUST NOT report packet counts: nothing in this
  design consumes one (D-R7, amended 2026-09-14).
- The steal reader's total jiffy count MUST exclude `guest` and
  `guest_nice` — the kernel already counts a guest VCPU's time inside
  `user` (or `nice`), so summing all ten fields double-counts it and
  dilutes steal's true share of the total (finding 8).
- The disk-depth reader MUST resolve the device by matching
  `stat(dataDirectory).Dev`'s major and minor against the `/proc/diskstats`
  line, and MUST report both fields absent, naming `diskstats`, when no
  line matches. It MUST NOT fall back to another device.
- A pressure reading MUST omit `cpu_full_avg10`/`cpu_full_total_us` when
  the kernel does not print a "full" line, rather than reporting either as
  zero, and MUST NOT name `psi` in `absent` when it read the pressure
  files successfully. It MUST name `psi`, and omit the whole object, when
  they do not exist at all — which means ALL THREE of `cpu.pressure`,
  `memory.pressure` and `io.pressure`: a cgroup hierarchy either has
  pressure stall information or it does not, so the probe requires the
  three together. The tolerance for a missing `full` line is
  `cpu.pressure`'s alone, because "full" is not a state the CPU scheduler
  can put a cgroup in; `memory.pressure` and `io.pressure` always print
  one, so a missing `full` line there is a malformed source and the whole
  reading is absent rather than half-reported with a fabricated zero.
- **Finding 2 (cgroup path resolution).** Every cgroup file `cpu.stat`,
  `cpu.pressure`, `memory.pressure`, `io.pressure` and `memory.events`
  reads MUST be opened under the member's own resolved cgroup directory —
  `/proc/self/cgroup`'s unified (`0::`) line joined onto the cgroup mount
  under root (`/sys/fs/cgroup<path>`), falling back to the mount root
  itself only when `/proc/self/cgroup` cannot be read or carries no
  unified line. `cpu.stat` and every `*.pressure` file MUST be trusted
  only when that resolved directory carries at least one non-root marker
  — `memory.current`, `cpu.max` or `memory.events` — present in it;
  without one, `cpu_throttled_periods`/`cpu_throttled_ns` and `pressure`
  MUST both report absent, naming `cgroup_cpu_stat` and `psi`
  respectively, rather than reporting the HOST's throttling and pressure
  as the member's own.
- Every host-wide reading MUST be documented as host-wide at its field and
  labelled host-wide wherever the console shows it (I-7).

**The event rule (normative).** The producer is still the HEARTBEAT
HANDLER, `handleInstanceHeartbeat` (`cluster/pkg/api/groups.go`), through
`resourceEventTracker` (`cluster/pkg/api/resourceevents.go`), writing into
the existing event feed.

*Chosen over the telemetry sampler's tick,* for the two reasons the
original build recorded: the tick walks ACTIVE groups only, so a kill on a
member whose group left the roster between the reading and the next tick
would never be compared at all; and the heartbeat is where the reading
actually arrives, which makes the comparison per-report rather than
per-two-seconds.

**Amended 2026-09-14: the comparison baseline moved onto the instance row
(finding 6).** The original build held the baseline in a map on `Server`,
reasoning that "Postgres's `HeartbeatInstance` is a blind UPDATE with no
read-back of the prior `resources_json`" — true of the build at the time,
and now fixed instead of worked around: `HeartbeatInstance`
(`cluster/pkg/postgres/instances.go`) now returns the instance's PREVIOUS
`resources_json`, read back inside the SAME atomic statement that stores
the new one, via a CTE that `SELECT`s the old row `FOR UPDATE` and is then
JOINED into the `UPDATE`'s own `FROM` clause (a scalar subquery reference
to the CTE from `RETURNING` was tried first and verified, against
Postgres 16, to silently answer `NULL` — the join form is required). This
fixes the two-replica deployment shape, two directory replicas behind
one store: a baseline held in either replica's own process memory let each
one independently treat the SAME counter rise as a fresh "first"
observation, depending on which replica a given heartbeat happened to
land on. `resourceEventTracker.observe` now takes the previous AND current
blocks as arguments (`observe(instanceID, previous, current
*resources.Resources, now time.Time)`) rather than comparing against its
own map; what remains in the tracker's map is only the OOM-events
rate-limit clock (below), which stays in memory because a brief
disagreement between two replicas' rate-limit clocks is a small,
non-critical imprecision, unlike the comparison baseline itself.

- When a member's `memory_oom_kills` is greater than the PREVIOUS stored
  block's value for that instance, the directory MUST record exactly one
  event: level `error`, `Node` the member's GROUP id, and a message naming
  the INSTANCE and the increase — "member `<instance id>` OOM-killed N
  time(s)".
  **Amended 2026-09-14 (review fixes, third pass): `Node` is the group,
  not the instance.** `Event.Node` is the feed's group axis and nothing
  else: `GET /api/v1/cluster/events?node=` matches it against group ids,
  the console's filter is populated from the group list
  (`ui/src/components/EventsPanel.jsx`), and every other producer in the
  tree — promotion, eviction, repin, reap, namespace verbs — files under a
  group id or under `""` for a cluster-level event. An event filed under
  an INSTANCE id therefore appeared under no filter at all except "all",
  which is exactly where an operator investigating one group does not
  look. The member is named in the message, which is the only place a
  per-member fact belongs in a feed whose axis is the group.
  `HeartbeatInstance` answers the group alongside the previous block, in
  the same observation (`cluster.HeartbeatObservation`), because the
  instance row is where both already live.
- It MUST record no event when the counter is equal, when it is smaller,
  or when no previous block is held (including a previous block that
  itself carried no such counter). A smaller value is a fresh container
  cgroup after a restart and MUST NOT be reported as a kill; a first
  observation, or a comparison with nothing on one side, has nothing
  meaningful to compare against.
- It MUST record at most one event per observed increase, whatever the
  size of the increase.
- **Amended 2026-09-14 (finding 3): the warn trigger moved from
  `memory_limit_hits` to `memory_oom_events`.** `memory.events`' `max` key
  rises whenever usage merely reaches the cgroup limit, which reclaim
  succeeds at far more often than it fails — a healthy member's page cache
  can sit at its ceiling in steady state, so the original trigger warned
  continuously on members that were never actually in trouble. The
  directory SHOULD record an event for a rise in the distinct `oom` key
  (`memory_oom_events`: reclaim FAILED and the kernel entered the OOM
  path, whether or not a kill followed) at level `warn`, `Node` the
  member's GROUP id, message "member `<instance id>` ran out of memory N
  time(s): reclaim failed", and MUST rate-limit those
  to at most one per member per minute. `memory_limit_hits` MUST NOT earn
  any event; it remains a reading only.
- The tracker MUST NOT grow without bound. It MUST forget an instance's
  rate-limit state on DEREGISTRATION (the deliberate leave,
  `handleDeregisterInstance`), and MUST bound itself against instances
  that merely DIE — which never deregister — by a cap that evicts the
  least recently observed entry. Evicting can only cost a rate-limit
  reset now (the comparison baseline lives on the row, not the tracker),
  never a missed or fabricated event on that axis; a DEREGISTERED
  instance's baseline needs no explicit forgetting either, because
  `DeregisterInstance` DELETEs the row, so a re-registered instance id
  starts from a NULL `resources_json` and its first heartbeat is a first
  reading.
- It MUST NOT let the event path affect the ack: the heartbeat answers 200
  whatever the tracker decided.
- Nothing MAY read either counter back into a promotion, fencing,
  admission or placement decision (I-6).

**The series (normative).** Beside the seven the history endpoint already
answers (`cluster/pkg/api/telemetryhistory.go`), emitted per live member on
the sampler's existing tick, all subject to the same staleness rule as the
four at `cluster/pkg/telemetry/sampler.go` (a block older than three
sample intervals emits nothing at all).

**Amended 2026-09-14 (finding 4): every delta below is measured over the
MEMBER's own `SampledAt` gap, not the directory's tick-to-tick clock.** The
collector, the heartbeat loop and the telemetry sampler each run on their
own ~2s timer; deriving a delta from the sampler's own `at` minus its
previous tick's `at` (the original build's approach) meant the SAME block
could be seen on two consecutive ticks (a zero real gap, but the code
would have divided by ~2s and reported a rate anyway) or a block two ticks
newer counted as spanning only one tick's worth of wall time. The sampler
now keeps each member's previous `SampledAt` alongside its previous
counters and computes every delta below over `current.SampledAt -
previous.SampledAt`, emitting NOTHING when that gap is not strictly
positive (`cluster/pkg/telemetry/memberseries.go`'s `resourceRates` and
`gapSeconds`).

**Extended 2026-09-14 (review fixes, third pass) to `ingest_rows_s`,
which had the same shape and the same defect.** `written_total` is not in
the resources block, so it has no `SampledAt`; the original rule divided
its delta by the directory's tick clock, and consecutive ticks routinely
see the SAME heartbeat (a zero-width gap charted as a rate of zero) and
then one two heartbeats newer (twice the real rate). Its member clock is
`last_heartbeat` — the directory's own receive stamp for the report that
carried the counter — so the series now divides by `Δlast_heartbeat` and
emits nothing when that has not advanced, which is the identical rule
stated over the identical shape.

**One implementation, not five (review fixes, third pass).** The first
build hand-copied the "record the counter, skip the first tick, clamp a
restart, divide by the gap" block once per series, and the copies had
already drifted from each other. Every delta-based series now goes through
`resourceSeries.delta` (`cluster/pkg/telemetry/memberseries.go`), which is
the sole owner of the first-tick skip, the restart clamp, the ΔSampledAt
rule, and one rule the copies did not have at all: a counter the member
did NOT report on the previous reading has no baseline, so a source that
blinks absent for one tick costs a skipped point rather than a fabricated
spike measured from zero.

**The series identity is the member's FULL instance id (review fixes,
third pass).** `Sample.Instance`, and the `id` of every `Series` the
history response carries, is `<k8s namespace>.<pod name>` — never the
display short id the console shows. The sampler's per-member delta
baselines and the sink's rings are keyed by it for the same reason: the
same release deployed into two Kubernetes namespaces registers two groups
whose members share a pod name, so a short-id key merged the two members'
histories into ONE series attributed to one group and crossed their
counter deltas, producing rates neither member ever had. The display name
is the console's own derivation from the id (`memberName` in
`ui/src/components/GroupsPanel.jsx`), not a second identity on the wire.

| Series | Derived from | Rule |
|---|---|---|
| `cpu_throttled_ratio` | Δ`cpu_throttled_periods` / Δ`cpu_periods` (finding 1) | 0..1, restart clamp, needs a previous reading with the member's SampledAt advanced; a gap in which NO enforcement period elapsed charts a measured zero rather than dividing — `nr_periods` stays at 0 for the life of a cgroup with no `cpu.max` quota, and "the kernel never took this container off the run queue" is that member's true throttling reading |
| `cpu_steal_percent` | reported as sampled | host-wide (I-7) |
| `pressure_cpu_some` | Δ`pressure.cpu_some_total_us` / Δwall_us (finding 5) | 0..1, restart clamp, needs a previous reading |
| `pressure_memory_some` | Δ`pressure.memory_some_total_us` / Δwall_us | as above |
| `pressure_io_some` | Δ`pressure.io_some_total_us` / Δwall_us | as above |
| `network_bytes_s` | (`network_rx_bytes` + `network_tx_bytes`) delta over the gap in seconds | restart clamp, needs a previous reading |
| `disk_io_busy_ratio` | `disk_io_time_ms` delta over the gap in milliseconds | 0..1, restart clamp, needs a previous reading, host-wide (I-7) |
| `gc_pause_p99_ms` | `gc_pause_p99_ns` divided by one million | cumulative over the process lifetime, not over the gap; NOT emitted when the block carries no `gc_pause_p99_ns` at all (finding 9) |

- A series that needs a previous reading MUST NOT be emitted on the first
  tick after the directory starts, after a member appears, when the
  member's `SampledAt` has not advanced past the previous reading held for
  it (finding 4), or when the previous reading did not carry that counter
  at all — exactly as `io_bytes_s` already required, now stated over the
  member's own clock rather than the directory's.
- A rate or ratio MUST take the same `max64(0, …)` restart clamp the
  existing rates take, so a counter reset charts as zero and never as a
  negative spike.
- A ratio bounded at 1 MUST be clamped to 1, for the same reason
  `cpu_percent_core` is clamped to its physical range
  (`pkg/resources/cpu.go`): a reading built from two counters and a clock
  can land outside its own range, and charting the boundary is better than
  charting an impossibility.
- `gc_pause_p99_ms` MUST NOT be emitted for a block whose `gc_pause_p99_ns`
  is absent (finding 9) — a member still on an older build must chart no
  GC series, never a false zero.

**The history response's scopes (normative, finding 8).**
`GET /api/v1/cluster/telemetry/history` MUST carry a `scopes` object beside
`metrics`, mapping every metric name the response answers to one of
`container` (this member's own cgroup or network namespace), `host`
(shared by every member on the same node — `cpu_steal_percent`,
`disk_io_busy_ratio`), `process` (this member's own Go process, narrower
than its container — `cpu_percent`, `gc_pause_p99_ms`) or `member` (the
directory's own view of the member, neither a cgroup nor a host reading —
`lag_rows`, `heartbeat_delay_ms`, `ingest_rows_s`). Every key in `metrics`
MUST have a matching key in `scopes`.

### 14.7 Test plan

Continuing §9. Unit tests sit beside the ones §10 built, against the same
fabricated tree the collector's root override already supports
(`pkg/resources/collector.go:30-44`), so none of them needs Linux to run.

- One parser test per new reader, against the fake tree:
  `cpu.stat` with `nr_periods`, `nr_throttled` and `throttled_usec`; each
  of the three `*.pressure` files, including a `cpu.pressure` with no
  `full` line (S10) and asserting the `*_total_us` fields, not just
  `avg10`; `/proc/stat` with two consecutive first-`cpu` lines, asserting
  the steal percentage over the gap AND that a large jump in `guest`/
  `guest_nice` between the two readings does not move it
  (`TestStealTotalExcludesGuestAndGuestNice`, finding 8); `memory.events`
  with `oom_kill`, the distinct `oom` and `max` (finding 3); `/proc/net/dev`
  with `lo` plus two real interfaces, asserting `lo` is excluded and the
  BYTE counters summed (the packet columns are no longer read at all —
  D-R7, amended); `/proc/diskstats` with a matching and a non-matching
  device, asserting the absent path names `diskstats` (S11).
- **Finding 2 (cgroup path resolution), two new tests:**
  `TestCgroupDirectoryFollowsProcSelfCgroup` proves a fake `/proc/self/cgroup`
  carrying a nested unified path (simulating a host-root cgroup mount) is
  followed to that nested directory rather than the naive mount root, so a
  decoy `cpu.stat` sitting at the mount root is never read; and
  `TestRootCgroupWithoutMarkersIsAbsent` proves a resolved directory with
  cgroup files present but none of the three non-root markers reports both
  `cpu_throttled_periods` and `pressure` absent, naming `cgroup_cpu_stat`
  and `psi`, rather than reading the host's own throttling and pressure.
  Two more cover `/proc/self/cgroup`'s other shapes (review fixes, third
  pass): `TestCgroupDirectoryUsesOnlyTheUnifiedLine` proves a HYBRID file —
  one `N:controller:path` line per cgroup v1 controller beside the single
  `0::path` unified line, with the v1 paths pointing somewhere else
  entirely — follows the unified line and never a v1 decoy; and
  `TestCgroupDirectoryFallsBackWithoutAUnifiedLine` proves a file with no
  unified line at all (a pure cgroup v1 system) falls back to the mount
  root, where the marker rule then reports both sources absent.
- `TestAbsentSourceIsAbsentNotZero` / `TestNewSourcesAbsentWithoutCgroup`
  extend to the new fields (`cpu_periods`, `memory_oom_events`) — with the
  fake tree removed, every new pointer field is nil and named, and no
  field is zero-valued in its place (I-3).
- **Finding 7 (`gc_cpu_share`):** `gcCPUShare`, the pure formula behind
  the collector's own derivation, is tested with fixed inputs
  (`TestGCCPUShareFormula`) — half the process's own CPU going to GC
  reports 0.5 regardless of core count, a non-positive process-CPU gap
  reports 0, and a ratio over 1 clamps to 1 — independent of any real
  getrusage/runtime-metrics reading, which a live test cannot hold still.
- Sampler derivations (`cluster/pkg/telemetry/telemetry_test.go`): one test
  per series asserting the first-tick rule, the restart clamp (S12), the
  0..1 bound, and that a stale block emits none of them.
  **Finding 1:** the throttled ratio's own test now derives it from
  `cpu_periods`/`cpu_throttled_periods` deltas, with values chosen so the
  old (throttled-time-over-wall-time) formula would have exceeded 1 and
  clamped, while the periods-based formula reads the true share.
  **Finding 4** (`TestSampler_ResourceRatesUseMemberSampledAt`): the SAME
  block presented on two consecutive directory ticks (`SampledAt`
  unchanged) emits nothing for any delta-based series; a block whose
  `SampledAt` is 4s newer — spanning two directory ticks — emits a rate
  computed over that real 4s gap, not the directory's assumed 2s.
  **Finding 5:** the pressure ratio tests assert the series tracks the
  `*_total_us` deltas, using values where the `avg10` figures in the same
  block would have implied a different number, so the test fails if the
  derivation regresses to avg10.
  **Finding 9** (`TestSampler_GCSeriesAbsentWithoutGCFields`): a block with
  nil GC fields (an old member's shape) emits no `gc_pause_p99_ms` series
  at all.
  **The series identity** (`TestSampler_SeriesAreKeyedByFullInstanceID`,
  review fixes third pass): two groups whose members carry the SAME pod
  name — `blue.statefs-0` and `green.statefs-0`, the shape one release
  deployed into two Kubernetes namespaces produces — emit two distinct
  series, each carrying its own group and its own value. Keyed on the
  display short id, both collapsed into one.
  **`ingest_rows_s` over the member's own clock**
  (`TestSampler_EmitsLagDelayAndRate`, extended): a tick that sees the
  SAME heartbeat again (`last_heartbeat` unchanged) adds no point, and the
  rate a heartbeat 2s newer produces is over that real 2s.
- **Finding 8:** `TestTelemetryHistoryServesScopes` proves the response's
  `scopes` object names every metric in `metrics`, with the documented
  host/container/process/member assignment.
- The event rule (`cluster/pkg/api/resourceevents_internal_test.go`,
  white-box, and `resourceevents_test.go`, black-box): `observe` now takes
  the previous AND current blocks as separate arguments (finding 6) rather
  than comparing against its own map, so the tests changed shape to match
  — a rise between the two arguments writes exactly one event at level
  error, an equal or lower current value writes none, either argument nil
  writes none, `memory_oom_events` is rate-limited to one warn per member
  per minute (finding 3, replacing the old `memory_limit_hits` trigger —
  `TestMemoryLimitHitsNeverEmits` pins that a rise in `memory_limit_hits`
  ALONE now earns nothing), `forget` drops the rate-limit clock so a
  swallowed rise re-warns immediately, and the tracker's map stays at its
  cap under churn. Two end-to-end tests drive real
  `POST .../instances/{id}/heartbeat` calls and read events back off
  `GET /api/v1/cluster/events`: the original single-replica test, and a
  NEW one for finding 6 — two `api.Server` instances (simulating two
  directory replicas) sharing one fake instance store, with the first
  heartbeat (no previous reading) landing on replica A and the rise
  landing on replica B, asserting exactly one event total across both
  replicas' own feeds.
- **Finding 6, at the store:** `TestHeartbeatInstance_ReturnsPreviousResources`
  (`cluster/pkg/postgres/instances_test.go`, requires a reachable test
  Postgres) proves `HeartbeatInstance`'s second return is nil on the
  first-ever heartbeat, the immediately-prior block on every heartbeat
  after, and nil again after a heartbeat that carried no resources at all
  — never this same call's own newly-stored block. This test is what
  caught finding 6's fix attempt getting the SQL wrong on the first try: a
  scalar subquery referencing the `FOR UPDATE` CTE from `RETURNING`
  compiled and ran but silently answered `NULL` against a live Postgres
  16, which only the join form (`FROM previous p ...`) resolved correctly
  — exactly the kind of bug a normative description of the *shape* of the
  fix cannot catch on its own.
- Drill, in the resource smoke test beside oracles A, A-prime, B and
  C (the script reports them by the
  ordinal numbers 1–4, so these two are reported as 5 and 6):
  - **Oracle A′, corrected (review fixes, third pass).** The §9 drill's
    oracle A′ asserted an EMPTY `absent` list for every Linux member, and
    it runs before oracle D. That is not a claim this design makes: `psi`
    is absent on a kernel built without `CONFIG_PSI`, and `diskstats` is
    absent BY DESIGN wherever the data directory is not on an enumerated
    block device (S11) — which is every local-path PVC on a kind rig, the
    very rig the drill targets, and which oracle D itself tolerates two
    oracles later. A′ now asserts only that the two CGROUP LIMIT sources —
    `cgroup_cpu` and `cgroup_memory` — are not named absent, which is the
    rig-configuration mistake the oracle exists to catch (a pod with no
    `resources.limits` makes the kernel write `max`, which D-R3 calls
    absent), and its failure message names the helm flags for exactly
    those two. Every other absent source is NOTED, not asserted on.
  - **Oracle D** — on the kind rig, every ACTIVE member reports `pressure`
    and `cpu_throttled_periods` present (the rig is Linux and its pods
    carry real cgroup limits, which is what the kind values were
    changed for in slice 7), and each new series exists in the history
    response with at least two points. Two qualifications, both of them
    the design's own rules rather than concessions. A series of ZEROS
    passes: `cpu_steal_percent` on unstolen hardware is legitimately zero
    at every point, and the claim is that the metric is flowing, not that
    it moved. And `disk_io_busy_ratio` is asserted only for a member whose
    block reports `disk_in_flight` — on kind the data directory is a
    local-path PVC, a directory on the node's own overlay filesystem,
    whose anonymous (major 0) device number `/proc/diskstats` never
    enumerates, so `diskstats` is absent by design there (S11). The
    drill notes which members it skipped and why.
  - **The drill's series lookups** key on the member's FULL instance id,
    not `short_id` (review fixes, third pass): `Series.id` is the instance
    id (§14.6), and the script's own `short_id` helper is gone rather than
    left to shadow the identity the endpoint actually answers with.
  - **Oracle E** — pin one member's CPU: `kubectl exec` two `yes >
    /dev/null` processes in one member pod for twelve seconds, then kill
    them. The limit is one core, so two spinners exceed it and the pod is
    throttled; twelve seconds covers six sampler ticks and one whole PSI
    `avg10` window, which is what makes `pressure_cpu_some` rise rather
    than round to zero. Assert that the member's `cpu_throttled_ratio` and
    `pressure_cpu_some` both rose above their PRE-PIN maxima over a 5m
    history window — pre-pin maxima rather than zero, so a rig already
    throttling under someone else's load cannot pass the oracle, and the
    window maximum rather than the latest point, because both readings
    fall back to zero once the pin ends. Assert `pgrep -x yes` finds
    nothing afterwards. Bounded in time and restoring, like oracle C's
    scale-down, with the kill registered through `atexit` BEFORE the pin
    starts so an interrupt mid-pin still restores the pod.
- The console screenshot check of §9, still outstanding there, extends to
  the new columns, the two new charts, the `gc pause p99` tile, and one
  member row rendering an em dash for a deliberately absent reading.

### 14.8 Consequences

- **The directory's sink.** Using Q4's build-note formula and its
  13-member count —
  `members x metrics x MemorySink.Retain x 32 bytes`, with `Retain` 1800
  (`cluster/pkg/telemetry/telemetry.go:79-80`, `:104-107`) and a `Point` being a
  `time.Time` plus a `float64` — one series costs 13 x 1800 x 32 B, about
  0.75 MB. The eight new series therefore add about 6.0 MB, taking the
  sink from about 5.2 MB at seven metrics to about **11.2 MB at fifteen**.
  Q4's answer is unchanged: one retention knob for every metric, revisited
  only if a durable sink lands (P13).
- **The wire.** Estimated from the structure above rather than measured:
  about 480 bytes of JSON for a fully-populated Linux member — the six
  pressure keys are about a third of it — taking the block from the 543
  bytes measured as built (§6.3) to roughly 1.0 KB, still constant per
  heartbeat and still not growing with the namespace count. On a macOS rig
  the six new absent names cost more than the two garbage-collection
  readings they accompany, taking that block from 340 bytes to roughly
  500. Measure it, and replace this estimate with the measurement, when
  the drill runs.
- **Easier:** telling a starved member from a busy one, which
  `cpu_percent_core` alone cannot do; seeing that a member's slowness is
  its network rather than its disk; and learning that a member was
  OOM-killed from the console's event feed rather than from
  `kubectl describe pod`.
- **Harder:** the block is now about thirty numbers rather than twenty,
  and §11's warning applies with more force — the next request for a
  per-member reading should be weighed against moving telemetry off the
  heartbeat entirely rather than adding a third group of fields.
- **Accepted drawbacks:** three readings are host-wide and will be
  misread by someone despite I-7's labelling; the OOM event misses the
  kill that takes the whole process (S9, Q17); `gc_pause_p99_ms` is a
  lifetime figure on a chart of instantaneous ones, and is labelled as
  such rather than windowed (Q20); and the new readings are Linux-only,
  so a macOS development rig gains only the two garbage-collection
  numbers. There is deliberately NO "oom kills" tile in the drawer
  (finding 8, review fixes 2026-09-14): a member killed for OOM restarts
  in a fresh container with a fresh cgroup counter reading 0, so a tile
  built the same way `mem`/`goroutines`/`gc pause p99` are — reading the
  CURRENT primary's resources block — would read "never killed" the
  instant after a kill actually happened. The event feed carries the kill,
  with the timestamp a counter cannot.
- **Retracted 2026-09-14 (review fixes, finding 9):** this section
  previously accepted, as a drawback, that the two garbage-collection
  fields were plain (not pointer) fields with no `omitempty` — "so a
  member still running the §10 build, which sends neither, charts
  `gc_pause_p99_ms` as a flat zero rather than as no series at all, until
  every member is upgraded." That is now fixed rather than accepted:
  `GCPauseP99Ns` and `GCCPUShare` (renamed from `GCCPUFraction`, finding 7)
  are pointers with `omitempty`; the sampler emits no `gc_pause_p99_ms`
  point for a block that carries neither key.
- **Ruled out by this amendment:** a per-core breakdown and the load
  average as member readings, and a per-container disk queue length,
  which does not exist to be built.
- **Retracted 2026-09-14 (review fixes, third pass):** the network packet
  counts. `network_rx_packets` and `network_tx_packets` were read,
  serialised and estimated into the wire figure above with no consumer
  anywhere — D-R7, amended, gives the reasoning. The wire estimate is
  about 30 bytes smaller for it; the point is not the bytes, it is that a
  field nothing reads cannot be noticed going wrong. `gc_cpu_share` was
  the same shape and took the opposite fix, gaining the drawer tile D-R9
  now names.

### 14.9 Open questions

Numbered from Q15 so this section's questions never collide with §12's as
that section gains verdicts. Each verdict is the recommendation this
amendment carried into the decision; the whole set was decided at once
(2026-09-14), not line by line, so each is marked as such.

- **Q15.** Are the new cumulative counters reported raw, with every
  derivation on the directory?
  **Verdict (2026-09-14):** yes, for every one of them except
  `cpu_steal_percent` (Q16). It is §6.2's standing rule, it keeps the
  member's sampler free of any state a restart would have to reason about,
  and it puts the restart clamp in the one place that already has one
  (`cluster/pkg/telemetry/sampler.go:167`). (recommended, adopted with the
  decision above)
- **Q16.** Why is `cpu_steal_percent` derived on the member when every
  other rate is derived on the directory?
  **Verdict (2026-09-14):** because reporting it raw would mean carrying
  `/proc/stat`'s whole first `cpu` line — at least the steal and total
  jiffy counters, and honestly all of them for the total to be
  reconstructible — as several more fields, to derive one number the
  member can compute exactly over its own gap with no extra wire cost. The
  reading is a percentage over the sample gap, it is labelled host-wide,
  and the sampler passes it through unchanged. (recommended, adopted with
  the decision above)
- **Q17.** What reports an OOM kill that takes the whole member process?
  **Verdict (2026-09-14):** the existing liveness path, not this. The
  counter lives in the container's cgroup, a restarted container gets a
  fresh one reading zero, and there is no process left to read the old one
  — so the member goes SUSPECT and then DEAD on the reaper path exactly as
  S1 already describes, and `memory_limit_hits` climbing beforehand is the
  warning this amendment adds. Reading the parent pod cgroup instead was
  considered and rejected: a container's cgroup namespace does not expose
  its parent, so it would work only by mounting the host hierarchy, which
  is a deployment change and a privilege this design will not ask for.
  (recommended, adopted with the decision above)
- **Q18.** Is `pressure` a nested object or six flat fields?
  **Verdict (2026-09-14):** a nested object with six optional keys. The
  six values are one reading of one mechanism, they are absent together
  when the kernel has no pressure stall information at all, and one of
  them is routinely missing on its own (S10) — which a nested object with
  `omitempty` keys expresses and six flat fields would only blur.
  (recommended, adopted with the decision above)
  **Addendum (2026-09-14, review fixes, finding 5):** the object grew from
  six fields to twelve — the cumulative `*_total_us` counter beside every
  `avg10` value, so the sampler can derive the `pressure_*_some` series
  from a delta of totals rather than the kernel's own smoothed average.
  The verdict's reasoning is unchanged and extends to the larger object:
  the totals are readings of the SAME mechanism as their avg10
  counterparts, absent (or present) together with them, one of them
  (`cpu_full_total_us`) routinely missing on its own exactly as
  `cpu_full_avg10` is.
- **Q19.** Is a host-wide `disk_in_flight` worth carrying, given it is
  absent on an overlay data directory and shared between co-located
  members?
  **Verdict (2026-09-14):** yes. On every deployment where the data
  directory is a real block device — which is the usual posture, a
  persistent volume — it is the queue-depth signal that Linux actually
  offers, and where it is absent it says so and `io_some_avg10` answers
  the same question from the cgroup's side. The alternative was carrying
  nothing about disk depth at all. (recommended, adopted with the decision
  above)
- **Q20.** Should `gc_pause_p99_ns` be windowed rather than cumulative
  over the process lifetime?
  **Verdict (2026-09-14):** not in this build. `runtime/metrics` gives a
  cumulative histogram, and windowing it means keeping the previous
  sample's buckets on the member and subtracting — real state, on the one
  goroutine this design keeps stateless by preference. It is documented as
  a lifetime figure at its field and in the tile that shows it. Revisit if
  an operator reads it as "recent" despite the label. (recommended,
  adopted with the decision above)

## 15. Amendment — network queues, drops, retransmits, connections (2026-09-14)

**Problem (2026-09-14).** The network chart §14's readings produced
shows bytes only. It does not show the receive and send queues, or the
other network values worth capturing.

**Decision (2026-09-14).** Implement the readings on this section's list
that the kernel exposes directly through standard interfaces.

**Prior input (a design note, 2026-09-14),** on
the list before it was decided: the socket queue sums must be taken over the
member's OWN sockets rather than over everything in the pod's network
namespace, and the connection-state gauges a leak shows up in
(`CLOSE_WAIT`) are worth carrying beside the namespace-wide established
count. Both are folded into D-R13 and §15.6 below, with their reasons.

**The problem.** §14's network reading is two cumulative byte counters, and
bytes per second answers only "how much moved" — never how much did not.
A member whose accept queue overflows under a connection burst drops the
connections silently: nothing is retransmitted at the byte layer the chart
watches, the surviving connections keep moving the same bytes, and the
chart is flat while clients time out. A peer that stops reading backs data
up in this member's socket send buffers, where it sits as queue depth no
byte counter can see, because bytes queued are bytes written but not yet
acknowledged (unsent + in flight). A member
falling behind on the replication feed grows a receive queue for exactly
the mirror-image reason. And loss on the path shows up as retransmitted
segments — the same bytes charted twice, so the byte rate does not move at
all while half the work is repeated. Each of those is a distinct failure
with a distinct fix (raise the backlog, look at the peer, look at this
member, look at the network), and §14's block cannot distinguish any of
them from a busy member or from an idle one.

**As found in code (2026-09-14, `fcde04f3`).**

- The network reader opens one file and parses two columns of it.
  `sampleNetwork` reads `/proc/net/dev` and fills `NetworkRxBytes` and
  `NetworkTxBytes` (`pkg/resources/network.go:31-45`); `readProcNetDev`
  skips the two header lines and every `lo` line and sums the rest
  (`:50-85`); and `parseProcNetDevCounters` parses field 0 and field 8 by
  index and deliberately leaves every other column unparsed, its own
  comment saying so: "nothing reads the errs/drop/fifo/frame ones"
  (`:98-124`, the indices at `:20-23`). The drop, error and fifo counters
  this section wants are therefore already under the reader's cursor, on
  the line it already has, and are discarded.
- No other network source is read anywhere in the tree. A search for
  `netstat`, `snmp`, `sockstat`, `softnet`, `net/tcp` and `conntrack`
  across `pkg/`, `cluster/`, `node/`, `query/`, `stats/`, `ui/src/` and
  `scripts/` returns nothing. `/proc/net/dev` is the whole of what statefs
  knows about its own networking.
- The absent-source vocabulary is twelve names
  (`pkg/resources/resources.go:14-28`), of which `proc_net_dev` is one
  (`:27`), and D-R3's rule is still enforced by construction: every reader
  appends its source name rather than writing a zero
  (`pkg/resources/network.go:33`, `:39`).
- `sample` calls twelve readers plus the engine's fsync copy
  (`pkg/resources/collector.go:201-227`), and `probe` decides once at
  construction which sources exist, including `procNetDev`
  (`:125-163`, the field at `:114`). Adding a source is one probe field and
  one reader call.
- The sampler's delta rule has one owner. `resourceSeries.delta` holds the
  first-tick skip, the restart clamp, the ΔSampledAt rule and the
  absent-baseline rule in one place
  (`cluster/pkg/telemetry/memberseries.go:90-98`), with `perSecond`
  (`:100-108`) and `busyRatio` (`:114-121`) expressed over it, and the
  counters it differences are an enum of eight
  (`:19-29`). A gauge that needs no baseline is emitted directly, the way
  steal and the GC pause are (`:241-251`).
- The history endpoint answers a hard-coded list of fifteen metric names
  and a `scopes` map beside them
  (`cluster/pkg/api/telemetryhistory.go:92-100`, the map at `:30-49`,
  the response at `:104-108`). The scope vocabulary is four words —
  `container`, `host`, `process`, `member` — and `network_bytes_s` is
  assigned `container` (`:45`), which is wrong in the same way §14 already
  says it is: D-R7's own text, the field's own comment
  (`pkg/resources/resources.go:126-132`) and §14.5's reader table all say
  the network reading is per POD, because containers in a pod share one
  network namespace. There is no `pod` scope to assign.
- The block's staleness rule is one comparison and applies to everything in
  it (`cluster/pkg/telemetry/sampler.go:194-204`, with
  `resourceStaleIntervals` at `:17`), so a gauge added here inherits it
  with no new rule.
- The console's connectivity panel charts eight entries from one list
  (`ui/src/components/ConnectivityPanel.jsx:57-66`) in a three-column grid
  (`:276-282`); the member table's resource run ends at `steal (host)`
  (`ui/src/components/GroupsPanel.jsx:292-310`, that column at `:309`);
  the roll-up is six tiles (`ui/src/components/GroupInsights.jsx:107-150`);
  the drawer's header tiles end at `gc cpu share` (`ui/src/App.jsx:259-262`).
  The shared 10-second telemetry poll every derived series is read through
  is `ui/src/telemetryLatest.js` (`:33`, `:94`), and a new series needs no
  new poll.
- The drill's oracles are lettered A, A-prime, B, C, D and E and reported
  by ordinal 1 through 6 (in the resource smoke test), so the two
  this section adds are F and G, reported as 7 and 8.

### 15.1 Decisions — D-R11…D-R14

All decided 2026-09-14. Every one of them rides
the collector, the heartbeat block, the sampler, the history endpoint and
the console routes §10 and §14 built. None adds a route, a credential, a
poll, a second collector, a privilege or a binary in the image.

- **D-R11 — the interface-level loss counters come from the same
  `/proc/net/dev` line the bytes already come from.** `network_rx_dropped`,
  `network_tx_dropped`, `network_rx_errors`, `network_tx_errors` and
  `network_rx_fifo` are parsed out of the columns
  `parseProcNetDevCounters` currently skips
  (`pkg/resources/network.go:98-124`), summed over every interface but
  `lo` exactly as the bytes are, reported raw, and absent under the same
  `proc_net_dev` name. *Chosen over* adding a second reader for the same
  file (one open, one parse and one absent decision per source is the
  shape every reader in `pkg/resources` has, and two readers of one file
  could disagree about which interfaces they counted); over per-interface
  reporting (D-R7's size rule stands — the block must not grow with the
  pod's interface count); and over taking only `dropped` (an error and a
  fifo overrun are different faults with the same symptom, and the two
  extra columns are already on the line being parsed, so the marginal cost
  of honesty here is two `strconv.ParseInt` calls).
- **D-R12 — the TCP protocol counters and gauges come from
  `/proc/net/netstat`, `/proc/net/snmp` and `/proc/net/sockstat`, keyed by
  header NAME, reported raw.** `TcpExt`'s `ListenOverflows`,
  `ListenDrops`, `TCPBacklogDrop`, `PruneCalled`, `TCPRcvCollapsed`,
  `TCPTimeouts` and `TCPAbortOnTimeout` from `netstat`; `Tcp`'s `InSegs`,
  `OutSegs`, `RetransSegs`, `AttemptFails`, `EstabResets` and the
  `CurrEstab` gauge from `snmp`; the `orphan` and `tw` gauges from
  `sockstat`. Each file is a header line and a value line, matched by
  position against the names on the header, so a kernel that omits a name
  omits that field and keeps the rest. *Chosen over* reading the files by
  column INDEX (the kernel adds counters between releases and the columns
  are not a contract — an index-keyed parser silently reports the wrong
  counter on a kernel it was not written against, which is the failure
  mode `/proc/net/dev`'s fixed, decade-stable layout does not have); over
  taking only the overflow counters (`ListenOverflows` says the accept
  queue overflowed and `RetransSegs` says the path lost segments, and an
  operator who has one without the other cannot tell a backlog that is too
  small from a network that is dropping); and over `conntrack`, `ss` and
  eBPF, all rejected in 15.2.
- **D-R13 — socket queue depth and connection state are summed over the
  member's OWN sockets in `/proc/net/tcp` and `/proc/net/tcp6`, with
  LISTEN sockets excluded from the receive sum.** The member's own sockets
  are the inodes its `/proc/self/fd` entries point at — a socket file
  descriptor's link target is `socket:[<inode>]` — matched against the
  inode column of the two `/proc/net/tcp` files; every other line in those
  files belongs to some other process sharing the pod's network namespace
  and is skipped. Both files are hexadecimal, both are summed in `uint64`
  and clamped into `int64`, and a LISTEN socket (state `0A`) is skipped
  for the receive sum because the kernel puts the accept BACKLOG COUNT in
  that column rather than a byte count, so including it adds a count of
  connections to a sum of bytes. Two connection-state gauges are counted
  over the same own-socket set: `tcp_sockets_close_wait` (state `08`) and
  `tcp_sockets_established_own` (state `01`). *Chosen over* summing the
  whole NAMESPACE (the reading is meant to say "this member's peers are
  not draining", and a logging or proxy sidecar in the same pod shares the
  namespace, so a namespace-wide sum would attribute the sidecar's backed-up
  sockets to the member and send an operator to the wrong process — the
  cgroup readings elsewhere in this design are per container for exactly
  this reason, and the `/proc/self/fd` join is what makes the socket
  readings per container too, in a file that is otherwise per pod); over
  reporting per-socket detail on the wire (unbounded: a member with ten
  thousand connections would put ten thousand rows on a heartbeat, and
  D4-1's whole point is that the block does not grow with anything); over
  `ss -tin`'s per-connection output (a binary the image does not carry,
  parsed from a format that is not a contract — 15.2); and over inferring
  backlog from `tcp_listen_overflows` alone (an overflow says the queue
  was full once, a queue depth says it is full NOW, and only the second
  one moves before the failure). `tcp_sockets_established_own` is carried
  BESIDE D-R12's namespace-wide `tcp_current_established` rather than
  instead of it, because the two answer different questions and their
  DIFFERENCE is itself a reading: the snmp gauge is what the pod holds and
  is the cheap one (one line, no `/proc/self/fd` walk, and the one an
  overflow scenario compares against), the own-socket gauge is what this
  member holds, and a gap between them on a member with no sidecar means
  the own-socket join is not seeing what it should.
- **D-R14 — softnet backlog loss comes from `/proc/net/softnet_stat`,
  summed over every CPU line, and is labelled HOST-WIDE.**
  `softnet_dropped` (column 2) is packets the kernel's per-CPU receive
  backlog dropped before any socket saw them, and `softnet_time_squeeze`
  (column 3) is the count of times the soft interrupt handler exhausted
  its budget with work left. Both are hexadecimal, both are node-level,
  and both fall under I-7 — two members on one node report the same
  numbers. *Chosen over* omitting softnet entirely (it is the one reading
  that distinguishes "this pod is dropping" from "this NODE is dropping",
  and a member blamed for the node's saturation is the wrong pod moved);
  over reporting it per CPU line (the block would grow with the node's
  core count — the per-core option 14.2 already rejected, in a different
  file); and over treating it as per pod (it is not, and I-7 exists
  because an unlabelled host reading gets misread).

### 15.2 Options considered, and the rejected ones

- **`conntrack` (`/proc/net/nf_conntrack`, `nf_conntrack_count`,
  `nf_conntrack_max`)** — **rejected.** It is the obvious place to look for
  "how many connections", and it is not readable from where statefs runs:
  the connection-tracking table is a property of the HOST's network
  namespace and its netfilter state, so a pod in its own namespace either
  cannot open the file at all or reads the node's table and attributes it
  to itself. Even where it can be read it answers a question about the
  node's firewall, not about this member's sockets, and the reading that
  does answer the member's question — `CurrEstab` from `/proc/net/snmp` —
  is in the member's own namespace and needs no privilege. D-R12 takes
  that one.
- **Per-socket detail on the wire** (one row per connection: peer, state,
  queue depths, round-trip time) — **rejected, because it is unbounded.**
  It is the reading an operator actually wants during an incident, and it
  is exactly the shape §6.3's size contract forbids: the block must not
  grow with anything, and connection count is the fastest-growing thing a
  member has. The bounded form of the same question is the pair D-R13
  takes — the SUM of the queues, which is one number whatever the
  connection count — plus the `orphan` and `tw` gauges, which say whether
  the socket table itself is filling. Per-socket detail belongs behind a
  debug endpoint an operator asks for once, not on a message sent every
  two seconds.
- **eBPF** (a kprobe or a tracepoint on the TCP stack, giving exact
  retransmit and drop attribution per socket) — **rejected on privilege.**
  It is strictly better data and it costs `CAP_BPF` or `CAP_SYS_ADMIN` on
  every member pod, a kernel version floor, and a verifier-dependent
  program shipped inside the image. This design has not asked for a
  privilege yet — Q17 already refused to mount the host cgroup hierarchy
  for a strictly better OOM reading — and a telemetry feature is not where
  that precedent should be set. Every counter this section takes is a
  world-readable file in the member's own namespace.
- **Parsing `ss -tin`** — **rejected.** It gives per-connection congestion
  state that no `/proc` file exposes in one place, and it requires
  `iproute2` in the member image (which does not carry it), a subprocess
  on every sample, and a parser for human-formatted output that is not a
  stability contract. Shelling out on a sampling goroutine also makes I-2
  harder to reason about than a file read does: a wedged `exec` is a
  different failure from a wedged `read`. The counters D-R12 takes answer
  the aggregate question the console charts from a file that is already
  open-and-scan.
- **Deriving the retransmit ratio on the member** — **rejected**, for the
  standing rule §6.2 set and 14.2 restated: cumulative counters go raw and
  the directory's sampler derives every rate and ratio, so the restart
  clamp and the first-tick rule live in the one place that already owns
  them (`cluster/pkg/telemetry/memberseries.go:90-98`). `cpu_steal_percent`
  remains the single deliberate exception, for Q16's reason.
- **Making a listen-queue overflow an EVENT rather than a series** —
  **rejected**, and it is the mirror of D-R8's reasoning rather than a
  contradiction of it. An OOM kill is discrete, rare and dated: the
  operator's question is "when". An accept-queue overflow is a RATE under
  load — a burst produces hundreds, and what matters is how many per
  second against how many connections arrived — so a feed entry per
  overflow would bury every other event, and one entry per burst would
  need a threshold this design has no business inventing (alerting is a
  §2 non-goal). A chart answers "how many per second, and is it rising"
  without a threshold. See Q23.

### 15.3 Invariants continued from §14.3

I-1 through I-7 hold unchanged and are not restated. What each one means
for the readings this section adds:

- **I-1 — the data path never pays.** Every new reading is a file read on
  the collector's own goroutine, inside the same `sample` call as the
  twelve already there (`pkg/resources/collector.go:201-227`). Nothing
  instruments a socket, a handler or the replication feed. `/proc/net/tcp`
  is the largest read this design has ever added — it is one line per
  socket — and it is still a read on the one goroutine that is allowed to
  be slow.
- **I-2 — a heartbeat is never delayed.** Unchanged, and it is why the
  socket scan lives in the collector: `freshResources` stays one
  non-blocking pointer read with a staleness drop
  (`node/loops.go:311-331`). A member with a very large socket table makes
  the COLLECTOR's tick slower and the heartbeat not at all, and a sample
  that misses its cadence ages out under the staleness rule rather than
  holding anything up. See Q21.
- **I-3 — absent is absent, never zero.** Five new source names join the
  vocabulary at `pkg/resources/resources.go:14-28`: `proc_net_netstat`,
  `proc_net_snmp`, `proc_net_sockstat`, `proc_net_tcp` and
  `proc_net_softnet`. A member with no `/proc/net/netstat` reports no
  listen-overflow counters and names the source, rather than reporting an
  overflow count of zero — which is the single most dangerous fabricated
  number in this section, because zero overflows is exactly what a healthy
  member reports.
- **I-4 — additive in both directions.** Every new field is a pointer with
  `omitempty` on a struct both sides already exchange, inside a block that
  is already optional. A member on the §14 build sends none of them and a
  directory on the §14 build ignores them.
- **I-7 — a host-wide reading is labelled host-wide, everywhere it is
  shown.** `softnet_dropped` and `softnet_time_squeeze` join
  `cpu_steal_percent`, `disk_in_flight` and `disk_io_time_ms` under it.
  The `softnet_dropped_s` series carries scope `host`, its chart caption
  says host-wide, and its field comment says host-wide.
- **I-8 (new) — a source that is present but does not print a name yields
  that FIELD absent, not the source.** `/proc/net/netstat` and
  `/proc/net/snmp` are header-and-value line pairs, and the set of names
  on the header differs between kernel versions. A file that was read
  successfully but does not carry `TCPBacklogDrop` reports every other
  `TcpExt` counter it did carry and omits that one; it MUST NOT name
  `proc_net_netstat` in `absent`, because the source was read. This is
  I-3's rule at the finer grain S10 already established for a missing
  `cpu_full_avg10` inside a present `pressure` object, stated once here as
  an invariant because five of this section's sources are name-keyed and
  it now applies to twenty fields rather than one.
- **The block stays per member and bounded.** D4-1's cap still does not
  apply. Nothing added is keyed by namespace, index or tenant, and nothing
  added grows with the namespace count, the core count, the interface
  count, the device count or — the new one this section had to rule on —
  the SOCKET count: D-R13 sums the per-socket queues into two numbers
  precisely so the block does not grow with connections.

### 15.4 Scenarios

Continuing §7's S1…S7 and §14.4's S8…S12.

- **S13 — a connection burst overflows the accept queue.** A client fleet
  reconnects at once and arrives faster than the member accepts.
  `tcp_listen_overflows` and `tcp_listen_drops` climb, so the sampler's
  `tcp_listen_overflows_s` rises, while `tcp_current_established`
  PLATEAUS — the member is holding the connections it managed to accept
  and refusing the rest, which is precisely the pair that separates this
  from a busy member. `network_bytes_s` may not move at all, because the
  refused connections carried no bytes. The console's `listen ovf` column
  and the connectivity charts show the discrimination. Holds **I-6**:
  nothing reads the overflow rate back into a decision — no admission
  control, no backlog auto-tuning, no placement.
- **S14 — a peer stops reading.** A consumer or a replica stops draining
  its side of a connection this member is writing to. The kernel accepts
  writes into the socket send buffer until it fills, so
  `tcp_send_queue_bytes` climbs ON THIS MEMBER while its byte rate falls,
  and `tcp_retransmit_ratio` does not move (nothing was lost, it was never
  sent). The console's `queues` column shows send climbing and receive
  flat, and the roll-up's `max send queue` names the member. Holds
  **I-3**: on a member whose `/proc/net/tcp` could not be read, the column
  is an em dash with `proc_net_tcp` named, not a queue depth of zero.
- **S15 — a member falls behind.** The mirror image: this member is the
  one not draining, so `tcp_receive_queue_bytes` climbs here while the
  peer's send queue climbs there. Both members report their own side, and
  the pair read together says which end is slow — the reading a single
  aggregate byte rate can never produce. The roll-up's `max receive
  queue`, named in the console shape below, is the tile that surfaces it
  without opening every member.
- **S16 — loss on the path.** A degraded link or a saturated uplink drops
  segments. `tcp_retrans_segs` climbs against a roughly unchanged
  `tcp_out_segs`, so `tcp_retransmit_ratio` rises, while `network_bytes_s`
  is UNCHANGED or slightly up — the same payload is being sent twice, so
  the byte counter cannot distinguish it from useful work. `tcp_timeouts`
  and `tcp_abort_on_timeout` rise behind it if the loss is bad enough to
  break connections. Holds **I-7**: the reading is this pod's own
  namespace, so it blames the pod's path and not the node's.
- **S17 — a peer closes and the member never does.** A client or a replica
  closes its end. The member's socket moves to `CLOSE_WAIT` and stays
  there, because closing is the application's job and this one did not do
  it — a descriptor leak, which classically shows up as a member that runs
  out of file descriptors days later with nothing in its metrics to
  explain why. `tcp_sockets_close_wait` climbs and does not come down, so
  `tcp_close_wait` charts a staircase; `tcp_sockets_established_own` does
  NOT move, which is the pair that distinguishes a leak from ordinary
  load; and `open_file_descriptors` from §6.2 climbs alongside it, which
  is the corroboration. Holds **I-6**: nothing closes a socket on the
  strength of the reading — it is reported, and the fix is a code change.
  The own-socket join (D-R13) is load-bearing here: a sidecar leaking
  descriptors in the same pod would otherwise be charted against this
  member and send the reader to the wrong process.
- **S18 — a kernel without `/proc/net/netstat`.** A stripped or older
  kernel, or a sandbox that does not mount the whole of `/proc/net`. The
  probe finds no file, the reader names `proc_net_netstat` in `absent`,
  every `TcpExt` field is omitted, and `tcp_listen_overflows_s` is not
  emitted for that member at all — the console's `listen ovf` column reads
  an em dash with the source named in the roll-up's absent line. The
  `/proc/net/snmp` readings are unaffected, because they are a different
  source with its own probe and its own absent name. Holds **I-3**, and
  its finer grain **I-8**: a kernel that DOES have the file but does not
  print `TCPBacklogDrop` omits that one field and keeps the rest, and
  names nothing absent.

### 15.5 C3 and C4 delta

C0, C1 and C2 are unchanged: no new actor, no new container, no new flow.
The delta is inside the same two boxes §14.5 drew in.

**C3 — inside the collector (delta only).** `sample` gains FIVE readers
beside the twelve at `pkg/resources/collector.go:201-227`, and `probe`
gains FIVE path checks beside the eleven at `:125-163`. The sixth group of
readings, the `/proc/net/dev` loss counters, adds no reader and no probe at
all: it is more columns parsed on the line `readProcNetDev` already holds
(`pkg/resources/network.go:50-85`). The `/proc/net/netstat` and
`/proc/net/snmp` readers are two calls over ONE header-and-value parser,
because the two files have the same shape and differ only in the section
key they look for.

| New reader | File | Reads | Scope | Probe | Absent name |
|---|---|---|---|---|---|
| interface loss | `network.go` (extended) | `/proc/net/dev` drop, error and fifo columns | per pod | none new — the existing `proc/net/dev` check | `proc_net_dev` |
| TCP extended counters | `netstat.go` | `/proc/net/netstat` `TcpExt` | per pod | `proc/net/netstat` exists | `proc_net_netstat` |
| TCP protocol counters | `netstat.go` (the same header-and-value parser) | `/proc/net/snmp` `Tcp` | per pod | `proc/net/snmp` exists | `proc_net_snmp` |
| socket table gauges | `sockstat.go` | `/proc/net/sockstat` `TCP:` line | per pod | `proc/net/sockstat` exists | `proc_net_sockstat` |
| socket queues and states | `tcpqueues.go` | `/proc/net/tcp` and `/proc/net/tcp6`, joined to the inodes behind `/proc/self/fd` | process (own sockets only, D-R13) — the source FILE is the pod's network namespace, but the join narrows the READING to this member's own sockets, so its history scope is `process`, not `pod` (reviewer finding, 2026-09-14) | `proc/net/tcp` exists (`tcp6` optional) | `proc_net_tcp` |
| softnet | `softnet.go` | `/proc/net/softnet_stat` | **host-wide** | `proc/net/softnet_stat` exists | `proc_net_softnet` |

Every scope in that table except softnet's is per POD rather than per
container, for D-R7's reason: `/proc/net/*` reflects the caller's network
namespace, and containers in a Kubernetes pod share one. That is what the
new `pod` scope word in §15.6 exists to say on the wire. The socket reader
is the one that narrows further, by D-R13's own-socket join — its SOURCE is
still the pod's namespace, which is what the scope word names, and on a pod
with no sidecar (the deployed case) the narrowing changes nothing; on a pod
with one it stops the sidecar's backed-up sockets being charted as this
member's.

**C3 — inside the console (delta only).** No new route and no new poll.
The rate and ratio series — which exist only on the history endpoint,
because only the directory can difference two readings — ride the shared
10-second telemetry poll (`ui/src/telemetryLatest.js:33`, `:94`); every
gauge is read straight off the member's block in the group view the panels
already hold, which is why the member table's cells need no series at all.

| Where | Today | Delta |
|---|---|---|
| Connectivity charts (`ui/src/components/ConnectivityPanel.jsx:57-66`) | eight entries, three per row (`:276-282`) | THREE more, for eleven: `tcp send queue`, `tcp receive queue` and `tcp retransmit ratio` (each worst member, member spread bands). The two queue charts are separate entries rather than one dual-line chart, as built: `LineView` already draws one line per member with a spread band, so a chart carrying both DIRECTIONS would need a chart shape this panel does not have, and the pair reads as two rows of the same grid anyway (S14 and S15 are read one at a time — which END is growing is the question). **Corrected by reviewer finding (2026-09-14):** the two queue captions read "this member's own sockets", not "per pod" — they are the own-socket join's sum over THIS PROCESS (D-R13); `tcp send queue`'s caption is exactly "bytes written but not yet acknowledged (unsent + in flight)" (**corrected by reviewer finding, 2026-09-14**: `tx_queue` is `write_seq - snd_una`, not "sent but not yet acknowledged" — a fast writer with a slow-acking peer shows a high send queue even for bytes the kernel has not put on the wire yet); `tcp retransmit ratio` stays per pod. The four byte charts (`io_bytes_s`, `network_bytes_s` and the two queues) pass the dashboard library's `formatBytes` as `LineView`'s `yFormat`, so axis ticks and tooltips carry units; nothing in the console hand-rolls a byte unit. **Closed by library fix (2026-09-14, `@quantumwake/terminal-ux-dashboard-components` 0.1.31, `ui/package.json` bumped to it — finding 7):** `formatBytes` is now DECIMAL (divide by 1000, labels B/KB/MB/GB/TB/PB, one decimal above 1 KB), per the product's 2026-07-24 requirement that byte figures in this console read as decimal units; `perSecond`'s own formatting is unchanged. No caller in `ui/` changed — the fix is entirely inside the library the callers already delegate to. **Closed by library fix (2026-09-14, `@quantumwake/terminal-ux-dashboard-components` 0.1.32):** `formatBytes` now rolls to the next unit when rounding would otherwise print `1000` of the current one (reviewer finding: `999,999 B` rounded to one decimal read as `1000.0 B` instead of `1.0 KB`); `ui/package.json` bumped to `^0.1.32` |
| Member table (`ui/src/components/GroupsPanel.jsx:292-310`) | the "why is it slow" run ends at `steal (host)` (`:309`) | four columns after it: `drops` (`network_drops_s`, per second, one decimal), `retrans` (the ratio as a percent, one decimal), `queues` (send / receive bytes, human units, one line — captioned "this member's own sockets: … bytes written but not yet acknowledged (unsent + in flight) / bytes not yet read", corrected 2026-09-14), `listen ovf` (overflows per second, `tcp_listen_drops` alone with a fallback to `tcp_listen_overflows`, corrected 2026-09-14 — see the listen-overflow row in §15.6's series table). Em dash when absent. **Added by reviewer finding (2026-09-14):** `queues` and `conns` both append `· sampled Ns ago` to their tooltip (`GroupsPanel.jsx`'s `tcpQueuesAgeNote`, the same compact `age()` form the heartbeat column uses) whenever `tcp_queues_sampled_at` is more than one poll interval behind wall-clock now — the own-socket pass runs on its own, slower cadence (`tcpQueueSampleEvery`) than the rest of the block, so these two cells can otherwise show a reading several ticks old with nothing marking it as such |
| Group roll-up (`ui/src/components/GroupInsights.jsx:107-150`) | six tiles | THREE more, as built: `max retransmit` (from the shared history poll), `max receive queue` and `max close_wait` (both block gauges, captioned "this member's own sockets", corrected 2026-09-14), each naming the member that holds it. The third came with the own-socket gauges (Q26): a leak is a GROUP-level question first — "which member is not closing sockets" — and the roll-up is where that question is asked before any member row is opened. **Added by reviewer finding (2026-09-14):** both tiles' tooltips append the same `· sampled Ns ago` note as the member table's `queues`/`conns` cells, carried off the SAME member `worstBy` picked as the worst, since these two tiles read fields off the same slower-cadence own-socket pass |
| Member table, the connection column (same table) | — | `conns (est / cw)`: `tcp_sockets_established_own` and `tcp_sockets_close_wait` as `N / M`, the second in warning colour when non-zero, with `tcp_current_established` (pod-wide, established + close_wait — corrected 2026-09-14: the kernel's `CurrEstab` includes CLOSE_WAIT), `tcp_sockets_orphaned` (HOST-WIDE, corrected 2026-09-14 — see §15.6) and `tcp_sockets_time_wait` (pod-wide) in the cell's tooltip — which is where the three block readings that earn no series get their ONLY reader. This row is the one part of §15's console delta added AFTER the shared console shape was fixed, together with the two own-socket gauges themselves (a design note, 2026-09-14) — see Q26 |
| Drawer header tiles (`ui/src/App.jsx:259-262`) | ends at `gc cpu share` | ONE more, as built: `tcp conns`, the group primary's own `est / close_wait`. The rest of §15 stays out of the drawer header for the reason this row gave before the own-socket gauges arrived — a per-member reading belongs in the member table — but the drawer header describes the PRIMARY specifically, and a primary holding sockets its peers already closed is the one member whose leak stalls the group |

**C4 — a sample through the sampler to a chart.** §14.5's C4 drew the one
path where a reading becomes something other than a point on a chart. This
section adds no such path, so the C4 worth drawing is the ordinary one,
which no diagram in this RFC has yet shown end to end: how a raw cumulative
counter on a kernel becomes a ratio on a line chart, and where each of the
four rules that make it honest is applied.

```mermaid
sequenceDiagram
  participant K as kernel
  participant C as member collector
  participant H as heartbeat loop
  participant R as instance row
  participant S as telemetry sampler
  participant M as memory sink
  participant U as console chart
  K->>C: proc/net/snmp Tcp line, OutSegs and RetransSegs
  C->>C: publish a whole sample, counters raw, SampledAt stamped
  H->>R: POST heartbeat, the resources block stored on the row
  Note over H,R: the heartbeat never waits for a sample and never takes one
  S->>R: tick, read every active group's members
  S->>S: drop a block older than three sample intervals
  S->>S: resourceSeries.delta, first tick skipped, restart clamped, no baseline no point
  S->>M: tcp_retransmit_ratio, one point keyed by the full instance id
  U->>M: GET telemetry history, one poll for every metric
  M->>U: the windowed series with its scope, pod
```

Omits: the other twenty-two metrics on the same tick, which take the same
path; the staleness rule's effect on the gauges, which is identical; the
`/proc/net/tcp` socket scan, which produces a gauge and so skips the
`delta` step entirely; the event feed, which this section adds nothing to;
and everything else the heartbeat carries.

### 15.6 Ports and contracts (normative)

**The block's new fields.** Appended to the `Resources` structure at
`pkg/resources/resources.go`, after §14's fields. Every one is a pointer
with `omitempty` and is an absent reading under D-R3's rule. The JSON
names are the contract; the Go identifiers spell the initialism `Tcp`
rather than `TCP` to match every other exported name in `pkg/resources`
(`cluster/pkg/telemetry`'s `Metric*` constants spell it `TCP`, matching
that package — the two conventions meet only at a field read, and neither
is on the wire).

```go
// Interface-level loss, from the SAME /proc/net/dev read the byte
// counters come from -- the columns parseProcNetDevCounters previously
// skipped. Summed over every interface but lo, exactly as the bytes are,
// so these are per POD (containers in a pod share one network
// namespace), and absent under the same proc_net_dev name. Reported raw:
// the sampler derives network_drops_s from the rx+tx dropped delta.
NetworkRxDropped *int64 `json:"network_rx_dropped,omitempty"`
NetworkTxDropped *int64 `json:"network_tx_dropped,omitempty"`
NetworkRxErrors  *int64 `json:"network_rx_errors,omitempty"`
NetworkTxErrors  *int64 `json:"network_tx_errors,omitempty"`
NetworkRxFifo    *int64 `json:"network_rx_fifo,omitempty"`

// /proc/net/netstat's TcpExt block (per pod), keyed by header NAME, not
// by column index. ListenOverflows and ListenDrops are the accept queue
// refusing a connection -- the reading that makes a connection burst
// visible when the byte counters cannot see it, because a refused
// connection carries no bytes. TCPBacklogDrop, PruneCalled and
// TCPRcvCollapsed are the receive path running out of room. TCPTimeouts
// and TCPAbortOnTimeout are connections the retransmit machinery gave up
// on. A kernel that does not print one of these names omits THAT FIELD
// and keeps the rest (I-8) -- the source is still present.
TcpListenOverflows *int64 `json:"tcp_listen_overflows,omitempty"`
TcpListenDrops     *int64 `json:"tcp_listen_drops,omitempty"`
TcpBacklogDrops    *int64 `json:"tcp_backlog_drops,omitempty"`
TcpPruneCalled     *int64 `json:"tcp_prune_called,omitempty"`
TcpRcvCollapsed    *int64 `json:"tcp_rcv_collapsed,omitempty"`
TcpTimeouts        *int64 `json:"tcp_timeouts,omitempty"`
TcpAbortOnTimeout  *int64 `json:"tcp_abort_on_timeout,omitempty"`

// /proc/net/snmp's Tcp block (per pod), also keyed by header name.
// RetransSegs over OutSegs is the retransmit ratio the sampler derives --
// the one reading that separates loss from idleness, because a
// retransmitted segment moves the same payload twice and so does not
// move the byte counters at all. CurrentEstablished is a GAUGE (CurrEstab),
// not a cumulative counter: connections held right now. **Corrected by
// reviewer finding (2026-09-14, measured):** the kernel's CurrEstab
// INCLUDES sockets in CLOSE_WAIT, not only ESTABLISHED (198 = 190
// ESTABLISHED + 5 CLOSE_WAIT + 3 in a sidecar on the reviewer's rig), so
// every caption for `tcp_current_established` reads "established +
// close_wait (pod)", never "established" alone.
TcpInSegs             *int64 `json:"tcp_in_segs,omitempty"`
TcpOutSegs            *int64 `json:"tcp_out_segs,omitempty"`
TcpRetransSegs        *int64 `json:"tcp_retrans_segs,omitempty"`
TcpAttemptFails       *int64 `json:"tcp_attempt_fails,omitempty"`
TcpEstabResets        *int64 `json:"tcp_estab_resets,omitempty"`
TcpCurrentEstablished *int64 `json:"tcp_current_established,omitempty"`

// /proc/net/sockstat's "TCP:" line. Both GAUGES: sockets whose owner is
// gone but whose kernel state is not, and sockets in TIME_WAIT. A member
// accumulating either is a member churning connections. **Corrected by
// reviewer finding (2026-09-14, measured on a 6.12 kernel):**
// TcpSocketsOrphaned is HOST-WIDE, not per pod -- orphan (like alloc and
// mem, both unread) has no network-namespace scoping in the kernel's
// sockstat implementation, so every container on the host reads the same
// global count (one container observed another container's 200 orphans).
// TcpSocketsTimeWait (tw) IS namespace-scoped and stays per pod. No
// history series exists for TcpSocketsOrphaned, so this does not change
// any `scopes` entry.
TcpSocketsOrphaned *int64 `json:"tcp_sockets_orphaned,omitempty"`
TcpSocketsTimeWait *int64 `json:"tcp_sockets_time_wait,omitempty"`

// Socket queue depth over the member's OWN sockets: the sum of tx_queue
// and rx_queue over every line in /proc/net/tcp and /proc/net/tcp6 whose
// inode column matches an inode behind one of this process's own
// /proc/self/fd links ("socket:[<inode>]"). Both GAUGES, in bytes -- how
// much is queued right now, which no cumulative byte counter can answer.
// TcpSendQueueBytes is `write_seq - snd_una`: bytes this member has
// WRITTEN but not yet ACKNOWLEDGED by the peer, unsent plus in flight
// (**corrected by reviewer finding, 2026-09-14**; an earlier version of
// this comment said "sent but not yet acknowledged", not "not yet sent")
// -- a fast writer with a slow-acking peer shows a high send queue even
// for bytes the kernel has not put on the wire yet. The files are per POD
// and a sidecar's sockets are in them too, so the own-socket join is what
// keeps a sidecar's backed-up queues from being charted as this member's
// (D-R13) -- and because of that join, the history scope for both fields
// is `process`, not `pod` (**corrected by reviewer finding, 2026-09-14**;
// see the scopes paragraph below). LISTEN sockets (state 0A) are excluded
// from the receive sum: the kernel puts the accept BACKLOG COUNT in a
// listening socket's rx_queue column, not a byte count.
TcpSendQueueBytes    *int64 `json:"tcp_send_queue_bytes,omitempty"`
TcpReceiveQueueBytes *int64 `json:"tcp_receive_queue_bytes,omitempty"`

// Connection-state GAUGES over that same own-socket set. CloseWait
// (state 08) is the leak signal: the peer closed and this member never
// did, so the socket is held by this process until it exits -- a count
// that only ever climbs is a file-descriptor leak with a return address.
// Its history scope is `process`, not `pod`, for the same own-socket-join
// reason as the two queue fields above (**corrected by reviewer finding,
// 2026-09-14**). EstablishedOwn (state 01) is what THIS member holds,
// carried beside TcpCurrentEstablished (which is the whole pod's, from
// snmp, and includes CLOSE_WAIT too -- see that field's own comment)
// rather than instead of it: the pod-wide gauge is the cheap one and the
// one an accept-queue burst is judged against, the own-socket gauge is
// the one that names this process, and a gap between them on a pod with
// no sidecar means the join is not seeing what it should.
TcpSocketsEstablishedOwn *int64 `json:"tcp_sockets_established_own,omitempty"`
TcpSocketsCloseWait      *int64 `json:"tcp_sockets_close_wait,omitempty"`

// TcpQueuesSampledAt is the own-socket pass's own last-SUCCESS time
// (**added by reviewer finding, 2026-09-14**), distinct from the block's
// own SampledAt above: the pass behind the six fields immediately above
// runs at tcpQueueSampleEvery's own, slower cadence, and every sample in
// between copies the cached fields into a block stamped with the CURRENT
// SampledAt -- without a field naming when the PASS itself last
// succeeded, a reader (the sampler's per-series gate, or a console cell)
// cannot tell a fresh reading from a copy up to tcpQueueSampleEvery-1
// samples old. Nil exactly when the block's other own-socket fields are
// (the pass has never succeeded); unaffected by the pod-wide
// TcpCurrentEstablished field, which carries its own cadence (every
// sample) and needs no such marker.
TcpQueuesSampledAt *time.Time `json:"tcp_queues_sampled_at,omitempty"`

// HOST-WIDE (I-7): /proc/net/softnet_stat, summed over every CPU line.
// SoftnetDropped is packets the kernel's per-CPU receive backlog dropped
// before any socket saw them, SoftnetTimeSqueeze the times the soft
// interrupt handler ran out of budget with work left. Both are about the
// NODE. Two members on one node report the same numbers, and a reader who
// takes either as this member's own will move the wrong pod. Each per-CPU
// column is a u32 (**reviewer finding, 2026-09-14**): a wrap on one busy
// CPU, or a CPU going offline between samples, LOWERS the sum the next
// tick reads, and `softnet_dropped_s`'s restart clamp then reports zero
// for that tick rather than a negative rate -- a real drop can read as "no
// drops" on the one tick the wrap or hot-unplug lands on.
SoftnetDropped     *int64 `json:"softnet_dropped,omitempty"`
SoftnetTimeSqueeze *int64 `json:"softnet_time_squeeze,omitempty"`
```

Five source names join the vocabulary at `pkg/resources/resources.go:14-28`:

```go
// RFC-0020 amendment (2026-09-14, §15): network queues, drops,
// retransmits, connections.
SourceProcNetNetstat  = "proc_net_netstat"  // /proc/net/netstat TcpExt (per pod)
SourceProcNetSnmp     = "proc_net_snmp"     // /proc/net/snmp Tcp (per pod)
SourceProcNetSockstat = "proc_net_sockstat" // /proc/net/sockstat TCP line (per pod)
SourceProcNetTCP      = "proc_net_tcp"      // /proc/net/tcp and tcp6 socket queues (per pod)
SourceProcNetSoftnet  = "proc_net_softnet"  // /proc/net/softnet_stat -- HOST-WIDE
```

**Normative rules for the readers, extending §6.3's and §14.6's.**

- Every counter above MUST be reported raw. No rate and no ratio is
  derived on the member. §14.6's single exception, `cpu_steal_percent`,
  is not extended by this section.
- The `/proc/net/dev` reader MUST parse the drop, error and fifo columns
  from the SAME line and the SAME scan it already parses the byte columns
  from, and MUST apply the identical `lo` exclusion and per-interface
  summation. It MUST NOT open the file twice, and it MUST NOT report
  per-interface figures.
- A line whose drop, error or fifo column cannot be parsed MUST fail the
  whole `/proc/net/dev` reading — naming `proc_net_dev` — rather than
  reporting some interfaces and silently skipping others, because a
  partial sum of a cumulative counter produces a NEGATIVE delta on the
  next sample and a clamped zero after it, which reads as "no drops".
- `/proc/net/netstat` and `/proc/net/snmp` MUST be parsed as pairs of
  lines sharing a first token (`TcpExt:` then `TcpExt:`, `Tcp:` then
  `Tcp:`): the first line names the counters, the second carries their
  values in the same positions. A reader MUST match by NAME and MUST NOT
  assume a column index. A name the header does not carry MUST leave that
  field absent and MUST NOT name the source in `absent` (I-8). A value
  line shorter than its header, or a header with no matching value line,
  MUST make the whole source absent.
- The `/proc/net/sockstat` reader MUST take `orphan` and `tw` from the
  `TCP:` line by reading the token AFTER each name, and MUST leave a
  missing name's field absent under I-8.
- The socket reader MUST first build the set of this process's OWN socket
  inodes, by reading `/proc/self/fd` and taking the `<inode>` out of every
  link whose target is `socket:[<inode>]`, and MUST then consider only
  lines of `/proc/net/tcp` and `/proc/net/tcp6` whose inode column is in
  that set (D-R13). It MUST NOT sum the whole namespace. A
  `/proc/self/fd` it cannot read makes the whole socket reading absent,
  naming `proc_net_tcp` — a namespace-wide fallback would silently change
  what the number means, which is worse than not having it.
- The socket reader MUST read `/proc/net/tcp` and, when it exists,
  `/proc/net/tcp6`, MUST parse `tx_queue` and `rx_queue` as HEXADECIMAL
  from the colon-separated `tx_queue:rx_queue` column, and MUST sum both
  files into one pair of numbers. It MUST skip a socket whose state column
  is `0A` (LISTEN) when accumulating the RECEIVE sum only — that column
  holds the accept backlog count for a listening socket, not bytes — and
  MUST include every own socket in the SEND sum. `/proc/net/tcp6` absent
  while `/proc/net/tcp` is present MUST NOT make the reading absent: an
  IPv4-only member is not a member with no sockets.
- **Amended by reviewer finding (2026-09-14), then corrected by a second
  reviewer finding the same day.** The `/proc/self/fd` walk's first fix —
  Lstat each entry and skip Readlink for one whose Lstat mode is neither a
  symlink nor a socket — turned out to filter nothing on a real kernel: on
  a real kernel EVERY `/proc/self/fd` entry is a symlink regardless of
  what it points at (a magic symlink whose target text names the kind —
  `socket:[N]`, `pipe:[N]`, an absolute path, `anon_inode:[...]`), so
  Lstat's mode check let all of them through anyway (measured: 20,000
  regular-file fds + 10,000 sockets → 30,007 Readlinks, 65ms — Readlink
  plus the "socket:[N]" string parse still paid on every fd). The walk
  MUST instead Stat (not Lstat) each entry, which on a real kernel FOLLOWS
  the magic symlink to the referent itself: a socket fd's followed Stat
  reports `fs.ModeSocket` directly, with the kernel's own inode available
  on the platform `Stat_t`'s `Ino` field, and any other fd's followed Stat
  reports some other mode — never a socket — with no string parse at all.
  This is one syscall per fd instead of two, and the mode check now
  actually excludes the non-socket majority it was meant to.
- **Amended by reviewer finding (2026-09-14).** `maxSocketScanEntries`
  (65536, Q21) MUST count only rows of `/proc/net/tcp[6]` that MATCH this
  process's own inode set, across BOTH files together, not every line —
  the previous rule counted every line regardless of ownership, so a
  churning pod (many sockets belonging to OTHER containers sharing the
  namespace) could exhaust the cap and take THIS member's own reading
  absent even though this member's own row count never came close. A
  separate, higher line ceiling, `maxNetnsLinesScanned` (1,048,576),
  bounds the raw number of lines read regardless of match — an unmatched
  line costs a field split and an inode lookup, not the hex parse and
  accumulation a matched one costs, so the ceiling exists only to stop a
  corrupted or pathological file from scanning forever, not to bound this
  member's own workload. Either cap failing MUST discard the partial sum
  and report the whole source absent, the same as before.
- **Amended by reviewer finding (2026-09-14).** The socket pass (the
  `/proc/self/fd` walk and the `/proc/net/tcp[6]` scan together) MUST run
  at a lower cadence than the rest of the sample — every `tcpQueueSampleEvery`-th
  sample (3, i.e. 6s at the default 2s interval — shorter than the
  member's ten-second header timeout, so a burst of held connections
  cannot fall between two scans) — and MUST serve the last successful
  reading on every sample in between, the same cadence-and-cache pattern
  §6.3 already specifies for the disk reading. Measured at 35-44ms at
  10,000 connections (about 2% of a core at the default interval), the
  pass is the one reading in this design whose cost scales with the
  member's own workload rather than a fixed-size file, and §15.8's
  "bounded work on the one goroutine allowed to be slow" is a weaker claim
  than "free" — the cadence is what keeps it from being paid on every
  tick. A scan that fails MUST make the reading absent until the NEXT
  cadence tick, never retried on every off-cadence sample (the same rule
  `sampleDisk` already follows for a stalled statfs).
- **Added by reviewer finding (2026-09-14).** Every sample MUST set
  `TcpQueuesSampledAt` to the block's own `SampledAt` on a cadence tick
  that actually ran the pass, and MUST copy the CACHED `TcpQueuesSampledAt`
  — not the current sample's `SampledAt` — on every off-cadence sample in
  between, alongside the other five cached fields. A cached sample that
  stamped this field with its own `SampledAt` instead of the pass's would
  show a reading up to `tcpQueueSampleEvery`-1 samples old as though it
  had just been measured — exactly the bug this field exists to make
  visible. `TcpQueuesSampledAt` MUST be absent exactly when the other five
  own-socket fields are (the pass has never succeeded).
- The same scan MUST count own sockets in state `08` into
  `tcp_sockets_close_wait` and state `01` into
  `tcp_sockets_established_own`, in ONE pass over the two files. Both are
  gauges and both MUST be reported as zero counts when the scan succeeded
  and found none — a successful count of zero is a measurement, not an
  absent reading, and D-R3's rule distinguishes the two by whether the
  source was read.
- The softnet reader MUST sum columns 2 and 3 of every line in
  `/proc/net/softnet_stat`, parsed as HEXADECIMAL, over all CPU lines, and
  MUST report both fields absent together when the file cannot be read.
- Every sum above MUST accumulate in `uint64` and MUST clamp to
  `math.MaxInt64` before being stored in the `*int64` field. A 64-bit
  kernel counter is unsigned, and a wrapped sum charted as a negative
  number is worse than a clamped one.
- Every host-wide reading MUST be documented as host-wide at its field and
  labelled host-wide wherever the console shows it (I-7).

**The series (normative).** Eight, beside the fifteen the history endpoint
already answers (`cluster/pkg/api/telemetryhistory.go:92-100`), emitted per
live member on the sampler's existing tick, all subject to the same
staleness rule (`cluster/pkg/telemetry/sampler.go:194-204`). Every
delta-based one MUST go through `resourceSeries.delta`
(`cluster/pkg/telemetry/memberseries.go:90-98`) and MUST NOT re-implement
the first-tick skip, the restart clamp, the ΔSampledAt rule or the
absent-baseline rule. The history list becomes TWENTY-THREE.

| Series | Derived from | Rule | Scope |
|---|---|---|---|
| `tcp_retransmit_ratio` | Δ`tcp_retrans_segs` / Δ`tcp_out_segs` | 0..1, restart clamp, needs a previous reading of BOTH counters; emits NOTHING when Δ`tcp_out_segs` is 0 — unlike `cpu_throttled_ratio`, whose zero denominator has a true reading ("the kernel never throttled this container"), a member that sent no segments has no retransmit ratio at all, and charting zero would say "no loss" about an interval with no evidence either way | `pod` |
| `tcp_listen_overflows_s` | Δ`tcp_listen_drops` / Δgap seconds, falling back to Δ`tcp_listen_overflows` only when `tcp_listen_drops` is absent | restart clamp, needs a previous reading. **Corrected by reviewer finding (2026-09-14, measured on a 6.12 kernel):** the two counters are NOT independent events — the kernel bumps `ListenDrops` every time it bumps `ListenOverflows` (`ListenDrops` is a SUPERSET, also counting SYN drops with no matching overflow) — so summing them, as this section originally specified, double-counted every overflow. `ListenDrops` alone is read when present; `ListenOverflows` is a fallback for a kernel old enough that its `TcpExt` header omits `ListenDrops` (I-8), and still undercounts relative to `ListenDrops` when used | `pod` |
| `network_drops_s` | Δ(`network_rx_dropped` + `network_tx_dropped`) / Δgap seconds | restart clamp, needs a previous reading of both — these two ARE independent events (rx and tx are different directions), unlike the listen-overflow pair above, so summing them is correct | `pod` |
| `tcp_send_queue_bytes` | `tcp_send_queue_bytes`, reported as sampled | a GAUGE, but **gated by reviewer finding (2026-09-14)** on `tcp_queues_sampled_at` having moved past this member's last-EMITTED value (tracked per member as `resourceRates.tcpQueuesSampledAt`) — the own-socket pass runs on its own, slower cadence than this sampler's tick, so a tick whose block merely carries a copied-forward cache must emit NOTHING, never a repeat point under a fresh timestamp. `write_seq - snd_una`: bytes WRITTEN but not yet acknowledged by the peer, unsent plus in flight (**corrected by reviewer finding, 2026-09-14** — not "sent but not yet acknowledged"; caption exactly "bytes written but not yet acknowledged (unsent + in flight)"). Also, per the reviewer finding immediately below, a sum over THIS PROCESS's own sockets, not the pod's | `process` |
| `tcp_receive_queue_bytes` | `tcp_receive_queue_bytes`, reported as sampled | as above (same `tcp_queues_sampled_at` gate; minus the tx_queue caption, which does not apply to the receive side) | `process` |
| `tcp_established` | `tcp_current_established`, reported as sampled | a GAUGE, from `CurrEstab` — the POD-wide count, which is the one an accept-queue burst is judged against (S13). Read off every sample with no cadence of its own, so it needs no `tcp_queues_sampled_at` gate. **Corrected by reviewer finding (2026-09-14, measured):** the kernel's `CurrEstab` INCLUDES sockets in CLOSE_WAIT, not only ESTABLISHED (198 = 190 ESTABLISHED + 5 CLOSE_WAIT + 3 in a sidecar on the reviewer's rig) — every caption for this series says "established + close_wait (pod)", never "established" alone | `pod` |
| `tcp_close_wait` | `tcp_sockets_close_wait`, reported as sampled | a GAUGE, over the member's OWN sockets (D-R13), gated on `tcp_queues_sampled_at` the same as the two queue gauges above (**reviewer finding, 2026-09-14**) — it rides the SAME own-socket pass. A count that only climbs is a descriptor leak (S17), so it is charted rather than folded into a total. **Corrected by reviewer finding (2026-09-14):** this is a sum over THIS PROCESS's own sockets (the own-socket join, D-R13), not the pod's — narrower than every OTHER series in this table except the two queue gauges above, so its scope word is `process`, not `pod` | `process` |
| `softnet_dropped_s` | Δ`softnet_dropped` / Δgap seconds | restart clamp, needs a previous reading, host-wide (I-7). Each per-CPU column is a u32 (reviewer finding, 2026-09-14): a wrap on one busy CPU, or a CPU going offline between samples, LOWERS the sum the next tick reads, and the restart clamp then reports zero for that tick rather than a negative rate — a real drop can read as "no drops" on the tick the wrap or hot-unplug lands on | `host` |

`tcp_sockets_established_own`, `tcp_sockets_orphaned` and
`tcp_sockets_time_wait` are readings on the block WITHOUT a series: they
are read off the member row directly by the console's `conns` column and
the member table, the way `pressure`'s `avg10` values and `steal` already
are, and a third connection-count line on a chart would say nothing the
two charted ones do not. They are not fields without a consumer — D-R7's
retracted packet counts are the shape being avoided, and §15.5's console
table names each one's reader.

- A series that needs a previous reading MUST NOT be emitted on the first
  tick after the directory starts, after a member appears, when the
  member's `SampledAt` has not advanced past the previous reading held for
  it, or when the previous reading did not carry that counter — the rules
  `resourceSeries.delta` already owns.
- A gauge series MUST be emitted from a fresh block with no previous
  reading at all, and MUST NOT be emitted for a block that omits its
  field: a member whose `/proc/net/tcp` could not be read charts no queue
  series, never a queue of zero (I-3). **Amended by reviewer finding
  (2026-09-14):** `tcp_send_queue_bytes`, `tcp_receive_queue_bytes` and
  `tcp_close_wait` are the exception — despite being gauges, each MUST
  additionally be withheld (even from an otherwise-fresh, field-carrying
  block) when `tcp_queues_sampled_at` has not moved past the value tracked
  for that member since it was last emitted, because the reading beneath
  them can be a cache carried forward under a newer `SampledAt` (see
  §15.6's `TcpQueuesSampledAt` field and the cadence rule above). Every
  OTHER gauge in this table — `tcp_established` included — keeps the
  unconditional rule.
- A ratio bounded at 1 MUST be clamped to 1, as §14.6 already requires.

**The history response's scopes (normative).** §14.6's `scopes` object
gains a fifth word, `pod`: a reading from the caller's NETWORK NAMESPACE,
which under Kubernetes is shared by every container in the pod and is
therefore wider than `container` and narrower than `host`. Every series in
the table above except `softnet_dropped_s` (`host`) and
`tcp_send_queue_bytes`, `tcp_receive_queue_bytes` and `tcp_close_wait`
(`process` — reviewer finding, 2026-09-14: these three are the own-socket
join's sum over THIS PROCESS's sockets, D-R13, narrower than the pod's
network namespace every other series here reads) MUST carry `pod`, and so
MUST `network_bytes_s`, whose present `container` assignment
(`cluster/pkg/api/telemetryhistory.go:45`) contradicts D-R7, the field's
own comment (`pkg/resources/resources.go:126-132`) and §14.5's own reader
table, all three of which say the network reading is per pod. Reassigning
it is in-contract: §14.6 required the object never be omitted precisely so
"a client cannot silently drift out of sync with a scope this endpoint
reassigns later". Every key in `metrics` MUST still have a matching key in
`scopes`, and the five words are now `container`, `pod`, `host`,
`process`, `member` -- `process` already existed for `cpu_percent` and
`gc_pause_p99_ms`, reused here rather than adding a sixth word.

### 15.7 Test plan

Continuing §9 and §14.7. Unit tests sit beside the ones already there,
against the same fabricated tree the collector's root override supports
(`pkg/resources/collector.go:35-45`), so none of them needs Linux to run.

- **One parser test per new reader, against a fake `/proc/net` tree whose
  fixtures are real-looking** — copied in shape from a live kernel, header
  names and column counts intact, not minimal two-column stubs, because
  every parser here is name-keyed or index-into-a-wide-line and a stub
  proves nothing about either:
  - `/proc/net/dev` with `lo` plus two real interfaces, asserting the five
    new columns are summed, `lo` is excluded from them exactly as it is
    from the bytes, and one malformed drop column fails the whole source
    rather than half of it.
  - `/proc/net/netstat` with a full `TcpExt` header-and-value pair,
    asserting every one of the seven fields by name; a second fixture with
    `TCPBacklogDrop` REMOVED from both lines, asserting that field absent,
    the other six present, and `proc_net_netstat` NOT named in `absent`
    (I-8); a third with a value line shorter than its header, asserting
    the whole source absent.
  - `/proc/net/snmp` with a full `Tcp` header-and-value pair, asserting
    the five counters and the `CurrEstab` gauge, and that the `Ip:` and
    `Udp:` pairs in the same file are not confused with it.
  - `/proc/net/sockstat`, asserting `orphan` and `tw` are read as the
    token AFTER their names rather than by position.
  - `/proc/net/tcp` and `/proc/net/tcp6` together, with a fake
    `/proc/self/fd` whose links are `socket:[<inode>]` targets, asserting:
    hexadecimal parsing of `tx_queue:rx_queue`; a LISTEN socket (state
    `0A`) excluded from the RECEIVE sum and included in the send sum (the
    rule most likely to regress into a silent wrong number); and `tcp6`
    absent with `tcp` present yielding a reading, not an absent source
    (`TestTCPQueuesSumHexAndSkipListen`, which carries all three).
  - **The own-socket join** (`TestTCPQueuesSumHexAndSkipListen`, same
    fixture): the `/proc/net/tcp` fixture carries a socket whose inode is
    NOT in `/proc/self/fd` — a sidecar's, with a `tx_queue` and `rx_queue`
    of `FFFFFFFF` chosen so a namespace-wide sum would visibly differ —
    and every queue sum and state count is asserted to exclude it (D-R13).
    `TestSocketSumsAbsentWithoutOwnFDs` proves an unreadable
    `/proc/self/fd` makes the whole socket reading absent, naming
    `proc_net_tcp`, rather than falling back to the namespace-wide sum.
  - **The state counts** (`TestSocketStateCounts`): own sockets in states
    `01`, `08` and `0A` across BOTH files, asserting
    `tcp_sockets_established_own` counts only `01`,
    `tcp_sockets_close_wait` only `08`, the queue sums taking both files
    in one pass, and — in
    `TestSocketCountsOfZeroAreMeasuredNotAbsent` — both reported as a
    measured ZERO, not absent, when the scan succeeded and found none.
  - `/proc/net/softnet_stat` with several CPU lines, asserting hexadecimal
    parsing and summation over all of them.
  - A sum-overflow test driving a counter at `uint64`'s own maximum through
    the accumulator (`TestTCPQueuesClampOnOverflow`), asserting the clamp
    to `math.MaxInt64` rather than a negative field, and that the other
    column is unaffected.
  - **The Stat-based own-socket filter** (`TestOwnSocketInodesStatSkipsNonSocketFDs`,
    reviewer finding, 2026-09-14): an injected stat function, since a
    fabricated tree's plain symlinks cannot themselves be Stat-followed
    into an actual socket the way a real kernel's magic symlink can —
    one case returns a socket mode with an inode (found), a second
    returns a regular-file mode carrying an inode too (NOT found, proving
    the mode check alone decides, not whether `Stat_t` happens to be
    populated). Every OTHER test above that builds a fake
    `/proc/self/fd` tree of symlinks wires the collector's `scanOwnSockets`
    to this same injected-stat path (`withFakeSocketScan`,
    `pkg/resources/networkqueues_test.go`) rather than the real `os.Stat`,
    for the same reason.
  - **`tcp_queues_sampled_at` staleness** (`TestTCPQueuesSampledAtStaysFixedAcrossCachedSamples`,
    reviewer finding, 2026-09-14): the field equals the sampling call's own
    time on the tick that actually ran the pass, and stays FIXED at that
    same time across every off-cadence sample in between — even though
    those samples are called with their own, later times — proving a
    cached reading is never re-stamped as current.
- `TestAbsentSourceIsAbsentNotZero` extends to the five new names: with
  the fake tree removed, every new pointer field is nil, all five sources
  are named, and no field is zero-valued in its place (I-3);
  `TestNetworkSourcesAbsentWithoutProcNet` makes the same claim for a tree
  with no `/proc/net` at all.
- **Sampler derivations** (`cluster/pkg/telemetry/telemetry_test.go`): one
  test per series asserting the first-tick rule, the restart clamp (S12),
  the ΔSampledAt rule, and that a stale block emits none of them. Three
  specific ones beyond the pattern:
  `TestSampler_TCPRetransmitRatioSkipsZeroOutSegsDelta` — the ratio emits
  NOTHING for a gap in which Δ`tcp_out_segs` is zero;
  `TestSampler_ListenOverflowsRateWithOneCounterPresent` — the overflow
  rate IS emitted when only one of its two counters is present, the
  absent one contributing nothing; and
  `TestSampler_NetworkGaugesAbsentWithoutFields` — a block that omits the
  gauges charts no series at all, never a zero; and
  `TestSampler_TCPQueueGaugesGatedOnSampledAtMovement` (reviewer finding,
  2026-09-14) — a tick whose `tcp_queues_sampled_at` is unchanged from the
  last-emitted value gets NO new point for `tcp_send_queue_bytes`,
  `tcp_receive_queue_bytes` or `tcp_close_wait` even when their VALUES
  change (the copied-forward-cache shape the bug produced), and a later
  tick whose `tcp_queues_sampled_at` DOES move gets a fresh point with the
  fresh values. `TestSampler_EmitsNetworkSeries`
  carries the rest: the four gauges on a member's FIRST fresh block with no
  previous reading (including a `tcp_close_wait` of a measured zero), the
  three rates and the ratio needing a second tick, and the restart clamp.
- `TestTelemetryHistoryServesScopes` extends: the response names all
  twenty-three metrics in `scopes`, the eight new ones carry `pod` except
  `softnet_dropped_s` (`host`) and `tcp_send_queue_bytes`,
  `tcp_receive_queue_bytes` and `tcp_close_wait` (`process` — reviewer
  finding, 2026-09-14), and `network_bytes_s` has MOVED from `container` to
  `pod`.
- **Drill**, in the resource smoke test beside oracles A, A-prime, B,
  C, D and E (the script reports them
  by ordinal, so these two are oracles F and G, reported as 7 and 8):
  - **Oracle F (reported as 7 — the ORDINAL is what the script prints and
    what a drill report should cite; the letter is this section's internal
    handle, continuing §14.7's A…E)** — every checked LINUX member reports
    `tcp_current_established` and `tcp_sockets_close_wait`, and each of
    the eight new series exists in the history response with at least two
    points for that member. A
    series of ZEROS passes, for oracle D's reason: `tcp_send_queue_bytes`
    and `tcp_receive_queue_bytes` on an idle member are legitimately zero
    at every point, `softnet_dropped_s` on an unsaturated node likewise,
    and the claim is that the metric is flowing, not that it moved. Any
    member naming `proc_net_netstat`, `proc_net_snmp`,
    `proc_net_sockstat`, `proc_net_tcp` or `proc_net_softnet` in `absent`
    is NOTED and skipped for the series that source feeds, the way oracle
    D already skips `disk_io_busy_ratio` for a member with no diskstats
    match.
  - **Oracle G (reported as 8)** — open N connections and watch the gauge
    move. `kubectl exec` into ONE member pod and run a shell loop that
    opens 50 TCP connections to that member's own data port with `nc`,
    holds them 8 seconds, and closes them. `nc`, not `/dev/tcp`: the
    member image is Alpine (`deploy/docker/Dockerfile.member`), whose
    `/bin/sh` is busybox ash and has no `/dev/tcp` at all. Nothing may
    depend on busybox nc's OPTION set either — `-z` is not a busybox
    option, and `-w` is a timeout for connects and final net reads rather
    than a hold — so the hold is a `sleep` piped into each `nc`'s STDIN
    (every nc holds its connection while stdin is open) and the close is
    an explicit `pkill -x nc`. The hold MUST stay under the member's
    `ReadHeaderTimeout` (10s, `node/cmd/statefs-member/main.go:219`):
    these connections send no bytes, so the server closes them itself at
    10s, and a longer hold would watch a gauge it had already let fall.
    The loop runs INSIDE the pod deliberately: the ingress terminates TCP,
    so connections opened from the smoke host would establish against the
    ingress and never appear in the member's own namespace. Assert `tcp_current_established` for that
    member rose by at least N/2 above its PRE-BURST maximum over a 5m
    history window — pre-burst maximum rather than zero, so a rig already
    holding connections cannot pass it, and the window maximum rather than
    the latest point, because the gauge falls back once the burst ends.
    Bounded and zombie-safe: the loop is a single `sh -c` that backgrounds
    its holders and `wait`s for them, with a hard timeout, and the kill is
    registered through `atexit` BEFORE the burst starts so an interrupt
    mid-burst still leaves the pod clean. `assert_no_leftover_connections`
    afterwards, the way oracle E asserts `pgrep -x yes` finds nothing.
    Assert `tcp_sockets_established_own` rose too — the connections are
    the member's own accepted sockets, so the own-socket gauge and the
    pod-wide one must move together on a pod with no sidecar, which is
    what the kind rig is, and a rise in one without the other is the
    own-socket join not seeing what it should (D-R13). It is read
    differently from its pod-wide twin and MUST be: it has no series
    (§15.6), so the drill holds the burst in a BACKGROUND `kubectl exec`
    and reads the gauge off the member's heartbeat block while the
    connections are up, rather than off a history window afterwards, by
    which time there is nothing left to see. Note the asymmetry when
    reading the numbers: each connection is TWO established sockets in the
    pod's namespace (the `nc` client end and the member's accepted end)
    and exactly ONE in the member's own-socket count, so the pod-wide
    gauge rises by roughly 2N and the own-socket gauge by roughly N
    against the same `>= N/2` bar.
- The console screenshot check of §9, still outstanding there and extended
  by §14.7, extends again: the five new member-table columns (including
  `conns`, Q26), the three new charts, the three new roll-up tiles, the
  drawer's `tcp conns` tile, and one member row rendering an em dash for a
  deliberately absent source.

### 15.8 Consequences

- **The wire.** Estimated from the structure above rather than measured:
  twenty-six more integer fields at roughly 32 bytes of JSON each — the
  key names in this section are long — is about 840 bytes for a
  fully-populated Linux member, taking the block from the roughly 1.0 KB
  §14.8 estimated to roughly **1.9 KB**. Still constant per heartbeat and
  still not growing with the namespace count, the interface count or the
  socket count. On a macOS rig the five new absent names cost about 110
  bytes, taking that block from roughly 500 to roughly 610. Measure both,
  and replace these estimates with the measurement, when the drill runs.
- **The directory's sink.** Using Q4's build-note formula and its
  13-member count — `members x metrics x MemorySink.Retain x 32
  bytes`, with `Retain` 1800 (`cluster/pkg/telemetry/telemetry.go:120-148`, pushed down
  from `:104` by this section's own Metric constants)
  and a `Point` being a `time.Time` plus a `float64` — one series costs
  13 x 1800 x 32 B, about 0.75 MB. The eight new series therefore add
  about 6.0 MB, taking the sink from about 11.2 MB at fifteen metrics to
  about **17.2 MB at twenty-three**. Q4's answer is unchanged: one retention
  knob for every metric, revisited only if a durable sink lands (P13).
- **The collector's tick.** `/proc/net/tcp` is the first source in this
  design whose READ COST grows with the member's own workload: it is one
  line per socket, so a member holding ten thousand connections scans ten
  thousand lines every scan. That is bounded work on the one goroutine
  allowed to be slow, and I-2 means a slow tick delays no heartbeat — but
  it is a new shape of cost in a design whose every other reading is a
  fixed-size file. It is bounded by two caps (`maxSocketScanEntries` on
  matched own rows, `maxNetnsLinesScanned` on raw lines), past which the
  source goes absent rather than partial, and — per the reviewer's Q21
  addendum below (2026-09-14, measured at 35-44ms at 10,000 connections) —
  it runs on a lower cadence than every-sample, the same pattern the disk
  reading already uses.
- **The socket reading is per container, in a file that is per pod.** The
  `/proc/self/fd` join D-R13 takes is the first place in this design where
  a per-pod source is narrowed to this container, and it costs one
  directory walk per sample. It is the reason a sidecar cannot pollute the
  queue sums, and it is also a new way for the reading to be wrong: a
  `/proc/self/fd` that cannot be read makes the whole socket reading
  absent rather than falling back, deliberately, because a namespace-wide
  fallback would silently change what the number means.
- **Easier:** telling a connection burst from a busy member
  (`tcp_listen_overflows_s` rising while `tcp_current_established`
  plateaus); telling a slow peer from a slow self (which end's queue is
  growing); telling loss from idleness (a retransmit ratio rising under an
  unchanged byte rate); telling a descriptor leak from ordinary load
  (`close_wait` climbing while `established_own` does not); and telling a
  saturated NODE from a saturated pod (softnet against the per-pod
  counters).
- **Harder:** the block is now about fifty-five numbers rather than
  thirty, and §11's warning and §14.8's restatement of it apply with more
  force again. The next request for a per-member reading should be weighed
  against moving telemetry off the heartbeat entirely — a member-side
  exporter the directory scrapes, or the `POST /api/v1/cluster/telemetry`
  seam Q7 keeps — rather than adding a fourth group of fields.
- **Accepted drawbacks:** two more readings are host-wide and will be
  misread by someone despite I-7's labelling; the queue gauges are a
  sample of an instantaneous value, so a queue that fills and drains
  entirely between two ticks is invisible and no amount of charting will
  show it; the retransmit ratio is noisy at low segment rates, which Q25
  rules on rather than smooths; and every reading here is Linux-only, so a
  macOS development rig gains five absent names and nothing else.
- **Corrected by this amendment:** `network_bytes_s`'s scope, from
  `container` to `pod` (§15.6). It was never a container reading — D-R7,
  the field's comment and §14.5's table all said per pod while the scopes
  map said otherwise — and the fifth scope word this section adds is what
  makes stating it correctly possible.
- **Accepted after release review (2026-09-14):** the own-socket filter's
  `os.Stat` through `/proc/self/fd/N` asks the TARGET filesystem, so a
  descriptor open on a hung NFS or FUSE mount blocks the collector
  goroutine where `readlink` did not — the same class of risk as the
  existing `statfs` read, bounded the same way (I-2: the heartbeat never
  waits, and a stale block is dropped by the staleness rule).
- **Accepted after release review (2026-09-14):** after a stale block, the
  next fresh block re-charts the own-socket gauges' same cached value once
  — one duplicate point per stale episode, not a wrong one.
- **Ruled out by this amendment:** conntrack as a connection-count source,
  per-socket detail on the wire, eBPF attribution, and `ss` parsing —
  each for a different reason, in 15.2.

### 15.9 Open questions

Numbered from Q21 so this section's questions never collide with §12's or
§14.9's. Each verdict is the recommendation this amendment carried into
the decision; the whole set was decided at once (2026-09-14), not line by
line, so each is marked as such.

- **Q21.** Is scanning `/proc/net/tcp` every two seconds bounded enough,
  given it is one line per socket?
  **Verdict (2026-09-14):** yes, and the cap is BUILT rather than left for
  later. A member holding a few thousand connections scans a few thousand
  short lines on the collector's own goroutine, which I-1 and I-2 already
  guarantee delays nothing; and the reading it produces — queue depth — is
  the one thing in this section that no cheaper source answers. But this
  is the only reader in the design whose cost is bounded by nothing the
  design controls (a pod's namespace can hold any number of sockets, and
  the `/proc/self/fd` walk is one `Stat` per descriptor), so
  `maxSocketScanEntries` (65536, `pkg/resources/tcpqueues.go`) bounds BOTH
  halves of the pass and, past it, reports the whole source ABSENT rather
  than a partial sum — a partial sum of a gauge is a wrong number, not a
  smaller one, and a half-counted send queue reads as a member that is
  fine. The cap sits above any descriptor limit a member runs with, so it
  is inert in every ordinary case and is a bound only on the pathological
  one. The answer to a member that actually hits it is still not a smaller
  sample interval. (recommended, adopted with the decision above; the cap
  built in the same change)
  **Addendum (reviewer finding, 2026-09-14, measured at 35-44ms at 10,000
  connections in a 6.12-kernel Docker rig, about 2% of a core at the
  default 2s interval):** bounded, but not for free, and the original cap
  had two gaps. First, cost: the pass now runs at a lower cadence
  (`tcpQueueSampleEvery`, every 3rd sample, 6 s at the default interval: shorter than the member's ten-second header timeout, so a burst of held connections cannot fall between two scans)
  and caches the reading between ticks, the same pattern §6.3 already uses
  for the disk reading — see the normative rules above. Second, the cap
  itself counted every LINE of `/proc/net/tcp[6]`, not just this member's
  own matched rows, so a churning pod (many sockets belonging to other
  containers sharing the namespace) could exhaust `maxSocketScanEntries`
  and take this member's own reading absent even though this member's own
  row count never came close; the cap now counts matched rows only, with a
  separate, higher `maxNetnsLinesScanned` (1,048,576) bounding the raw line
  count so a corrupted or pathological file still cannot scan forever.
  **Corrected by a second reviewer finding, 2026-09-14:** the `/proc/self/fd`
  walk's first fix here — Lstat each entry, skip Readlink for one that is
  neither a symlink nor a socket — filtered nothing on a real kernel,
  because every entry there is itself a symlink regardless of what it
  points at; the walk now Stats (follows) each entry instead, which a real
  kernel's magic symlink resolves to the referent's own mode and inode
  directly (`fs.ModeSocket` plus `Stat_t.Ino` for a socket fd, some other
  mode for anything else), one syscall and no string parse. If this
  measured cost ever bites on a real member (not yet observed), the
  documented future path is `NETLINK_SOCK_DIAG` (`man 7 sock_diag`), which
  answers the same own-socket questions through the kernel's push-model
  netlink socket-diagnostics interface instead of a line-per-socket
  `/proc` scan — ruled out for this amendment on the same grounds §15.2
  ruled out eBPF attribution (a new capability and a new failure mode for
  a reading the `/proc` scan already answers within budget), revisited
  only if the cadence and cap above are not enough.
- **Q22.** Why are LISTEN sockets excluded from the receive-queue sum but
  not from the send-queue sum?
  **Verdict (2026-09-14):** because the kernel overloads one column. A
  listening socket's `rx_queue` holds the number of connections waiting to
  be accepted, not a byte count, so including it adds a count to a sum of
  bytes and makes the gauge meaningless the moment a backlog forms — which
  is exactly when it is being read. Its `tx_queue` is a genuine zero (a
  listening socket sends nothing), so excluding it from the send sum would
  buy nothing and cost a second rule. The accept backlog is not lost by
  the exclusion: `tcp_listen_overflows_s` reports what it did when it
  overflowed. (recommended, adopted with the decision above)
- **Q23.** Should an accept-queue overflow be an event rather than a
  series, the way an OOM kill is (D-R8)?
  **Verdict (2026-09-14):** a series. The two readings have opposite
  shapes: an OOM kill is discrete, rare and dated, so "when did this
  happen" is the question and a feed entry is the answer; an overflow is a
  RATE under load, hundreds per burst, and "how many per second, and is it
  rising" is the question. A feed entry per overflow would bury every
  other event in the feed, and one entry per burst needs a threshold —
  which is alerting, a §2 non-goal this design has held to twice.
  Revisit only if an operator asks to be told about overflows without
  watching a chart, which is the same request as alerting and should be
  answered there. (recommended, adopted with the decision above)
- **Q24.** Does `network_bytes_s` move from scope `container` to scope
  `pod` with the new series?
  **Verdict (2026-09-14):** yes. It reads the same file, in the same
  namespace, under the same D-R7 rule as every series this section adds,
  and its `container` assignment was a labelling mistake made when no
  `pod` word existed to use. The reassignment is in-contract by §14.6's
  own words — the object is never omitted precisely so a scope can be
  reassigned without a client drifting — and leaving one network series
  labelled `container` beside seven labelled `pod` would teach a reader
  that the difference means something. (recommended, adopted with the
  decision above)
- **Q25.** Is `tcp_retransmit_ratio` meaningful on a nearly idle member,
  where one retransmit out of ten segments reads as 10% loss?
  **Verdict (2026-09-14):** yes, and it is left unsmoothed. The ratio is
  honest about the interval it measures: ten segments with one
  retransmitted IS ten percent retransmitted over that gap, and a
  smoothing rule or a minimum-segment floor would be this design
  inventing a threshold, which §2 rules out and Q23 refuses for the same
  reason. The series emits nothing at all when Δ`tcp_out_segs` is zero
  (§15.6), which removes the only case that would be a fabricated number
  rather than a noisy one, and the console charts the worst member rather
  than an average, so a spike on an idle member is visible as a spike and
  not smeared into a group figure. Revisit if an operator reads a
  low-traffic spike as an incident. (recommended, adopted with the decision
  above)
- **Q26.** The two own-socket connection gauges
  (`tcp_sockets_close_wait`, `tcp_sockets_established_own`), the
  `tcp_close_wait` series and the member table's `conns` column arrived
  from a design note (2026-09-14) AFTER the
  console shape the rest of §15 was built against was fixed. Is the
  console column part of this build or the next?
  **Verdict (2026-09-14):** part of this build, and recorded here as the
  one piece most likely to trail the rest of it. The readings themselves
  are cheap — the same single pass over `/proc/net/tcp` D-R13 already
  makes — and leaving them on the wire with no reader is exactly the
  failure D-R7's retracted packet counts and finding 9's `gc_cpu_share`
  both record. So the column is normative, and if the build lands without
  it the gauges land with it, not before it. (recommended, adopted with
  the decision above)
