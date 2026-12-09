package cluster

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrNoCandidates is returned by a Placement when given an empty candidate set.
	ErrNoCandidates = errors.New("placement: no candidate nodes")

	// ErrNoNodes is returned by the Router when a new namespace must be placed but
	// no nodes are currently active.
	ErrNoNodes = errors.New("router: no active nodes")

	// ErrNodeUnavailable is returned by the Router when a namespace is pinned to a
	// node that is not currently active. The Router fails closed rather than
	// re-routing a node-bound namespace to a node that lacks its manifest.
	ErrNodeUnavailable = errors.New("router: owning node unavailable")

	// ErrNodeNotFound is returned by a NodeRegistry lookup for an unknown node id.
	ErrNodeNotFound = errors.New("registry: node not found")
	// ErrGroupHasPrimary refuses a leaderless-only promotion (the reaper's)
	// because a live PRIMARY exists at promote time: one installed after
	// the reaper's snapshot, by a switchover or another sweeper (DB-3).
	ErrGroupHasPrimary = errors.New("registry: group already has a live primary")

	// ErrStaleHeartbeat is returned when a heartbeat's seq is not newer than the
	// stored one (D4-12): a delayed or retried report must never overwrite
	// fresher marks — marks feed candidate choice at promotion.
	ErrStaleHeartbeat = errors.New("directory: stale heartbeat (seq regression)")
)

// Pending-delete timing (RFC-0029 §6.1 C3 steps 2 and 7). The directory
// signs every entry it serves with an expiry PendingDeleteTTL out; a member
// tolerates PendingDeleteSkew of clock difference (ticket.DefaultSkew; a
// test pins the two equal). A namespace whose last pending row cleared
// stays unusable for PendingDeleteQuarantine, so no signed entry for the
// old namespace can still be valid when a new one takes the name (I-6).
const (
	PendingDeleteTTL  = 10 * time.Minute
	PendingDeleteSkew = 30 * time.Second

	// PendingDeleteQuarantine must outlast the LAST moment any member
	// could still accept an entry signed for the old name. The member
	// (node/pendingdelete.go) spends the skew twice: it accepts an entry
	// up to PendingDeleteSkew past expires_at on its own clock, and it
	// applies while its clock is up to PendingDeleteSkew behind the
	// directory's. An entry signed at S is therefore accepted until
	// S + TTL + 2*skew on the directory's clock = S + 11m. On top of that
	// sit the time between the row read and the signature, two directory
	// replicas' clock difference (one signs, another quarantines, a third
	// pins) and second truncation of DirectoryUnix; one minute of margin
	// covers them. 11m, the RFC's "lifetime plus skew", left zero margin.
	PendingDeleteQuarantine = 12 * time.Minute

	// MaxDeletesAppliedPerBeat caps how many pending_ids one heartbeat may
	// ask the directory to clear; the rest ride the next beat.
	MaxDeletesAppliedPerBeat = 1024
)

// The quarantine must cover the entry lifetime plus the member's two uses
// of the skew: this fails to compile if someone shortens it below that.
const _ = uint(PendingDeleteQuarantine - (PendingDeleteTTL + 2*PendingDeleteSkew))

// ErrUnappliedDeletes is what a promotion answers when the candidate still
// has unconfirmed pending deletes (RFC-0029 I-4). Match with errors.Is; the
// concrete *UnappliedDeletesError names the instance and namespaces.
var ErrUnappliedDeletes = errors.New("registry: candidate has unapplied deletes")

// UnappliedDeletesError is the typed form of ErrUnappliedDeletes.
type UnappliedDeletesError struct {
	Instance   string
	Namespaces []string
}

func (e *UnappliedDeletesError) Error() string {
	n := len(e.Namespaces)
	noun := "unapplied delete"
	if n != 1 {
		noun += "s"
	}

	return fmt.Sprintf("%s has %d %s (%s); it applies on its next settings pull",
		e.Instance, n, noun, strings.Join(e.Namespaces, ", "))
}

func (e *UnappliedDeletesError) Is(target error) bool { return target == ErrUnappliedDeletes }

// ErrNamespaceDeleting refuses to create a pin for a name that is still
// being deleted on some member, or is inside the quarantine after its last
// pending row cleared (RFC-0029 I-6).
var ErrNamespaceDeleting = errors.New("directory: namespace still being deleted")

// NamespaceDeletingError is the typed form of ErrNamespaceDeleting.
// Instances names the members still owing the delete; it is empty during
// the post-clear quarantine.
type NamespaceDeletingError struct {
	Namespace string
	Instances []string
}

func (e *NamespaceDeletingError) Error() string {
	if len(e.Instances) == 0 {
		return "namespace still being deleted (quarantined after the last member confirmed)"
	}

	return "namespace still being deleted (on " + strings.Join(e.Instances, ", ") + ")"
}

func (e *NamespaceDeletingError) Is(target error) bool { return target == ErrNamespaceDeleting }

// ErrInstanceRetired refuses a registration under an instance id the
// operator released (RFC-0029 §7).
var ErrInstanceRetired = errors.New("registry: instance id retired")

// ErrInstanceLive refuses the operator's release of a member that is on
// the roster and not DEAD (RFC-0029 §7): a live member clears its own
// deletes on its next settings pull, and releasing it would retire an id
// that is running. Match with errors.Is; *InstanceLiveError names it.
var ErrInstanceLive = errors.New("registry: instance is live")

// InstanceLiveError is the typed form of ErrInstanceLive.
type InstanceLiveError struct{ Instance string }

func (e *InstanceLiveError) Error() string {
	return e.Instance + " is live; it clears its own deletes on its next pull"
}

func (e *InstanceLiveError) Is(target error) bool { return target == ErrInstanceLive }

// ErrInstanceOtherGroup refuses the operator's release of a member under a
// group it does not belong to (RFC-0029 §7): the roster, the departed
// record or the pending rows know it under ANOTHER group, and releasing it
// from the wrong one would retire the id while the right group's rows
// stayed. Match with errors.Is; *InstanceGroupError names both.
var ErrInstanceOtherGroup = errors.New("registry: instance belongs to another group")

// InstanceGroupError is the typed form of ErrInstanceOtherGroup: Group is
// the group the instance is known under.
type InstanceGroupError struct{ Instance, Group string }

func (e *InstanceGroupError) Error() string {
	return e.Instance + " belongs to group " + e.Group
}

func (e *InstanceGroupError) Is(target error) bool { return target == ErrInstanceOtherGroup }

// ErrDeleteRaced refuses a teardown whose group changed between the
// member fan-out and the unpin transaction: the pin moved to another
// group, or a member the fan-out could not reach is now the group's live
// PRIMARY (promoted meanwhile). Writing a pending row for a live primary
// would break I-4, so the teardown keeps the pin and the caller retries;
// the retry's fan-out reaches the new primary.
var ErrDeleteRaced = errors.New("directory: the group changed during the delete; the pin is kept, retry")

// PendingDeleteRow is one stored pending delete: this member still owes
// the namespace's deletion.
type PendingDeleteRow struct {
	ID        string
	Instance  string
	Namespace string
}
