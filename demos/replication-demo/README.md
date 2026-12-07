# replication-demo — live WAL-ship visualization

An ASCII dashboard showing the **reality** of statefs WAL-ship replication
(P3): one real primary engine and N real replica engines in this process
(topology is yours to set — see `-replicas` below; default two), connected by
real gRPC over localhost TCP, with real WAL files appearing and disappearing
on the primary's disk. Nothing is simulated.

Every component (the primary and each replica) owns its own diagnostics
(`stats`) and serves them on its own ports over **both** transports:

| face | endpoint | shape |
|---|---|---|
| gRPC | `statefs.stats.v1.Stats` | `Get` (one snapshot) + `Watch(interval_ms)` (server stream) |
| HTTP | `GET /stats`, `GET /metrics` | one-shot JSON; `?watch=1&interval_ms=200` → ndjson stream |

The dashboard is a **pure consumer of those endpoints** — it renders what the
components report about themselves. Only two numbers come from outside: the
producer-side append ack latency (a caller-seam measurement no component can
self-report) and the WAL file count/bytes physically on disk.

## Run it

Easiest — precanned scenarios, one word each:

```sh
make demo-play          # THE GAME: 4 replicas, no auto outages - kill/revive with keys
make demo-heavy         # 20k rows/s, 4 replicas, mixed outages incl. a 12s blackout
make demo-heavy-heavy   # 20k rows/s, 8 replicas - 2 ALWAYS active, 6 churning incl. 12s/15s blackouts
make demo-max           # UNCAPPED rows/s, interval fsync - find this host's ceiling
make demo-flappy        # 3k rows/s, 3 replicas flapping constantly
make demo-blackout      # 5k rows/s, 2 replicas, one 18s blackout (retention floor showcase)
make demo-calm          # 2k rows/s, 3 replicas, no outages (steady state)
```

Presets set rate, duration, topology, and WAL rotation together; any explicit
flag still overrides its preset value (from `demos/`, `go run ./replication-demo -preset
heavy -rate 5000` runs heavy's topology at 5k rows/s).

Fully manual:

```sh
make demo-replication                       # ANSI, redraws in place
make demo-replication-plain                 # append frames (log/CI friendly)
make demo-replication RATE=5000 PRODUCE=20s # tunables
make demo-replication STATS=false           # diagnostics off (see below)

# Control the topology: one up/down/cycles cadence per replica —
# each replica follows for `up`, drops for `down`, repeats `cycles`
# times, then stays up until convergence.
make demo-replication REPLICAS=3s/2s/3,2s/20s/1,5s/8s/2 PRODUCE=30s
```

Or directly, from `demos/`:

```sh
go run ./replication-demo               # flags: -preset -rate -produce -plain -stats -replicas -rows-per-file
go run ./replication-demo -preset heavy-heavy
go run ./replication-demo -produce 30s -replicas "3s/2s/3,2s/20s/1,5s/8s/2"
```

Long outages are fine even past the produce window: production stops on
schedule, but the run keeps going until every replica has rejoined, caught up,
and retention has pruned — convergence is waited for, not assumed.

## Game mode (interactive)

Any ANSI run (not `-plain`) grabs the keyboard: press a replica's **number**
to kill it, press it again to revive it, **q** to stop producing, converge,
and verify. Works in every preset — manual kills override the automatic
cadence. `demo-play` is the pure playground: no automatic outages, you are
the chaos.

## The backpressure valve (`-max-lag`, `-valve`)

A really slow replica is a failover risk: promote it and you lose everything
it hadn't applied. By default the primary never slows down (fully async), so
that gap is unbounded. The valve bounds it:

```sh
go run ./replication-demo -preset play -max-lag 5000 -valve 2
```

reads as: **at least 2 replicas must be within 5000 rows of head, or the
producer pauses**. The signal is the primary's own marks board — no new
machinery. When you kill too many replicas the dashboard shows
`valve CLOSED - throttling producer`, append latency rises (the user-visible
cost), and lag stays bounded instead of running away; revive a replica and
the valve reopens. Measured in the blackout preset: lag held at ~5000 rows
through an 18s outage (vs ~90k unvalved), producer held 16.6s total.

This is the demo-scale version of semi-synchronous replication (PACELC:
choosing consistency-of-failover over latency); the same mechanism ships in
the library as `replication.Gate` (OPEN/SLOWDOWN/STOP) — wiring it at the
node's write door is a P5 concern driven by the same Board marks.

## Durability policy (`-sync`)

Every engine in the demo (primary AND replicas) runs the WAL durability
policy you choose; the header shows which is active. `-rate 0` uncaps the
producer (2000-row batches back-to-back, no pacing) so the append rate you
see IS this host's ceiling under that policy:

| `-sync` | meaning | loss window on crash | uncapped ceiling* |
|---|---|---|---|
| `always` (default) | fsync before every `Append` returns — the ack latency on the dashboard is the fsync | none (acked = durable) | ~71k rows/s (ack p50 ~20ms) |
| `rotate` | ride the page cache within a segment, fsync ONCE at each rotation — rotation is the durability point, so `-rows-per-file` doubles as the durability knob | up to one active segment | ~122k rows/s (ack p50 ~6ms) |
| `interval` | fsync on a timer (`-sync-interval`, default 100ms) | up to one interval | ~239k rows/s |
| `off` | rely on the OS page cache — fastest, weakest | OS-decided | ~200k rows/s |

\* one dev host, 3 always-active fsyncing replicas sharing one disk, 10k-row
segments, single 8s runs (`make demo-max SYNC=<mode> RATE=0 PRODUCE=8s`) —
relative ordering is the point, not the absolute numbers. `interval`
outrunning `off` here is real: unsynced page cache accumulates into larger
writeback stalls, while the 100ms timer drains it steadily.

Every `make demo-*` preset target accepts command-line overrides — a knob is
forwarded only when you actually pass it, so preset values keep authority
otherwise: `RATE= PRODUCE= REPLICAS= STATS= SYNC= SYNC_INTERVAL= SHIP_BATCH=
ROWS_PER_FILE= MAX_LAG= SLOWDOWN_LAG= VALVE= PLAIN=1`.

At uncapped rates the replicas' ship+apply pipeline (~150k rows/s each here)
falls behind the primary — watch retention grow into hundreds of files, then
drain after production stops. Convergence still verifies exactly.

Related targets:

```sh
make test-replication   # feed server/client tests: churn, fencing, bootstrap (-race)
make test-stats         # stats endpoint tests: collector, gRPC + HTTP faces, toggle
```

## Reading the dashboard

```
statefs replication - live | term 1 | t+ 8.0s | diagnostics true
  primary    http://127.0.0.1:55581/stats   grpc 127.0.0.1:55580
  replica-1  http://127.0.0.1:55583/stats   grpc 127.0.0.1:55582
  replica-2  http://127.0.0.1:55585/stats   grpc 127.0.0.1:55584
==============================================================================
PRIMARY  head   11780  append   1431 rows/s  ack lat avg 6.8ms max 11.2ms (8 calls)
         floor   2751  (holding 9029 rows of WAL)  retained 41 file(s), 531 KiB
         pid 17019  goroutines 66  heap 6.3 MiB  cpu 4%  gc 16

replica-1 [FOLLOW] head   11739 [#######################################-] lag 41
          apply   1224 rows/s  tail-freshness 42.0ms   believed-mark 11739 (ack gap 0)
          pid ...
replica-2 [OUTAGE] head    2839 [#########-------------------------------] lag 8941
          apply      0 rows/s  tail-freshness 5.86s    believed-mark 2751 (ack gap 88)
          pid ...
```

Measured control points (the seams):

| line | seam | what it proves |
|---|---|---|
| `append … ack p50/p90/p95/p99` | producer → `Engine.Append` | write throughput + the full ack (fsync) distribution; never blocks on followers |
| `lag N rows / X ms` | time lag | rows behind AND ms of history missing (replica tail age minus primary tail age) — the async replication lag time; ~ship+apply latency while following, grows through outages, ~0 when the producer idles |
| `floor … retained N file(s)` | retention | the floor (min written mark over members) pins WAL on disk; a lagging replica costs **disk, never RAM** |
| `apply rows/s` | ship → `AppendAt` | replica apply throughput from its own engine counters |
| `tail-freshness` | end to end | rows carry their append wall-clock; the replica self-reports the age of its newest applied row = append → ship → apply propagation |
| `believed-mark (ack gap)` | marks | primary's belief vs the replica's actual head; a non-zero gap after an outage = rows shipped whose acks never arrived (closed on rejoin) |
| `pid / goroutines / heap / cpu / gc` | process | per-component Go + OS process stats |

The demo's story: replica-1 is flappy (short repeated outages), replica-2
takes one long outage. Watch retained WAL climb while replica-2 is down, then
the floor chase to head and retention prune back to 1 file when it rejoins.
The run exits by reading **every row back from both replicas** and verifying
exact contiguous convergence:

```
VERIFIED: all 2 replicas hold exactly 24743 contiguous rows - no gaps, no duplicates.
```

followed by the **run summary** — scenario config, effective throughput, the
LIFETIME ack distribution, valve cost, retention peak, convergence time, and
per-replica outage + peak-lag accounting in both rows and time:

```
================================ run summary ================================
scenario   blackout | sync always | 5000 rows/s target | ship-batch 256 | 2 replica(s)
produced   24743 rows in 8.0s -> effective 3092 rows/s
ack        p50 5.8ms p90 11.3ms p95 13.1ms p99 234.1ms max 367.5ms | mean 10.9ms ±33.6ms (216 appends)
retention  peak 17 file(s) / 1.0 MiB on disk (17570 rows of WAL held)
converge   12.73s from producer stop to floor=head + prune
replica-1  2 outage(s), down 4.09s | peak lag 4923 rows / 2.45s
replica-2  1 outage(s), down 18.00s | peak lag 17570 rows / 6.01s
=============================================================================
```

## Poke the endpoints while it runs

The header prints each component's live URLs. In another terminal:

```sh
curl -s http://127.0.0.1:<port>/stats | jq .                       # one snapshot
curl -sN 'http://127.0.0.1:<port>/metrics?watch=1&interval_ms=200' # ndjson stream
```

A snapshot carries `process` (pid, goroutines, heap, GC, CPU%), `engine`
(append/row totals + windowed TPS, resident bytes, seals, per-namespace
head/floor), and `replication` (primary: term + believed member marks;
replica: state + tail freshness).

## Diagnostics are a feature, not a fixture

`-stats=false` (or `STATS=false`) turns capture off: endpoints still answer,
but snapshots carry identity only and **nothing is sampled**. Replication
verifies identically either way — capture is provably not load-bearing.

By design nothing in `stats` runs on the engine's append/read hot path
(the hot path only bumps atomics the engine keeps for itself; the collector
samples them when asked), so diagnostics cannot reduce read/write throughput.
See the cost contract in [`stats/collector.go`](../../stats/collector.go).
