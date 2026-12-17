// transfer.go — RFC-0036 step 3: the domain words of a namespace transfer
// (a move to another node group). A transfer is one row in the directory;
// a worker drives it through its states and the member routes of step 2.
//
// Nothing here talks to a database or a member. The store lives in
// cluster/pkg/postgres, the worker and the HTTP adapter in cluster/pkg/api,
// and the member calls sit behind the TransferMembers port below so a test
// can drive the whole worker with a fake (cluster/clustertest).
package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// TransferState is where a transfer is in its life (RFC-0036 §5.3).
type TransferState string

const (
	TransferChecking  TransferState = "checking"
	TransferCopying   TransferState = "copying"
	TransferComparing TransferState = "comparing"
	TransferSwitching TransferState = "switching"
	TransferDone      TransferState = "done"
	TransferFailed    TransferState = "failed"
	TransferCancelled TransferState = "cancelled"
)

// Final says that the transfer will not change again. A namespace has at
// most one transfer that is not final.
func (s TransferState) Final() bool {
	return s == TransferDone || s == TransferFailed || s == TransferCancelled
}

// TransferKindMove is the only kind built. A clone is a later step.
const TransferKindMove = "move"

// Transfer is the directory's record of one move.
type Transfer struct {
	ID          string        `json:"id"`
	Namespace   string        `json:"namespace"`
	Kind        string        `json:"kind"`
	SourceGroup string        `json:"source_group"`
	TargetGroup string        `json:"target_group"`
	State       TransferState `json:"state"`

	// Head is the row count that prepare answered on the source. nil until
	// the first prepare. It is the number that every later step must see
	// again: the compare, and the second prepare in `switching`.
	Head *int64 `json:"head,omitempty"`

	// CordonBefore is what the cordon was when the transfer was created.
	// A failed or cancelled transfer, and a finished one, put it back.
	CordonBefore bool   `json:"cordon_before"`
	Error        string `json:"error,omitempty"`
	CreatedBy    string `json:"created_by,omitempty"`

	// SourceLeader and TargetLeader are the instance ids that prepare and
	// import ran on. A different leader now means the step runs again
	// (RFC-0036 §5.3, rule for the directory).
	SourceLeader string `json:"source_leader,omitempty"`
	TargetLeader string `json:"target_leader,omitempty"`

	// RowsCopied is the head that the target leader last answered.
	RowsCopied int64 `json:"rows_copied"`
	// Attempts counts failed tries of the current step in a row.
	Attempts int `json:"attempts"`
	// ImportStarted says that an import was called at least once: the
	// target group may hold files of this namespace (a leftover, §4.2).
	ImportStarted bool `json:"import_started"`
	// CancelRequested is the operator's cancel. The worker acts on it.
	CancelRequested bool `json:"cancel_requested"`

	// TicketsEndAt is when the last write ticket that was minted before the
	// transfer began has ended and its skew has passed (§4.1). The switch
	// does not run before it.
	TicketsEndAt time.Time `json:"tickets_end_at"`
	// CompareSince is when `comparing` began; it bounds the wait.
	CompareSince *time.Time `json:"compare_since,omitempty"`
	// NextAttemptAt is when the worker may work on this transfer again.
	NextAttemptAt time.Time `json:"next_attempt_at"`

	CreatedAt  time.Time  `json:"created_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`

	// ReleaseOwed lists the instances whose release call failed when the
	// transfer ended. The worker repeats the call until it works or the member
	// is gone. While the list is not empty a member may still be frozen: the
	// console says "releasing the old group".
	ReleaseOwed []string `json:"release_owed,omitempty"`
	// ReleaseAttempts counts the sweeps that tried the owed releases.
	ReleaseAttempts int `json:"release_attempts,omitempty"`
}

// TransferNew is what a caller gives to create a transfer.
type TransferNew struct {
	Namespace   string
	TargetGroup string
	CreatedBy   string
	// TicketsWait is ticket lifetime + skews. The store adds it to ITS clock
	// after it holds the name and pin locks, so the wait starts when the
	// transfer exists, not when the caller began to build it (§4.1).
	TicketsWait time.Duration
}

// TransferPatch is a change of the worker's fields. Each pointer that is nil
// stays as it is. It is applied only by the holder of the lease.
type TransferPatch struct {
	State         *TransferState
	Head          *int64
	Error         *string
	SourceLeader  *string
	TargetLeader  *string
	RowsCopied    *int64
	Attempts      *int
	ImportStarted *bool
	CompareSince  *time.Time
	ClearCompare  bool
	NextAttemptIn *time.Duration
	ReleaseOwed   *[]string
}

// Leftover is a copy of a namespace that stays in a group after a move, or
// after a copy that failed (RFC-0036 §4.2).
type Leftover struct {
	Namespace  string    `json:"namespace"`
	Group      string    `json:"group"`
	TransferID string    `json:"transfer_id"`
	Reason     string    `json:"reason"`
	CreatedAt  time.Time `json:"created_at"`
}

// Leftover reasons.
const (
	LeftoverMoved      = "moved"       // the old copy in the source group
	LeftoverFailedCopy = "failed_copy" // files in the target group of a transfer that did not finish
)

var (
	// ErrTargetHasLeftover refuses a repin into a group that holds an old copy
	// of the name (RFC-0036 §4.2, rule 2).
	ErrTargetHasLeftover = errors.New("the group holds an old copy of this namespace")

	// ErrTransferRunning refuses a second transfer of a namespace, and any
	// action that §4.3 forbids while a transfer runs.
	ErrTransferRunning = errors.New("a transfer of this namespace runs")

	// ErrTransferLeaseLost tells a worker that another worker holds the
	// transfer now. It must stop and touch nothing.
	ErrTransferLeaseLost = errors.New("transfer: the lease is held by another worker")

	// ErrTransferNotFound answers an id that no transfer has.
	ErrTransferNotFound = errors.New("transfer: not found")

	// ErrTransferSwitchRefused means that the switching transaction found
	// the namespace changed (another group, not cordoned, in the trash).
	// Nothing was written.
	ErrTransferSwitchRefused = errors.New("transfer: the namespace changed; the switch was refused")

	// ErrTransferTooLate refuses a cancel after `switching` began.
	ErrTransferTooLate = errors.New("transfer: it is switching and cannot be cancelled")
)

// TransferRunningError is ErrTransferRunning with the transfer that runs,
// so an answer can name it (§4.3: "each names the transfer").
type TransferRunningError struct{ Transfer Transfer }

func (e *TransferRunningError) Error() string {
	return "a transfer of this namespace runs (" + e.Transfer.ID + ", " + string(e.Transfer.State) + ")"
}

func (e *TransferRunningError) Is(target error) bool { return target == ErrTransferRunning }

// TransferPrepared is a member's answer to prepare (step 2).
type TransferPrepared struct {
	Head      int64 `json:"head"`
	Watermark int64 `json:"watermark"`
}

// TransferImported is a member's answer to import (step 2).
type TransferImported struct {
	Head int64 `json:"head"`
	Done bool  `json:"done"`
}

// MemberStatusError is a member answering with an HTTP status that is not
// 200. The worker decides from the status what to do (retry, or fail).
type MemberStatusError struct {
	Status  int
	Message string
}

func (e *MemberStatusError) Error() string {
	return fmt.Sprintf("member answered HTTP %d: %s", e.Status, e.Message)
}

// TransferMembers is the port for the calls of a transfer to a member's
// admin routes (node/cmd/statefs-member/transfer_routes.go and the cordon
// route). The HTTP adapter is in cluster/pkg/api; the fake is in
// cluster/clustertest. A call that the member answers with a status other
// than 200 returns a *MemberStatusError; a transport error is any other
// error.
type TransferMembers interface {
	// Prepare seals the tail of the namespace on the source leader and
	// answers the head. kind is "move".
	Prepare(ctx context.Context, member Instance, namespace, kind string) (TransferPrepared, error)

	// Import copies the namespace from source (the feed address of the
	// source leader) to the target leader, up to head.
	Import(ctx context.Context, member Instance, namespace, source string, head int64) (TransferImported, error)

	// Release lifts the freeze and the importing mark. Idempotent.
	Release(ctx context.Context, member Instance, namespace string) error

	// Cordon pushes the write freeze (or its end) to one member.
	Cordon(ctx context.Context, member Instance, namespace string, cordoned bool) error
}
