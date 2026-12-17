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
			// A step error that is not a lease loss: the lease runs out
			// by itself, and the next worker (or tick) retries the step.
			if wctx.Err() == nil {
				_ = w.s.transfers.ReleaseTransferLease(ctx, t.ID, w.owner)
			}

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
	if t.CancelRequested && t.State != cluster.TransferSwitching {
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
		return !strings.Contains(st.Message, "not the leader")
	}

	return st.Status >= 400 && st.Status < 500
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
		var err error
		if t, err = w.update(ctx, t, cluster.TransferPatch{ImportStarted: ptr(true), TargetLeader: &tgt.ID}); err != nil {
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

	members, err := w.s.instances.InstancesForNamespace(ctx, t.TargetGroup, t.Namespace)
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
func (w *TransferWorker) compareMembers(t cluster.Transfer, members []cluster.Instance) (waiting, over []string) {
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

// abort ends a transfer that has not switched (failed or cancelled): release
// both leaders (best effort, the result goes into the error text), put the
// cordon back to what it was, record the leftover copy in the target group
// if an import started, and set the final state. A failure of the cordon
// write itself is returned, so the next try repeats the whole abort.
func (w *TransferWorker) abort(ctx context.Context, t cluster.Transfer, final cluster.TransferState, reason string) (stepResult, cluster.Transfer, error) {
	notes := []string{reason}
	if src, tgt, err := w.leaders(ctx, t); err == nil {
		notes = append(notes, w.releaseNote("source", src, t), w.releaseNote("target", tgt, t))
	} else {
		notes = append(notes, "release skipped: "+err.Error())
	}

	if err := w.restoreCordon(ctx, t); err != nil {
		return stepYield, t, err
	}

	if t.ImportStarted {
		if err := w.s.transfers.RecordLeftover(ctx, t.Namespace, t.TargetGroup, t.ID, cluster.LeftoverFailedCopy); err != nil {
			return stepYield, t, err
		}
	}

	next, err := w.update(ctx, t, cluster.TransferPatch{State: &final, Error: ptr(strings.Join(notes, "; "))})
	if err == nil {
		w.s.log.Warn("namespace transfer ended", "transfer", t.ID, "namespace", t.Namespace, "state", final, "reason", reason)
		w.s.RecordEvent("warn", t.SourceGroup, "namespace-transfer", "transfer "+t.ID+" of "+t.Namespace+" "+string(final)+": "+reason)
	}

	return stepEnded, next, err
}

func (w *TransferWorker) releaseNote(side string, m cluster.Instance, t cluster.Transfer) string {
	ctx, cancel := context.WithTimeout(context.Background(), transferReleaseTimeout)
	defer cancel()
	if err := w.s.transferMembers.Release(ctx, m, t.Namespace); err != nil {
		return "release on " + side + " " + m.ID + " failed: " + err.Error()
	}

	return "released " + side + " " + m.ID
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
