# Rotation & failure scenarios — the write path, end to end

This document walks the SCENARIOS: what actually happens to writes, replicas,
and clients when leadership moves — gracefully, by crash, repeatedly, or down
to a last survivor — and, critically, **how every party finds the new primary
afterwards**. Each scenario composes mechanisms that are built elsewhere.
This table shows where each mechanism is in the code:

| Mechanism | Code |
|---|---|
| Delivery contract (exactly-once switchover; lossy failover), DRAINING precision, redirect protocol | [`node/door`](../../node/door) |
| Promotion transaction (term+1, demote-alive-or-dead, CAS, 40001 retry, idempotency) | [`cluster/pkg/postgres/instances.go`](../../cluster/pkg/postgres/instances.go) |
| Reaper ladder ACTIVE → SUSPECT → DEAD + failover promotion | `ReapInstances`, [`cluster/pkg/cluster/promotion.go`](../../cluster/pkg/cluster/promotion.go) |
| Fork point, discard policy on rejoin | `runGate`, [`node/loops.go`](../../node/loops.go); `ArchiveTruncate`, [`node/ports.go`](../../node/ports.go) |
| Bootstrap below the retained WAL floor | [`node/bootstrap.go`](../../node/bootstrap.go) |
| Live executable version of most of this | [`demos/cluster-demo`](../../demos/cluster-demo) (`make demo-cluster`) |

Vocabulary used throughout: the **directory** is the control plane (Postgres
store + API; referee of roles and terms). The **feed** is the data plane
(leader's gRPC WAL-ship; term-fenced). The **write door** is the node's
admission valve with states `OPEN | DRAINING | FOLLOWER | SELF-FENCED`. Offsets are
next-position (exclusive) everywhere on the wire.

---

## 0. How anyone learns leadership changed — the three signals

There is **no push notification**. Leadership news travels on three channels,
and every party uses the one matching its relationship to the old leader:

1. **The fence** (data plane, reactive, fastest — but only for the connected).
   Promotion bumps the term on both feed servers. Every established stream on
   the OLD leader fails its next send/recv with `FailedPrecondition`, which
   the client maps to `ErrFenced` ("re-resolve the primary"). A fence is a
   *kick*, not an address: it says "your leader is stale," never who leads now.

2. **Directory refetch** (control plane, pull, authoritative). `route/{id}`
   and the group view return the current primary + term. Everything falls
   back to this: fenced followers re-resolve here, writers whose redirects
   ran out re-resolve here, rejoiners start here. Freshness is poll-bounded
   (the demo watches at 500ms).

3. **The write-door redirect** (write path, in-band). A writer hitting a
   `DRAINING`/`FOLLOWER` door receives the typed redirect
   `{moved: instance_id, base_url, grpc_addr, term}` and retries against the
   new address with exponential backoff and a max-attempts cap; exhaustion or
   no-redirect-available (dead socket) degrades to channel 2.

**The dead-leader caveat (found live by the demo):** a *crashed* leader emits
no fence — clients see transport errors, and the feed client treats transport
errors as **transient by contract**: `Run` redials internally forever. The
*host* must bound that patience with channel 2 — "is my target still the
primary?" — and cancel the run when the answer is no. A follower that only
listens to its socket will faithfully redial a corpse until the end of time.

**The fourth signal — the heartbeat ack (the primary's own channel).** The
three channels above tell *followers and writers* about rotation; none of
them reaches the one party that must stop first: the primary itself. Its
signal is the **lease** (D4-12): each acknowledged heartbeat renews its
authority to keep exercising its term, and the ABSENCE of acks is the
message — lease expiry self-fences the door before the reaper could
possibly have promoted a successor. The ack payload carries `{role, term}`,
so the first heartbeat through after an outage also tells a deposed zombie
what it has become. See S9.

```mermaid
flowchart TD
    S[follower stream ends] --> Q{how did it end?}
    Q -->|ErrFenced<br/>term changed on leader| R[re-resolve primary<br/>via directory]
    Q -->|ErrBootstrapRequired<br/>below retained WAL| B[bootstrap from blocks<br/>then re-follow]
    Q -->|clean EOF<br/>idle eviction| W[wait — FollowAll resubscribes<br/>only when digest shows new writes]
    Q -->|transport error| T[internal redial with backoff]
    T --> G{"host check:<br/>target still primary<br/>per directory?"}
    G -->|yes| T
    G -->|no| R
    R --> F[subscribe to new leader<br/>From = OWN head]
    B --> F
```

The re-subscribe rule is the same for everyone: **resume from your own
durable head, never from remote state**. Positions dedupe; the feed is
exactly-once across rotation by construction.

---

## S1. Steady state — the baseline every scenario perturbs

```mermaid
sequenceDiagram
    participant W as writer
    participant A as A (primary, term n)
    participant B as B (replica)
    participant C as C (replica)
    participant D as directory

    W->>A: append(ns, records)
    A->>A: WAL + engine apply
    A-->>W: ack {RowStart..RowEnd}
    par feed ship (term n)
        A->>B: rows [head_B, ...)
        B-->>A: mark {written = new head_B}
        A->>C: rows [head_C, ...)
        C-->>A: mark {written = new head_C}
    end
    par heartbeats (each member, ~500ms)
        A->>D: heartbeat {written_total = head, marks}
        B->>D: heartbeat
        C->>D: heartbeat
    end
```

Two facts that matter later: the **marks** the leader holds are the drain
oracle for S2, and the **heartbeat heads** are the candidate-choice oracle
for S3 (until D4-9 polls actual heads at promotion time).

## S2. Graceful switchover — exactly-once, by construction

The delicate dance (D4-11), in order. Loss is impossible because nothing is
promoted until the candidate provably holds everything; duplicates are
impossible because the door refuses new work while the proof is taken.

```mermaid
sequenceDiagram
    participant W as writer
    participant A as A (primary, term n)
    participant B as B (candidate)
    participant C as C (replica)
    participant D as directory

    Note over A: door: OPEN -> DRAINING
    W->>A: append
    A-->>W: redirect {moved: B, urls, term}
    Note over A: wait out IN-FLIGHT appends<br/>(DRAINING precision - refuse new AND drain in-flight)
    A->>A: flush, then observe mark(B) == head
    Note over A: drain-equality: B has everything
    A->>D: promote(B)
    D->>D: one SERIALIZABLE txn: demote A,<br/>CAS B onto live-primary, term = n+1<br/>(40001 retried, already-leading = no-op)
    D-->>A: ok, term n+1
    Note over B: door: FOLLOWER -> OPEN<br/>feed serves at term n+1
    Note over A: feed fenced at term n+1<br/>door: DRAINING -> FOLLOWER
    C--xA: stream fails: ErrFenced
    C->>D: re-resolve primary
    C->>B: subscribe From = own head
    A->>B: subscribe From = own head (A is now a follower — no fork exists)
    W->>B: append (redirect honored, backoff)
    B-->>W: ack
```

Edge cases:

- **Writer never saw the redirect** (its connection died between door-close
  and redirect): backoff → attempts exhausted → directory re-resolve. Same
  destination, slower path.
- **Promote refused** (candidate not `ACTIVE`/`REPLICA` at CAS time): the
  door re-opens on A and traffic resumes — a failed switchover must degrade
  to "nothing happened," never to "no primary."
- **The deposed primary needs no repair.** It drained; its history is a
  prefix of B's. It re-points at B from its own head like any follower.
  This is the difference between S2 and S3's corpse.

Oracle: `TestSwitchoverWithLiveWriter` (replication module) — live writer
through door-close → drain → fence → re-point → resume; every row exactly
once on all three nodes.

## S3. Unexpected failover — crash or connection loss

Nobody announces a crash. The system infers it from silence, and the
inference takes time — that window is where the contract honestly degrades
to "client-dependent."

```mermaid
sequenceDiagram
    participant W as writer
    participant A as A (primary, term n)
    participant B as B (replica)
    participant C as C (replica)
    participant D as directory
    participant R as reaper

    W->>A: append
    A-->>W: ack (rows may NOT have shipped yet)
    Note over A: 💥 crash / partition
    W--xA: appends fail (transport, no redirect)
    B--xA: stream dies (transport error, NOT a fence)
    Note over B,C: internal redial, bounded by the<br/>host's "still primary?" directory check
    R->>D: sweep: A missed heartbeats
    Note over D: A: ACTIVE -> SUSPECT (suspectTTL)<br/>-> DEAD (deadTTL)
    R->>D: failover-promote most caught-up ACTIVE replica
    D->>D: demote A (dead), CAS B, term n+1, ledger row<br/>with fork_positions (A's last known marks)
    Note over B: enacts promotion: feed at term n+1, door OPEN
    C->>D: re-resolve (redial bound tripped)
    C->>B: subscribe From = own head
    W->>D: re-resolve (attempts exhausted, no redirect existed)
    W->>B: append resumes
```

What the contract says about the gap:

- Rows **acked by A but never shipped** are the **forked suffix** — lost,
  unless the client replays them (the durable-publisher SDK item: buffer
  until known-durable, on reconnect ask B's head `H`, evict `RowEnd < H`,
  replay `RowStart >= H`).
- Replays without idempotency keys can duplicate anything that DID ship.
  Loss-free AND duplicate-free failover needs both halves: client replay +
  write-door dedup. Neither is v1; both are specified.
- **B may be behind A's acked head** even after promotion — the reaper picks
  the most caught-up *ACTIVE* replica (heartbeat marks today, D4-9 live head
  poll planned), which is the best *available* history, not necessarily the
  best history that ever existed.

## S4. Flip-flop — leadership bounces A → B → A

Rapid successive rotations (operator indecision, a flapping health check, or
manual switchover immediately followed by failover). Nothing special is
*supposed* to happen — this scenario exists to name what protects it:

- **Terms are the clock.** Every rotation burns exactly one term (the
  promote txn is idempotent — a duplicate concurrent promote of the same
  candidate is a no-op, asserted by `TestPromoteRace`). A's second reign is
  term n+2, unrelated to its term-n past.
- **Fencing is by term, not identity.** A follower still attached to B when
  A retakes leadership gets fenced by B's own term bump; a *stale* stream
  carrying term n that reaches A-at-term-n+2 is refused. Identity never
  authorizes anything — the term does.
- **Writers chase redirects, capped.** A redirect chain (A says B, B says A)
  cannot loop forever: backoff + max attempts degrade to a directory
  re-resolve, and the directory has exactly one answer per term.
- **The ledger keeps the receipts.** One row per term with fork positions —
  a flip-flop is fully reconstructable after the fact.

```mermaid
stateDiagram-v2
    direction LR
    state "A leads (term n)" as An
    state "B leads (term n+1)" as Bn1
    state "A leads (term n+2)" as An2
    An --> Bn1: switchover or failover
    Bn1 --> An2: switchover or failover
    note right of Bn1
        each hop: demote + CAS + term+1
        in ONE serializable txn -
        two leaders at once is
        unrepresentable in the directory
    end note
```

The hazard that remains is **operational**, not correctness: each graceful
hop pays the drain latency, each crash hop pays the reaper TTLs plus a loss
window. Flip-flopping multiplies windows; it never corrupts.

## S5. Cascade to a single survivor

Members fail one after another until one replica remains. Each failure runs
the S3 machinery independently — the interesting state is the destination:

```mermaid
flowchart LR
    subgraph t0 [3 members]
        A0[A primary] --- B0[B replica] --- C0[C replica]
    end
    subgraph t1 [A dies -> S3]
        B1[B primary, term n+1] --- C1[C replica]
    end
    subgraph t2 [C dies too]
        B2[B primary, term n+2?<br/>NO - no promotion needed,<br/>B already leads a group of one]
    end
    t0 --> t1 --> t2
```

Properties of a group of one:

- **Writes continue.** The door is open; availability is preserved. There is
  no quorum requirement on the write path — the directory is the referee,
  and it still has one live instance to point at.
- **Durability is naked.** Replication factor is zero; the failover contract
  would lose *everything unacknowledged elsewhere* if the survivor dies.
  This state should be loudly visible (UI: a group with `replicas: 0`).
- **WAL retention grows.** Under the group-member posture
  (`WALRetainUnacked`) nothing acks, so the retained WAL floor stops
  advancing. That is correct — it is exactly what lets a reviving peer
  resume from the feed instead of needing a full block bootstrap — but it is
  unbounded until a peer returns; watch it.
- **If the last failure was the primary and the survivor was behind**, the
  survivor's promotion truncates history to what it has (the fork suffix on
  the corpse is lost per S3). "Most caught-up survivor" is a best-effort
  choice among the living.

## S6. Total loss but one — mass simultaneous failure

Different from S5's cascade in one important way: ordering. If the primary
and all-but-one replicas die *at once*:

- The reaper can only promote an **ACTIVE** replica. If the survivor's
  heartbeats are intact, the next sweep promotes it — this is S3 with one
  candidate. Downtime ≈ suspectTTL + deadTTL + sweep interval.
- If **everything** died (no survivor), there is **no primary and no
  promotion** — writers get "no live primary" from the directory and park.
  This is the CP choice: total outage, never split-brain. The group heals
  when the first member revives and re-registers (DEAD instances MUST
  re-register — heartbeats alone cannot resurrect them); the next sweep
  promotes it, term+1, and S7 governs everyone else's return.

## S7. Rejoin — how each kind of returnee gets back in

Three returnees, three ladders, one rule: *the directory decides roles; the
data plane decides how much history you may keep.*

```mermaid
flowchart TD
    X[returning member] --> RR["re-register with directory<br/>as REPLICA — required if DEAD"]
    RR --> K{did it ever lead<br/>a term it crashed out of?}
    K -->|no - clean replica<br/>or gracefully deposed primary| H[history is a prefix<br/>of the live timeline]
    K -->|yes - deposed by failover| F[consult ledger fork_positions<br/>for its last led term]
    F --> P{local head vs fork point}
    P -->|head <= fork| H
    P -->|"head > fork:<br/>FORKED SUFFIX"| DISC["DISCARD (default)<br/>truncate to fork, archive the suffix<br/>MERGE is not built"]
    DISC --> H
    H --> WAL{own head within leader's<br/>retained WAL floor?}
    WAL -->|yes| FEED[subscribe From = own head<br/>feed catches it up]
    WAL -->|no - ErrBootstrapRequired| BOOT[bootstrap from blocks<br/>then subscribe]
    BOOT --> FEED
```

- **A replica that was merely disconnected** (fenced or partitioned, never
  led): its rows are always a prefix of the live timeline. Re-resolve,
  resume from own head. This is the everyday path and costs one handshake.
- **A gracefully deposed primary** (S2): drained before demotion, so no fork
  by construction — same everyday path.
- **A crash-deposed primary** (S3): may hold a forked suffix past the
  promoted head. It must NOT resume from its own head — that would graft new
  rows after fork garbage. DISCARD reconciles it (truncate to the
  ledger's fork point, archive the suffix for forensics); a full rebuild
  is the degenerate discard-everything
  variant, and it forces the bootstrap branch since a from-zero head is always
  below the WAL floor.
- **The handshake is the gatekeeper** for the last step: the leader answers
  `NeedsBootstrap` when the follower's head is below the retained WAL —
  surfaced as `ErrBootstrapRequired`, which is *fatal to the follower loop
  on purpose*: catching up by feed would be wrong (the tail isn't there) and
  retrying won't change that. The host bootstraps, then re-follows.

## S8. Readers across all of the above (brief)

Request/response readers are trivially safe: any live member serves reads at
its own head; a rotation is invisible except as routing. The one streaming
reader is the SSE live tail served by the member
(`GET /api/v1/state/{ns}/events`). When a primary's head is below the
client's position, the tail ends with a `moved` event, and the client
re-resolves through the directory and reconnects — and the
replication feed itself (replica catch-up) is exactly-once across rotation:
term fencing + resume-from-own-head + positional dedupe.

## S9. Zombie primary — alive, accepting writes, invisible to the directory

The scenario S3 quietly assumed away: the primary does NOT crash. It is
healthy, writers keep publishing, it keeps acking — but its heartbeats never
arrive (partition or congestion on the control path). The reaper cannot tell
silence-because-dead from silence-because-unreachable; it walks the primary
SUSPECT → DEAD and promotes. Without a countermeasure there are now TWO
accepting writers, and every ack on the old one after promotion is a
guaranteed-discarded forked suffix.

The countermeasure is D4-12: **terms are never self-governed — authority
is.** The primary holds a lease renewed by each *acknowledged* heartbeat,
measured on its own monotonic clock from the send of the acked heartbeat.
The pairing principle: *the leader's patience must be shorter than the
referee's credulity* — `lease_ttl ≤ InstanceDeadTTL − margin`, so the door
self-fences strictly before the reaper is even allowed to promote.

```mermaid
sequenceDiagram
    participant W as writer
    participant A as A (primary, term n)
    participant B as B (replica)
    participant D as directory
    participant R as reaper

    A->>D: heartbeat
    D-->>A: ack {role: PRIMARY, term: n} — lease renewed
    Note over A,D: 🌩 control-path partition (data plane fine)
    W->>A: append
    A-->>W: ack (still within lease)
    A--xD: heartbeats lost (no acks return)
    A->>B: feed keeps shipping the acked tail
    Note over A: lease_ttl elapses since last acked send<br/>door: OPEN -> SELF-FENCED
    W->>A: append
    A-->>W: typed marker: re-resolve (no successor known — blip vs deposal undecidable)
    Note over D: only NOW may the reaper act<br/>(DeadTTL > lease_ttl)
    R->>D: A SUSPECT -> DEAD, promote B, term n+1
    W->>D: re-resolve
    W->>B: append resumes
    Note over A,D: partition heals
    A->>D: heartbeat
    D-->>A: ack {role: REPLICA, term: n+1}
    Note over A: deposed while invisible:<br/>FOLLOWER + real redirect, rejoin ladder (S7)
```

Edge cases and consequences:

- **The blip.** Congestion clears before DeadTTL: the next ack says "still
  PRIMARY, term n" — reopen the door. Total cost = write availability for
  the blip's duration past `lease_ttl`. This is the price of pairing with
  the as-built staleness-only reaper; once D4-9/D4-10 corroboration lands,
  the lease relaxes to the group rule (self-fence on majority-loss of the
  VOTING GROUP, tolerate directory-loss) and blips cost nothing. The two
  rules MUST be upgraded together — a group-lease primary against a
  staleness-only reaper reopens this scenario.
- **Self-fenced ≠ redirect.** A fenced zombie cannot name a successor (it
  may not have one). Its marker says "re-resolve," full stop; the D4-11
  redirect with an address only becomes possible after the healing
  heartbeat teaches it who leads.
- **The feed keeps serving while fenced.** Shipping the acked tail shrinks
  the eventual forked suffix — but it also means a replica attached to the
  zombie can apply rows AFTER B was promoted. If B never held them,
  positional dedupe would silently preserve that garbage at re-point.
  Hence the D4-12 corollary: the fork-point check (own head vs the ledger's
  `fork_positions` for the term transition) applies to EVERY follower at
  handshake with a new-term leader, not only to deposed primaries.
- **Writers during the window** see acks up to lease expiry (those rows are
  on A and mostly shipped), then re-resolve markers. The durable-publisher
  SDK (not built) replays anything past B's head — same reconciliation
  as S3, but the window is bounded by `lease_ttl` instead of by luck.

---

## Scenario × mechanism matrix

| | S1 steady | S2 switchover | S3 failover | S4 flip-flop | S5/S6 survivors | S7 rejoin | S9 zombie |
|---|---|---|---|---|---|---|---|
| Write door | OPEN | OPEN→DRAINING→FOLLOWER | dies with node | per-hop | OPEN on survivor | FOLLOWER | OPEN→SELF-FENCED (lease expiry) |
| Term change | — | +1, drained first | +1, after reaper ladder | +1 per hop | +1 if promotion needed | rejoiner adopts current | +1, only after lease already expired |
| Fence fires | — | yes (old leader) | NO (crash is silent) | per hop | on each promotion | fences are why it left | SELF-fence (absence of acks IS the signal) |
| Discovery channel | — | redirect → directory | bounded-redial → directory | redirect chain → directory | directory | directory (re-register) | heartbeat ack {role, term} |
| Loss possible | no | **no (contract)** | forked suffix (attributed) | per-hop windows | suffix if survivor behind | suffix discarded | suffix bounded by lease_ttl |
| Dup possible | no | **no (contract)** | only via naive client replay | same as S3 | same as S3 | no (positional dedupe) | same as S3 |
| Needs block bootstrap | no | no | no | no | no | if below WAL floor | on rejoin, per S7 |

The S1–S3, S7 and S9 columns are executable; S4 and S5/S6 are not driven
by the demo or by a named test. S1–S3 and S7 play out in
`make demo-cluster` (watch the events feed narrate promotion, rejoin, and
bootstrap); S2's exactly-once claim is enforced by
`TestSwitchoverWithLiveWriter`; the promotion column by
`TestPromoteInvariants`/`TestPromoteRace`; the reaper column by
`TestReapInstancesPromotes`. S9 is built: `node/lease` (D4-12 authority clock: born expired, send-time
renewal, TTLFor pairing) + the door's SELF-FENCED state + the heartbeat-ack
`{role, term}` payload; oracle `TestZombieLease` (acks stop → self-fence
within TTL; resume-primary → blip reopen; resume-replica → demote+follow).
The zombie window is closed.
