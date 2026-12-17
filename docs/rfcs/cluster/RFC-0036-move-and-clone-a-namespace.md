# RFC-0036 — Move or clone a namespace to another node group

- **Decision:** Draft 2026-12-17. Nothing is built.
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

## 4. The main risk: a late write to the old group

After a move, a program can still have the address of the old group. If the old group accepts its rows, they are in a copy that nobody reads. They are lost without an error.

The cordon is not enough: a member that starts again gets its cordons from the directory, and the directory no longer lists this namespace for the old group.

**Rule.** The directory writes the owner group in each ticket. A member refuses a ticket that names another group: `421`, code `wrong_group`. The member needs no list of moved namespaces, so a restart changes nothing.

A ticket from before the switch names the old group. So during a move the directory makes no write tickets for this namespace, and the switch waits until all earlier ones have ended. The copy runs during this wait.

```mermaid
sequenceDiagram
  participant W as a writer
  participant D as directory
  participant A as group a (old)
  participant B as group b (new)
  Note over D,A: 10:00 writes stop, no new write tickets
  B->>A: copy the files
  Note over D: 10:05 the last old ticket has ended
  D->>D: b is now the owner
  W->>D: ticket, please
  D-->>W: ticket for group b
  W->>A: write (old address)
  A-->>W: 421 wrong_group
  W->>D: who owns it?
  W->>B: write
```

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
| Directory, ticket | a new field `group`. No write ticket while the namespace moves |
| Member, ticket check | refuses a ticket that names another group |
| Member, `POST /admin/transfer/prepare/{ns}` | waits for running writes, writes the newest rows to files, answers the last row |
| Member, `POST /admin/transfer/import/{ns}` | copies the files, and continues after a break |
| Go client | on `wrong_group`: forget the address, ask the directory, try once more |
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
- **`switching` is one transaction.** It sets the new owner only if the namespace is still in the old group and still stopped.
- **A clone gets new IDs for its files**, because a file ID can be in a member only one time (`pkg/manifest/sqlite.go`).

### 5.4 The check before the start

The transfer is refused, with the reason, when:

- the namespace is in the trash, or already has a transfer
- the new group does not exist, is cordoned, or has no leader
- a member of the new group has less free space than the namespace needs, plus 20%
- the new group still has an old copy of this namespace
- the members do not use tickets (§4 depends on them), or a member of either group is older than this feature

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
| Writes stop for the whole move | at least one ticket lifetime (5 minutes by default), and longer for a large namespace |
| A live tail or socket ends at the switch | the client connects again and continues from its position |
| Programs with an older client | they get an error after the move. They keep an address for 5 minutes at most (`routeCacheFor`), but a program that holds one open writer must be started again |
| Searches through an index | slower or incomplete in the new group until the index is built |
| The old copy | uses disk until an operator deletes it. statefs never deletes it by itself |
| One installation only | not between two statefs installations |
| One transfer at a time | others wait |
| A clone is not a mirror | rows that are written after the start are not in it |

## 7. Tests that must pass

1. Move with 1 million rows, with files in S3 and rows that are only in the log: the same rows, positions, `_by` and times.
2. Stop the leader of the old group, the leader of the new group, and the directory, each in the middle of a copy: the transfer continues or fails cleanly, and no row is lost.
3. A writer that never stops trying, with the old address: after the move, each row that it got a success for is in the new group.
4. Start the old group again after a move: it still refuses the namespace.
5. Clone while a writer runs: the clone has the rows up to the noted position and no others.
6. A full disk in the new group: the move fails, and the source works as before.

## 8. Alternatives

| Alternative | Result | Why |
|---|---|---|
| Copy while writes continue, stop writes only for the last rows | later | shorter stop, but more states to test. The parts of this RFC are the same, so it can be added |
| Each old member keeps a list of moved namespaces | rejected | a member that was down during the move does not have the list |
| Copy row by row through the client | rejected | the writer of each row is lost, and it is slow |
| `repin` and then copy | rejected | the new owner is empty while the copy runs |

## 9. Build order

1. The group in the ticket: first the member check and the client, then the directory.
2. Prepare and import on the member.
3. The transfer record, the worker and the checks in the directory. Move, then clone.
4. The operator console.
5. "Delete the old copy", as its own action with its own confirmation.

Each step is a pull request. Step 1 must be live on all members before step 3 can start a transfer.
