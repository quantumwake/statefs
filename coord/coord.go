// Package coord holds the replication-group coordination primitives that are
// shared by every host — statefs-node, the cluster directory, and (later) KRAP —
// WITHOUT dragging in the storage engine: marks, the floor calculation, and
// leadership terms.
//
// LEAF RULE (enforced by TestCoordImportsStdlibOnly): coord imports the standard
// library only. Never the engine (duckdb/CGO), never gRPC. Consumers that must
// stay lean (the cluster directory) import coord alone.
package coord

import "sync"

// Member identifies a replication-group member (an instance id).
type Member string

// Term is the leadership generation (epoch). It is bumped on every promotion;
// entries and requests stamped with an older term are rejected (fencing).
type Term uint64

// Position is an absolute global row index within one namespace's log
// (offset ≡ row number: 1 WAL record = 1 row). Aliased to int64 so it interops
// directly with the engine's row arithmetic.
type Position = int64

// Board tracks, for ONE namespace, each member's durably-WRITTEN mark and
// derives the replication floor = min(written over members) — the "everyone has
// it up to here" line that gates WAL retention pruning.
//
// Only WRITTEN (disk-ack) marks belong here. HEARD (in-memory) marks feed
// read-routing/liveness elsewhere and must never drive the floor (the erase
// rule: never delete what a crashing member still needs to re-hear).
//
// Monotonicity is enforced twice on purpose (belt + braces with the engine's
// SetReplicationFloor): per-member marks never regress, so the floor never
// regresses. A member that legitimately needs to restart BELOW its old mark has
// lost durable state — that is the bootstrap case, decided at handshake, not a
// board transition.
type Board struct {
	mu    sync.Mutex
	marks map[Member]Position
}

// NewBoard returns an empty board (no members → no floor).
func NewBoard() *Board { return &Board{marks: make(map[Member]Position)} }

// Report records m's durable mark. A first report REGISTERS the member (do this
// at handshake with the member's start position, BEFORE data flows, so the floor
// holds retention from there). Lower-than-recorded marks are ignored
// (per-member monotonic). Returns the current floor.
func (b *Board) Report(m Member, written Position) (floor Position, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if cur, exists := b.marks[m]; !exists || written > cur {
		b.marks[m] = written
	}
	return b.floorLocked()
}

// Evict removes a member (dead / too-slow) so the floor can advance past it.
// The evicted member must re-register via Report (typically after a bootstrap
// decision at handshake). Returns the new floor; ok=false if no members remain.
func (b *Board) Evict(m Member) (floor Position, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.marks, m)
	return b.floorLocked()
}

// Floor returns min(written) over members; ok=false if the board is empty.
func (b *Board) Floor() (Position, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.floorLocked()
}

// Mark returns m's recorded mark.
func (b *Board) Mark(m Member) (Position, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.marks[m]
	return p, ok
}

// Members returns the registered members (order unspecified).
func (b *Board) Members() []Member {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Member, 0, len(b.marks))
	for m := range b.marks {
		out = append(out, m)
	}
	return out
}

func (b *Board) floorLocked() (Position, bool) {
	if len(b.marks) == 0 {
		return 0, false
	}
	first := true
	var min Position
	for _, p := range b.marks {
		if first || p < min {
			min, first = p, false
		}
	}
	return min, true
}

// Marks is one member's replication progress for a namespace: the two-mark
// pair from the feed protocol. WRITTEN is the durable position (anchors
// floors, retention, and promotion choice); HEARD is observability only and
// never anchors anything (the erase rule). This is shared vocabulary — the
// node side reports it, the directory stores and reasons about it.
type Marks struct {
	Heard   Position `json:"heard"`
	Written Position `json:"written"`
}
