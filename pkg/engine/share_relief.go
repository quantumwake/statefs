// share_relief.go frees one identity's or one tenant's share of the write
// budget (write_budget.go).
//
// A share can be full of quiet namespaces while the member has room. An
// append that a share refuses first seals its own namespace, if that is large
// enough to be worth a block (sealForShare). If that does not help, small
// segments or other namespaces hold the share, and nothing would
// ever seal the small ones. So the relief seals those too, the ones that hold
// most of the share first, until the share is half full and the refused
// append fits.
//
// The rules are those of budget_relief.go: only segments that were open when
// the append was refused, over as many rounds as it takes, with no second
// refusal. A share also has a high mark. At three quarters of the share the
// relief seals quiet segments down to one half, with no refusal, and only
// when those segments can bring the share to its target.
package engine

import (
	"context"
	"sort"
	"time"
)

// shareRelief is one refused share that the relief works for.
type shareRelief struct {
	target    int64     // the use of the share at which this ends
	refusedAt time.Time // the last check that saw a refusal of this share

	need       int64          // what one choice must still find; negative = nothing
	candidates []pressureSeal // of one choice; bytes is the part of this share
}

// checkShares is the part of a check for the refused shares.
func (r *budgetRelief) checkShares(ctx context.Context, now time.Time) {
	if now.Before(r.sharePause.notBefore) {
		return // a refusal stays recorded for the next look
	}

	r.noteShares(now)
	if len(r.shares) == 0 {
		return
	}

	picks := r.e.chooseShareSeals(r.shares, now)
	for share, relief := range r.shares {
		// As for the total: nothing can free the bytes now, and the segments
		// that were too young at the refusal had their second look.
		if len(relief.candidates) == 0 && now.Sub(relief.refusedAt) > reliefCheckInterval {
			delete(r.shares, share)
		}
	}

	if len(picks) == 0 {
		return
	}

	r.e.logger.Info("write budget: a share is full; its small segments seal early",
		"shares", len(r.shares), "segments_to_seal", len(picks))
	r.round(ctx, picks, &r.sharePause)
}

// noteShares takes the refusals since the last look, and drops each share
// that is at its target.
func (r *budgetRelief) noteShares(now time.Time) {
	for share, refused := range r.e.writeBudget.takeShares() {
		_, limit := r.e.writeBudget.shareUse(share)
		target := max(0, min(limit/2, limit-refused))
		if old := r.shares[share]; old != nil {
			target = min(target, old.target)
		}

		if r.shares == nil {
			r.shares = map[writeHolder]*shareRelief{}
		}
		r.shares[share] = &shareRelief{target: target, refusedAt: now}
	}

	// A share at its high mark is relieved with no refusal. refusedAt stays
	// zero, so only quiet segments are taken.
	for share, limit := range r.e.writeBudget.highShares() {
		if r.shares[share] != nil {
			continue
		}
		if r.shares == nil {
			r.shares = map[writeHolder]*shareRelief{}
		}
		r.shares[share] = &shareRelief{target: limit / 2}
	}

	for share, relief := range r.shares {
		held, _ := r.e.writeBudget.shareUse(share)
		relief.need = held - relief.target
		if relief.need <= 0 {
			delete(r.shares, share)
		}
	}
}

// chooseShareSeals answers what to seal for all the refused shares, in one
// pass over the namespaces. It leaves in each share the candidates it found.
func (e *Engine) chooseShareSeals(shares map[writeHolder]*shareRelief, now time.Time) []pressureSeal {
	for _, relief := range shares {
		relief.candidates = nil
	}

	e.segments.Range(func(k, v any) bool {
		h := v.(*nsHandle)
		hold := h.reliefHold.Load()
		view := h.view.Load()
		if hold > now.UnixNano() || view == nil {
			return true
		}

		for _, s := range view.pending {
			s.eachShare(func(share writeHolder, n int64) {
				relief := shares[share]
				if relief == nil {
					return
				}

				if hold == 0 {
					relief.need -= n // the sealer has it
					return
				}
				relief.add(pressureSeal{namespace: k.(string), handle: h, segment: s, bytes: n})
			})
		}

		active := view.active
		if active == nil || active.rows() == 0 {
			return true
		}

		active.eachShare(func(share writeHolder, n int64) {
			relief := shares[share]
			if relief != nil && e.mayTake(active, now, relief.refusedAt) {
				relief.add(pressureSeal{namespace: k.(string), handle: h, segment: active, bytes: n})
			}
		})
		return true
	})

	var picks []pressureSeal
	chosen := map[*nsHandle]int{} // the place in picks
	for _, relief := range shares {
		for _, pick := range relief.choose(max(1, reliefRoundSegments/len(shares))) {
			at, ok := chosen[pick.handle]
			if !ok {
				chosen[pick.handle] = len(picks)
				picks = append(picks, pick)
				continue
			}

			// Two shares want this namespace. The later segment takes the
			// earlier ones along.
			if pick.segment.startRow() > picks[at].segment.startRow() {
				picks[at] = pick
			}
		}
	}

	return picks
}

// add notes a segment that holds some of the share. A later segment of the
// same namespace takes the earlier one's place, because its seal seals both.
func (s *shareRelief) add(pick pressureSeal) {
	last := len(s.candidates) - 1
	if last < 0 || s.candidates[last].handle != pick.handle {
		s.candidates = append(s.candidates, pick)
		return
	}

	pick.bytes += s.candidates[last].bytes
	s.candidates[last] = pick
}

// choose answers the candidates that free what the share needs, those that
// hold the most of it first, and at most limit of them. With no refusal,
// quiet segments that cannot bring the share to its target are left open.
func (s *shareRelief) choose(limit int) []pressureSeal {
	if s.refusedAt.IsZero() {
		var quiet int64
		for _, pick := range s.candidates {
			quiet += pick.bytes
		}
		if quiet < s.need {
			s.candidates = nil
			return nil
		}
	}

	sort.Slice(s.candidates, func(i, j int) bool {
		if s.candidates[i].bytes != s.candidates[j].bytes {
			return s.candidates[i].bytes > s.candidates[j].bytes
		}
		return s.candidates[i].segment.openedAt.Before(s.candidates[j].segment.openedAt)
	})

	var freed int64
	for i, pick := range s.candidates {
		if freed >= s.need || i >= limit {
			return s.candidates[:i]
		}
		freed += pick.bytes
	}

	return s.candidates
}
