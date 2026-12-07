package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/quantumwake/statefs/pkg/types"
)

// ErrBelowWatermark is returned by a ReplicaCursor whose position sits below the
// namespace's unsealed watermark: those rows have been sealed into Parquet blocks
// and (absent a retention slot — seam 2a.2) their WAL removed, so they can no
// longer be streamed as append records. The caller must bootstrap from blocks + a
// manifest snapshot and re-open the cursor at the bootstrap position.
var ErrBelowWatermark = errors.New("statefs: replica cursor position below unsealed watermark (bootstrap required)")

// ReplicaCursor streams a namespace's ordered append log from a global row
// position, following the growing tail — the read side of the ReplicaFeed
// protocol (seam 2a.1).
//
// It is the SINGLE, uniform path for both catch-up (a far-behind or restarted
// replica) and steady-state tailing (a healthy replica sitting at the head):
// Next returns whatever rows are available from the current position and advances
// it; at the head it returns (nil, nil) so the caller waits and calls again. Rows
// come from the unsealed segments (pending + active) via the RCU view, so a cursor
// reflects rotations and live appends with no re-open — reading the active
// segment's memtable (or an evicted frozen segment's WAL via pread), which makes
// it MemtableMode-agnostic.
//
// v1 is APPEND-ONLY: it streams rows. ROTATE/COMPACT control ops (the "ops log",
// seam 2g) are a later addition for cross-node block-set consistency; in v1
// replicas rotate/compact locally, so the cursor carries rows alone.
//
// Concurrency: many cursors over one namespace are safe — each holds its own
// position and reads via pread / the segment RLock (no shared file offset); the
// view is loaded lock-free (RCU) on each call.
type ReplicaCursor struct {
	e   *Engine
	ns  string
	pos int64 // next global row to return
}

// OpenReplicaCursor returns a cursor over namespace's append log starting at the
// global row position fromPosition (0 = from the start of what is still retained).
func (e *Engine) OpenReplicaCursor(namespace string, fromPosition int64) *ReplicaCursor {
	if fromPosition < 0 {
		fromPosition = 0
	}
	return &ReplicaCursor{e: e, ns: namespace, pos: fromPosition}
}

// Position is the global row the cursor will read next.
func (c *ReplicaCursor) Position() int64 { return c.pos }

// Head returns the namespace's current logical head — the next position to be
// assigned (sealed rows + unsealed tail); 0 for an empty/unknown namespace.
// Replication uses it for the handshake ("how far does the leader go?") and for
// promotion ("flush, then lead from here").
func (e *Engine) Head(ctx context.Context, namespace string) (int64, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return 0, err
	}

	return e.logicalRowCount(ctx, namespace)
}

// Next returns up to maxN append records from the cursor's position, advancing it
// by however many are returned:
//
//   - (records, nil), len>0  — rows were available.
//   - (nil, nil)             — caught up to the tail head; the caller should wait
//     for more appends and call Next again (the uniform catch-up==tail signal).
//   - (nil, ErrBelowWatermark) — the position was sealed away; bootstrap required.
//
// One call returns rows from at most one segment (it stops at a segment boundary);
// the next call continues into the following segment, so repeated calls cross
// rotations seamlessly.
func (c *ReplicaCursor) Next(maxN int64) ([]types.Record, error) {
	if maxN <= 0 {
		return nil, fmt.Errorf("statefs: replica cursor Next maxN must be > 0, got %d", maxN)
	}
	v := c.e.loadView(c.ns)
	if v == nil {
		// No unsealed tail. That means ONE of two very different things:
		// the namespace is empty (nothing to stream — wait), or its entire
		// history is sealed into blocks with the WAL gone (e.g. after a
		// restart once the floor passed) — in which case the caller MUST
		// bootstrap, and answering "caught up" would stall the follower
		// silently forever. The logical head tells the two apart.
		return nil, c.sealedOnlyAnswer()
	}
	total, ok := v.totalRows()
	if !ok {
		return nil, c.sealedOnlyAnswer() // view without segments: same fork in the road
	}
	if c.pos >= total {
		return nil, nil // caught up to the head; caller waits for more
	}
	if c.pos < v.watermark() {
		// Below the watermark the rows are sealed into blocks — but with a
		// replication slot active (seam 2a.2) the sealed segment's WAL file is
		// RETAINED until the replication floor passes it, so stream from there.
		if h, ok := c.e.nsHandleFor(c.ns, false); ok {
			if r := h.retainedFor(c.pos); r != nil {
				recs, live, err := r.readRange(c.pos, maxN)
				if err != nil {
					return nil, fmt.Errorf("statefs: replica cursor retained read ns=%q pos=%d: %w", c.ns, c.pos, err)
				}
				if live && len(recs) > 0 {
					c.pos += int64(len(recs))
					return recs, nil
				}
				// dropped mid-read (floor passed it) → fall through to bootstrap.
			}
		}
		return nil, ErrBelowWatermark // sealed + WAL gone below here; bootstrap
	}
	seg := v.segmentFor(c.pos)
	if seg == nil {
		// In range but momentarily unowned (a rotation/retire raced the view load).
		// Treat as "nothing right now"; the caller retries.
		return nil, nil
	}
	recs, err := seg.readRange(c.pos, maxN)
	if err != nil {
		return nil, fmt.Errorf("statefs: replica cursor read ns=%q pos=%d: %w", c.ns, c.pos, err)
	}
	c.pos += int64(len(recs))
	return recs, nil
}

// sealedOnlyAnswer answers Next when the namespace has NO unsealed tail:
// nil ("wait") only when the position is truly at/past the logical head;
// ErrBelowWatermark when sealed history exists past the position — those
// rows live in blocks only and can never be streamed, so the follower must
// bootstrap. Without this check a fully-sealed namespace reads as "caught
// up" and the follower stalls silently at zero.
func (c *ReplicaCursor) sealedOnlyAnswer() error {
	head, err := c.e.logicalRowCount(context.Background(), c.ns)
	if err == nil && c.pos < head {
		return ErrBelowWatermark
	}

	return nil
}
