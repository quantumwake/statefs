# RFC-0029 — A delete that finishes: pending deletes for members that missed one

- **Decision:** Proposed 2026-10-23; Option A was accepted and built. It answers security item SR-48 (Medium).
- **Build:** ✅ built. The directory side is `cluster/pkg/postgres/pendingdelete.go` and `cluster/pkg/api/pendingdeletes.go`; the member side is `node/pendingdelete.go`; the tier retry list is `pkg/engine/tierretry.go`. A security review accepted Option A and I-1. Its five conditions are folded in as I-8, I-9, I-10 (signed entries that expire), the release rule in §7, and the tier list's place in C3 step 8.
- **Series:** cluster
- **Depends on:** [RFC-0018 §10](RFC-0018-index-read-surface-and-query-path.md), the settings pull this rides on. It is unchanged in shape and gains one field.
- **Related:**
  - a later change (SR-46, SR-47): a deleted tenant or namespace leaves nothing behind *on the members that were up*. This RFC covers the members that weren't.
  - Constraint: a member deletes only what the directory recorded as deleted. This design never decides to delete anything; it only finishes a delete an owner already asked for (§2, §3 Option B).
- **Verified against `main` at `0ab8cccd`:**
  - `cluster/pkg/api/namespaces.go:1152-1290`: `handleNamespaceDelete`, `tearDownNamespace`, `fanoutDelete`, and `deleteOnMember`.
  - `cluster/pkg/api/settings.go`: `handleGroupSettings`.
  - `cluster/pkg/api/groups.go:290`: `handlePromote`.
  - `node/settings.go:170-230`: `runSettingsPull`, `pullSettings`, `applySettings`.
  - `node/node.go:631`: `register`, which registers as `RoleReplica`.
  - `node/loops.go:237`: a heartbeat ack's `SettingsVersion` kicks a pull.
  - `node/bootstrap.go:45-95`: a follower installs every namespace in the leader's digest.
  - `replication/client.go`: `FollowAll`, the follow loop's install from the digest.
  - `pkg/engine/namespace.go`: `DeleteNamespace`.
  - `pkg/tier/s3.go:89-102`: `Delete`.

## Summary

When a namespace is deleted, the directory asks every live member of its group to drop the data, then removes the pin. A member that is down at that moment is **skipped** (`fanoutDelete`, `namespaces.go:1252`: "skipped (dead or no control url)"). The delete still answers 200, and the skipped member keeps its copy for good, because nothing ever tells it later.

Worse, if that member comes back and is promoted to lead its group, the leader's digest lists the deleted namespace, and every follower installs it again (`bootstrap.go:76`). The deleted namespace comes back on every member. A failed S3 `DeleteObject` during any delete is also only logged, so its object stays in the bucket.

This RFC adds a **pending delete**:
- **The record:** the directory writes one row per (namespace, member that didn't confirm).
- **Delivery:** the row reaches the member through the settings pull it already does on registration and on every settings change.
- **Applying it:** the member deletes the namespace locally and confirms on its next heartbeat. The directory refuses to promote a member that still has unconfirmed deletes, and followers refuse to install a namespace the group lists as deleted.
- **Tier deletes:** S3 deletes that fail go into a small durable list on the member and are retried.
- **Re-creating the name:** a name that is still being deleted somewhere cannot be pinned again until every member has confirmed.

## 1. Context

**In plain words.** Think of three copies of a notebook in three offices. You ask for the notebook to be shredded, and two offices shred theirs. The third office is closed for the day, so nobody tells it. Later it reopens with its copy intact. If that office then becomes the head office, it sends its copy to the other two, and the notebook you shredded is back everywhere. The fix is a note on the door: "when you reopen, shred notebook X before you do anything else", and a rule that an office with an unread note can't become the head office.

**Worked example (a rig scenario, not a production event).**
1. Group `g1` has members `m1` (leader), `m2` and `m3`. `m3` is restarting.
2. An operator deletes namespace `acme-orders`. `m1` and `m2` drop it. `m3` is marked dead and skipped. The directory unpins `acme-orders` and answers 200.
3. `m3` comes back and registers as a replica. It still holds `acme-orders`: WAL, blocks, index, and its S3-tiered blocks under `statefs/g1/m3/acme-orders/…`.
4. `m1` is drained for a node upgrade, and `m3` is promoted.
5. `m1` and `m2` follow `m3`. The digest lists `acme-orders`, so both install its blocks. The deleted namespace is back on all three members. No pin points at it, so no client can reach it, but its data is there, in the bucket and on disk.
6. Someone pins `acme-orders` again as a fresh namespace. Its new rows land on top of the old ones.

```mermaid
sequenceDiagram
  participant Op as operator
  participant D as directory
  participant M1 as m1 (leader)
  participant M2 as m2
  participant M3 as m3 (down)
  Op->>D: DELETE namespace acme-orders
  D->>M1: delete
  D->>M2: delete
  D--xM3: skipped (dead)
  D-->>Op: 200, unpinned
  Note over M3: comes back with acme-orders
  D->>M3: promote (m1 drained)
  M1->>M3: digest?
  M3-->>M1: [..., acme-orders]
  Note over M1,M2: install acme-orders again
```

**As found in code.**
- **The skip.** `fanoutDelete` (`namespaces.go:1239-1263`) skips a member with `Status == InstanceDead` or no control URL and does not count it as a failure. So `tearDownNamespace` unpins and answers 200 (`:1201-1236`). Only a *live* member that answers an error keeps the pin and gets a 502 for retry.
- **No later delivery.** The comment at `:1152-1158` says it: "the feed does not replicate deletes yet — the ops-log is the recorded endgame." Neither the settings pull nor the heartbeat carries deletes.
- **The digest is trusted blindly.** `Bootstrap` (`bootstrap.go:69-87`) installs every namespace in the leader's `Namespaces` digest. The follow loop's `FollowAll` (`replication/client.go`) opens a stream for every namespace the leader is ahead on. Neither checks whether the namespace is still pinned.
- **Nothing makes the returning member catch up before promotion.** A member registers as a replica (`node.go:631`), and its settings pull runs asynchronously off a kick channel (`settings.go:170-190`). `handlePromote` (`groups.go:290`) does not ask whether the candidate is up to date on anything but its marks.
- **Tier deletes.** `S3Storage.Delete` returns the error. `DeleteNamespace` logs it as "failed to delete block file" and moves on. The same applies to the archived S3 blocks a later change added.
- **The race security noted.** A follower's bootstrap install, or a disk-cache fill, can write under `<ns>/blocks/` without the namespace lock. If a delete runs at the same moment, a file can land after `RemoveAll`, or a manifest row can outlive its file, until the next delete.

## 2. Goals and non-goals

**Goals.**
1. A delete the directory accepted is carried out on **every** member that held the namespace, including members that were down, however long they were down.
2. A deleted namespace can never be brought back by replication, whether through bootstrap, the follow loop, or a promotion.
3. A tier delete that failed is retried until it succeeds, and the count is visible on the member's status.
4. Re-using a deleted name cannot pick up the old data.
5. No new route between directory and member, and no new credential. The settings pull and heartbeat already carry what's needed.

**Non-goals.**
- **No garbage collection by inference.** A member never deletes a namespace because it is "not pinned" or "not in the list". It deletes only what the directory explicitly recorded as deleted (§3 Option B, rejected). This keeps a directory bug, a partial read or a scopes-disabled rig from deleting a namespace.
- Sweeping the S3 prefix of a member that is decommissioned for good. That is a separate, operator-run step (§13).
- Replicating deletes through the feed as an operation log (§3 Option C).

## 3. Options considered

### Option A — pending-delete rows, delivered through the settings pull (recommended)
- **Recording:** the directory records one row per member that didn't confirm.
- **Delivery:** it moves the group's settings version, so every member pulls, and a member that registers pulls anyway.
- **Applying:** a member deletes what is listed and confirms in its heartbeat.
- **Guards:** promotion and bootstrap refuse what is pending.

It uses only paths that exist and are tested. It covers a member that was down for a minute or a month.

### Option B — members delete every local namespace the directory doesn't list — rejected
It's simple and self-healing. But it turns "the directory didn't list it" into "delete it": a directory bug, a truncated answer, a pin moved to another group mid-flight, or a rig with scopes off would delete real namespaces. That is exactly the failure the never-delete rule forbids.

### Option C — replicate deletes through the feed (the "ops-log endgame") — rejected for now
It's the eventual shape the code comment names. But it covers only members that follow a leader that saw the delete. It doesn't help when the member that missed the delete *is* the leader (step 4 of the example), and it needs an operation log the feed doesn't have. It's larger than Option A and solves less of SR-48.

### Option D — refuse the delete while any member is down — rejected
It's correct but unusable: one dead member blocks every delete in its group until an operator acts, and "down" is the normal state of a member mid-upgrade.

### Comparison

| | A pending rows | B infer from pins | C feed op-log | D refuse |
|---|---|---|---|---|
| Down follower gets the delete | yes | yes | yes | n/a |
| Down *leader* gets the delete | yes | yes | **no** | n/a |
| Can delete a namespace nobody deleted | no | **yes** | no | no |
| New wire surface | one field each on pull and heartbeat | none | new feed message + log | none |
| Delete works with a member down | yes | yes | yes | **no** |

## 4. Recommendation

Option A.

## 5. Rationale

- **It only finishes what was asked.** A member deletes a namespace only when a directory row names that namespace as deleted. Losing a row can leave data behind, which is today's behaviour. A row can never cause a delete the owner didn't ask for.
- **The guards close the resurrection path at both ends.** The leader can't be promoted while it has unapplied deletes (the directory refuses). A follower won't install a namespace the group lists as deleted (the member refuses). Either one alone leaves a window; together they leave none.
- **It reuses delivery that already works.** The settings pull is how cordon, durability and index declarations already reach a member that missed a push (RFC-0018 §10). Adding deletes there means a returning member catches up in the one step it already takes.

## 6. Design

### 6.1 Shape — C0 → C4

**C0 — one picture.**

```mermaid
flowchart LR
  op["operator or app deletes a namespace"] --> dir["directory"]
  dir -->|"up now: delete"| up["members that are up"]
  dir -->|"down now: leave a note"| note[("pending delete")]
  note -->|"on return: delete, then confirm"| back["member that was down"]
```

**C1 — context.** Same actors as today: the operator or application (the DELETE), the directory (pins, groups, settings), the members (data), and the S3 bucket (tiered blocks, one prefix per member). No new actor.

**C2 — containers.**

```mermaid
flowchart TB
  subgraph Directory
    api["namespaces.go\ntearDownNamespace"]
    pg[("Postgres\nstatefs_pending_delete")]
    settings["settings.go\nGET groups/{id}/settings"]
    hb["heartbeat handler"]
    promote["groups.go\nhandlePromote"]
  end
  subgraph Member
    pull["node/settings.go\npullSettings / applySettings"]
    eng["engine\nDeleteNamespace"]
    boot["node/bootstrap.go\nBootstrap"]
    tierq[("<data>/pending-tier-deletes\n(beside blocks/, outside LocalPath)")]
  end
  api --> pg
  settings --> pg
  hb --> pg
  promote --> pg
  pull --> settings
  pull --> eng
  eng --> tierq
  boot -. "skips listed namespaces" .- pull
```

**C3 — components and flow.**
1. **Delete (directory).** `fanoutDelete` runs as today and reports which members it reached. In the same transaction as the unpin, the store writes a pending row for every member of the group it did **not** reach, and bumps the group's `settings_version`. That set is (roster ∪ departed) − reached − retired, read from one snapshot.
   - **The roster** covers members that are dead or have no control URL.
   - **Departed** members are the ones `PurgeInstances` dropped from the roster after `INSTANCE_PURGE_TTL` (15 minutes by default), or that an operator deregistered. The roster deletes them along with their per-namespace state, so without this record a member down for longer than 15 minutes would get no row (found in PR 2's correction pass). A departed record is written in the same statement that drops the roster row. It ends when the instance registers again, or on release.
   - **Two locks.** The teardown takes a lock on the name, and a lock on the group row that promotion also takes. If the group's primary changed, or the pin moved, since the fan-out, it answers 409 and keeps the pin rather than write a row against a member that is now leading. The answer stays 200; each skipped member's outcome reads `"pending: deletes on return"` instead of `"skipped …"`. A live member that answers an error keeps today's behaviour: 502, the pin is kept, and the caller retries.
2. **Delivery (directory → member).** `handleGroupSettings` adds `deleted: [{namespace, pending_id, sig}]`, listing the group's pending rows for *any* member of the group (security agreed). It leaves out, and alarms on, any row whose namespace has a live pin (I-8). `sig` is the directory's Ed25519 signature, made with the ticket signing key, over the purpose tag `statefs/pending-delete/v1\n` followed by length-prefixed (group, namespace, pending_id, expires_at). Tickets sign their raw JSON body, which starts with `{`, so neither can pass as the other. `group` is the settings route's `{id}` (`GroupSettings.NodeID`, the member's own `GROUP_ID`). Each entry is signed fresh on every answer, with `expires_at` about 10 minutes out. Every member applies the whole list. Deleting a namespace a member doesn't hold is cheap and idempotent, and a member that was never down but was racing a bootstrap is covered too.
3. **Apply (member).** `applySettings` verifies each entry's `sig` and `expires_at` (30 s skew, as tickets use) and drops any that fail. The guard set (step 6) goes up for every verified entry **before** any delete runs, so a bootstrap pass or follow stream can't reinstall in between. If they name more than `MEMBER_PENDING_DELETE_MAX` distinct namespaces (default 25; the answer lists one row per namespace *and* member still owing it, so members being behind mustn't trip the cap), it applies **none** of them, reports `pending_deletes_held` on Status and waits for an operator (I-9). Ids it applied in an earlier pull that are still listed keep being confirmed, so a row that really was deleted still clears. Otherwise it runs `DeleteNamespace` for each listed namespace before it applies anything else in the answer, and records the `pending_id`s that returned nil.
4. **Confirm (member → directory).** The next heartbeat carries `deletes_applied: [pending_id…]`. The heartbeat handler deletes the rows for (pending_id, this instance). When a namespace has no rows left, its name is free.
5. **Promotion guard (directory).** `handlePromote` refuses a candidate that still has rows (409, "m3 has 1 unapplied delete (acme-orders); it applies on its next settings pull"). The member is promotable one heartbeat after its pull.
6. **Install guard (member).** `Bootstrap`, the follow loop's `FollowAll`, and `reconcileAheadOfLeader` skip a namespace in the member's last **verified** `deleted` set (applied or held), and log it once. A follow stream already open for such a namespace ends cleanly before its next batch, and `Run` won't reconnect it.
7. **Re-pin guard (directory).** Pinning a name that still has pending rows answers 409 "still being deleted on m3". After the last row clears, the name stays quarantined for 12 minutes. That is the 10-minute entry lifetime, plus the 30 s skew counted twice (a member accepts an entry up to 30 s past expiry, and applies while its clock is up to 30 s behind the directory's), plus margin for directory replicas' clocks and the gap between reading a row and signing it. So no signed entry for the old namespace can still be valid when a new one takes the name. Pin and re-pin take the same name lock as the teardown, so a pin can't slip in while a teardown is mid-transaction. This keeps step 6 of the example from happening.
8. **Tier retries (member).** When `DeleteNamespace` or `deleteArchivedS3Blocks` gets an error from a tier delete, it appends (namespace, path) to `<data>/pending-tier-deletes`. That file sits beside `blocks/` (`main.go:150`: `LocalPath = <data>/blocks`), **not inside** `LocalPath`. `ValidateNamespace` allows a name like `.pending-tier-deletes`, so a file under `LocalPath` could be wiped by deleting that namespace. A retry deletes a path only if it starts with the listed namespace + `/`, the same check as a later change's. A loop retries that list with backoff and drops each path on success. `Status` reports the count, so the console and operators can see it.
9. **The race (member).** Each namespace gets a delete generation, bumped by `DeleteNamespace` under the namespace lock. A bootstrap install, a disk-cache fill, and a follower `AppendAt` that opens a namespace at position 0 read the generation when they start (a skip check can pass just before the guard goes up). Before committing (the rename into place, or the manifest insert), they compare it again under a small per-namespace generation lock that `DeleteNamespace` also holds while it bumps, and discard their work if it moved. That lock is not the namespace write lock, because readers never take that lock and some of its holders read blocks, so a disk-cache fill waiting on it could deadlock. `AppendAt` already holds the namespace lock for the whole append. **Retries and reused names:** each tier-retry entry records the generation it was written under. A retry deletes only while the name is absent locally and the generation is unchanged. Otherwise it drops the entry and deletes nothing. After a restart the generation (in memory) is gone, so absence alone carries the check. Block keys are `<ns>/blocks/<uuid>.parquet`, so a new incarnation can't collide with an old key anyway.

**C4 — code.**

| Where | Change |
|---|---|
| `cluster/pkg/postgres/schema.sql` | `statefs_pending_delete(id uuid pk, node_id text, instance_id text, namespace text, created_at timestamptz, unique(node_id, instance_id, namespace))` |
| `cluster/pkg/postgres/scopes.go` | `AddPendingDeletes(tx, node, ns, instances)`, `PendingDeletesByNode`, `ClearPendingDeletes(instance, ids)`, `HasPendingDeletes(instance)`, `NamespaceDeleting(ns)`; the bump of `settings_version` |
| `cluster/pkg/api/namespaces.go` | `tearDownNamespace` records skipped members; pin create checks `NamespaceDeleting` |
| `cluster/pkg/cluster/types.go` | `GroupSettings.Deleted []PendingDelete`; heartbeat `DeletesApplied []string` |
| `cluster/pkg/api/settings.go`, heartbeat handler, `groups.go:handlePromote` | serve the list, clear on confirm, refuse promotion |
| `node/settings.go` | apply `Deleted` first; keep the set for the install guard |
| `node/node.go` heartbeat | send `DeletesApplied` |
| `node/bootstrap.go` (`Bootstrap`), `replication/client.go` (`FollowAll`, the follow loop's install from the digest), `node/loops.go` (`reconcileAheadOfLeader`) | skip listed namespaces |
| `pkg/engine/namespace.go` | delete generation; tier failures to the pending list |
| `pkg/engine/` (new `tierretry.go`) | the durable list and its retry loop |

### 6.2 Data

A pending row is (namespace, member instance) and nothing else. It holds no data, no scope, and no tenant. The member-local tier list is JSON lines, one entry (namespace, path, delete generation) per line, so a key holding a newline or tab stays one entry. It is written by append + fsync, rewritten by atomic rename when it is retried, and a torn last line is repaired when it is opened.

### 6.3 Contracts (normative)

- **I-1.** A member deletes a namespace only if the directory's settings answer lists it under `deleted`, or the operator's DELETE reached it directly. Never by inference.
- **I-2.** A pending row is written in the same transaction that unpins. An unpin with a skipped member and no row is impossible.
- **I-3.** A member confirms a `pending_id` only after `DeleteNamespace` returned nil for it.
- **I-4.** The directory never promotes a member with an unconfirmed row.
- **I-5.** A member never installs or follows a namespace while it is in its last verified `deleted` set, applied or held.
- **I-6.** A name with any pending row cannot be pinned, nor for 12 minutes after its last row cleared (entry lifetime + 2 × skew + margin; `cluster.PendingDeleteQuarantine`, checked at compile time).
- **I-7.** An older member, one that doesn't send `deletes_applied`, never clears its rows. It therefore can't be promoted and blocks re-pinning until it is upgraded. That fails safe, and the rollout order in §10 avoids it.
- **I-8.** The directory never serves a pending delete for a namespace that has a live pin. The settings answer drops such a row and logs an alarm. A bug that writes a row for the wrong namespace or group then fails safe instead of deleting live data.
- **I-9.** A member applies no pending deletes from an answer that names more than `MEMBER_PENDING_DELETE_MAX` distinct namespaces (default 25). It holds them, says so on Status, and waits for an operator. A mass delete never rides a background pull.
- **I-10.** A member applies only entries whose signature, purpose tag included, verifies under the directory's ticket key and whose `expires_at` has not passed. It applies new entries only while its clock is within the skew of the directory's, as the last heartbeat ack reports it (`HeartbeatAck.DirectoryUnix`). Otherwise it holds them, with the reason on Status. With I-6's quarantine, a replayed entry can never reach a namespace re-created under the same name.

### 6.4 State and concurrency

- A delete writes its rows and bumps `settings_version` in one transaction. The settings answer reads the version **before** the rows, as it already does for pins (RFC-0018 §10.4 I-3). An answer can therefore carry a row newer than its version (harmless: the delete is idempotent), but never a version without the rows that came before it.
- `tearDownNamespace` today calls `Unpin` on its own. I-2 needs the row insert, the version bump and the unpin moved into one store call; that is part of PR 2.
- `DeleteNamespace` already holds the namespace lock and waits out seals. The new generation counter is read and bumped under the same lock.

## 7. Failure modes

| What fails | What happens |
|---|---|
| The member dies after deleting, before confirming | The next registration pulls again, the delete is a no-op, and it confirms |
| The directory loses the row (restore from an older backup) | Today's behaviour for that namespace: the copy stays. It is never worse than now |
| A member is gone for good (disk lost) | Its rows never clear; the name stays blocked and the member can't be promoted (it doesn't exist). The operator releases it: `DELETE …/groups/{id}/members/{instance}/pending-deletes`, owner-only. It removes rows only, never data, **and retires that instance id**: a later registration under it is refused, so a disk that wasn't really lost can't come back without its rows and be promoted. It refuses a member that is still live (409: it clears its own rows on its next pull), and register and release take the same lock on the instance id, so they can't interleave. **Open:** instance ids are StatefulSet ordinals, and their volumes outlive a scale-down. A released ordinal therefore can't rejoin after a later scale-up without an operator undoing the retirement, and until a scaled-down ordinal is released, every delete in that group leaves it a row. After 25 such deletes, the group's members hit I-9's cap and hold every new pending delete, with `over cap` on Status, until the operator releases the ordinal. That fails safe and is visible, but scaling a group down should therefore be followed by a release |
| S3 is down for a day | The tier list grows, `Status` shows the count, and retries succeed when S3 returns |
| A live primary registered with no control URL | The fan-out can't reach it, and the teardown then reads it as a leader that changed under the delete, so every delete in that group answers 409 and keeps the pin. Before PR 2 that delete completed and silently skipped the primary. Real members always register with a control URL; this fails safe, and the 409 names the cause |
| Two deletes of the same name race | The unique key keeps one row per member; the second insert is a no-op |

## 8. Cross-cutting

- **Security.** No new credential. The settings route is already behind the cluster token, and it lists namespace names the group already holds. The release route is owner-only.
- **The member-to-directory hop.** Run it on a trusted network or with TLS.
- **Observability.** The member's `Status` gains `pending_tier_deletes`. The directory's group view shows pending rows per member.
- **Deletes only on record.** I-1 is the line. Review this RFC against it first.

## 9. Test plan

- **Directory unit tests (Postgres 16):** a skipped member gets a row in the unpin transaction; confirming clears it; promote is refused while a row exists; pin is refused while a row exists; release removes rows only.
- **Member unit tests:** `applySettings` deletes listed namespaces and returns their ids; bootstrap skips a listed namespace; the generation discards an install that raced a delete; the tier list survives a restart and drains.
- **kind drill (`make smoke-pending-delete-kind`), 3 members:**
  1. Stop `m3`.
  2. Delete a namespace. The answer is 200 with `m3: pending`.
  3. Start `m3`. Its local copy and its S3 prefix objects are gone within one heartbeat.
  4. Before `m3` confirms, `promote m3` is refused. After it confirms, it's allowed.
  5. Re-pinning the name is refused until `m3` confirms.
  6. Second run: promote `m3` with the guard turned off in the test build. The follower guard alone still stops the reinstall.
- **Mutations to kill:** drop the row insert; confirm before deleting; drop each of the three guards; drop I-8 (a row for a pinned namespace must be left out); drop I-9 (26 entries must apply none); skip the signature check; release without retiring the instance.

The drill runs only on a local kind cluster.

## 10. Delivery

Sized L. Four PRs, each reviewable on its own, in this order:

1. **Members understand the list.** Verify and apply `deleted` under the cap, send `deletes_applied`, the install guard, and the signing helpers in `pkg/ticket`. Ships with nothing listed yet, so it is inert.
2. **The directory writes and serves rows.** Promotion and re-pin guards with the quarantine, the release route, and signing with `expires_at`. With an open data plane (no ticket key; dev rigs only, since SR-43 refuses it in production) the directory has nothing to sign with, so it **writes no pending rows at all** and skips a dead member as today. Rows it couldn't sign would never clear, and I-4/I-6 would then wedge promotion and re-pinning. The kind drill runs with tickets on. PR 2 also sets `HeartbeatAck.DirectoryUnix` on every ack, and builds the signed bytes exactly as `pkg/ticket/pendingdelete.go` pins them, signing with the settings route's `{id}`. Deploy after every member runs PR 1 (I-7).
3. **The engine side.** The tier retry list, and the delete generation that discards a bootstrap install or disk-cache fill that raced a delete (C3 step 9). Both live in `pkg/engine` and are reviewed together.
4. **The kind drill and the ledger row.** SR-48 moves to "Closed by PR" and is released with the next tag.

## 11. Consequences

- A delete with a member down now finishes, later and on its own, instead of never.
- A name can be blocked from re-use for as long as a member stays down. The 409 says which member, and the release route ends it.
- Promotion can be refused for about one heartbeat after a member returns.

## 12. Open questions

Both settled in the security review:
1. **The answer when members are pending:** 200, with `"complete": false` and the pending member ids, so a caller can tell. Existing clients are unchanged.
2. **Delivery:** to every member of the group. It covers the bootstrap race, and I-8 keeps it safe.

## 13. Future work

- A decommission step that sweeps a removed member's whole S3 prefix, `statefs/{group}/{instance}/`.
- Option C, when the feed gains an operation log.
