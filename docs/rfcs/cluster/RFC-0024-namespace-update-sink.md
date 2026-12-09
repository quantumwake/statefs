# RFC-0024 — Namespace updates: per-namespace directory state beyond `MarksCap`

- **Decision:** Adopted 2026-09-20. One change, one PR, no staged deprecation. A rolling update is acceptable; losing a namespace is not.
- **Build:** ✅ **Released in v0.5.31.** Drilled on kind before the merge (240 probe namespaces; a crash failover recorded 132 fork positions where the cap was 64). Not drilled on a cluster, covered by the Postgres tests only: a wiped volume, a member rollback, tombstones.
- **Series:** cluster. Directory control plane only (`node/loops.go`, `cluster/pkg/api`, `cluster/pkg/postgres`); no engine or feed change.
- **Depends on:** D4-1 (the capped detail this supplements — it keeps riding every beat, see §6.2); D4-13 / [RFC-0005 §14](RFC-0005-replication-modes-and-quorum.md) (the promotion floor, one of the readers switched here); D15-11 / [RFC-0018 §11](RFC-0018-index-read-surface-and-query-path.md) (`Appended`, the mechanism generalized here).
- **Decisions:** D4-14, this RFC — continues the P4 cluster-directory series (D4-1…D4-13) since the defect and the fix are both directory bookkeeping, not a new subsystem.
- **Related:** an internal gap list (the D4-14 row); §9 (what an operator sees and the rolling order).
- **Verified against:** `node/loops.go`, `node/node.go`, `cluster/pkg/api/groups.go`, `cluster/pkg/api/indexes.go`, `cluster/pkg/api/server.go`, `cluster/pkg/postgres/instances.go`, `cluster/pkg/postgres/namespacemember.go`, `cluster/pkg/postgres/postgres.go`, `cluster/pkg/postgres/schema.sql`, `cluster/pkg/cluster/promotion.go`, `cluster/pkg/cluster/types.go`, `pkg/engine/index.go` — read on the build branch, off `origin/main` at v0.5.30, and corrected against the code again after the review pass that produced §4's corrections 2-4.

## Summary

A member reports per-namespace detail — marks, sizes, index state — by re-sending its whole current state on every 2-second heartbeat, so only the 64 largest namespaces by footprint (`MarksCap`) are ever named. Four directory readers are therefore blind past 64 namespaces per member. This RFC adds a second list to the same heartbeat, `Updates`: head, footprint and index state for every namespace that CHANGED since the directory last confirmed storing it, capped by change volume rather than by footprint and tiered exactly as `Appended` already is. The directory upserts a beat's batch into one new table, `statefs_cluster_namespace_member_state`, one row per (instance, namespace). **That capped detail keeps riding every beat exactly as it always did**, so it never goes stale, and it is what every reader takes for the namespaces it names; the table covers everything past the cap. The wire change is **additive and negotiated**: a member fills `Updates` only while an ack says the directory reads them, and nothing in a mixed fleet regresses, in either rollout direction or either rollback direction.

Three rules keep the two ends honest. A batch is acknowledged only when the directory says it was APPLIED. A namespace a member stops holding is TOMBSTONED, so the directory's rows and the member's acknowledged set stay the same set — which is the only thing that makes a row COUNT a usable drift signal, and the member re-reports everything when that count comes in short. And every beat carries the member's PROCESS EPOCH: instance ids are stable, so the rows of a previous process life would otherwise outlive a member that came back with an empty volume, either blocking every promotion in the group or letting an empty replica clear the promotion floor — the directory drops them in the heartbeat's own statement instead.

## 1. Context

**Problem (2026-09-19).** Every active namespace should be reported, and the design reports only some of them. **Decision.** The heartbeat carries namespace updates to the directory in batches; what changed goes into the next batch.

**As found in code.** `heartbeatLoop` (`node/loops.go`) ticks every `HeartbeatInterval`, default 2s, and `buildHeartbeat` re-derived the whole report each time. Namespaces were sorted by `TotalBytes` descending and only the first `MarksCap` (default 64, `node/node.go`) got `Marks`, `Sizes` and `Indexes`; `HeartbeatInstance` (`cluster/pkg/postgres/instances.go`) rewrote `marks_json`/`sizes_json`/`indexes_json` on the instance row wholesale every beat. One list already escaped the cap: `Appended` (D15-11), every namespace whose head rose since the member's last sent report, capped at `AppendedCap` (512) and ordered `moved` before `waited` before size, with a reserve share (`drainReserveDivisor`) so a backlog can never starve outright.

**The four consumers that were blind past 64 namespaces, in plain words.**

| Consumer | Where | What it lost |
|---|---|---|
| The promotion freshness floor (D4-13) | `cluster/pkg/cluster/promotion.go` `FloorShortfall`, called from `ReapInstances` and `promoteOnce` (`cluster/pkg/postgres/instances.go`) and from the group view (`cluster/pkg/api/groups.go`) | A replica short on namespace 150 of 200 was never checked, so it could be promoted while missing rows nobody had evidence for |
| The term ledger's fork positions | `promoteOnce`, which recorded the candidate's raw `marks_json` whenever the caller supplied none — every crash failover and every manual failover | A returning ex-primary's rejoin gate (`node/loops.go` `runGate`) reconciles a forked suffix only for namespaces named in that record, so a namespace outside the old candidate's top 64 kept a never-adopted forked suffix for good |
| The namespace record's `index_state` and the console's index route | `cluster/pkg/api/indexes.go` | A crowded-out namespace's index read as `unreported`, which is indistinguishable from "nobody has built it" |
| Per-namespace sizes (metering, the console) | `cluster/pkg/api/groups.go`, `PrimaryOf().Sizes` | Complete only for the 64 largest |

**What does not change.** The data plane never reads index state from the directory — it reads the member directly (`client.Client.Indexes`, and the query service's `builtThrough` through the same client method). Nothing here touches the engine, the WAL, the replication feed, or any namespace's data or pin.

## 2. Goals and non-goals

**Goals:** every namespace whose head, footprint, or index state changed is eventually reported, regardless of footprint rank; directory write cost tracks change, not namespace count; the four consumers above see every namespace a member has reported; a mixed fleet is safe during the rollout; **nothing is ever acknowledged that the directory did not store.**

**Non-goals:** changing the lease, role/term ack, or heartbeat cadence; moving the resource sample (per-member, never capped); a member-side pull; changing what the data plane reads for index state; per-instance rate limiting of the heartbeat.

## 3. Options considered

### Option A — generalize `Appended` in place, same beat, same cap (chosen)

A second list on the same heartbeat carrying `{namespace, head, sizes, indexes}`, dirty on any of the three changing, same cap, same ordering, same carry-over. One PR: the wire shape, the new table, and every reader's switch land together. **For:** reuses a mechanism already reviewed for exactly this shape (D15-11's five findings); no new route, no second loop, no second credential. **Against:** the member and the directory have to agree on which shape is in use. **Cost:** medium.

### Option B — raise `MarksCap` — rejected as the fix

Reproduces the identical defect one order of magnitude later (D15-11's own reasoning against exactly this for one field).

### Option C — a separate sink route, a second table, staged dual-write and deprecation — superseded

The first plan: a new `POST .../namespace-updates` route with its own batch sequence and resync protocol, dual-write behind a flag, readers migrated one at a time. Superseded by a decision to move faster and accept some risk rather than carry two paths, with fewer PRs.

### Option D — a persistent stream or socket — rejected for now

The cost being fixed is full-state resend, not the transport; a stream still needs the same dirty-set discipline.

### Option E — members write to Postgres directly — rejected

Breaks "the directory is never a data hop" and trades one shared credential for direct database access on every member pod.

## 4. Decision

**Option A.** Decided 2026-09-20. Registered as **D4-14**.

Four corrections to the plan as drafted, the first made while building and the rest after an independent review of the branch:

1. **The wire change is additive and ack-negotiated, not a rename of `Appended`.** A rename would have made the deploy order load-bearing with no recovery if it were got wrong; negotiating costs one boolean.
2. **The capped `Marks`/`Sizes`/`Indexes` detail keeps riding every beat** (§6.2). The draft stopped sending it once `Updates` were accepted and had the directory freeze the stored blob to compensate. Two directory pods behind one Service would have blanked it between them, and a rollback would have made that permanent.
3. **A member's PROCESS LIFE is part of the protocol** (§6.7). Instance ids are stable, so a wiped member's old rows would have outlived it and either blocked every promotion or cleared the floor on a position nobody holds.
4. **A namespace a member stops holding is TOMBSTONED** (§6.6). Without it the directory's row count drifts above the member's acknowledged set on every namespace delete, until the count can no longer reveal a genuinely lost row.

## 5. Rationale

`Appended` already proved, for one fact, that a heartbeat-riding, change-driven, capped-by-volume list works here and survives review. Generalizing it rather than inventing a parallel mechanism means D15-11's findings apply once, not three times. A new table, not a bigger blob, because a per-namespace row can be updated with a predicate touching only that namespace — `RecordAppends`'s own `UPDATE ... FROM unnest(...)` is the template. The bar that no namespace may be lost is why the acknowledgement path is two-phase and why drift is repaired rather than assumed away.

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — in one picture.** A member's heartbeat already says "I am alive", and it already carries a note listing its sixty-four biggest namespaces, rewritten from scratch every time. It keeps doing exactly that. What it now ALSO says is "here is what changed about my other namespaces since you last told me you had written it down" — for as many as fit one beat; what does not fit waits for the next. The directory writes each one into its own line in a table, one line per member per namespace. Nothing is considered told until the directory says it wrote it down. If a member stops holding a namespace it says so, so the lines and the member's memory stay the same list. If the directory turns out to have fewer lines than the member believes it sent, the member says everything again. And if the member is a NEW PROCESS — it restarted, and may have come back with an empty disk — the directory throws away every line the previous process left, because none of them are about the member that is talking now.

```mermaid
flowchart TB
  change["a namespace's head, size or index state changes"]
  dirty["it differs from what the directory last confirmed"]
  beat["it rides the next heartbeat, up to the cap"]
  apply["the directory writes it to that member's line for that namespace"]
  ack["the ack says it was written; only then is it considered told"]
  change --> dirty --> beat --> apply --> ack
  gone["the member stops holding a namespace"] -->|a tombstone rides the same beat| beat
  restart["the member restarts"] -->|a new process id on every beat| wipe["the directory drops that member's lines and it starts again"]
```

Omits: how the beat chooses which namespaces go first.

**C1 — context.** Who is involved. Omits: the feed, the engine and every route that is not the heartbeat.

```mermaid
flowchart TB
  member["member, node/"] -->|heartbeat, now carrying namespace updates| directory["directory, cluster/pkg/api"]
  directory --- store[("directory Postgres")]
  console["operator console"] -->|index state, per-namespace sizes| directory
  reaper["promotion floor and term ledger, D4-13"] --> directory
```

**C2 — containers.** What a beat writes. Omits: the feed and the engine, neither reached.

```mermaid
flowchart TB
  build["node/loops.go buildHeartbeat<br/>updatesSince: dirty, tiered, capped"]
  route["POST .../instances/{id}/heartbeat<br/>unchanged route"]
  instrow[("statefs_cluster_node_instance<br/>marks_json/sizes_json/indexes_json, rewritten EVERY beat<br/>+ updates_epoch, the member's process life")]
  nstable[("statefs_cluster_namespace_member_state<br/>one row per (instance, namespace)")]
  pin[("statefs_cluster_namespace_pin.head<br/>RecordAppends, unchanged")]
  build --> route
  route -->|"HeartbeatInstance: store the blob, compare the epoch,<br/>clear this instance's rows if it changed"| instrow
  route -->|"clears rows on a new process life (same statement)"| nstable
  route -->|"UpsertNamespaceMemberState: one upsert + one delete, one transaction"| nstable
  route -->|RecordAppends, from Appended| pin
  route -->|ack: accepts_updates, updates_applied, updates_known| build
```

**C3 — the two sides.** The pieces that exist, by name.

```mermaid
flowchart TB
  subgraph member["member, node/"]
    us["updatesSince<br/>dirty by head OR sizes OR index state"]
    fd["forgetDirty<br/>a dropped namespace owes a tombstone"]
    tk["takeUpdates<br/>tombstones first, then cap,<br/>moved-first, drain reserve, byte budget"]
    pend["pendingUpdates + pendingTombstones<br/>this beat's proposal"]
    settle["settleUpdates<br/>drift check, then commit, then adopt accepts_updates"]
    acked["ackedUpdates + owedTombstones<br/>what the directory has confirmed, and what it still owes"]
    us --> fd --> tk --> pend --> settle --> acked
    acked --> us
  end
  subgraph dir["directory, cluster/"]
    h["handleInstanceHeartbeat<br/>sets updates_applied"]
    up["UpsertNamespaceMemberState<br/>sorted, deduped: one upsert + one delete, one transaction"]
    hb["HeartbeatInstance<br/>epoch compare-and-clear, then<br/>counts this instance's rows -> updates_known"]
    mrg["mergedInstances<br/>the beat's own blob for the namespaces it names,<br/>pin-scoped rows for the rest"]
    h --> up
    h --> hb
    mrg --> readers["floor, ledger, index surface, sizes"]
  end
  pend -->|Updates| h
  h -->|ack| settle
  up --> mrg
```

**C4 — the one path this design turns on.** A beat's life, in the order the code runs it.

```mermaid
sequenceDiagram
  participant M as member heartbeat loop
  participant D as directory API
  participant P as Postgres
  M->>M: buildHeartbeat: capped detail (always) + updatesSince<br/>(tombstones, then dirty, tiered, capped, byte-bounded)
  M->>D: POST heartbeat {Marks/Sizes/Indexes, Appended, Updates, updates_epoch}
  D->>P: HeartbeatInstance: one statement — store the blob,<br/>clear this instance's rows if the epoch changed,<br/>count what is left -> updates_known
  D->>P: UpsertNamespaceMemberState: upsert + tombstone delete, one transaction
  D-->>M: ack {accepts_updates, updates_applied, updates_known}
  M->>M: settleUpdates: if updates_known < len(acked) drop the baseline<br/>(but KEEP owed tombstones)
  M->>M: if updates_applied commit pendingUpdates and discharge pendingTombstones
  Note over M: a failed POST, a stale 409, or updates_applied=false<br/>leaves everything in the beat owed
```

### 6.2 The wire

`Heartbeat` gains three fields; nothing is removed, and nothing that was
already sent stops being sent.

```go
Updates         []NamespaceUpdate `json:"updates,omitempty"`
UpdatesOverflow int64             `json:"updates_overflow,omitempty"`
UpdatesEpoch    int64             `json:"updates_epoch,omitempty"`   // this PROCESS's start, unix ns, never 0

type NamespaceUpdate struct {
    Namespace  string                `json:"namespace"`
    Head       int64                 `json:"head"`
    Gone       bool                  `json:"gone,omitempty"`         // a TOMBSTONE: delete this row
    HasSizes   bool                  `json:"has_sizes,omitempty"`
    Sizes      NamespaceSize         `json:"sizes,omitempty"`
    HasIndexes bool                  `json:"has_indexes,omitempty"`
    Indexes    map[string]IndexState `json:"indexes,omitempty"`
}
```

`HasSizes` and `HasIndexes` separate "unchanged since the last confirmed
report" from "measured and found empty", so the directory keeps the last
known value for an omitted part rather than erasing it. A namespace's
FIRST report always carries both, so a stored row always has a footprint
and an index state.

`HeartbeatAck` gains three fields; nothing is removed.

```go
AcceptsUpdates bool  `json:"accepts_updates,omitempty"`  // this directory reads Updates
UpdatesApplied bool  `json:"updates_applied,omitempty"`  // THIS beat's batch was written
UpdatesKnown   int64 `json:"updates_known,omitempty"`    // rows the directory holds for this instance
```

**`Marks`, `Sizes`, `Indexes` and `Appended` keep being filled on every
beat, exactly as before this change**, whatever the ack says. Only
`Updates` is negotiated: a member builds a batch only while the last ack
said `AcceptsUpdates`, because a batch nothing acknowledges would leave
every namespace dirty and be re-sent on every beat for the whole rollout.

The earlier draft of this branch did stop filling the capped detail once
`Updates` were accepted, and announced that with a `legacy_detail_omitted`
flag the directory used to skip its blob columns. That is removed. Two
directory pods sit behind one Service during a rollout and a member's
beats alternate between them, so an OLD pod answering the next beat would
have rewritten `marks_json`/`sizes_json`/`indexes_json` to `{}` from the
member's now-empty maps — and a new pod would then have frozen them that
way, because the flag told it not to write. A directory rollback would
have made that permanent. Keeping the detail on every beat costs one sort
of the held namespaces (measured in §6.10) and removes the failure mode
entirely; it is also what makes the merge rule of §6.4 sound.

`UpdatesEpoch` and `Gone` are §6.7 and §6.6. `UpdatesEpoch` rides every
beat regardless of `AcceptsUpdates`, because it is the directory that acts
on it.

### 6.3 The tables

```sql
CREATE TABLE statefs_cluster_namespace_member_state (
    instance_id  TEXT NOT NULL REFERENCES statefs_cluster_node_instance(instance_id) ON DELETE CASCADE,
    namespace    TEXT NOT NULL,
    head         BIGINT NOT NULL DEFAULT 0,
    rows BIGINT, blocks BIGINT, block_bytes BIGINT,
    wal_bytes BIGINT, total_bytes BIGINT, avg_row_bytes BIGINT,
    indexes_json JSONB,
    reported_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (instance_id, namespace)
);

ALTER TABLE statefs_cluster_node_instance
    ADD COLUMN IF NOT EXISTS updates_epoch BIGINT NOT NULL DEFAULT 0;
```

Defined once in `schema.sql`, which is re-applied on every directory start,
so every statement in it is idempotent. The size columns and `indexes_json`
are nullable because NULL is the only way to say "never reported", which a
`NOT NULL DEFAULT 0` column cannot distinguish from "reported as zero".

`head` is the namespace's own position. There is no separate `written`
column because there has never been a separate number: the capped loop
builds `Marks{Heard: rows, Written: rows}` for a primary and a replica
alike, and a row is read back the same way — so the floor's WRITTEN
comparison means exactly what it meant before.

`UpsertNamespaceMemberState` applies a beat in one transaction: the
ordinary entries in ONE set-based statement (`INSERT ... SELECT FROM
unnest(...) ON CONFLICT ... DO UPDATE`), never a loop, and the tombstones
in one `DELETE ... WHERE instance_id = $1 AND namespace = ANY($2)` beside
it. The batch is sorted by namespace before the arrays are built — the
deadlock rule `RecordAppends` already follows — and deduplicated last-wins,
because Postgres refuses an `ON CONFLICT DO UPDATE` that would touch one
row twice in a single command and would fail the whole batch; the dedup is
also what stops a wire-supplied batch naming one namespace both ways from
racing itself. It runs as its own transaction after `HeartbeatInstance`,
never nested in it, so a slow apply cannot hold up the ack a member's
lease depends on.

**Scoping is a read-side rule.** The upsert stores whatever a member
reports, including a namespace pinned to another group; every read joins
`statefs_cluster_namespace_pin` on the group, so such a row is invisible. A
writer that silently dropped rows would break the count of §6.5, because
the member cannot tell a dropped report from a lost row.

### 6.4 The merge rule

`mergedInstances` (`cluster/pkg/postgres/namespacemember.go`) is the single
entry point; `InstancesByGroup`, `referencePrimary`, `promoteOnce` and
`PrimaryOf` all go through it, so the background sweep and the console can
never disagree. For an instance with **no rows** the blob is returned
untouched — every old member and every new one before its first `Updates`
beat, and the guarantee that no reader ever sees LESS than before this
change. For an instance **with rows**, per namespace:

> A namespace named in the instance's capped detail blob takes ALL THREE of
> marks, sizes and index state FROM THAT BLOB. Every other namespace takes
> them from its table row.

The blob wins for its own namespaces because it is **rewritten by every
beat** (§6.2), so for the `MarksCap` namespaces it names it can never be
older than a row — while a row can lag by however many beats the per-beat
cap needs to drain. That is also why the blob needs no pin filter: a
namespace that leaves the group simply stops appearing in the next beat's
detail, exactly as it did before this table existed, so
`cluster.FloorShortfall` is never stuck on a namespace the group has lost.
And it is why a blob namespace takes its INDEX state from the blob too: an
absent entry there has always meant "no index open on this member", never
"unknown", so reading a row's index state for a namespace the blob
describes would resurrect a declaration the member has since dropped.

`Sizes` is the blob's membership test, because the capped loop writes
`Marks` and `Sizes` together for every namespace it keeps.

`promoteOnce` reads the merged candidate state inside its own SERIALIZABLE
transaction, the same one `referencePrimary` is read in, so both sides of
the floor come from one snapshot; it reads the candidate's `sizes_json`
alongside its `marks_json` precisely so the rule above has its
discriminator. Its ledger insert now records the merged marks when the
caller supplies no fork positions, which closes the capped-fork-point
defect in the table of §1. The graceful switchover path is unchanged: it
supplies the true heads of everything it drained, and those still win.

### 6.5 Nothing acknowledged that was not stored

Three rules, in the order `settleUpdates` (`node/loops.go`) applies them.

1. **Drift.** `updates_known` is how many rows the directory holds for this
   instance, counted before this beat's batch and after any process-life
   clear (§6.7). Fewer than the member's own acknowledged set means rows
   went missing behind its back. The member drops the baseline and
   re-reports everything under the normal cap. Cost: one count over the
   instance's primary-key prefix per beat per member, inside the statement
   the heartbeat already runs. **Measured after the release** (a
   measurement run, 2026-09-20, local Postgres 16, 8 instances,
   1,000,000 rows in the table): the per-beat count costs
   about 10-14 ms at 125,000 rows per instance; the merged read every
   `InstancesByGroup` call runs returns 2 members × 10,000 namespaces in
   about 20-27 ms server side and 2 × 125,000 in about 65-106 ms, before
   transfer and decoding. The deferred namespace filter and maintained
   counter (§11) are what to build when a member nears 100,000.
2. **Commit only what was applied.** `pendingUpdates` becomes
   `ackedUpdates`, and an owed tombstone is discharged, only when the ack
   says `UpdatesApplied`. A failed POST, a stale 409, or an apply that
   errored all leave the beat's entries owed, to be re-diffed and resent.
3. **Adopt the ack's `AcceptsUpdates`,** not latched, so a beat that lands
   on an older directory pod stops building batches nothing would
   acknowledge, within one beat. The capped detail is unaffected either
   way (§6.2).

A fourth repair sits in `heartbeatLoop` itself: a heartbeat answered
"unknown or dead instance" means the directory's instance row is gone, and
its namespace rows went with it (`ON DELETE CASCADE`). The baseline AND the
tombstone debt are dropped there — there is nothing left to delete — on the
heartbeat loop's own goroutine, never in `register()`, which the conductor
goroutine runs and where touching these maps would be a data race.

The opposite direction, the directory holding MORE rows than the member can
account for, is **logged and not repaired**: `settleUpdates` writes one INFO
line after three consecutive beats of it, and counts only beats on which
the member believed it had nothing left to report. One or two beats is
ordinary (a batch that landed whose ack was lost is re-sent, and the count
is taken before the batch), and mid-drain the comparison means nothing at
all, since the directory legitimately holds rows the member has not yet
re-reported; a run of them at a settled baseline means rows nobody owns,
which with §6.6 and §6.7 in place should not happen. Deleting rows on the
strength of a count would be a guess, and this design does not guess about
state.

### 6.6 Tombstones, and why the two sets must be the same set

`updates_known` counts every row of the instance. `len(ackedUpdates)` counts
namespaces the member holds. Those are only comparable if they are the same
set — and without tombstones they drift apart by construction: `Unpin`
leaves rows behind on purpose (§6.8), so every namespace deleted during a
member's process life leaves a row nothing will ever mention again. Forty
such ghosts mean the count cannot fall below the acknowledged size until
forty-one real rows are lost, so the drift repair degrades to nothing
exactly when it is needed.

So `NamespaceUpdate.Gone` is a tombstone, and the member owes one for every
namespace it drops out of its acknowledged set (`forgetDirty`), or that it
proposed in a beat whose outcome is still unknown — a POST that never came
back may have been applied all the same. Tombstones:

- **ride `Updates`** and count toward the cap, sent FIRST: they are the
  smallest entries on the wire and a backlog of dirty namespaces must never
  push them out indefinitely;
- **are two-phase** like everything else — owed until a beat carrying them
  is acknowledged with `updates_applied`;
- **are cancelled by the namespace's return**: a namespace held again
  before its tombstone was sent needs no delete, because its ordinary
  update overwrites the row.

A **drift repair keeps owed tombstones.** Dropping them there would be the
one place a ghost becomes permanent: the re-drain rebuilds a row for every
namespace still held and nothing in it removes a row for one that is not.
Only the re-register path clears them, because there the rows themselves
are gone.

With §6.7 and this, `count(rows of instance) == len(ackedUpdates)` in steady
state. That is the invariant the whole anti-entropy story rests on.

### 6.7 The process life

Instance ids are stable — StatefulSet pod names — so rows written by one
process life survive a restart. Two failure modes follow, and both are
severe:

- **A wiped ex-primary blocks the group for ever.** A member whose volume
  was lost re-registers under the same id, holds nothing, and reports
  nothing. Its blob goes empty on its first heartbeat, as it always did,
  but its rows still say "head 72,000" — and if the term ledger names it
  the group's last leader it is still the REFERENCE PRIMARY. Every
  candidate is then measured against a position nobody holds, for ever.
- **A wiped replica clears the floor on nothing.** The same member as a
  CANDIDATE: its rows say it held all 72,000, so it passes
  `FloorShortfall`, is promoted, serves an empty namespace, and writes
  those stale positions into the term ledger as fork points. That is the
  incident D4-13 exists to prevent, re-opened through the new table.

The repair is **not** delete-on-register. A crash-looping primary's kept
position is evidence until it heartbeats — that is what `position_kept_role`
and D4-13's own tests are about — so these rows must survive
re-registration exactly as `marks_json` does.

Instead the member sends `updates_epoch`, its process start time in unix
nanoseconds, fixed for the process's life, never 0, on **every** heartbeat
whatever the directory version. The instance row carries `updates_epoch`
(`BIGINT NOT NULL DEFAULT 0`), and `HeartbeatInstance` compares the two
**in the heartbeat's own statement**: a data-modifying CTE deletes every
namespace row of the instance when the epochs differ, and the `UPDATE`
stores the new one. The compare-and-set has to be in SQL, not in a
directory pod's memory, because two pods share one Postgres and a member's
beats alternate between them. `updates_known` is computed to describe the
state AFTER that clear, so the member's own comparison is against the
truth its batch is about to land on.

Epoch 0 is reserved for "a member that sends none". A beat with epoch 0
against a stored non-zero epoch is therefore also a difference and clears
the rows — which is exactly what a member ROLLED BACK to a build without
`Updates` needs, since its rows would otherwise outrank the nothing it now
says. The clear repeats the `UPDATE`'s own acceptance test (not DEAD, seq
not stale), so a heartbeat the directory refuses never takes rows with it.

**A healthy restarted member therefore reads as "the blob for its top 64,
absent for everything else" until it has re-drained.** That is a SAFE
transient: absent is what `FloorShortfall` already treats as WRITTEN 0,
which disqualifies a candidate rather than promoting it on an assumption.
The drain costs `namespaces / UpdatesCap` beats at 2 s each — for 10,000
namespaces and the default cap of 512, about 40 seconds with nothing else
competing (§7 S1).

### 6.8 Pin, unpin, repin

`Pin` clears any rows a previous incarnation of a reused name left behind,
**in the same statement as the insert**:

```sql
WITH created AS (
  INSERT INTO statefs_cluster_namespace_pin (namespace, node_id)
  VALUES ($1, $2) ON CONFLICT (namespace) DO NOTHING
  RETURNING namespace
)
DELETE FROM statefs_cluster_namespace_member_state
 WHERE namespace IN (SELECT namespace FROM created)
```

Two statements can come apart: the pin created, the cleanup failed, an
error returned — and the name now pinned with the previous incarnation's
head and index state attached, which nothing would ever clean up. The hot
path is unchanged: re-resolving an existing pin returns no row from the
CTE, so the delete matches nothing.

`Unpin` deliberately does NOT delete a namespace's rows. They are already
invisible without a pin, and deleting them behind a member's back would
shrink `updates_known` and cost a full re-report pass on every namespace
delete. The member that held the namespace stops holding it and tombstones
the row on its own next beat (§6.6), which removes it without either side
losing count.

`Repin` DOES delete them: a move back to the old group would otherwise
resurface evidence the old group's members would never re-report. Those
members still hold the data, so they have the namespace in their
acknowledged sets, the next ack's count comes in short, and each re-drains
once. **That is the accepted cost of a rare operator action**, and it is
exactly what the drift check is for.

### 6.9 The batch's two bounds

`UpdatesCap` (512) bounds a batch by ENTRIES. `updatesByteBudget`
(256 KiB) bounds it by estimated encoded SIZE. The directory refuses a
heartbeat body over `defaultMaxBodyBytes` (1 MiB, `cluster/pkg/api`'s
`server.go`), and the body also carries the capped detail, the resource
sample and `Appended`; 512 entries with long names and several index
states each pass a quarter of a megabyte on their own (measured in
`TestTakeUpdates_ByteBudgetBoundsTheBatch`: 512 such namespaces fill the
budget at 240 entries). Entries that did not fit are overflow and compete
next beat exactly like a count overflow. At least one entry always goes
out, however large, or a namespace with an enormous declaration would
never be reported at all.

The estimate is a deliberate over-estimate of the JSON scaffolding — a
fixed per-entry allowance plus the namespace's length, plus a fixed
allowance plus its name's length per index — so it costs one integer add
per entry and no marshalling, which is what keeps the beat's cost flat at
ten thousand namespaces (§6.10).

### 6.10 Per-beat cost

`indexStatesFor` is called for every held namespace every beat, not only
the already-dirty ones, because a namespace whose ONLY change is its index
state would otherwise never be noticed. `Engine.IndexStates` is a read lock
plus one `sync.Map` load that returns nil for a namespace with nothing
open, so this is cheap relative to the metering pass the beat already does.

Measured on an Apple M3 Max, 10,000 real namespaces, nothing dirty
(`node/loops_bench_test.go`, `-benchtime 20x`); both benchmarks now send
the capped detail, and differ only in whether the `Updates` dirty scan runs
as well:

| Beat | ns/op | B/op | allocs/op |
|---|---|---|---|
| `BenchmarkBuildHeartbeat_LegacyDetail` — capped detail only; byte-for-byte the beat as it was BEFORE this change | 129,529,467 | 9,817,392 | 200,270 |
| `BenchmarkBuildHeartbeat_UpdatesOnly` — capped detail PLUS the `Updates` dirty scan | 131,512,696 | 10,414,348 | 210,305 |

About 1.5% and 10,000 allocations apart — one `IndexStates` lookup and a
handful of struct comparisons per held namespace — and both dominated by
the `NamespaceSize` metering pass the beat already did.

## 7. Invariants and failure modes

- **I-1** Nothing in this design deletes a namespace, a pin, WAL or blocks.
  The only deletes are rows of `statefs_cluster_namespace_member_state`.
  **This change cannot lose a namespace.**
- **I-2** A namespace not present in a beat's `Updates` leaves its row
  untouched — silence is never erasure. So is an update whose
  `HasSizes`/`HasIndexes` is false, for that part of the row. The one
  entry that removes a row says so explicitly (`Gone`).
- **I-3** A namespace's baseline advances, and a tombstone debt is
  discharged, only after the POST succeeded AND the ack said the batch was
  applied. Anything else re-sends.
- **I-4** Every read of the table is scoped to the group's pins, so a row
  written for a namespace this group does not own is never evidence about
  it.
- **I-5** `runGate`'s rule — a namespace absent from a term's fork
  positions is SKIPPED, never truncated — is untouched. Ledger rows written
  before this change stay capped; the change only makes new ones complete.
- **I-6** In steady state the directory's row count for an instance equals
  the size of that instance's acknowledged set (§6.6, §6.7).

**Scenarios.**

**S1 — a member restarts.** Its baseline is empty AND the directory drops
its previous life's rows on its first heartbeat (§6.7), so the member reads
as *the capped detail for its top `MarksCap` namespaces, absent for
everything else* until it re-drains. The drain is `namespaces / UpdatesCap`
beats at `HeartbeatInterval`: 10,000 namespaces at the default 512 and 2 s
is about 40 seconds with nothing else competing, and at the reserve share
(`UpdatesCap/8` = 64/beat) in the worst case of saturated live activity, on
the order of five minutes.

**S2 — the floor during that drain.** A namespace not yet drained and
outside the capped detail reads as ABSENT, which `FloorShortfall` already
treats as WRITTEN 0 — disqualifying a candidate rather than promoting it on
an assumption. So the transient is safe in the direction that matters: it
can delay a promotion, never authorise a wrong one. It is bounded by the
drain time above, against a permanent blind spot before this change.

**S3 — the directory's apply fails.** The ack says `updates_applied=false`;
the member re-sends on the next beat.

**S4 — rows vanish behind the member's back.** `updates_known` falls below
the member's baseline; the member drops it and re-reports everything.

**S5 — a member's volume is lost and it returns under the same id.** Its
first heartbeat's new epoch clears its rows, so it reads as empty — see
§6.7 for the two incidents that closes.

## 8. Mixed-version matrix

`Appended` AND the capped `Marks`/`Sizes`/`Indexes` detail are unchanged and
unconditional, so every cell below keeps the pre-change behaviour as its
floor: an old directory stamps heads through `RecordAppends` and stores the
blob exactly as it always did.

| Member | Directory | Behaviour | Test |
|---|---|---|---|
| old | old | Unchanged. | the existing suite |
| old | new | The capped blob is stored as before; the table stays empty for that instance; every reader falls back to the blob untouched. An old member sends no epoch, so the stored epoch stays 0 and nothing is ever cleared. | `TestInstancesByGroup_NoRowsFallsBackToBlobUnchanged` (`cluster/pkg/postgres`) |
| new | old | The ack never sets `accepts_updates`, so the member builds no batch. It keeps sending the capped detail and the epoch; the old directory ignores both. Nothing regresses, nothing accumulates. | `TestBuildHeartbeat_CappedDetailRidesEveryBeat`, `TestSettleUpdates_OldDirectoryNeverDrifts` (`node`) |
| new | new, first beat | The beat already carries the capped detail and the epoch; its ack switches `Updates` on for the next one. | `TestBuildHeartbeat_CappedDetailRidesEveryBeat` (`node`) |
| new | new, steady | Capped detail AND `Updates`; the table merged under §6.4's rule. | `TestInstanceHeartbeat_AppliesNamespaceUpdates` (`cluster/pkg/api`), `TestInstancesByGroup_MergesNamespaceUpdatesOverLegacyBlob`, `TestInstancesByGroup_CappedDetailWinsOverAStalerRow`, `TestPromotionFloor_BeyondMarksCapDetectedViaNamespaceMemberState`, `TestPromotionFloor_LedgerForkPositionsBeyondMarksCap` (`cluster/pkg/postgres`) |
| new | **two directory pods at different versions, answering alternate beats** | The beat that lands on the OLD pod is stored whole (capped detail, `Appended`) and answers no `accepts_updates`; the member simply builds no batch for the next beat, and builds one again after the next beat that lands on a NEW pod. Neither pod can blank the other's columns, because the detail is unconditional. The old pod does not write `updates_epoch`, so the new pod's next beat sees the epoch it stored itself and clears nothing. | `TestBuildHeartbeat_CappedDetailRidesEveryBeat`, `TestSettleUpdates_OldDirectoryNeverDrifts` (`node`); `TestHeartbeatInstance_TheSameProcessLifeClearsNothing` (`cluster/pkg/postgres`) |
| new | new, **directory rolled BACK** mid-session | The next ack has no `accepts_updates`; the member stops building batches from the following beat. The stored blob keeps being refreshed throughout, and the rows that remain stay merged under §6.4 once a new directory is back. | `TestBuildHeartbeat_CappedDetailRidesEveryBeat` (`node`) |
| **MEMBER rolled back** | new | The rolled-back build sends no epoch. Epoch 0 against a stored non-zero epoch clears its rows in that beat's own statement, so readers fall back to the capped blob it is still sending — never to rows it can no longer speak for. | `TestHeartbeatInstance_ARolledBackMemberLosesItsRows` (`cluster/pkg/postgres`) |
| new | new, apply fails | `updates_applied=false`; the member keeps the batch owed and re-sends. | `TestInstanceHeartbeat_FailedUpsertDoesNotAcknowledge` (`cluster/pkg/api`), `TestSettleUpdates_UnappliedBatchIsNotAcknowledged`, `TestUpdates_UnappliedTombstoneIsResent`, `TestUpdatesLoop_UnappliedBatchIsResentUntilItLands` (`node`) |
| new | new, rows lost | `updates_known` falls; the member re-reports everything. | `TestSettleUpdates_DriftClearsTheBaseline`, `TestUpdates_GhostRowsWouldMaskALostRow`, `TestUpdatesLoop_RowsDeletedBehindTheMembersBackAreReReported` (`node`), `TestHeartbeatInstance_AckCarriesUpdatesKnown` (`cluster/pkg/postgres`) |
| new | new, instance forgotten | 404, re-register, baseline and tombstone debt dropped, everything re-reported. | `TestUpdatesLoop_ReregistrationClearsTheBaseline` (`node`) |
| new | new, **member restarted, volume lost** | The first beat of the new process life clears its rows; the member reads as empty and cannot lead on a position nobody holds. | `TestPromotionFloor_WipedExPrimarysRowsGoWithItsProcessLife`, `TestPromotionFloor_WipedReplicasRowsDoNotClearTheFloor`, `TestHeartbeatInstance_ANewProcessLifeClearsTheRows`, `TestHeartbeatInstance_RowsSurviveReRegistrationUntilTheFirstHeartbeat` (`cluster/pkg/postgres`) |
| new | new, a namespace moved away | It leaves the next beat's capped detail by itself, and its rows go with the repin; the member notices the shorter count and re-drains once. | `TestInstancesByGroup_AMovedNamespaceLeavesTheBlobOnTheNextBeat`, `TestNamespaceMemberState_CleanupOnRepin` (`cluster/pkg/postgres`) |
| new | new, a namespace deleted on the member | It is tombstoned, the row goes, and the two sets stay equal. | `TestUpdates_DeletedNamespaceIsTombstonedAndTheRowGoes`, `TestUpdates_ReappearanceCancelsTheTombstone` (`node`), `TestNamespaceMemberState_TombstoneDeletesTheRow`, `TestNamespaceMemberState_TombstoneIsScopedToTheReportingInstance` (`cluster/pkg/postgres`) |

## 9. Rolling update and what an operator sees

**Directory first, then members one at a time.** The directory rolls first because an old
member against a new directory is a no-op; a new member against an old
directory is also safe, it simply does not yet benefit. Step 1 of the
directory rollout applies `schema.sql`, which creates the new table with
its foreign key and adds one column to `statefs_cluster_node_instance` —
both take brief locks that block heartbeat writes while they run. A brief write outage during the directory rollout is
acceptable (decided 2026-09-20); losing state silently is not,
which is what §6.5 is for.

An operator watches the member's `GET /status`: `updates_pending`
(namespaces dirty as of the last beat, plus tombstones still owed) and
`updates_oldest_age_seconds` (the oldest dirty one, in beats ×
`HeartbeatInterval`). Growing across several polls means the backlog is not
draining. Zero means either "nothing to report" or "never built a
heartbeat", indistinguishable on purpose. The directory logs
`namespace updates backlog` at INFO when a beat overflows, and
`namespace member state upsert failed — member will re-send` at ERROR when
an apply fails; the member logs
`directory holds fewer namespace rows than reported` at WARN when it
re-drains, and
`directory holds more namespace rows than this member can account for` at
INFO after three consecutive beats of unexplained rows.

## 10. What this does NOT cover

- **A report acknowledged after the last heartbeat the directory ever
  delivers.** If the directory writes the rows and the member never
  receives the ack, the member re-sends them on the next beat; if the
  member then dies, the rows are already stored. The converse — the member
  believing a batch landed that did not — is what `updates_applied`
  removes. What remains is a beat in flight at the moment a member dies: it
  is simply not reported, exactly as any last beat is.
- **A directory DATABASE RESTORE.** A restore can put back a consistent
  table whose stored HEADS are older than the members' memory of what they
  reported, with the row COUNT intact — and drift compares counts, so
  nothing notices. **Restart the members** (a rolling restart, one at a
  time): each new process life gets a new epoch, the directory drops that
  instance's rows on its first heartbeat, and everything is re-reported
  from scratch.
- **Term ledger rows written before this change stay capped.** `runGate`
  skips namespaces absent from a fork-position record, so old records keep
  their old, capped reconciliation behaviour for good. Only records written
  from now on are complete.
- **A delayed beat from a previous process life.** D4-12's seq guard treats
  registration as the seq epoch boundary, so a straggling beat from an old
  process with a high seq can still be accepted after a restart — and it
  would now also clear the new life's rows (its epoch differs). The member
  re-drains; nothing is lost. Closing it properly means making the seq
  guard epoch-aware, which is a D4-12 change, not this one.
- **A clock that steps BACKWARDS across a restart.** The epoch is a
  difference test, not a monotonic one, so a smaller epoch still clears —
  which is the safe direction. A restart that lands on the EXACT same
  nanosecond would not clear; it is not a case worth code.
- **The state word itself.** `pointIndex.State()` and `vectorIndex.State()`
  both return `ready` with epoch 1 unconditionally, so the aggregate's
  stale-epoch logic is still dead code. Reporting it for more namespaces
  does not make it richer.
- **Anything in the data plane.** It never read the directory's copy of
  index state.

## 11. Deferred

Cosmetic or optional, each with the one line of why:

- **A namespace filter on the merged read for single-namespace paths**
  (`namespaceIndexState`, `attachIndexSummaries`). They read a whole
  group's rows to answer about one namespace. **Measure first** — the join
  is on the primary-key prefix and these routes are console-rate, so there
  is no evidence yet that it costs anything.
- **`lock_timeout` around the schema migration.** Step 1 of the rollout
  briefly blocks heartbeat writes while the table and its foreign key are
  created; a `lock_timeout` would turn a pathological wait into a failed
  start instead. An internal runbook carries one line on it now; the guard itself is a
  `schema.sql`-wide change, not this feature's.
- **A maintained counter instead of `count(*)`.** `updates_known` counts on
  every beat. A counter column would be cheaper and would have to be kept
  right through every delete path — not worth it until the count is
  measured to matter.
- **The reused-name claim, weakened to what is true.** `Pin` clearing rows
  for a recreated name only removes what the DIRECTORY holds. A member that
  still holds the old data re-reports it on its next beat, and the row comes
  back. The pin-time cleanup is a tidy start, not a guarantee about what a
  recreated namespace shows.
- **`Appended`/`reportedHeads` stays one-phase.** Its baseline still
  advances at heartbeat-BUILD time, so a beat whose POST fails loses that
  `Appended` entry until the namespace's head moves again. It is activity
  telemetry, not evidence the floor or the ledger reads, and `Updates`
  carries the same heads two-phase.
- **A console surface for the backlog.** `updates_pending` /
  `updates_oldest_age_seconds` are on the member's `/status` and
  `UpdatesOverflow` is only in the directory's logs. A tile would be nice;
  nothing depends on it.
- **Dropping the legacy blob columns.** They are load-bearing now — §6.4's
  merge rule reads them as the freshest evidence for a member's top
  `MarksCap` namespaces — so this is further away than it was.
- **Re-tuning the reserve share** (`UpdatesCap/8`) and **sizing
  `UpdatesCap` apart from `AppendedCap`.** No evidence either needs it.
- **Deployment numbers.** No document establishes a real deployment's per-member
  namespace counts, the heartbeat's true wire size, or the directory's write
  rate from heartbeats.

## 12. Consequences

Every namespace a member holds becomes reachable by the directory's
per-namespace views once that member has rolled, not only its 64 largest.
The promotion floor's blind window becomes bounded (a restart's drain time)
instead of permanent, and a crash failover's fork positions become
complete. The wire stays compatible in both directions and in both
rollback directions, so the rolling order is a preference rather than a
trap. `Appended` and `Updates` now share one dirty-set shape, so a future
review of one is a review of both.
