# RFC-0036 — Move or clone a namespace to another node group

- **Decision:** Draft 2026-12-16. Steps 1–4 of §9 are built (move); step 5 is not. Step 1 is the group in the ticket. Step 2 is prepare and import on the member; it is for a move only, and the clone import is not built. Step 3 is the transfer record, the worker, the checks and the refusals in the directory, for a move only; clone is not built. See the gaps in §9.
- **Reviewed** 2026-12-16 against the code. The review found the two risks in §4.2 and §4.3.
- **Series:** cluster
- **Parent:** [RFC-0001](RFC-0001-replication-and-write-ordering.md) (groups, pins, the order of writes)
- **Related:** [RFC-0029](RFC-0029-a-delete-that-finishes.md) (pending deletes), [RFC-0035](RFC-0035-allowed-kinds.md) (the last field that was added to the ticket)
- **Verified against `main` at `33f607b`.**

## Summary

**Problem.** A namespace stays in the node group where it was made. When a group is full, or too busy, an operator cannot give a namespace to another group. The route `repin` changes the owner and copies no data.

**Proposal.** Two actions for an operator:

| | Move | Clone |
|---|---|---|
| Result | the same namespace, in another group | a second namespace with a new name |
| Copies | everything, to the last row | everything up to the last row at the start |
| Writes to the source | **stopped from the start to the end** | never stopped |
| Reads from the source | work until the switch | never stopped |
| Positions, writers and times of the rows | the same | the same |

This is the simple version. It is for a namespace that nobody needs to write to for some minutes. A move that keeps writes open is not in this RFC (§8).

## 1. The idea in one picture (C0)

```mermaid
flowchart LR
  subgraph Move
    direction LR
    A1["1. Stop writes"] --> A2["2. Copy all files"] --> A3["3. Compare"] --> A4["4. Switch the owner<br/>and allow writes"]
  end
  subgraph Clone
    direction LR
    B1["1. Note the last row"] --> B2["2. Copy the files<br/>up to it"] --> B3["3. Compare"] --> B4["4. Open the copy<br/>with its new name"]
  end
```

## 2. Example

Group `a` has little disk space left. The namespace `orders-2025` has 40 million rows, and its nightly job is finished.

1. The operator selects `orders-2025`, **Move to another group**, and group `b`. The console shows the size, the free space in `b`, and that writes stop.
2. The operator confirms. Writes get "this namespace is being moved". Reads work.
3. Group `b` copies the files. The console shows the progress.
4. The copy has the same number of rows, and each member of `b` has it. The directory makes `b` the owner, and writes work again.
5. The old copy stays in `a` until the operator deletes it.

## 3. What exists (found in the code)

- `Repin` (`cluster/pkg/postgres/postgres.go`) changes the group of a namespace in one transaction, and copies no data.
- A new member copies the files of its leader, with the same row positions (`node/bootstrap.go`, `pkg/engine/bootstrap.go`). Files in the S3 tier are included.
- The cordon stops writes to one namespace (`POST /api/v1/cluster/namespaces/{ns}/cordon`). The members keep it in memory.
- The newest rows are in the write-ahead log and not yet in files. `sealNamespaceOnClose` (`pkg/engine/wal_engine.go`) writes them to files when a member stops.
- `statefs clone` copies row by row through the client. The member then stamps the person who runs the clone as the writer of each row (`node/cmd/statefs-member/stamp.go`).
- A ticket names the namespace and not the group. It lives 5 minutes at most, unless the installation sets another time.

## 4. The risks

### 4.1 A late write to the old group

After a move, a program can still have the address of the old group. If the old group accepts its rows, they are in a copy that nobody reads. They are lost without an error.

The cordon is not enough: a member that starts again gets its cordons from the directory, and the directory no longer lists this namespace for the old group.

**Rule.** The directory writes the owner group in each ticket. A member refuses a ticket that names another group: `421`, code `wrong_group`. The member needs no list of moved namespaces, so a restart changes nothing.

The member checks the ticket before it checks the cordon. A member of the old group can still have the cordon of the move in its memory, and a client does not try again after "cordoned". With this order the client gets `wrong_group` and asks the directory.

A ticket from before the switch names the old group. So during a move the directory makes no write tickets for this namespace, and the switch waits until all earlier ones have ended: one ticket lifetime, plus the 30 seconds that a member accepts a ticket after its end (`ticket.DefaultSkew`), plus 30 seconds for clocks that differ. The copy runs during this wait.

```mermaid
sequenceDiagram
  participant W as a writer
  participant D as directory
  participant A as group a (old)
  participant B as group b (new)
  Note over D,A: 10:00 writes stop, no new write tickets
  B->>A: copy the files
  Note over D: 10:06 the last old ticket has ended
  D->>D: b is now the owner
  W->>D: ticket, please
  D-->>W: ticket for group b
  W->>A: write (old address)
  A-->>W: 421 wrong_group
  W->>D: who owns it?
  W->>B: write
```

### 4.2 The old copy must never come back

A move leaves the old files in the old group, and so does a move that fails in the new group. A delete removes the files only in the group that owns the namespace (`cluster/pkg/postgres/pendingdelete.go`), and the name is then free again. A member serves each namespace that it has on its disk to a valid ticket.

Without a rule, this could happen: organization X moves `orders` from `a` to `b`, and later deletes it. Organization Y makes a namespace with the same name, and the directory puts it in `a`. Y then reads the rows of X.

**Rule.** The directory keeps a record of each copy that is left in a group: namespace, group, reason, time.

- A delete of the namespace also deletes each recorded copy, with the same pending deletes as today (RFC-0029).
- The directory never puts a namespace in a group that has a recorded copy of that name.
- The record goes away only when each member of the group has answered that the files are gone.

### 4.3 Someone changes the namespace during a transfer

The cordon stops the writes, but the owner of a namespace can remove a cordon. A row could then arrive in the old group after the copy read its last row, and the move would lose it.

**Rule.** While a namespace has a transfer, the directory refuses these actions with `409 transfer_running`: to change the cordon, delete, restore, `repin`, and to move it to another organization. Each names the transfer, and an operator can cancel it. The switch also reads the last row of the old group again after the wait. If it is not the row that was copied, the transfer fails and nothing changes.

## 5. Design

### 5.1 Who talks to whom (C1, C2)

```mermaid
flowchart LR
  O([operator]) --> C["operator console"]
  C --> D["directory<br/>one record for each transfer"]
  D -- "prepare: write the newest rows to files" --> PA["leader of the old group"]
  D -- "import: copy these files" --> PB["leader of the new group"]
  PB -- "reads files" --> PA
  PB -- "as today" --> RB["other members<br/>of the new group"]
```

The leader of the new group pulls. It uses the two calls that a new member uses today, `SnapshotManifest` and `FetchBlock`.

### 5.2 The parts (C3)

| Part | Change |
|---|---|
| Directory, table `statefs_cluster_namespace_transfer` | one row for each transfer: kind, source, target, state, rows, error, times |
| Directory, transfer worker | takes one transfer at a time under a lease, so that a restart continues it |
| Directory, ticket | a new field `group` (built). No write ticket while the namespace moves |
| Directory, table `statefs_cluster_namespace_leftover` | one row for each copy that is left in a group (§4.2) |
| Directory, cordon, trash, restore, `repin`, change of organization | refused while a transfer runs (§4.3) |
| Member, ticket check | refuses a ticket that names another group, before it checks the cordon (built) |
| Member, `POST /admin/transfer/prepare/{ns}` (built, move) | stops new writes under the namespace lock, writes the newest rows to files, answers the head: the number of rows |
| Member, `POST /admin/transfer/import/{ns}` (built, move) | copies the files, and continues after a break |
| Go client, Python client, stream proxy | on `wrong_group`: forget the address and the ticket, ask the directory, try once more (built) |
| Operator console | "Move to another group" and "Clone", a check before the start, progress, history |

### 5.3 The states (C4)

```mermaid
stateDiagram-v2
  [*] --> checking
  checking --> copying: move stops writes first
  copying --> comparing
  comparing --> switching: the same rows on each live member of the new group
  switching --> done
  checking --> failed
  copying --> failed
  comparing --> failed
  failed --> copying: try again
  copying --> cancelled
  done --> [*]
```

- **Before `switching`, nothing changes for the namespace** except that writes are stopped. A failed or cancelled move puts the cordon back to what it was before.
- **`switching` is one transaction.** It sets the new owner only if the namespace is still in the old group, still stopped, and its last row there is the row that was copied. It also writes the record of the old copy (§4.2).
- **The marks on a member are in memory.** The cordon mark, the freeze on the source and the importing mark on the target are not saved. A member restart clears all three. The cordon comes back at the next settings pull; until then, the member can take writes for the namespace. The freeze and the importing mark do not come back. The freeze is not tied to the cordon: a settings pull that sets the cordon to false does not lift it. Only `POST /admin/transfer/release/{ns}` and a delete of the namespace lift the freeze and the importing mark. After a successful move, the old copy stays frozen (§4.2).
- **Compaction stays off for the namespace** on the source (frozen) and on the target (importing). A merge that already runs when prepare starts finishes before prepare answers, and each later pass checks the mark again behind the compaction gate. A merge makes new file IDs, and the import compares IDs and row ranges with the source, so a merge after the copy started would stop a retry.
- **Rule for the directory (step 3).** Before `switching`, it runs prepare again on the CURRENT source leader and requires the same head. After a change of leader on either side, it runs prepare and import again. A `409` after a restart and a compaction is a safe stop: the directory deletes the target copy and starts the transfer again.
- **A clone gets new IDs for its files**, because a file ID can be in a member only one time (`pkg/manifest/sqlite.go`).

### 5.4 The check before the start

The transfer is refused, with the reason, when:

- the namespace is in the trash, or already has a transfer
- the new group does not exist, is cordoned, or has no leader
- a member of the new group has less free space than the namespace needs, plus 20%
- the new group still has an old copy of this namespace
- the members do not use tickets (§4 depends on them), or a member of either group, or a running directory, is older than this feature: an older directory makes tickets with no group, and each member accepts those

### 5.5 What goes with it

| | Move | Clone |
|---|---|---|
| Owner, organization | the same | the same |
| Access of other accounts | the same | **not copied** |
| Allowed kinds, durability | the same | the same |
| Indexes | built again in the new group | built again |
| Links of a plugin, such as a Slack channel | the same, they use the ID | not copied |

### 5.6 Who can do it

Only the operator console, with its own credential, as for a move between organizations (`authorizeConsole`). An administrator of an organization cannot: groups belong to the installation.

`POST /api/v1/cluster/state/{id}/repin` moves no data. It stays for recovery, and gets a required field `without_data: true`.

## 6. Limits of this version

| Limit | What it means |
|---|---|
| Writes stop for the whole move | at least one ticket lifetime and one minute (6 minutes by default), and longer for a large namespace |
| Readers of the old group are late | a read ticket from before the switch works in the old group until it ends: 5 minutes, and the 30 seconds of §4.1. Its reader sees the old last row, and a live tail is silent. Then the client connects again, gets the new group and continues from its position. No row is lost or repeated |
| Programs with an older client | they get an error after the move. A Go program with a cache keeps an address for 5 minutes at most (`routeCacheFor`). An older Python client, and a program that holds one open writer, must be started again |
| Searches through an index | slower or incomplete in the new group until the index is built |
| The old copy | uses disk until an operator deletes it. statefs deletes it by itself only when the namespace is deleted (§4.2) |
| One installation only | not between two statefs installations |
| One transfer at a time | others wait |
| A clone is not a mirror | rows that are written after the start are not in it |
| Marks are in memory | a member restart clears the cordon mark (until the first pull), the freeze and the importing mark. The directory must run prepare again before `switching` (§5.3). A `409` after a restart and a compaction means: delete the target copy and start again |

## 7. Tests that must pass

1. Move with 1 million rows, with files in S3 and rows that are only in the log: the same rows, positions, `_by` and times.
2. Stop the leader of the old group, the leader of the new group, and the directory, each in the middle of a copy: the transfer continues or fails cleanly, and no row is lost.
3. A writer that never stops trying, with the old address: after the move, each row that it got a success for is in the new group.
4. Start the old group again after a move: it still refuses the namespace.
5. Clone while a writer runs: the clone has the rows up to the noted position and no others.
6. A full disk in the new group: the move fails, and the source works as before.
7. Move a namespace, delete it, and make one with the same name in another organization: the new one is empty, in each group. The same after a move that failed.
8. Remove the cordon, delete, and `repin` during a move: each is refused, and no row is lost.

## 8. Alternatives

| Alternative | Result | Why |
|---|---|---|
| Copy while writes continue, stop writes only for the last rows | later | shorter stop, but more states to test. The parts of this RFC are the same, so it can be added |
| Each old member keeps a list of moved namespaces | rejected | a member that was down during the move does not have the list |
| Copy row by row through the client | rejected | the writer of each row is lost, and it is slow |
| `repin` and then copy | rejected | the new owner is empty while the copy runs |

## 9. Build order

1. The group in the ticket: first the member check and the clients, then the directory. **Built.**
2. Prepare, import and release on the member. **Built for a move.** The clone import is not built. The release route `POST /admin/transfer/release/{ns}` lifts the freeze and the importing mark; the directory calls it when a transfer is cancelled or fails.
3. The transfer record, the worker and the checks in the directory. **Built for a move**; clone is not built. Parts: table `statefs_cluster_namespace_transfer` and `statefs_cluster_namespace_leftover`; the routes `POST/GET /api/v1/cluster/namespaces/{ns}/transfers`, `GET /api/v1/cluster/transfers/{id}` and `POST .../cancel` (operator console credential only; `dry_run` defaults to true); the worker (`cluster/pkg/api/transferworker.go`) under a lease on the row; the refusals of §4.3 (cordon, uncordon, delete, restore, `repin`, change of organization); no write ticket while a transfer runs (`423 namespace_moving`); `repin` needs `without_data: true`. Gaps in this step, plainly:
   - **The compare is on row counts.** Each live member of the target group must report `written == head` for the namespace in its heartbeat (the directory's per-namespace member state). It does not compare row content. The import checks block ids and row ranges against the source (step 2). A member that reports nothing is waited for (30 minutes by default), then the transfer fails. A namespace with 0 rows has nothing to compare. A dead member is not asked. The compare reads the per-namespace rows of the target members without the pin join (`Store.TargetMembersOn`), because the pin is still the source group while the transfer runs.
   - **The size in the check can be unknown.** When the source leader has reported no size for the namespace, the check says so (`size_known: false`, a gap) and does not run the disk test.
   - **The check of versions is not built, for members and for directories.** Members do not report a version, so the check in §5.4 cannot see a member older than step 1. It also cannot see a running directory that is older than this feature (one that makes tickets with no group): a directory has no version in the shared database either. It checks only that this directory mints tickets. The answer lists the gap. Step 1 must be live on all members first (the last line of this section).
   - **The old copy is recorded, and nothing deletes it yet.** The leftover row is written at the switch (reason `moved`) and when a transfer fails after an import began (reason `failed_copy`), with the pin's incarnation (one value for each life of the name; a repin to another group starts a new one). Placement, `repin` and a new pin never put the name in a group that has a row for it. The check refuses a target with a `moved` row. A `failed_copy` row of the same life does not block: the import resumes a copy with the same history or refuses other data, and the switch deletes the row. One of another life blocks. Deleting the copy with the namespace and clearing the row after each member confirmed are step 5, and are not built. Until then the old copy uses its disk.
   - **A release that does not get through is owed.** It is retried with backoff until it works or the member's row is purged (a dead member is kept and called when it is back). A newer running transfer hides the debt; a newer done move hides only the debt of its source group (the old copy, frozen on purpose). Two limits: a member that is purged and then returns as the same process keeps its freeze (registration has no boot id; a restart clears it); and the sweep reads the debt and then calls, so a directory worker that pauses for minutes in the middle of a call, while another one runs a whole move of the same namespace from the same group, could unfreeze that move's old copy (a release names no transfer).
   - **The cancel is a mark.** The route marks the transfer; the worker ends it (release, cordon back). With no worker running, nothing ends it.
   - **The refusals are checked by the route, and by the switch.** A route reads "is there a transfer" and then acts; a transfer created between the two is caught by the switch, which refuses if the namespace left the old group, is not cordoned or is in the trash. The change of organization (RFC-0023) is refused inside its own transaction.
   - Clone is not built.
4. The operator console.
5. "Delete the old copy", as its own action with its own confirmation.

Each step is a pull request. Step 1 must be live on all members before step 3 can start a transfer.
