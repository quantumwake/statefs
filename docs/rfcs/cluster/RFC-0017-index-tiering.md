# RFC-0017 — Tiering index files to S3

- **Status:** DRAFT, INCOMPLETE 2026-09-11. Recorded as an RFC so it is
  not forgotten. Sections 1 to 3
  are the position; section 4 lists what is still to be decided, and it
  is decided once [RFC-0016](RFC-0016-vector-search.md) §6 A exists, so
  that the files this RFC tiers exist first.
- **Relation:** [RFC-0016](RFC-0016-vector-search.md) (the files),
  [P15](../../phases/P15-indexing.md) (the index lifecycle), the S3 tier
  and disk cache in `pkg/tier` and `pkg/diskcache` (the mechanism,
  unchanged), P10 bootstrap.

## 1. What it buys

Not durability. Every index is a cache of the rows and rebuilds from the
blocks already in S3 plus the WAL tail. It buys:

- **Time to ready** after a node loss for the large namespaces (summary
  and graph namespaces, RFC-0016 §1.1). A rebuild there reads every block
  back, retrains the codebook, and rewrites every sidecar: minutes to
  hours. A restore from tiered files is a download and a tail replay.
- **Local disk.** With sidecars and the store tiered and evictable, an
  idle namespace's footprint on the member is zero. This is what finishes
  the million-namespaces story that idle-namespace unload starts.

## 2. What tiers, and how

| File | Mutability | Tier as |
|---|---|---|
| vector sidecar, one per sealed block | immutable, keyed by position range, unchanged by compaction | exactly like a block: same tier layer, same disk cache, same path family, uploaded when its block is |
| codebook per epoch (RFC-0016 §4 B) | immutable per epoch | one small file per epoch |
| Pebble store (`_store`) | Pebble manages its files; tiering them one by one fights it | a **Pebble checkpoint**, a consistent snapshot directory, uploaded as a unit at an interval or an epoch; restore is the checkpoint plus replay from its markers. Worth it only for large namespaces; a session's store rebuilds from blocks in milliseconds |
| `_definitions.json` | rewritten on PATCH | with the checkpoint, or re-fanned by the directory |

## 3. Invariants

- **Never ahead of the blocks.** An index file uploads only after the
  block it covers is in S3. An index in S3 that describes rows S3 does
  not hold would be a lie a restore could believe.
- **Restore is adopt, reconcile, replay.** Adopt whatever tiered index
  files exist; cut anything past the data's head with the reconcile the
  engine already does on open (`maintainerFor`, `pkg/engine/index.go`);
  replay the tail through the tap.
- **Rebuild stays the fallback.** A missing or corrupt tiered index is
  never fatal; it costs a rebuild.
- **Replication is unchanged.** Members still build their own indexes
  from the WAL. Tiering is for durability of effort and disk footprint,
  not for moving index bytes between members.

## 4. Still to decide (what makes this RFC incomplete)

- When a sidecar uploads: with its block (simplest, one more file in the
  same step) or on a separate schedule.
- Checkpoint cadence and retention for the store, and whether sessions
  are checkpointed at all (proposed: no).
- Eviction: whether index files join the disk cache's eviction as blocks
  do, and how a namespace's index files are pulled back on load (prefetch
  the sidecars a search will scan, or fetch on first touch).
- Bootstrap (P10): whether a joining member fetches tiered index files or
  rebuilds; proposed: fetch for large namespaces, rebuild for sessions.

Nothing built so far blocks this: index paths are already tier-relative
under the namespace, like blocks.
