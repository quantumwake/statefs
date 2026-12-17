// transferworker.go — RFC-0036 step 3: the worker that drives a transfer
// through its states. It is built the way the other directory sweeps are:
// the sweeper-lock holder calls Run (cmd/statefs-node-cluster), and ON TOP of
// that each transfer row carries a lease (see postgres/transfer.go), so a
// second worker, an admin's retry or a restarted directory never drives the
// same transfer at once. After a restart the new worker waits for the old
// lease to end (Lease) and then continues from the state in the row; each
// step is safe to run again.
//
// The states, and what each step does:
//
//	checking   set the cordon in the directory and on the source members
//	copying    prepare on the CURRENT source leader (head), then import on the
//	           CURRENT target leader until it answers done
//	comparing  every live member of the target group reports the head
//	switching  wait out the last old write ticket, prepare AGAIN and require
//	           the same head, then SwitchTransfer (one transaction)
//
// A leader that differs from the one in the row means the step runs again on
// the new leader (§5.3). A failure or a cancel before `switching` releases
// both groups (best effort), puts the cordon back and ends the transfer.
package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// TransferWorker drives transfers. Build it with Server.NewTransferWorker;
// the exported fields may be set before the first RunOnce.
type TransferWorker struct {
	s     *Server
	owner string

	// Lease is how long a lease lasts without a renewal. A crashed
	// directory's transfer waits this long before another worker takes it.
	Lease time.Duration
	// MaxAttempts is how many tries in a row a step may fail (a 502, a
	// timeout, no leader) before the transfer fails.
	MaxAttempts int
	// Backoff is the wait before try n+1 of a step (n >= 1).
	Backoff func(attempt int) time.Duration
	// CompareTimeout bounds how long `comparing` waits for the members of
	// the target group to report the head.
	CompareTimeout time.Duration
	// PollEvery is the wait between two looks at the members' reports, and
	// between two waits for the last old ticket.
	PollEvery time.Duration
}

var workerSeq atomic.Int64

// NewTransferWorker returns a worker with the default timings.
func (s *Server) NewTransferWorker() *TransferWorker {
	return &TransferWorker{
		s:              s,
		owner:          fmt.Sprintf("w%d-%d", time.Now().UnixNano(), workerSeq.Add(1)),
		Lease:          time.Minute,
		MaxAttempts:    10,
		Backoff:        defaultTransferBackoff,
		CompareTimeout: 30 * time.Minute,
		PollEvery:      5 * time.Second,
	}
}

// defaultTransferBackoff: 1s, 2s, 4s ... at most one minute.
func defaultTransferBackoff(attempt int) time.Duration {
	d := time.Second << min(max(attempt-1, 0), 6)
	return min(d, time.Minute)
}

// Run works on transfers every `every` while lead says this directory is the
// sweeper. It returns when ctx ends.
func (w *TransferWorker) Run(ctx context.Context, every time.Duration, lead func(context.Context) (bool, error), log func(msg string, err error)) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if ok, err := lead(ctx); err != nil || !ok {
				continue
			}

			if _, err := w.RunOnce(ctx); err != nil && ctx.Err() == nil {
				log("transfer worker", err)
			}
		}
	}
}

// outcome of one step.
type stepResult int

const (
	stepAgain stepResult = iota // run the next step now
	stepYield                   // give the lease back; the next tick continues
	stepEnded                   // the transfer is final
)

// RunOnce claims the oldest transfer that is due and works on it until it
// must wait or ends. progressed=false: nothing was claimed.
func (w *TransferWorker) RunOnce(ctx context.Context) (bool, error) {
	if w.s.transfers == nil {
		return false, nil
	}

	// A failed sweep never holds the queue: it is logged and tried again.
	if err := w.sweepReleases(ctx); err != nil && ctx.Err() == nil {
		w.s.log.Warn("transfer: sweep of owed releases failed", "error", err)
	}

	t, ok, err := w.s.transfers.ClaimTransfer(ctx, w.owner, w.Lease)
	if err != nil || !ok {
		return false, err
	}

	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go w.keepLease(wctx, cancel, t.ID)
	for {
		res, next, err := w.step(wctx, t)
		if errors.Is(err, cluster.ErrTransferLeaseLost) {
			return true, nil // another worker has it; touch nothing
		}

		if err != nil {
			if wctx.Err() != nil {
				return true, err // the lease is lost or the worker stops
			}

			w.stepFailed(wctx, t, err)
			_ = w.s.transfers.ReleaseTransferLease(ctx, t.ID, w.owner)
			return true, err
		}

		t = next
		switch res {
		case stepAgain:
			continue
		case stepYield:
			_ = w.s.transfers.ReleaseTransferLease(ctx, t.ID, w.owner)
			return true, nil
		default:
			return true, nil
		}
	}
}

// stepFailed counts a step that returned an error (a store failure, not a
// member's answer) as a failed try, so that an error that never clears does
// not hold the queue for ever: before `switching` the transfer fails after
// MaxAttempts tries, and every try is recorded in the row. In `switching`
// the worker keeps trying (the switch may be half known), with the backoff,
// and the error stays visible in the row.
func (w *TransferWorker) stepFailed(ctx context.Context, t cluster.Transfer, cause error) {
	cur, found, err := w.s.transfers.TransferByID(ctx, t.ID)
	if err != nil || !found || cur.State.Final() {
		return
	}

	if cur.State != cluster.TransferSwitching {
		_, _, _ = w.retry(ctx, cur, cause)
		return
	}

	n := cur.Attempts + 1
	_, _ = w.update(ctx, cur, cluster.TransferPatch{Attempts: &n, Error: ptr(cause.Error()), NextAttemptIn: ptr(w.Backoff(n))})
}

// keepLease renews the lease while a member call blocks. If it is lost, the
// work context is cancelled so the step stops.
func (w *TransferWorker) keepLease(ctx context.Context, stop context.CancelFunc, id string) {
	tick := time.NewTicker(max(w.Lease/3, 10*time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := w.s.transfers.RenewTransferLease(ctx, id, w.owner, w.Lease); err != nil && ctx.Err() == nil {
				stop()
				return
			}
		}
	}
}

// step does the work of the current state.
func (w *TransferWorker) step(ctx context.Context, t cluster.Transfer) (stepResult, cluster.Transfer, error) {
	// A cancel that was accepted before `switching` (the route refuses one
	// in it) ends the transfer as cancelled, in whatever state the worker
	// finds it, also the first step of `switching`.
	if t.CancelRequested {
		return w.abort(ctx, t, cluster.TransferCancelled, "cancelled by the operator")
	}

	switch t.State {
	case cluster.TransferChecking:
		return w.stepChecking(ctx, t)
	case cluster.TransferCopying:
		return w.stepCopying(ctx, t)
	case cluster.TransferComparing:
		return w.stepComparing(ctx, t)
	case cluster.TransferSwitching:
		return w.stepSwitching(ctx, t)
	}

	return stepEnded, t, nil
}

func (w *TransferWorker) update(ctx context.Context, t cluster.Transfer, p cluster.TransferPatch) (cluster.Transfer, error) {
	return w.s.transfers.UpdateTransfer(ctx, t.ID, w.owner, p)
}

func ptr[T any](v T) *T { return &v }

// retry records a failed try and waits (backoff), or fails the transfer
// after MaxAttempts tries in a row.
func (w *TransferWorker) retry(ctx context.Context, t cluster.Transfer, cause error) (stepResult, cluster.Transfer, error) {
	n := t.Attempts + 1
	if n >= w.MaxAttempts {
		return w.abort(ctx, t, cluster.TransferFailed, fmt.Sprintf("gave up after %d tries in %s: %v", n, t.State, cause))
	}

	next, err := w.update(ctx, t, cluster.TransferPatch{
		Attempts: &n, Error: ptr(cause.Error()), NextAttemptIn: ptr(w.Backoff(n)),
	})
	return stepYield, next, err
}

// wait yields for d without counting a failure.
func (w *TransferWorker) wait(ctx context.Context, t cluster.Transfer, d time.Duration) (stepResult, cluster.Transfer, error) {
	next, err := w.update(ctx, t, cluster.TransferPatch{NextAttemptIn: &d})
	return stepYield, next, err
}

// moveOn sets the next state and clears the failure count and error.
func (w *TransferWorker) moveOn(ctx context.Context, t cluster.Transfer, state cluster.TransferState, p cluster.TransferPatch) (stepResult, cluster.Transfer, error) {
	p.State, p.Attempts, p.Error = &state, ptr(0), ptr("")
	next, err := w.update(ctx, t, p)
	return stepAgain, next, err
}

// memberFailure classifies a member's answer. fatal: the transfer cannot go
// on (a 409 other than "not the leader", a 400/401/404/423). Anything else
// (a 502, a 5xx, a timeout, a lost connection, "not the leader") is tried
// again after the backoff.
func memberFailure(err error) (fatal bool) {
	var st *cluster.MemberStatusError
	if !errors.As(err, &st) {
		return false
	}

	if st.Status == http.StatusConflict {
		return !transientConflict(st.Message)
	}

	return st.Status >= 400 && st.Status < 500
}

// transientConflict says that a 409 will pass: the member is not the leader
// (a failover is running), or an import of the namespace is still running on
// it (node.ErrImportRunning, for example after the directory's own call timed
// out). Every other 409 is a fact about the data and ends the transfer.
func transientConflict(msg string) bool {
	return strings.Contains(msg, "not the leader") || strings.Contains(msg, "import of this namespace runs")
}

// handleMemberError is the one place a failed member call is judged.
func (w *TransferWorker) handleMemberError(ctx context.Context, t cluster.Transfer, what string, err error) (stepResult, cluster.Transfer, error) {
	if ctx.Err() != nil {
		return stepYield, t, ctx.Err()
	}

	if memberFailure(err) {
		return w.abort(ctx, t, cluster.TransferFailed, what+": "+err.Error())
	}

	return w.retry(ctx, t, fmt.Errorf("%s: %w", what, err))
}

// leaders finds the CURRENT leader of each group. ok=false carries the
// reason (a step then retries: a group can be leaderless for a while).
func (w *TransferWorker) leaders(ctx context.Context, t cluster.Transfer) (src, tgt cluster.Instance, reason error) {
	src, ok, err := w.s.instances.PrimaryOfLite(ctx, t.SourceGroup)
	if err != nil {
		return src, tgt, err
	}

	if !ok {
		return src, tgt, fmt.Errorf("source group %s has no leader", t.SourceGroup)
	}

	tgt, ok, err = w.s.instances.PrimaryOfLite(ctx, t.TargetGroup)
	if err != nil {
		return src, tgt, err
	}

	if !ok {
		return src, tgt, fmt.Errorf("target group %s has no leader", t.TargetGroup)
	}

	return src, tgt, nil
}

// pushCordon sends the cordon to every live member of a group. The leader
// must take it (prepare refuses without it); the others are best effort and
// converge by the settings pull.
func (w *TransferWorker) pushCordon(ctx context.Context, group, ns string, cordoned bool, mustHave string) error {
	members, err := w.s.instances.InstancesByGroupLite(ctx, group)
	if err != nil {
		return err
	}

	var leaderErr error
	for _, m := range members {
		if m.Status == cluster.InstanceDead || m.ControlURL == "" {
			continue
		}

		if err := w.s.transferMembers.Cordon(ctx, m, ns, cordoned); err != nil && m.ID == mustHave {
			leaderErr = fmt.Errorf("cordon on leader %s: %w", m.ID, err)
		}
	}

	return leaderErr
}

func (w *TransferWorker) stepChecking(ctx context.Context, t cluster.Transfer) (stepResult, cluster.Transfer, error) {
	if err := w.s.scopes.SetCordon(ctx, t.Namespace, true); err != nil {
		return w.retry(ctx, t, fmt.Errorf("set cordon: %w", err))
	}

	src, _, reason := w.leaders(ctx, t)
	if reason != nil {
		return w.retry(ctx, t, reason)
	}

	if err := w.pushCordon(ctx, t.SourceGroup, t.Namespace, true, src.ID); err != nil {
		return w.retry(ctx, t, err)
	}

	return w.moveOn(ctx, t, cluster.TransferCopying, cluster.TransferPatch{})
}

// prepareSource runs prepare on the current source leader, after the cordon
// reached it, and keeps the head. If the row has a head already, the answer
// must be the same one (§5.3): a different head fails the transfer.
func (w *TransferWorker) prepareSource(ctx context.Context, t cluster.Transfer, src cluster.Instance) (stepResult, cluster.Transfer, error) {
	if err := w.pushCordon(ctx, t.SourceGroup, t.Namespace, true, src.ID); err != nil {
		return w.retry(ctx, t, err)
	}

	ans, err := w.s.transferMembers.Prepare(ctx, src, t.Namespace, cluster.TransferKindMove)
	if err != nil {
		return w.handleMemberError(ctx, t, "prepare on "+src.ID, err)
	}

	if t.Head != nil && *t.Head != ans.Head {
		return w.abort(ctx, t, cluster.TransferFailed,
			fmt.Sprintf("the source head changed from %d to %d after the first prepare", *t.Head, ans.Head))
	}

	next, err := w.update(ctx, t, cluster.TransferPatch{Head: &ans.Head, SourceLeader: &src.ID, Attempts: ptr(0)})
	return stepAgain, next, err
}

func (w *TransferWorker) stepCopying(ctx context.Context, t cluster.Transfer) (stepResult, cluster.Transfer, error) {
	src, tgt, reason := w.leaders(ctx, t)
	if reason != nil {
		return w.retry(ctx, t, reason)
	}

	// No head yet, or the source leader is not the one that prepared: run
	// prepare (again) on the current leader.
	if t.Head == nil || t.SourceLeader != src.ID {
		return w.prepareSource(ctx, t, src)
	}

	if src.GRPCAddr == "" {
		return w.retry(ctx, t, fmt.Errorf("source leader %s has no feed address", src.ID))
	}

	// Record the call BEFORE it: from here the target group may hold files.
	if !t.ImportStarted || t.TargetLeader != tgt.ID {
		// A new target leader counts rows from its own disk, so the count of
		// the old one is no baseline for "did it advance".
		var err error
		if t, err = w.update(ctx, t, cluster.TransferPatch{ImportStarted: ptr(true), TargetLeader: &tgt.ID, RowsCopied: ptr(int64(0)), Attempts: ptr(0)}); err != nil {
			return stepYield, t, err
		}
	}

	ans, err := w.s.transferMembers.Import(ctx, tgt, t.Namespace, src.GRPCAddr, *t.Head)
	if err != nil {
		return w.handleMemberError(ctx, t, "import on "+tgt.ID, err)
	}

	if ans.Done {
		return w.moveOn(ctx, t, cluster.TransferComparing, cluster.TransferPatch{RowsCopied: &ans.Head, CompareSince: ptr(time.Now())})
	}

	// Not done yet. If it did not advance, count it as a failed try so a
	// stuck copy ends; if it did, go on at once.
	if ans.Head <= t.RowsCopied {
		return w.retry(ctx, t, fmt.Errorf("import on %s did not advance (%d of %d rows)", tgt.ID, ans.Head, *t.Head))
	}

	next, err := w.update(ctx, t, cluster.TransferPatch{RowsCopied: &ans.Head, Attempts: ptr(0)})
	return stepAgain, next, err
}

// stepComparing compares ROW COUNTS: every live member of the target group
// must report written == head for the namespace in its heartbeat (the
// directory's per-namespace member state). It does not compare the content
// of the rows: the import itself checks block ids and row ranges against the
// source (node.ImportNamespace). A member that reports nothing yet is waited
// for, up to CompareTimeout.
func (w *TransferWorker) stepComparing(ctx context.Context, t cluster.Transfer) (stepResult, cluster.Transfer, error) {
	_, tgt, reason := w.leaders(ctx, t)
	if reason != nil {
		return w.retry(ctx, t, reason)
	}

	// A new target leader never took the import: copy again on it.
	if tgt.ID != t.TargetLeader {
		return w.moveOn(ctx, t, cluster.TransferCopying, cluster.TransferPatch{TargetLeader: &tgt.ID, ClearCompare: true})
	}

	members, err := w.s.transfers.TargetMembersOn(ctx, t.TargetGroup, t.Namespace)
	if err != nil {
		return w.retry(ctx, t, err)
	}

	waiting, over := w.compareMembers(t, members)
	if len(over) > 0 {
		return w.abort(ctx, t, cluster.TransferFailed,
			"a member of the target group has more rows than the source head: "+strings.Join(over, ", "))
	}

	if len(waiting) == 0 {
		return w.moveOn(ctx, t, cluster.TransferSwitching, cluster.TransferPatch{ClearCompare: true})
	}

	if t.CompareSince != nil && time.Since(*t.CompareSince) > w.CompareTimeout {
		return w.abort(ctx, t, cluster.TransferFailed,
			"the target members did not report the head in time: "+strings.Join(waiting, ", "))
	}

	return w.wait(ctx, t, w.PollEvery)
}

// compareMembers answers the live members that have not reported the head
// yet, and the ones that report more than it.
//
// A namespace with no rows (head 0) has nothing to compare: a member does not
// list an empty namespace in its heartbeat, so waiting for a report would
// wait for ever. The import already answered done for head 0.
func (w *TransferWorker) compareMembers(t cluster.Transfer, members []cluster.Instance) (waiting, over []string) {
	if *t.Head == 0 {
		return nil, nil
	}

	live := 0
	for _, m := range members {
		if m.Status == cluster.InstanceDead {
			continue
		}

		live++
		marks, reported := m.Marks[t.Namespace]
		switch {
		case !reported || marks.Written < *t.Head:
			waiting = append(waiting, m.ID)
		case marks.Written > *t.Head:
			over = append(over, m.ID)
		}
	}

	if live == 0 {
		waiting = append(waiting, "(no live member)")
	}

	return waiting, over
}

func (w *TransferWorker) stepSwitching(ctx context.Context, t cluster.Transfer) (stepResult, cluster.Transfer, error) {
	// No earlier write ticket may still be valid (§4.1).
	if left := time.Until(t.TicketsEndAt); left > 0 {
		return w.wait(ctx, t, min(left, w.PollEvery))
	}

	src, tgt, reason := w.leaders(ctx, t)
	if reason != nil {
		return w.retry(ctx, t, reason)
	}

	if tgt.ID != t.TargetLeader {
		return w.moveOn(ctx, t, cluster.TransferCopying, cluster.TransferPatch{TargetLeader: &tgt.ID})
	}

	// §5.3: prepare AGAIN on the CURRENT source leader; the head must be the
	// one that was copied. prepareSource fails the transfer if it is not.
	res, next, err := w.prepareSource(ctx, t, src)
	if res != stepAgain || err != nil {
		return res, next, err
	}

	err = w.s.transfers.SwitchTransfer(ctx, t.ID, w.owner)
	if errors.Is(err, cluster.ErrTransferSwitchRefused) {
		return w.abort(ctx, next, cluster.TransferFailed, err.Error())
	}

	if err != nil {
		return stepYield, next, err
	}

	w.afterSwitch(ctx, t, tgt)
	done, _, _ := w.s.transfers.TransferByID(ctx, t.ID)
	return stepEnded, done, nil
}

// afterSwitch is best effort: the switch is committed. The new group's
// members get the cordon of cordon_before (they pull it too), and the target
// leader drops its importing mark. The source stays frozen: that is the old
// copy, which must never serve (§4.2).
func (w *TransferWorker) afterSwitch(ctx context.Context, t cluster.Transfer, tgt cluster.Instance) {
	_ = w.pushCordon(ctx, t.TargetGroup, t.Namespace, t.CordonBefore, "")
	if err := w.s.transferMembers.Release(ctx, tgt, t.Namespace); err != nil {
		w.s.log.Warn("transfer: release of the importing mark failed", "transfer", t.ID, "member", tgt.ID, "error", err)
	}

	w.s.RecordEvent("warn", t.TargetGroup, "namespace-transfer", "transfer "+t.ID+": "+t.Namespace+" moved from "+t.SourceGroup+" to "+t.TargetGroup)
	w.s.log.Info("namespace transfer done", "transfer", t.ID, "namespace", t.Namespace, "source", t.SourceGroup, "target", t.TargetGroup)
}

// abort ends a transfer that has not switched (failed or cancelled). It first
// checks that this worker still holds the lease: a worker that lost it must not
// release marks or change the cordon of a transfer that another worker drives.
// Then it releases every member that could hold a freeze or an importing mark
// (releaseAll), puts the cordon back to what it was, records the leftover copy
// in the target group if an import started, and sets the final state. A
// failure of the cordon write itself is returned, so the next try repeats the
// whole abort.
func (w *TransferWorker) abort(ctx context.Context, t cluster.Transfer, final cluster.TransferState, reason string) (stepResult, cluster.Transfer, error) {
	if err := w.s.transfers.RenewTransferLease(ctx, t.ID, w.owner, w.Lease); err != nil {
		return stepYield, t, err
	}

	notes, owed := w.releaseAll(ctx, t)
	notes = append([]string{reason}, notes...)
	if err := w.restoreCordon(ctx, t); err != nil {
		return stepYield, t, err
	}

	if t.ImportStarted {
		if err := w.s.transfers.RecordLeftover(ctx, t.Namespace, t.TargetGroup, t.ID, cluster.LeftoverFailedCopy); err != nil {
			return stepYield, t, err
		}
	}

	next, err := w.update(ctx, t, cluster.TransferPatch{State: &final, Error: ptr(strings.Join(notes, "; ")), ReleaseOwed: &owed})
	if err == nil {
		w.s.log.Warn("namespace transfer ended", "transfer", t.ID, "namespace", t.Namespace, "state", final, "reason", reason)
		w.s.RecordEvent("warn", t.SourceGroup, "namespace-transfer", "transfer "+t.ID+" of "+t.Namespace+" "+string(final)+": "+reason)
	}

	return stepEnded, next, err
}

// releaseAll calls release on every member of the source group and of the
// target group that is not dead, and on every leader that the row recorded
// (whatever its state now): a freeze is on the member that prepared, an
// importing mark on the one that imported, and a failover may have moved the
// leadership since. Each call stands alone: a group with no leader, or a
// member that does not answer, never stops the others. The answer is one note
// for each member that was called.
func (w *TransferWorker) releaseAll(ctx context.Context, t cluster.Transfer) (notes, owed []string) {
	recorded := map[string]bool{t.SourceLeader: true, t.TargetLeader: true}
	seen := map[string]bool{}
	for _, g := range []struct{ side, id string }{{"source", t.SourceGroup}, {"target", t.TargetGroup}} {
		members, err := w.s.instances.InstancesByGroupLite(ctx, g.id)
		if err != nil {
			// The roster is unknown: every leader the row recorded stays owed.
			notes = append(notes, "release skipped on "+g.side+" group "+g.id+": "+err.Error())
			for _, id := range []string{t.SourceLeader, t.TargetLeader} {
				if id != "" && !seen[id] && ((g.side == "source") == (id == t.SourceLeader)) {
					seen[id] = true
					owed = append(owed, id)
				}
			}

			continue
		}

		for _, m := range members {
			if seen[m.ID] || m.ControlURL == "" {
				continue
			}

			seen[m.ID] = true
			// DEAD is heartbeat silence, not a restart: the same process may
			// register again with its freeze still in memory. A leader the row
			// recorded is still called once (the silence may be only the
			// heartbeat); any other dead member is not called but stays owed.
			if m.Status == cluster.InstanceDead && !recorded[m.ID] {
				notes = append(notes, "release owed on "+g.side+" "+m.ID+": the member is dead")
				owed = append(owed, m.ID)
				continue
			}

			note, err := w.releaseNote(ctx, g.side, m, t)
			notes = append(notes, note)
			if err != nil {
				owed = append(owed, m.ID)
			}
		}
	}

	return notes, owed
}

func (w *TransferWorker) releaseNote(ctx context.Context, side string, m cluster.Instance, t cluster.Transfer) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, transferReleaseTimeout)
	defer cancel()
	if err := w.s.transferMembers.Release(ctx, m, t.Namespace); err != nil {
		return "release on " + side + " " + m.ID + " failed: " + err.Error(), err
	}

	return "released " + side + " " + m.ID, nil
}

// sweepReleases repeats the release calls that a final transfer still owes.
// Why: prepare freezes the source leader, and the freeze lasts until a release
// reaches it (or the member restarts). One failed call at the end of a failed
// move would leave the namespace refusing every write in its old group. A
// member that is gone (not in its group, or dead) owes nothing: its freeze
// went with it. A call that fails again stays owed and waits Backoff(n).
func (w *TransferWorker) sweepReleases(ctx context.Context) error {
	owing, err := w.s.transfers.OwedReleases(ctx, 20)
	if err != nil {
		return err
	}

	for _, t := range owing {
		var still []string
		for _, id := range t.ReleaseOwed {
			m, st := w.owedMember(ctx, t, id)
			switch st {
			case memberGone:
				continue
			case memberCalled:
				if _, err := w.releaseNote(ctx, "owed", m, t); err != nil {
					still = append(still, id)
				}
			default: // dead or unknown: it stays owed
				still = append(still, id)
			}
		}

		if err := w.s.transfers.SettleRelease(ctx, t.ID, still, w.Backoff(t.ReleaseAttempts+1)); err != nil {
			return err
		}
	}

	return nil
}

// What a sweep knows about an owed member.
type owedState int

const (
	memberGone   owedState = iota // no instance row in either group: purged from the roster
	memberCalled                  // alive: call it
	memberKept                    // DEAD, unreachable list, or no control URL: keep the debt
)

// owedMember finds an owed instance by id. DEAD is heartbeat silence only:
// the same process can register again and still holds its freeze (only a
// release or a delete clears it), so a DEAD row keeps the debt. The debt ends
// when the row is purged (PurgeInstances, after the purge TTL; default 15
// minutes) or the member releases. The gap that remains: a member that is
// purged and then comes back as the same process keeps its freeze and nobody
// releases it; the next prepare/release of that namespace or a restart clears it.
// A read error keeps the debt.
func (w *TransferWorker) owedMember(ctx context.Context, t cluster.Transfer, id string) (cluster.Instance, owedState) {
	failed := false
	for _, g := range []string{t.SourceGroup, t.TargetGroup} {
		members, err := w.s.instances.InstancesByGroupLite(ctx, g)
		if err != nil {
			failed = true
			continue
		}

		for _, m := range members {
			if m.ID != id {
				continue
			}

			if m.Status == cluster.InstanceDead || m.ControlURL == "" {
				return m, memberKept
			}

			return m, memberCalled
		}
	}

	if failed {
		return cluster.Instance{}, memberKept
	}

	return cluster.Instance{}, memberGone
}

// restoreCordon puts the cordon back to cordon_before. It does nothing for a
// namespace that is in the trash: the trash set its own cordon (and restore
// brings back the cordon of before the delete), and a transfer must not
// change that. The pin may be in another group by now (a repin through the
// store); the cordon this transfer set is still the transfer's to undo.
func (w *TransferWorker) restoreCordon(ctx context.Context, t cluster.Transfer) error {
	if w.s.trash != nil {
		_, trashed, err := w.s.trash.TrashedNamespace(ctx, t.Namespace)
		if err != nil {
			return err
		}

		if trashed {
			return nil
		}
	}

	if err := w.s.scopes.SetCordon(ctx, t.Namespace, t.CordonBefore); err != nil {
		return fmt.Errorf("restore cordon: %w", err)
	}

	if t.CordonBefore {
		return nil
	}

	group, ok, err := w.s.dir.Lookup(ctx, t.Namespace)
	if err != nil || !ok {
		return nil // the settings pull carries the change to every member
	}

	if leader, ok, err := w.s.instances.PrimaryOfLite(ctx, group); err == nil && ok {
		_ = w.pushCordon(ctx, group, t.Namespace, false, leader.ID)
	}

	return nil
}
