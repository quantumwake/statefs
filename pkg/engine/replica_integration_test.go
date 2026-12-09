package engine

import (
	"context"
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Integration churn test for the v1 replication seams (2a.1 + 2a.2 + 2d) working
// TOGETHER under concurrency:
//
//		generator ──appends──▶ PRIMARY engine ──ReplicaCursor──▶ replica goroutines
//		                          ▲     │ WAL rotate → seal → retain      │ AppendAt
//		                          │     └──────── retained files ─────────┘
//		                          └── SetReplicationFloor(min written over replicas)
//
//	  - A generator feeds the primary while two replica goroutines (waitgroup-
//	    managed) consume via ReplicaCursor → AppendAt into their own engines.
//	  - The floor is computed from each replica's WRITTEN (disk-ack) mark — the
//	    position confirmed by AppendAt's return at the replica's OWN durability
//	    setting (r1 fsync, r2 page/off) — never the HEARD (memory) mark, which is
//	    tracked but only observational (read-routing/liveness in the real system).
//	    (v1 simplification: an off-mode replica anchors the floor too; the
//	    durability-roster split is P7 hardening.)
//	  - Churn: r1 sleeps twice (5–10s bucket) and on wake REWINDS its cursor below
//	    its written mark (simulating redelivery after a lost memory tail) — dedup
//	    must absorb it. r2 sleeps once (10–20s bucket) and then RESTARTS (engine
//	    Close + reopen, resuming from its recovered on-disk row count).
//	  - While a replica sleeps the floor freezes at its written mark, so retained
//	    WAL accumulates on the primary; once everyone catches up the floor reaches
//	    the head and retention prunes to zero.
//
// Run explicitly (skipped under -short): go test -run TestReplicationChurn -v
func TestReplicationChurnIntegration(t *testing.T) {
	if testing.Short() {
		t.Skip("integration churn test (~30-45s); run without -short")
	}
	// Deterministic but RANDOMIZED shapes: batch sizes, ship sizes, naps, rewinds.
	// One seeded rng PER goroutine — *rand.Rand is not goroutine-safe.
	newRng := func(salt int64) *rand.Rand { return rand.New(rand.NewSource(42 + salt)) }
	ctx := context.Background()
	const ns = "ns"

	// --- primary: frequent rotations so retention is exercised hard.
	pCfg := walConfig(t.TempDir())
	pCfg.MaxRowsPerFile = 300
	primary := openEngine(t, pCfg)
	defer primary.Close()

	// --- floor board: floor = min WRITTEN over all registered replicas.
	type board struct {
		mu    sync.Mutex
		marks map[string]int64
	}
	fb := &board{marks: map[string]int64{"r1": 0, "r2": 0}}
	reportWritten := func(id string, written int64) {
		fb.mu.Lock()
		fb.marks[id] = written
		min := int64(math.MaxInt64)
		for _, m := range fb.marks {
			if m < min {
				min = m
			}
		}
		fb.mu.Unlock()
		primary.SetReplicationFloor(ns, min)
	}
	// boardMark is the primary-side view of a replica's last ACKED mark — the
	// only legitimate resume point for a replica that lost its own tracking.
	// Always ≥ floor by construction (the floor is min over these marks), so a
	// resume from it can never fall below retention.
	boardMark := func(id string) int64 {
		fb.mu.Lock()
		defer fb.mu.Unlock()
		return fb.marks[id]
	}
	reportWritten("r1", 0) // register the slot at birth → full history retained

	// --- generator: ~12s of feed in RANDOM batches (1..120 rows every 100ms,
	// ~7200 rows total), so rotation points fall irregularly relative to batch
	// boundaries.
	const target = 7200
	var produced atomic.Int64
	var genDone atomic.Bool
	var redeliveredRows atomic.Int64 // rows re-shipped after crash-resume (must be >0 and deduped)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer genDone.Store(true)
		grng := newRng(1)
		for produced.Load() < target {
			start := int(produced.Load())
			n := 1 + grng.Intn(120)
			if rem := target - int64(start); int64(n) > rem {
				n = int(rem)
			}
			if _, err := primary.Append(ctx, ns, makeRecs(start, n)); err != nil {
				t.Errorf("generator append @%d: %v", start, err)
				return
			}
			produced.Add(int64(n))
			time.Sleep(100 * time.Millisecond)
		}
	}()

	// --- observability: sample retention while the system runs.
	retainedCount := func() int {
		h, ok := primary.nsHandleFor(ns, false)
		if !ok {
			return 0
		}
		h.retainMu.Lock()
		defer h.retainMu.Unlock()
		return len(h.retained)
	}
	var maxRetained atomic.Int64
	stopSampler := make(chan struct{})
	var samplerWg sync.WaitGroup // separate from wg: the sampler stops AFTER wg.Wait
	samplerWg.Add(1)
	go func() {
		defer samplerWg.Done()
		tick := time.NewTicker(500 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stopSampler:
				return
			case <-tick.C:
				r := int64(retainedCount())
				if r > maxRetained.Load() {
					maxRetained.Store(r)
				}
				floor, _ := primary.ReplicationFloor(ns)
				fb.mu.Lock()
				w1, w2 := fb.marks["r1"], fb.marks["r2"]
				fb.mu.Unlock()
				t.Logf("sample: produced=%d floor=%d retained=%d walFiles=%d written[r1]=%d written[r2]=%d",
					produced.Load(), floor, r, len(walFiles(t, primary, ns)), w1, w2)
			}
		}
	}()

	// consume pulls the primary's stream into eng from position `from` until the
	// generator is done AND the replica is fully caught up, or until `pause`
	// signals a churn break. Returns the written (disk-ack) position reached.
	consume := func(id string, rng *rand.Rand, eng *Engine, from int64, pause <-chan time.Time) int64 {
		cur := primary.OpenReplicaCursor(ns, from)
		written := from
		pendingAck := int64(-1) // written value applied but not yet acked (pipelined ack)
		for {
			select {
			case <-pause:
				return written
			default:
			}
			recs, err := cur.Next(1 + rng.Int63n(96)) // random ship-batch size → varying AppendAt overlap splits
			if err != nil {
				t.Errorf("%s cursor @%d: %v", id, cur.Position(), err)
				return written
			}
			if len(recs) == 0 {
				if genDone.Load() && written == produced.Load() {
					reportWritten(id, written) // final ack always lands once caught up
					return written
				}
				time.Sleep(10 * time.Millisecond) // v1: poll at the head (no tail-notify yet)
				continue
			}
			// The HEARD (memory) mark would advance to cur.Position() right here —
			// in the real protocol it feeds read-routing/liveness. Only WRITTEN
			// (the AppendAt disk-ack below) ever feeds the floor.
			//
			// Acks are PIPELINED: batch N−1's written mark is acked when batch N
			// arrives, and the crash/pause exit never acks — so the primary-side
			// mark ALWAYS lags the replica's true state by the in-flight batch,
			// exactly like acks lost mid-flight in a real crash. A resume from
			// boardMark() therefore re-fetches a guaranteed-nonempty overlap,
			// which AppendAt must dedup.
			if pendingAck >= 0 {
				reportWritten(id, pendingAck)
			}
			pos := cur.Position() - int64(len(recs))
			if _, err := eng.AppendAt(ctx, ns, recs, pos); err != nil {
				t.Errorf("%s apply @%d: %v", id, pos, err)
				return written
			}
			written = pos + int64(len(recs)) // disk-ack at eng's own durability level
			pendingAck = written
		}
	}
	bucket := func(rng *rand.Rand, lo, hi time.Duration) time.Duration {
		return lo + time.Duration(rng.Int63n(int64(hi-lo)))
	}

	// --- replica r1: fsync durability; two sleep cycles in the 5–10s bucket,
	// rewinding below its written mark on each wake (redelivery → dedup).
	r1Cfg := walConfig(t.TempDir()) // WALSync default (always → fsync ack)
	r1 := openEngine(t, r1Cfg)
	defer r1.Close()
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := newRng(2)
		var written int64
		for cycle := 0; cycle < 2; cycle++ {
			written = consume("r1", rng, r1, written, time.After(2*time.Second))
			nap := bucket(rng, 5*time.Second, 10*time.Second)
			t.Logf("r1: sleeping %v at written=%d (last acked=%d)", nap, written, boardMark("r1"))
			time.Sleep(nap)
			// Crash-resume from the STALE primary-side mark (pipelined acks, and the
			// pause exit never acks) — never below it: a replica may not rewind
			// below its own reported durable mark (that would be disk loss →
			// bootstrap, not redelivery). The unacked overlap re-ships; AppendAt
			// dedups it. Overlap safety is by construction: the floor is min over
			// these marks, so the stale mark is always ≥ floor → always readable.
			rewind := boardMark("r1")
			if overlap := written - rewind; overlap > 0 {
				redeliveredRows.Add(overlap)
			}
			t.Logf("r1: waking; resuming from stale acked mark %d (true state %d, overlap %d)",
				rewind, written, written-rewind)
			written = consume("r1", rng, r1, rewind, time.After(2*time.Second))
		}
		consume("r1", rng, r1, written, nil) // final catch-up to the head
	}()

	// --- replica r2: page-cache durability (WALSync off); one long sleep in the
	// 10–20s bucket, then a RESTART — Close + reopen, resuming from the position
	// its own recovered disk state reports (not a tracked variable).
	r2Dir := t.TempDir()
	r2Cfg := walConfig(r2Dir)
	r2Cfg.WALSync = "off" // page ack: written mark = AppendAt return at page durability
	r2 := openEngine(t, r2Cfg)
	var r2Final atomic.Pointer[Engine]
	r2Final.Store(r2)
	defer func() { r2Final.Load().Close() }() // closes whichever engine is current
	wg.Add(1)
	go func() {
		defer wg.Done()
		rng := newRng(3)
		written := consume("r2", rng, r2, 0, time.After(1*time.Second))
		nap := bucket(rng, 10*time.Second, 20*time.Second)
		t.Logf("r2: sleeping %v at written=%d", nap, written)
		time.Sleep(nap)

		// Restart: orderly close (seals its tail — so page-durability loses
		// nothing here; a HARD crash of an off-mode replica losing its tail below
		// the floor is exactly the durability-roster hazard deferred to P7),
		// reopen the SAME dir, and resume from the row count the recovered disk
		// state actually reports — not from a tracked variable.
		if err := r2.Close(); err != nil {
			t.Errorf("r2 close: %v", err)
			return
		}
		re, err := NewEngine(r2Cfg, testLogger())
		if err != nil {
			t.Errorf("r2 reopen: %v", err)
			return
		}
		r2Final.Store(re)
		resume, err := re.logicalRowCount(ctx, ns)
		if err != nil {
			t.Errorf("r2 recovered row count: %v", err)
			return
		}
		t.Logf("r2: restarted; disk state resumes at %d (was written=%d)", resume, written)
		reportWritten("r2", resume)
		consume("r2", rng, r2Final.Load(), resume, nil)
	}()

	wg.Wait()          // generator + both replicas fully caught up
	close(stopSampler) // sampler has its own waitgroup
	samplerWg.Wait()

	total := produced.Load()
	if total != target {
		t.Fatalf("generator produced %d, want %d", total, target)
	}

	// Retention was genuinely exercised: while replicas slept the floor froze and
	// sealed WAL accumulated.
	if maxRetained.Load() < 3 {
		t.Errorf("max retained segments during churn = %d; want ≥3 (churn did not stress retention)", maxRetained.Load())
	}

	// Redelivery was genuinely exercised: the pipelined-ack model guarantees a
	// non-empty unacked overlap at each crash-pause, all of it deduped (proven by
	// the exact final counts below).
	if redeliveredRows.Load() == 0 {
		t.Error("no rows were redelivered across r1's crash-resumes; the dedup path was not exercised")
	}
	t.Logf("redelivered (and deduped) rows across crash-resumes: %d", redeliveredRows.Load())

	// After everyone caught up the floor reaches the head and retention prunes to
	// zero (only the active WAL file remains).
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && retainedCount() > 0 {
		time.Sleep(50 * time.Millisecond)
	}
	if rc := retainedCount(); rc != 0 {
		floor, _ := primary.ReplicationFloor(ns)
		t.Errorf("retained not pruned after catch-up: %d segments remain (floor=%d head=%d)", rc, floor, total)
	}

	// Correctness: both replicas hold exactly the generator's rows — contiguous,
	// no duplicates (despite r1's deliberate redelivery rewinds), no gaps.
	for _, tc := range []struct {
		id  string
		eng *Engine
	}{{"r1", r1}, {"r2", r2Final.Load()}} {
		rr, err := tc.eng.Read(ctx, ns, 0, total+100)
		if err != nil {
			t.Fatalf("%s read: %v", tc.id, err)
		}
		if int64(len(rr.Records)) != total {
			t.Fatalf("%s: want %d rows, got %d (duplicates or loss)", tc.id, total, len(rr.Records))
		}
		assertContiguous(t, rr.Records, 0)
	}
}
