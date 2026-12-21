// budget_relief.go is the way out of a full write budget (write_budget.go).
//
// The age sweep seals a segment only when it holds enough rows or bytes to
// be worth a block (minSealRows, minSealBytes). Rows below both limits stay
// unsealed, and they keep their part of the member-wide budget. One quiet
// namespace costs nothing that way. Many of them fill the budget, and then
// each client append on the member is refused with no event left that could
// free a byte: the refused appends were the only thing that rotates a
// segment.
//
// So the engine looks at the budget once a second. Under pressure it seals
// small segments too, the largest first, until the use is back at a low
// mark. Without pressure this file does nothing, and small segments wait as
// before.
//
// # When
//
//   - The use reaches the high mark (3/4 of the budget). Only quiet segments
//     are taken: older than SegmentMaxAge, the age at which the sweep
//     already calls a segment due. They are taken only if they can bring the
//     use to the low mark. If they cannot, the busy segments hold the
//     budget, those seal by themselves, and tiny blocks would buy little.
//   - A client append was refused. Then each segment that was open at that
//     time may be taken, busy ones too, because the alternative is that the
//     member takes no writes. That holds until the relief ends, over as many
//     rounds as it needs, and it needs no second refusal. A member that
//     starts with a full budget comes back this way: a recovered segment is
//     as old as the process.
//   - A replica apply waits for room (apply_room.go), or the use is over the
//     limit. Both count as a refusal at each check. A follower refuses
//     nothing, so without this rule nothing would tell its relief to start.
//
// # What stops a storm of small blocks
//
//   - The gap between the marks. A relief ends at 1/2 of the budget, so a
//     quarter of the budget must be written before the next one starts.
//   - The largest segments go first, so a relief makes the fewest blocks
//     that free the bytes it needs.
//   - A refusal takes only the segments that were open then, and none that
//     is younger than one check. So one namespace gets at most one early
//     block for each second in which an append is refused.
//   - A round takes at most reliefRoundSegments, then measures again.
//   - Seals that fail end the round. The namespace that failed is left alone
//     for reliefMaxWait, and after a round with failures only, the wait
//     before the next one grows.
//
// # What it costs the appends
//
// The relief has its own goroutines and seals what it rotates itself. It
// puts nothing into the seal queue, where thousands of tiny segments would
// stand in front of a busy namespace's own seals. It holds one namespace lock
// for one rotation, the same hold the age sweep has.
package engine

import (
	"context"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// reliefCheckInterval is how often the engine looks at the budget. It is
	// the Retry-After of a refusal (one second), so a client that waits
	// that long finds a relief that has started.
	reliefCheckInterval = time.Second

	// reliefRoundSegments is the most segments one round seals before the
	// budget and the segments are measured again. A long relief thus sees
	// segments that grew, sealed or went away while it ran.
	reliefRoundSegments = 1024

	// reliefWorkers is how many namespaces a round seals at once. A small
	// seal is a chain of fsyncs, so a few at a time overlap; the manifest
	// commits one block at a time, so more add little and would crowd the
	// appends' own fsyncs.
	reliefWorkers = 4

	// reliefMaxFailures is how many seals in a row may fail before a round
	// ends: the disk is full or gone, and each more attempt only freezes
	// one more segment that cannot seal.
	reliefMaxFailures = 3

	// reliefMaxWait is the longest pause after failed rounds, and how long
	// the relief leaves a namespace alone after a seal or a rotation of it
	// failed.
	reliefMaxWait = 30 * time.Second

	// reliefLogInterval is the least time between two pressure warnings.
	reliefLogInterval = time.Minute
)

// budgetRelief is the state of the relief between two checks. Only its own
// goroutine touches it, so it has no lock.
type budgetRelief struct {
	e *Engine

	running   bool      // a relief is in progress: it goes on below the high mark
	target    int64     // the use at which the relief in progress ends
	refusedAt time.Time // the last check of this relief that saw a refusal; zero = none

	started time.Time // of the relief in progress
	sealed  int       // segments the relief in progress sealed

	reliefPause           // after failed rounds for the member's total
	warned      time.Time // the last pressure warning

	shares     map[writeHolder]*shareRelief // the refused shares it still works for (share_relief.go)
	sharePause reliefPause                  // after failed rounds for the shares
}

// reliefPause is the wait after rounds in which each seal failed.
type reliefPause struct {
	failedRounds int           // such rounds in a row
	wait         time.Duration // the pause after the last one
	notBefore    time.Time     // the end of that pause
}

// startBudgetRelief starts the check loop. It does nothing when the budget
// is off. It runs after WAL recovery, which charges the recovered tails.
func (e *Engine) startBudgetRelief() {
	if e.writeBudget == nil {
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.reliefStop, e.reliefDone = cancel, done
	relief := &budgetRelief{e: e}
	go func() {
		defer close(done)
		ticker := time.NewTicker(reliefCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				relief.check(ctx, time.Now())
			}
		}
	}()
}

// stopBudgetRelief stops the loop and waits for it. A seal that is running
// finishes first; Close seals the rest.
func (e *Engine) stopBudgetRelief() {
	if e.reliefStop == nil {
		return
	}

	e.reliefStop()
	<-e.reliefDone
	e.reliefStop = nil
}

// check is one look at the budget: at most one round of seals for the
// member's total, and then one for the refused shares. Each part reads what
// is held when it starts and has its own wait. now is the time of the look.
func (r *budgetRelief) check(ctx context.Context, now time.Time) {
	r.checkTotal(ctx, now)
	r.checkShares(ctx, now)
}

// checkTotal is the part for the member's total.
func (r *budgetRelief) checkTotal(ctx context.Context, now time.Time) {
	if now.Before(r.notBefore) {
		return // after failed seals; a refusal stays recorded for the next look
	}

	use := r.e.writeBudget.takeUse()
	if !r.begin(use, now) {
		return
	}

	if use.held <= r.target {
		r.finish(use)
		return
	}

	picks := r.e.choosePressureSeals(use, r.target, now, r.refusedAt)
	r.warn(use, len(picks))
	if len(picks) > 0 {
		r.sealed += r.round(ctx, picks, &r.reliefPause)
		return
	}

	// Nothing here can free the bytes now. Seals already under way, or the
	// segments' own limits, must do it. After a refusal the segments that
	// were too young then are of age one check later, so look once more.
	if now.Sub(r.refusedAt) > reliefCheckInterval {
		r.finish(use)
	}
}

// begin says if a relief is due or in progress, and sets where it ends.
func (r *budgetRelief) begin(use budgetUse, now time.Time) bool {
	due := use.refused > 0 || use.held >= use.highMark()
	if !due && !r.running {
		return false
	}

	if !r.running {
		r.running, r.target, r.refusedAt = true, use.lowMark(), time.Time{}
		r.started, r.sealed = now, 0
	}

	// A replica apply is never refused, so a follower can stand over the limit
	// with no refusal (a recovered tail, a batch larger than the limit). Over
	// the limit counts as one.
	if use.refused > 0 || use.held > use.limit {
		r.refusedAt = now
		// The refused append can need more room than the low mark leaves. Its
		// Retry-After must come true too.
		r.target = min(r.target, use.limit-use.refused)
	}

	return true
}

// finish ends the relief in progress and reports what it did.
func (r *budgetRelief) finish(use budgetUse) {
	r.running = false
	if r.sealed == 0 {
		return
	}

	r.e.logger.Info("write budget relief ended",
		"segments_sealed", r.sealed, "held_bytes", use.held, "limit_bytes", use.limit,
		"took", time.Since(r.started).Round(time.Millisecond))
}

// warn reports the pressure, at most once each reliefLogInterval.
func (r *budgetRelief) warn(use budgetUse, picks int) {
	if time.Since(r.warned) < reliefLogInterval {
		return
	}

	r.warned = time.Now()
	r.e.logger.Warn("write budget under pressure: unsealed rows hold most of it; small segments seal early",
		"held_bytes", use.held, "limit_bytes", use.limit, "refused_total", use.refusedTotal,
		"applies_waiting", use.waiting, "segments_to_seal", picks)
}

// round seals the picks, reliefWorkers at a time, and answers how many it
// sealed. It ends early when the engine closes or when seals keep failing. If
// each of them failed, it sets the pause.
func (r *budgetRelief) round(ctx context.Context, picks []pressureSeal, pause *reliefPause) int {
	var next, sealed, failed, failedInRow atomic.Int64
	var wg sync.WaitGroup
	for range min(reliefWorkers, len(picks)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil && failedInRow.Load() < reliefMaxFailures {
				i := next.Add(1) - 1
				if i >= int64(len(picks)) {
					return
				}

				switch r.e.sealForBudget(picks[i]) {
				case pressureSealed:
					sealed.Add(1)
					failedInRow.Store(0)
				case pressureSealFailed:
					failed.Add(1)
					failedInRow.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	if failed.Load() == 0 || sealed.Load() > 0 {
		pause.failedRounds = 0
		return int(sealed.Load())
	}

	pause.failedRounds++
	pause.wait = reliefMaxWait
	if pause.failedRounds < 5 {
		pause.wait = min(pause.wait, reliefCheckInterval<<pause.failedRounds)
	}

	pause.notBefore = time.Now().Add(pause.wait)
	r.e.logger.Error("write budget relief: seals fail; the rows stay in the WAL and hold their budget",
		"failed_rounds", pause.failedRounds, "next_try_in", pause.wait)
	return 0
}

// holdRelief keeps the relief away from the namespace after a failure there.
// Without it the same segment, if it is the largest, is the first choice of
// each round.
func (h *nsHandle) holdRelief() {
	h.reliefHold.Store(time.Now().Add(reliefMaxWait).UnixNano())
}

// pressureSeal is one namespace chosen for an early seal: everything it
// holds up to and including segment.
type pressureSeal struct {
	namespace string
	handle    *nsHandle
	segment   *segment // the active one, or the last frozen one of a head that failed
	bytes     int64    // what the seal gives back to the budget
}

// choosePressureSeals answers what to seal early, the largest first and the
// older first among equals, up to the bytes that bring the use to target. It
// answers none when seals already under way will do that, or when no append
// was refused and the quiet segments alone cannot. refusedAt is the time of
// the last refusal this relief works for, or zero.
//
// It reads each namespace's view without a lock, like the age sweep.
func (e *Engine) choosePressureSeals(use budgetUse, target int64, now, refusedAt time.Time) []pressureSeal {
	var picks []pressureSeal
	var sealing, chosen int64
	e.segments.Range(func(k, v any) bool {
		h := v.(*nsHandle)
		hold := h.reliefHold.Load()
		if hold > now.UnixNano() {
			// A seal or a rotation failed here a short time ago. A new one
			// frees nothing yet, and its pending bytes do not come back soon.
			return true
		}

		view := h.view.Load()
		if view == nil {
			return true
		}

		pick := pressureSeal{namespace: k.(string), handle: h}
		for _, s := range view.pending {
			pick.segment = s
			pick.bytes += s.writeBudgetReserved()
		}

		if hold == 0 {
			// The sealer has these. They are not the relief's to take.
			sealing += pick.bytes
			pick.segment, pick.bytes = nil, 0
		}

		if active := view.active; active != nil && active.rows() > 0 && e.mayTake(active, now, refusedAt) {
			pick.segment = active
			pick.bytes += active.writeBudgetReserved()
		}

		if pick.segment == nil {
			return true
		}

		picks = append(picks, pick)
		chosen += pick.bytes
		return true
	})

	need := use.held - sealing - target
	if need <= 0 || (refusedAt.IsZero() && chosen < need) {
		return nil
	}

	sort.Slice(picks, func(i, j int) bool {
		if picks[i].bytes != picks[j].bytes {
			return picks[i].bytes > picks[j].bytes
		}
		return picks[i].segment.openedAt.Before(picks[j].segment.openedAt)
	})

	var freed int64
	for i, pick := range picks {
		if freed >= need || i >= reliefRoundSegments {
			return picks[:i]
		}
		freed += pick.bytes
	}

	return picks
}

// mayTake says if an active segment may seal early now: it is quiet, or it
// was open when an append was refused and is not younger than one check.
func (e *Engine) mayTake(s *segment, now, refusedAt time.Time) bool {
	age := now.Sub(s.openedAt)
	if e.config.SegmentMaxAge > 0 && age >= e.config.SegmentMaxAge {
		return true
	}

	return !s.openedAt.After(refusedAt) && age >= reliefCheckInterval
}

// pressureOutcome is what became of one choice.
type pressureOutcome int

const (
	pressureSealed     pressureOutcome = iota // its bytes are back
	pressureSkipped                           // the segment was sealed or deleted first
	pressureSealFailed                        // it still holds its bytes
)

// sealForBudget freezes one chosen segment and seals it here. Rows appended
// since the choice go with it.
func (e *Engine) sealForBudget(pick pressureSeal) pressureOutcome {
	frozen, err := e.freezeChosen(pick)
	if err != nil {
		pick.handle.holdRelief()
		return pressureSealFailed
	}
	if !frozen {
		return pressureSkipped
	}

	e.drainSeals(context.Background(), pick.namespace, pick.handle)
	if pick.segment.writeBudgetReserved() > 0 {
		return pressureSealFailed
	}

	if e.metrics != nil {
		e.metrics.PressureSeals.Add(1)
	}

	return pressureSealed
}

// freezeChosen makes sure that the chosen segment is in the namespace's
// pending list, and says if it is. It is not when a delete, a truncate or a
// finished seal took it since the choice: the segment that stands there now
// was not chosen.
func (e *Engine) freezeChosen(pick pressureSeal) (bool, error) {
	lock := e.getNamespaceLock(pick.namespace)
	lock.Lock()
	defer lock.Unlock()
	view := e.loadView(pick.namespace)
	if view == nil {
		return false, nil
	}

	if slices.Contains(view.pending, pick.segment) {
		return true, nil
	}

	if view.active != pick.segment {
		return false, nil
	}

	_, err := e.replaceActive(pick.namespace, pick.handle, pick.segment)
	return err == nil, err
}

// WriteBudgetStats is the state of the write budget, for a status page.
type WriteBudgetStats struct {
	LimitBytes    int64 `json:"limit_bytes"`    // Config.WriteBudgetBytes; 0 = no budget
	HeldBytes     int64 `json:"held_bytes"`     // unsealed bytes now, over all namespaces
	RefusedTotal  int64 `json:"refused_total"`  // client appends refused since the start
	PressureSeals int64 `json:"pressure_seals"` // small segments sealed early since the start
	// AppliesWaiting is how many namespaces of a follower wait for room now.
	// The follower lags its leader while they wait.
	AppliesWaiting int `json:"applies_waiting"`
}

// WriteBudgetStats answers how full the write budget is. An operator who
// watches held_bytes against limit_bytes sees slow growth before the first
// refusal.
func (e *Engine) WriteBudgetStats() WriteBudgetStats {
	stats := e.writeBudget.stats()
	if e.metrics != nil {
		stats.PressureSeals = e.metrics.PressureSeals.Load()
	}

	return stats
}
