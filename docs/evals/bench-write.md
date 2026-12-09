# Write benchmark: `statefs bench write`

`statefs bench write` measures how fast one namespace takes writes, and how
slowly it answers while it does. It runs from your own seat (your context
and your sign-in), through the client SDK, the same path every writer
takes. This page gives the method, a baseline on a local kind cluster,
and a plan for a run against production.

## In plain words

The tool writes rows into one namespace at a rate that goes up in steps,
for example 100, then 500, then 1,000 rows per second, 30 seconds each.
For each step it prints how many rows per second went in, how long each
batch took, and how many batches failed and why. It stops at once when
too many batches fail or when batches get too slow.

```text
$ statefs bench write -n bench-kind-2026-12-05 --rates 100,500 --step 10s
statefs bench write
  context       directory.statefs.localhost/admin
  directory     http://directory.statefs.localhost (local)
  namespace     bench-kind-2026-12-05 (must exist; never deleted)
  ladder        open loop, 100, 500 rows/s, 10s per step
  batches       100 rows of about 512 bytes, 8 in flight, 0% sync
  stop when     failed > 5% | p99 > 2s | 2000000 rows | 5m0s | Ctrl-C
  writes        at most 6000 rows, about 3 MB, kept in the namespace
  namespace id  35e629c6-a4b0-4927-bc51-e14fd7795e63 (found)
  group         default.group-a, leader http://group-a-1.statefs.localhost

  step  target/s   kind  batches  rows/s  MB/s  ok  202  307  413  refused  5xx  4xx  timeout  other  missed   p50   p90   p99   max
     1       100  async       10     100  0.05  10    0    0    0        0    0    0        0      0       0  47ms  50ms  55ms  55ms
     2       500  async       50     500  0.26  50    0    0    0        0    0    0        0      0       0  50ms  57ms  65ms  65ms

namespace     bench-kind-2026-12-05 (id 35e629c6-a4b0-4927-bc51-e14fd7795e63) (kept: this tool deletes nothing)
rows          6000 written of 6000 sent, 3.1 MB, in 20s
stopped       no: every step ran
```

Run `statefs bench write --help` for every flag.

## Method

**Open loop (the default).** Batches arrive on a fixed schedule: at 1,000
rows/s with 100-row batches, one batch is due every 100 ms. A batch's
latency is measured from the time it was due, not from the time it was
sent. A slow server therefore cannot hide its slowness by delaying the
next request (this error is called coordinated omission). At most
`--concurrency` batches are in flight. When all of them are busy, a due
batch waits, and the wait counts in its latency. A batch that is still
waiting when its step ends is not sent; the `missed` column counts it.

**Closed loop (`--closed-loop`).** `--concurrency` workers send batches
back to back, as fast as the server answers. There is one step of
`--step`. Use it to find a ceiling, not to measure latency.

**Durability.** `--sync-pct` is the share of batches that ask for sync
durability (the `X-Durability: sync` header: the leader answers after the
replica quorum confirms). The tool spreads that share evenly over the
batches and reports sync and async batches on separate lines.

**Answers by class.**

| Column | Meaning |
|---|---|
| `ok` | 200: written. |
| `202` | A sync batch is written on the leader, but the replica quorum did not confirm in time. The rows exist. Not a failure. |
| `307` | Redirect answers. The leader moved, and the client followed it. The batch is counted by how it ended. |
| `413` | The batch is larger than the member accepts (`APPEND_MAX_BYTES`, `APPEND_MAX_ROWS`). |
| `refused` | 429 or 503: the member refused. An overloaded member refuses and does not queue. The tool counts the refusal and adds no retry (see the SDK's one retry case below). |
| `5xx`, `4xx` | Other server and client errors (for example 423: the namespace is cordoned). |
| `timeout` | No answer within `--timeout` (default 10 s). The limit is per batch, every attempt included. |
| `missed` | Open loop only: due in the step, never sent, because every writer was busy. A client-side limit, not a server error. |

The client SDK retries one case itself: a 503 that is not a budget
refusal (or a 307 that names no leader) means leadership is moving, and
the SDK asks the directory again and re-sends, at most five times, with a
growing pause. A 429 and a budget 503 (`over_write_budget`,
`over_memory_budget`) come back at once and are not re-sent. The tool
adds no retries of its own, and once the run stops it lets no batch be
re-sent.

**Stop rules.** The run stops at once when:

- the failed share of a step (413, refused, 5xx, 4xx, timeout, other) is
  above `--max-error-pct` (default 5%);
- the p99 batch latency of a step is above `--max-p99` (default 2 s);
- `--max-rows` rows were sent (default 2,000,000) or `--max-duration`
  passed (default 5 minutes);
- you press Ctrl-C.

Mid-step, the error and p99 rules wait for 20 finished batches. At a
step's end they apply to all of its batches. "At once" means that no new
batch starts, and no batch is re-sent. Batches in flight finish their
current attempt (each batch within `--timeout`), so every row sent is in
the report. A second Ctrl-C abandons the batches in flight.

**Exit codes.** 0: the run finished, or stopped at the row or time limit.
1: it could not start. 2: the directory is not local and `--yes` is
missing. 3: the error or p99 rule stopped it. 130: Ctrl-C.

**Rows.** Each row is an event: `run`, `seq`, `ts`, `event`, `region`,
`user_id`, `success`, `amount`, a `tags` list, a `meta` object, and a
`payload` text that brings the row's JSON to about `--row-bytes` (default
512 bytes, the same size as the engine benchmarks in
[performance.md](performance.md)). The payload is random text, so it does
not compress to nothing. Every row carries the run id in `run`.

**Safety.** The tool deletes nothing and has no cleanup step. `-n` names
the namespace by id or display name. If it does not exist, the run
refuses to start, unless `--create` is given; then the name becomes the
display name, the directory mints the id, and the scope is marked
`purpose=bench-write`. An existing namespace without that mark is refused
unless `--any-namespace` is given, so a name that matches a real
namespace does not put test rows into it. Before it sends anything, the
tool prints the context, the directory, the namespace, the ladder, the
stop limits and the most it will write. When the directory is not local
(`localhost`, a loopback address, or a `*.localhost` name), or when
`--ingress` sends its host names to an address that is not local, the
tool refuses to start without `--yes`. That check comes before any
request.

## Baseline on a local kind cluster (2026-12-05)

**This is a baseline for the tool, not a capacity figure.** Everything ran
on one laptop: the client, the ingress, the directory, both members and
the S3 store. No step reached a limit, so these runs do not show where the
kind cluster stops. They show what the tool reports when nothing fails.

**Environment.**

| Item | Value |
|---|---|
| Machine | Apple M3 Max, 16 cores, 128 GiB, macOS 15.5 |
| Docker | 29.4.1, 16 CPUs and 12.4 GiB given to its VM |
| Cluster | kind `statefs-demo`, one node, Kubernetes 1.32.0 |
| Group | `group-a`: 2 members (one leader, one replica), each limited to 1 CPU and 1 GiB |
| Member settings | chart defaults for kind: `WAL_SYNC=interval` (100 ms), `MAX_ROWS_PER_FILE=50000`, `MEMBER_REQUIRE_TICKETS=true`; the write budget is one eighth of 1 GiB |
| Image | `statefs-member:dev`, the demo's local build |
| Client | `statefs bench write` from branch `feat/bench-write`, same laptop, through the kind ingress on 127.0.0.1:80 |
| Seat | the demo tenant's seed admin, signed in with `statefs login --password` (the password used once, a keypair registered) |
| Namespace | `bench-kind-2026-12-05`, id `35e629c6-a4b0-4927-bc51-e14fd7795e63`, kept |

**Plan.** The default ladder: 100, 500, 1,000, 2,500, 5,000 and 10,000
rows/s, 30 s per step, `--concurrency 8`, `--row-bytes 512`. Four runs:
batch 100 and batch 1,000, each with `--sync-pct 0` and `--sync-pct 100`.
Each run wrote 573,000 rows (about 294 MB). Latency is open-loop latency,
from when each batch was due.

**Results.** Every batch answered 200. There were no 202, 307, 413,
refused, 5xx, 4xx, timeout or missed batches in any step, and no run
stopped early.

| Batch | Sync | Target rows/s | Achieved rows/s | MB/s | Batches | p50 ms | p90 ms | p99 ms | max ms |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 100 | 0% | 100 | 100 | 0.05 | 30 | 50 | 52 | 58 | 58 |
| 100 | 0% | 500 | 500 | 0.26 | 150 | 50 | 54 | 57 | 57 |
| 100 | 0% | 1,000 | 1,000 | 0.51 | 300 | 49 | 53 | 58 | 59 |
| 100 | 0% | 2,500 | 2,499 | 1.28 | 750 | 48 | 51 | 56 | 63 |
| 100 | 0% | 5,000 | 4,996 | 2.56 | 1,500 | 46 | 48 | 56 | 88 |
| 100 | 0% | 10,000 | 9,989 | 5.12 | 3,000 | 45 | 48 | 75 | 92 |
| 100 | 100% | 100 | 100 | 0.05 | 30 | 331 | 575 | 644 | 644 |
| 100 | 100% | 500 | 500 | 0.26 | 150 | 93 | 164 | 181 | 184 |
| 100 | 100% | 1,000 | 1,000 | 0.51 | 300 | 75 | 129 | 138 | 144 |
| 100 | 100% | 2,500 | 2,499 | 1.28 | 750 | 56 | 95 | 137 | 146 |
| 100 | 100% | 5,000 | 4,992 | 2.56 | 1,500 | 58 | 67 | 72 | 107 |
| 100 | 100% | 10,000 | 9,985 | 5.12 | 3,000 | 53 | 69 | 202 | 332 |
| 1,000 | 0% | 100 | 100 | 0.05 | 3 | 31 | 81 | 81 | 81 |
| 1,000 | 0% | 500 | 500 | 0.26 | 15 | 37 | 81 | 85 | 85 |
| 1,000 | 0% | 1,000 | 1,000 | 0.51 | 30 | 64 | 79 | 85 | 85 |
| 1,000 | 0% | 2,500 | 2,500 | 1.28 | 75 | 64 | 78 | 91 | 91 |
| 1,000 | 0% | 5,000 | 5,000 | 2.57 | 150 | 64 | 74 | 88 | 89 |
| 1,000 | 0% | 10,000 | 10,000 | 5.13 | 300 | 63 | 76 | 802 | 1,056 |
| 1,000 | 100% | 100 | 100 | 0.05 | 3 | 584 | 908 | 908 | 908 |
| 1,000 | 100% | 500 | 500 | 0.26 | 15 | 517 | 938 | 952 | 952 |
| 1,000 | 100% | 1,000 | 1,000 | 0.51 | 30 | 327 | 609 | 672 | 672 |
| 1,000 | 100% | 2,500 | 2,500 | 1.28 | 75 | 132 | 334 | 379 | 379 |
| 1,000 | 100% | 5,000 | 5,000 | 2.57 | 150 | 104 | 187 | 206 | 273 |
| 1,000 | 100% | 10,000 | 10,000 | 5.13 | 300 | 72 | 107 | 164 | 192 |

The four ladder runs used a build in which a step's rate was measured up
to its last answer, not over the step's full 30 s. The rows/s and MB/s
above are recalculated from the `--json` files over the full step:
rows written ÷ max(30 s, step time). Latencies and counts are as
measured. With the fixed build, a check run at batch 1,000 (100 and
1,000 rows/s) printed 100 and 1,000 rows/s, with p99 34 ms and 92 ms.

**Member memory.** A sampler read each member's cgroup `memory.current`
(heap and page cache together) every 2-3 s. The 1 GiB limit was
never reached: no OOM events, no restarts.

| Run | Peak, leader (`group-a-1`) | Peak, replica (`group-a-0`) |
|---|---:|---:|
| batch 100, sync 0% | 566 MB | 428 MB |
| batch 100, sync 100% | 549 MB | 513 MB |
| batch 1,000, sync 0% | 848 MB | 499 MB |
| batch 1,000, sync 100% | 570 MB | 514 MB |

**What the numbers show, and what they do not.**

- Async batch p50 stayed between 31 and 64 ms at every rate. It did not
  rise with load, so the load did not set it. The cause was not
  measured.
- Sync batches were SLOWER at LOW rates (p50 331 ms at 100 rows/s, 53 ms
  at 10,000 rows/s, batch 100). The time to the replica's confirmation
  goes down as traffic goes up. The cause was not measured; it is an open
  question for the replication owners, not a defect claim.
- At batch 1,000 and 10,000 rows/s (async), p99 rose to 802 ms and the
  leader's memory went from 309 MB to 848 MB of its 1 GiB within that
  step (it stayed under 510 MB in the steps before). That is the first
  sign of pressure in these runs.
- No step failed, so the kind ceiling is above 10,000 rows/s (5 MB/s) at
  these settings. A closed-loop run, or a ladder above 10,000, finds it.
- The mid-step p99 rule and Ctrl-C were also checked on this cluster:
  `--max-p99 40ms` stopped a 1,000 rows/s run after 21 batches (exit 3,
  "p99 86ms (limit 40ms)"); SIGINT after 6 s stopped a run with every
  sent batch counted (exit 130).

## Production run plan

The owner runs this himself, from his own context. Nobody else runs it,
and no token is copied anywhere.

**Command** (the first run; dates are examples):

```bash
statefs bench write -n bench-write-2026-12-06 --create \
  --rates 100,250,500,1000,2500 --step 30s \
  --batch 100 --concurrency 8 --row-bytes 512 --sync-pct 0 \
  --max-error-pct 5 --max-p99 2s --max-rows 2000000 --max-duration 5m \
  --json bench-write-2026-12-06.json --yes
```

- It starts at 100 rows/s and ends at 2,500 rows/s, five steps of 30 s:
  2.5 minutes in total, under the 5-minute limit.
- It writes at most 130,500 rows, about 67 MB.
- Remove `--yes` for a dry look: the tool prints the plan and the
  directory it would use, then refuses (exit 2) and sends nothing.
- A second run, only when the first is clean: the same command with
  `--sync-pct 100` and a new `-n`. The default ladder up to 10,000 rows/s
  (573,000 rows, about 294 MB) comes after that, and only on the
  owner's decision.

**What to watch while it runs.**

- The operator console, Groups panel, for the group that the tool prints
  on its `group` line: each member's memory (used / limit), the group's
  max memory, rows written and WAL bytes.
- Member memory most of all. The cluster had an out-of-memory incident
  under load before. On kind, the leader's memory (heap and page cache)
  rose to 79% of its limit at the top step. **Stop at the first sign:** memory that climbs
  step after step without a plateau, any member above 75% of its limit,
  a member restart, or a member that leaves the group.
- The tool's progress line (stderr): achieved rows/s against the target,
  failed batches, p99.

**What "good" looks like.**

- Each step's achieved rows/s is within a few percent of its target, and
  `missed` is 0.
- No refused, 5xx or timeout batches. A few 307 answers are normal when
  leadership moves; they are followed, not failed.
- p99 stays well under the 2 s limit and does not climb sharply from one
  step to the next. Expect a higher floor than kind: the client is on
  the internet, not on the same machine.
- Member memory rises during a step and levels off, and no member
  restarts.

**Risks, in plain words.**

- The namespace stays. It holds about 67 MB after the first run (about
  130 MB after the sync run as well). The tool has no cleanup step. If the
  owner wants it gone, that is his own decision, in the console.
- The namespace is placed on one group, and other users of that group
  share it. A brief write slowdown for them is possible during the top
  steps. The tool cannot choose the group.
- If the group refuses (429 or a budget 503), the tool stops at once and
  does not retry the refusals. Each refused batch reaches the member once.
  A plain 503 (leadership moving) is re-sent by the SDK a few times, never
  after the run stops.

**How to stop.**

- Ctrl-C once: no new batches start, no batch is re-sent, the batches in
  flight finish (at most 10 s each), and the table so far is printed.
- Ctrl-C twice: the batches in flight are abandoned too.
- The run also stops by itself at 5% failed batches, at a p99 above 2 s,
  at 2,000,000 rows, or after 5 minutes.
