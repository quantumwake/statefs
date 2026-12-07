# RFC-0006 — ReplicaFeed gRPC protocol (wire contract)


> **As-built (2026-07-27):** the service also carries `Namespaces` (discovery digest), `SnapshotManifest` and `FetchBlock` (P10 bootstrap-from-blocks) beyond the RPCs specified below.
- **Status:** Adopted with deviations — shipped in v0.2.0 (2026-06-29; promoted
  from `proposals/replicafeed-grpc-protocol` to the RFC series 2026-08-01); the
  P3 phase doc + checked-in proto are authoritative over this spec
- **Defines the transport for:** [replica-feed-protocol](RFC-0004-replica-feed-protocol.md)
  (semantics), governed by [replication-modes-and-quorum](RFC-0005-replication-modes-and-quorum.md)
  (durability/quorum/fencing) and [RFC-0003](RFC-0003-rejoin-reconciliation-and-merge.md)
  (rejoin/fork). Platform: [RFC-0002](RFC-0002-queryable-log-platform.md).
- **Implements:** Phase 3 (replication lib) + the gRPC seam — **shipped** in
  statefs **v0.2.0** as `pkg/replication` (+ `replicafeedpb`), now the
  `replication/` module (`replication/replicafeedpb/`).

> This is the **wire contract**: the gRPC service, messages, connection state machine,
> and the sequence of the ship→apply→seal→mark→truncate loop. The *why* lives in the
> parent docs; this pins the *how* on the wire.

> ⚠️ **v1 as-built deviates (P3, 2026-07-03+)** — authoritative for the implementation
> is the [P3 phase doc](../../phases/P3-replication-lib.md) (decisions P3-D1..D8 + current
> diagrams) and the checked-in proto (`replication/replicafeedpb/replicafeed.proto`):
> **namespace-scoped** streams (not per-node_id) · single absolute **int64 positions**
> (not `(segment_id, seq)`) · **AppendBatch** of WAL-TLV payloads (not per-record
> entries; adaptive batches, single cap MaxBatch=4096) · a **`Namespaces` digest RPC**
> added for discovery (the FollowAll supervisor opens streams only where the
> primary's head exceeds the follower's own) · `COMPACT` is **P9**, not v1 ·
> marks = client-stream with `written` anchoring the floor. This doc remains the
> target-state contract (multiplexing, ops-log entries).

---

## 1. Scope & design considerations

The **leader** ships an ordered WAL stream per `node_id` (shard) to **followers**;
followers report progress marks. Everything else is derived from these decisions:

- **Pull, server-streamed.** A follower *opens* a subscription from a resume offset; the
  leader server-streams entries. Pull ⇒ the follower paces consumption (natural
  backpressure via gRPC flow control); a partitioned leader is simply unreachable (no
  buffering ambiguity).
- **Resumable, at-least-once.** On disconnect the follower reconnects and resumes from
  its last offset. Re-delivery is possible ⇒ **idempotent apply** (dedup key) is
  mandatory (§ AppendRecord).
- **Ordered, offset-addressed.** One ordered stream per `node_id`; every entry carries a
  global `Offset = (segment_id, seq)`, comparable lexicographically. `ROTATE` markers are
  **inline** in the stream (so a lagging follower seals identical blocks at identical
  points — RFC block-identity-by-row-range).
- **Fenced by term.** Every entry and every request carries the leadership **term**
  (epoch). A follower rejects a stream from a stale term; the leader rejects a subscribe/
  mark from a superseded term and tells the caller the `current_term` so it re-resolves.
- **Marks flow back, group-internal.** Followers stream `heard` (memory, frequent) and
  `written` (durable, per rotation) marks to the leader; `min(written)` drives WAL
  truncation. Only a coarse summary goes to the cluster (directory).
- **(Re)join negotiates a fork point.** On connect the follower and leader agree the last
  common `(term, offset)`; the follower truncates its divergent suffix (DISCARD, RFC-0003
  default) or bootstraps if it has fallen behind the leader's retained WAL.
- **Auth.** Node-to-node, internal: **mTLS** (or a cluster-issued service token) + the
  leader authorizes the `node_id` it is asked to serve. Not on the public ingress.
- **Liveness.** Empty-tail `Heartbeat` entries keep the stream warm and let the follower
  distinguish "caught up, idle" from "stalled."
- **One stream per node_id.** A node backing several shards opens one Subscribe stream per
  `node_id` (matches per-`node_id` granularity; bounded fan-out).

---

## 2. The contract (C4 — service & messages)

```proto
syntax = "proto3";
package statefs.replicafeed.v1;

// ReplicaFeed: leader ships an ordered WAL stream per node_id; followers report marks.
service ReplicaFeed {
  // (Re)join: negotiate the fork point before streaming.
  rpc Handshake (HandshakeRequest) returns (HandshakeResponse);

  // Follower subscribes from a resume offset; leader server-streams ordered entries.
  rpc Subscribe (SubscribeRequest) returns (stream FeedEntry);

  // Follower continuously reports progress marks; drives the truncation floor.
  rpc ReportMarks (stream MarkReport) returns (MarkAck);
}

// Global position within a node_id's log; order = (segment_id, seq) lexicographic.
message Offset { uint64 segment_id = 1; uint64 seq = 2; }

message HandshakeRequest {
  string node_id       = 1;
  string follower_id   = 2;   // instance id
  uint64 follower_term = 3;   // last term the follower knows
  Offset follower_head = 4;   // follower's last local offset
}
message HandshakeResponse {
  uint64 leader_term    = 1;
  Offset fork_point     = 2;   // last common (term,offset); follower truncates suffix > fork_point
  bool   needs_bootstrap = 3;  // fork_point older than leader's retained WAL start → bootstrap first
}

message SubscribeRequest {
  string node_id     = 1;
  string follower_id = 2;
  uint64 term        = 3;      // stale term → FAILED_PRECONDITION + current_term
  Offset from        = 4;      // resume point (exclusive)
}

message FeedEntry {
  uint64 term   = 1;           // stamps every entry (fencing)
  Offset offset = 2;
  oneof kind {
    AppendRecord append  = 3;
    RotateMarker rotate  = 4;
    CompactOp    compact = 6;  // log-ordered compaction → identical LIVE block set on every node
    Heartbeat    beat    = 5;
  }
}
// CompactOp replicates the compaction DECISION so every node applies the same
// merge at the same applied offset → identical live block set (required for direct
// cross-node Parquet reads). Merged block id/key is deterministic from [row_start,row_end].
message CompactOp {
  string namespace  = 1;
  int64  row_start  = 2;   // merged block's deterministic range (its id/key derives from this)
  int64  row_end    = 3;
  repeated string tombstone = 4; // block ids/keys retired by this merge
}
message AppendRecord {
  string namespace = 1;        // state_id within the shard
  bytes  dedup_key = 2;        // idempotency: offset-derived v1; op-id/content-hash later (pluggable)
  int64  row_start = 3;        // deterministic row range (block identity by range)
  int64  row_end   = 4;
  bytes  payload   = 5;        // encoded engine record batch
}
message RotateMarker { string namespace = 1; Offset at = 2; } // seal ≤ at into a block
message Heartbeat    { int64 unix_nanos = 1; }

message MarkReport {
  string node_id     = 1;
  string follower_id = 2;
  uint64 term        = 3;
  Offset heard       = 4;      // applied in memory (frequent)
  Offset written     = 5;      // durable / sealed (per rotation) — anchors the floor
  bool   healthy     = 6;
}
message MarkAck { bool ok = 1; uint64 current_term = 2; } // current_term lets a stale follower learn it's superseded
```

**Error contract:** stale `term` → `FAILED_PRECONDITION` carrying `current_term`;
`from` older than retained WAL → `Subscribe` fails `OUT_OF_RANGE` → follower must
`Handshake` again → `needs_bootstrap`; leader not serving this `node_id` →
`FAILED_PRECONDITION` (re-resolve via the cluster).

---

## 3. Transport view (C2)

```mermaid
flowchart TB
  client["client / writer"]
  dir["cluster / directory<br/>(resolve node_id + current leader)"]
  subgraph leadN["LEADER node"]
    L["ReplicaFeed server<br/>+ statefs engine"]
  end
  subgraph follN["FOLLOWER node"]
    F["ReplicaFeed client<br/>+ statefs engine"]
  end

  client -->|"1 resolve"| dir
  dir -->|"leader base_url + term"| client
  client -->|"2 write (append) → leader"| L
  F -->|"Handshake (fork point)"| L
  F -->|"Subscribe(from) ⟵ stream FeedEntry"| L
  F -->|"ReportMarks (heard / written) →"| L
  L -.->|"coarse lag summary"| dir
```

---

## 4. Component view (C3 — inside each node)

```mermaid
flowchart LR
  subgraph leader["LEADER node — ReplicaFeed server side"]
    wal["WAL (pkg/wal)<br/>global offset reader"]
    sess["per-follower session<br/>(Subscribe stream)"]
    marks["MarkStore<br/>(heard/written per follower)"]
    trunc["TruncationController<br/>min(written) → WAL retain"]
    wal --> sess
    marks --> trunc
    trunc --> wal
  end
  subgraph follower["FOLLOWER node — ReplicaFeed client side"]
    fc["FeedClient<br/>(Subscribe + resume)"]
    apply["ApplyLoop<br/>dedup → engine.Append"]
    seal["Sealer<br/>on ROTATE → block"]
    rep["MarkReporter<br/>heard + written"]
    ofs["OffsetStore<br/>durable last-written"]
    fc --> apply --> seal --> ofs
    apply --> rep
    seal --> rep
  end
  sess -->|"stream FeedEntry"| fc
  rep -->|"ReportMarks"| marks
```

---

## 5. Follower connection lifecycle (state)

```mermaid
stateDiagram-v2
  [*] --> DISCONNECTED
  DISCONNECTED --> HANDSHAKE: resolve leader + Handshake
  HANDSHAKE --> BOOTSTRAP: needs_bootstrap (behind retained WAL)
  HANDSHAKE --> STREAMING: fork_point ok (truncate divergent suffix)
  BOOTSTRAP --> STREAMING: snapshot loaded → resume at snapshot offset
  STREAMING --> CATCHING_UP: behind head
  CATCHING_UP --> IN_SYNC: heard ≥ head − lag_bound
  IN_SYNC --> CATCHING_UP: fell behind
  STREAMING --> DISCONNECTED: stream error → reconnect (resume from offset)
  IN_SYNC --> FENCED: stale term (superseded)
  CATCHING_UP --> FENCED: stale term (superseded)
  FENCED --> DISCONNECTED: re-resolve new leader
  IN_SYNC --> [*]: drained / evicted
```

---

## 6. Steady-state loop (sequence)

```mermaid
sequenceDiagram
  autonumber
  participant F as Follower
  participant L as Leader (ReplicaFeed)
  F->>L: Handshake(node_id, follower_head, term)
  L-->>F: fork_point, leader_term, needs_bootstrap=false
  F->>F: truncate divergent suffix > fork_point
  F->>L: Subscribe(from = fork_point, term)
  loop stream
    L-->>F: FeedEntry(append @offset, term)
    F->>F: dedup(dedup_key) → engine.Append (in memory = "heard")
    L-->>F: FeedEntry(ROTATE @N)
    F->>F: seal block ≤ N (durable = "written")
    F->>L: ReportMarks(heard, written)
    L->>L: floor = min(written over followers) → truncate WAL
    L-->>F: FeedEntry(Heartbeat)  %% when idle
  end
```

## 7. Reconnect & fence (sequence)

```mermaid
sequenceDiagram
  autonumber
  participant F as Follower
  participant L1 as old leader (term t)
  participant L2 as new leader (term t+1)
  F--xL1: stream breaks (leader down / partitioned)
  F->>F: reconnect w/ backoff; re-resolve leader via cluster
  F->>L2: Handshake(follower_head, term=t)
  L2-->>F: leader_term=t+1, fork_point (last common), [needs_bootstrap?]
  F->>F: truncate suffix > fork_point
  F->>L2: Subscribe(from=fork_point, term=t+1)
  Note over F,L2: entries now stamped term t+1; any late L1 entry (term t) is rejected
```

---

## 8. Open questions

1. **Payload encoding** — reuse the statefs engine record batch format on the wire, or a
   dedicated proto row encoding? (Prefer engine format to avoid re-encode.)
2. **Marks channel** — client-stream `ReportMarks` (as above) vs piggyback marks on the
   Subscribe stream's return path (bidi). Bidi halves connections but couples the two.
3. **Bootstrap transport** — snapshot fetch over a separate RPC vs out-of-band (S3, when
   the cold tier lands). v1 (local disk) = full replay from genesis, no bootstrap RPC.
4. **Auth substrate** — mTLS vs cluster-issued service token; where the node_id
   authorization is checked.
5. **Multi-shard multiplexing** — one Subscribe per `node_id` (simple) vs one multiplexed
   stream per peer carrying many `node_id`s (fewer connections, more framing).
