package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/quantumwake/statefs/pkg/types"
)

// ErrPositionGap is returned by AppendAt when the batch starts BEYOND the
// namespace's current head — rows in between are missing. That is a protocol
// violation on the replication stream (entries arrive in order), so the caller
// must re-handshake/resubscribe from its durable position rather than continue.
var ErrPositionGap = errors.New("statefs: AppendAt position beyond current head (gap)")

// AppendAt is the idempotent replica-apply path (seam 2d): append records whose
// FIRST row is the global position `position`. Because the replication stream is
// a single ordered log and offset ≡ global row number, dedup is pure arithmetic
// against the namespace head — no token table:
//
//   - head == position            → normal append.
//   - head >  position (overlap)  → the first head−position records were already
//     applied (an at-least-once redelivery, e.g. re-subscribing from an older
//     durable mark after a crash); they are SKIPPED and only the unseen suffix is
//     appended. A fully-duplicate batch appends nothing.
//   - head <  position (gap)      → ErrPositionGap; the caller must resync.
//
// The returned AppendResult always describes the FULL batch range
// [position, position+len(records)-1], whether or not a prefix was deduped, so a
// replica can advance its applied mark to RowEnd+1 unconditionally.
//
// Requires WAL mode (replicas run WAL-enabled; the non-WAL path writes one block
// per append and has no use for positional redelivery).
//
//	namespace the log being replicated into.
//	records   the redelivered batch, in original order.
//	position  the batch's FIRST row's absolute position on the leader's
//	          log. At/below our head = idempotent dedupe (already-applied
//	          prefix skipped); above it = ErrPositionGap (never applied).
func (e *Engine) AppendAt(
	ctx context.Context,
	namespace string,
	records []types.Record,
	position int64) (*types.AppendResult, error) {
	return e.AppendAtSince(ctx, namespace, e.DeleteToken(namespace), records, position)
}

// AppendAtSince is AppendAt for a batch whose work began at token
// (DeleteToken): the follow loop takes it before its install-guard check
// (RFC-0029 C3 step 9), so a delete that guard did not yet show still
// refuses the batch, with ErrNamespaceDeleted, before it recreates anything
// of the namespace.
func (e *Engine) AppendAtSince(
	ctx context.Context,
	namespace string,
	token uint64,
	records []types.Record,
	position int64) (*types.AppendResult, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	done, err := e.enter()
	if err != nil {
		return nil, err
	}

	defer done()
	if len(records) == 0 {
		return nil, fmt.Errorf("no records to append")
	}
	if err := validateRecords(records); err != nil {
		return nil, err
	}
	if position < 0 {
		return nil, fmt.Errorf("statefs: AppendAt negative position %d", position)
	}
	if !e.config.WALEnabled {
		return nil, fmt.Errorf("statefs: AppendAt requires WALEnabled (replica apply is a WAL-mode path)")
	}

	// RFC-0029 C3 step 9. The token was taken before the lock was awaited
	// (by the caller, before its skip check); a DeleteNamespace that began
	// since moves the generation, and the batch (a straggler from a stream
	// the delete outlived, which the install guard's skip check can miss
	// just before the guard goes up) must not recreate the namespace. At
	// position 0 it would open it; past 0 it would still open a fresh WAL
	// segment under <ns>/wal/ (ensureActive) before the position gap is
	// seen, and that empty directory makes the deleted name look present.
	// Under the lock no delete runs, so the compare here is the commit
	// point, whatever the position.
	if e.beforeCommit != nil {
		e.beforeCommit("append-at")
	}

	lock := e.getNamespaceLock(namespace)
	lock.Lock()
	defer lock.Unlock()

	if e.deletedSince(namespace, token) {
		return nil, ErrNamespaceDeleted
	}

	if err := e.WALDamage(namespace); err != nil {
		return nil, err
	}

	h, _ := e.nsHandleFor(namespace, true)
	active, err := e.ensureActive(ctx, namespace, h)
	if err != nil {
		return nil, err
	}
	head := active.nextRow()

	skip := head - position
	if skip < 0 {
		return nil, fmt.Errorf("%w: position=%d head=%d namespace=%q", ErrPositionGap, position, head, namespace)
	}

	full := &types.AppendResult{
		Namespace: namespace,
		RowStart:  position,
		RowEnd:    position + int64(len(records)) - 1,
		RowCount:  len(records),
	}
	if skip >= int64(len(records)) {
		// Entire batch already applied — idempotent no-op.
		e.logger.Debug("wal append-at: full duplicate skipped",
			"namespace", namespace, "position", position, "rows", len(records), "head", head)
		return full, nil
	}
	if skip > 0 {
		e.logger.Debug("wal append-at: deduped overlapping prefix",
			"namespace", namespace, "position", position, "skipped", skip, "head", head)
		records = records[skip:]
	}
	// enforceWriteBudget=false: a replica applies what the leader already
	// committed and must never be refused by ITS OWN write budget (RFC-0022
	// D-M8) — see appendWALLocked's doc comment.
	if _, err := e.appendWALLocked(ctx, namespace, h, active, records, false); err != nil {
		return nil, err
	}
	return full, nil
}
