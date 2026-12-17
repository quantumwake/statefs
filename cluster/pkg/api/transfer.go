// transfer.go — RFC-0036 step 3, the directory's HTTP side of moving a
// namespace to another node group: the store port, the operator-console
// routes, the checks before the start (§5.4) and the refusals that apply
// while a transfer runs (§4.3, §5.2). The worker that drives a transfer is
// in transferworker.go; the calls to members are in transfermembers.go.
//
// Routes (operator console credential only, authorizeConsole, like the
// RFC-0023 move; no other credential is accepted):
//
//	POST /api/v1/cluster/namespaces/{ns}/transfers   {target_group, dry_run}
//	GET  /api/v1/cluster/namespaces/{ns}/transfers   the history
//	GET  /api/v1/cluster/transfers/{id}
//	POST /api/v1/cluster/transfers/{id}/cancel
//
// dry_run defaults to TRUE, as for the RFC-0023 move: a body that leaves it
// out checks and starts nothing.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// TransferStore is the store surface of a transfer. The Postgres Store
// satisfies it; nil = transfers are off (503).
type TransferStore interface {
	CreateTransfer(ctx context.Context, in cluster.TransferNew) (cluster.Transfer, error)
	TransferByID(ctx context.Context, id string) (cluster.Transfer, bool, error)
	ActiveTransferOf(ctx context.Context, namespace string) (cluster.Transfer, bool, error)
	TransfersOf(ctx context.Context, namespace string, limit int) ([]cluster.Transfer, error)
	ClaimTransfer(ctx context.Context, owner string, lease time.Duration) (cluster.Transfer, bool, error)
	RenewTransferLease(ctx context.Context, id, owner string, lease time.Duration) error
	ReleaseTransferLease(ctx context.Context, id, owner string) error
	UpdateTransfer(ctx context.Context, id, owner string, p cluster.TransferPatch) (cluster.Transfer, error)
	RequestTransferCancel(ctx context.Context, id string) (cluster.Transfer, error)
	SwitchTransfer(ctx context.Context, id, owner string) error
	OwedReleases(ctx context.Context, limit int) ([]cluster.Transfer, error)
	SettleRelease(ctx context.Context, id string, remaining []string, retryIn time.Duration) error
	RecordLeftover(ctx context.Context, namespace, group, transferID, reason string) error
	LeftoverIn(ctx context.Context, namespace, group string) (reason string, sameLife, found bool, err error)
	// TargetMembersOn is the compare's read of a group's members: their
	// position on one namespace, without the pin join (see the store).
	TargetMembersOn(ctx context.Context, group, namespace string) ([]cluster.Instance, error)
}

// WithTransfers turns the namespace transfer on. The members are called
// over HTTP with the cluster credential; WithTransferMembers swaps that.
func (s *Server) WithTransfers(store TransferStore) *Server {
	s.transfers = store
	s.transferMembers = NewHTTPTransferMembers(s.cluster)
	s.transferMargin = 2 * ticket.DefaultSkew
	return s
}

// WithTransferMembers replaces the port for the member calls (a test's fake).
func (s *Server) WithTransferMembers(m cluster.TransferMembers) *Server {
	s.transferMembers = m
	return s
}

// SetTransferTicketMargin sets the wait, after the ticket lifetime, before
// the switch (default: two clock skews, §4.1). For tests.
func (s *Server) SetTransferTicketMargin(d time.Duration) { s.transferMargin = d }

// transfersEnabled answers 503 when the deployment has no transfer store or
// no group roster to find leaders in.
func (s *Server) transfersEnabled(w http.ResponseWriter) bool {
	if s.transfers == nil || s.instances == nil || s.transferMembers == nil {
		writeError(w, http.StatusServiceUnavailable, "namespace transfer not enabled")
		return false
	}

	return true
}

// refuseIfTransferring answers 409 transfer_running for an action that
// RFC-0036 §4.3 forbids while a transfer runs: it names the transfer, and an
// operator can cancel it. true = refused (or failed to read, answered 500).
func (s *Server) refuseIfTransferring(w http.ResponseWriter, r *http.Request, ns string) bool {
	if s.transfers == nil {
		return false
	}

	t, found, err := s.transfers.ActiveTransferOf(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if !found {
		return false
	}

	writeJSON(w, http.StatusConflict, map[string]any{
		"error": "a transfer of this namespace runs", "code": "transfer_running",
		"namespace": ns, "transfer_id": t.ID, "state": t.State,
	})
	return true
}

// transferRequest is the wire body of the create route.
type transferRequest struct {
	TargetGroup string `json:"target_group"`
	DryRun      *bool  `json:"dry_run"`
}

// Refusal codes of the check before the start (§5.4).
const (
	refuseNamespaceDeleted = "namespace_deleted"
	refuseTransferRunning  = "transfer_running"
	refuseSameGroup        = "same_group"
	refuseTargetUnknown    = "target_unknown"
	refuseTargetCordoned   = "target_cordoned"
	refuseTargetNoLeader   = "target_no_leader"
	refuseSourceNoLeader   = "source_no_leader"
	refuseTargetNoSpace    = "target_no_space"
	refuseTargetLeftover   = "target_has_old_copy"
	refuseTicketsOff       = "tickets_off"
)

type transferRefusal struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// transferCheck is the answer of the check before the start.
type transferCheck struct {
	Namespace   string `json:"namespace"`
	SourceGroup string `json:"source_group"`
	TargetGroup string `json:"target_group"`
	OK          bool   `json:"ok"`
	// SizeBytes is what the source leader last reported for the namespace
	// (0 when it has reported none). NeededBytes is SizeBytes plus 20%.
	SizeBytes   int64 `json:"size_bytes"`
	NeededBytes int64 `json:"needed_bytes"`
	// SizeKnown is false when the source leader has reported no size for the
	// namespace: SizeBytes is then 0 and the disk test was NOT run. A gap
	// says so.
	SizeKnown bool `json:"size_known"`
	// TargetFreeBytes is the smallest free disk that a live member of the
	// target group reported; nil when none reported one (not a refusal).
	TargetFreeBytes *int64            `json:"target_free_bytes,omitempty"`
	Refusals        []transferRefusal `json:"refusals"`
	// Gaps names what this check cannot see (see the RFC, §5.4).
	Gaps []string `json:"gaps,omitempty"`
}

func (c *transferCheck) refuse(code, msg string) {
	c.Refusals = append(c.Refusals, transferRefusal{Code: code, Message: msg})
}

// checkTransfer runs the §5.4 checks. found=false: the namespace is not
// pinned (the route answers 404). It writes nothing.
func (s *Server) checkTransfer(ctx context.Context, ns, target string) (c transferCheck, found bool, err error) {
	c = transferCheck{Namespace: ns, TargetGroup: target, Refusals: []transferRefusal{}}
	source, pinned, err := s.dir.Lookup(ctx, ns)
	if err != nil || !pinned {
		return c, false, err
	}

	c.SourceGroup = source
	if err := s.checkTransferNamespace(ctx, &c, ns, target); err != nil {
		return c, true, err
	}

	if err := s.checkTransferGroups(ctx, &c, ns, source, target); err != nil {
		return c, true, err
	}

	if s.ticketSigner == nil {
		c.refuse(refuseTicketsOff, "the directory does not mint tickets, so a member cannot refuse a write for another group")
	}

	// The members do not report their version, so the check cannot tell a
	// member older than this feature. Step 1 must be live on all members
	// before the first transfer (RFC-0036 §9); the operator makes sure.
	c.Gaps = append(c.Gaps, "member versions are not reported; the check cannot see a member older than the group check")
	c.OK = len(c.Refusals) == 0
	return c, true, nil
}

func (s *Server) checkTransferNamespace(ctx context.Context, c *transferCheck, ns, target string) error {
	if s.trash != nil {
		if _, trashed, err := s.trash.TrashedNamespace(ctx, ns); err != nil {
			return err
		} else if trashed {
			c.refuse(refuseNamespaceDeleted, "the namespace is in the trash")
		}
	}

	if t, running, err := s.transfers.ActiveTransferOf(ctx, ns); err != nil {
		return err
	} else if running {
		c.refuse(refuseTransferRunning, "the namespace has a transfer ("+t.ID+")")
	}

	if c.SourceGroup == target {
		c.refuse(refuseSameGroup, "the namespace is in this group already")
	}

	return nil
}

func (s *Server) checkTransferGroups(ctx context.Context, c *transferCheck, ns, source, target string) error {
	if _, ok, err := s.instances.PrimaryOf(ctx, source); err != nil {
		return err
	} else if !ok {
		c.refuse(refuseSourceNoLeader, "the source group has no leader")
	} else if err := s.sourceSize(ctx, c, ns, source); err != nil {
		return err
	}

	node, ok, err := s.reg.Get(ctx, target)
	if err != nil {
		return err
	}

	if !ok {
		c.refuse(refuseTargetUnknown, "the target group does not exist")
		return nil
	}

	if node.Status != cluster.NodeActive {
		c.refuse(refuseTargetCordoned, "the target group is cordoned")
	}

	if _, ok, err := s.instances.PrimaryOfLite(ctx, target); err != nil {
		return err
	} else if !ok {
		c.refuse(refuseTargetNoLeader, "the target group has no leader")
	}

	if err := s.checkTargetSpace(ctx, c, target); err != nil {
		return err
	}

	// Only a finished move leaves a full, frozen old copy: that one blocks a
	// move back (§4.2). A failed copy is a prefix of the same history at most:
	// the import resumes on it, or refuses when it holds other data (the
	// member says so and the transfer fails with that text).
	reason, sameLife, left, err := s.transfers.LeftoverIn(ctx, ns, target)
	if err != nil {
		return err
	}

	switch {
	case left && reason == cluster.LeftoverMoved:
		c.refuse(refuseTargetLeftover, "the target group still has the old copy of this namespace from an earlier move")
	case left && !sameLife:
		// The name was deleted and created again. A follower of the target may
		// hold rows of the earlier life, and the import checks only the leader.
		c.refuse(refuseTargetLeftover, "the target group holds files of an earlier namespace with this name")
	}

	return nil
}

// sourceSize reads the footprint that the source leader last reported.
func (s *Server) sourceSize(ctx context.Context, c *transferCheck, ns, source string) error {
	leader, ok, err := s.instances.PrimaryOf(ctx, source)
	if err != nil || !ok {
		return err
	}

	size, known := leader.Sizes[ns]
	c.SizeKnown = known
	if !known {
		c.Gaps = append(c.Gaps, "the source leader has reported no size for this namespace; the disk space of the target was not tested")
		return nil
	}

	c.SizeBytes = size.TotalBytes
	c.NeededBytes = c.SizeBytes + c.SizeBytes/5
	return nil
}

// checkTargetSpace refuses when a live member of the target group reports
// less free disk than the namespace needs plus 20% (§5.4). A member that
// reports no disk figure is not a refusal; the answer shows the gap.
func (s *Server) checkTargetSpace(ctx context.Context, c *transferCheck, target string) error {
	members, err := s.instances.InstancesByGroup(ctx, target)
	if err != nil {
		return err
	}

	for _, m := range members {
		if m.Status == cluster.InstanceDead || m.Resources == nil || m.Resources.DiskTotalBytes <= 0 {
			continue
		}

		free := m.Resources.DiskFreeBytes
		if c.TargetFreeBytes == nil || free < *c.TargetFreeBytes {
			f := free
			c.TargetFreeBytes = &f
		}
	}

	if c.SizeKnown && c.TargetFreeBytes != nil && *c.TargetFreeBytes < c.NeededBytes {
		c.refuse(refuseTargetNoSpace, "a member of the target group has less free disk than the namespace needs plus 20%")
	}

	return nil
}

// handleTransferCreate: POST /api/v1/cluster/namespaces/{ns}/transfers.
func (s *Server) handleTransferCreate(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConsole(w, r) || !s.transfersEnabled(w) {
		return
	}

	var req transferRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || req.TargetGroup == "" {
		writeError(w, http.StatusBadRequest, `body must be {"target_group":"...","dry_run":true|false}`)
		return
	}

	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	}

	ns := r.PathValue("ns")
	check, found, err := s.checkTransfer(r.Context(), ns, req.TargetGroup)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !found {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	if dryRun {
		writeJSON(w, http.StatusOK, map[string]any{"dry_run": true, "check": check})
		return
	}

	if !check.OK {
		writeJSON(w, http.StatusConflict, map[string]any{"dry_run": false, "check": check})
		return
	}

	t, err := s.transfers.CreateTransfer(r.Context(), cluster.TransferNew{
		Namespace: ns, TargetGroup: req.TargetGroup, CreatedBy: consoleActor,
		TicketsWait: s.ticketTTL + s.transferMargin,
	})
	if errors.Is(err, cluster.ErrTransferRunning) {
		check.OK = false
		check.refuse(refuseTransferRunning, err.Error())
		writeJSON(w, http.StatusConflict, map[string]any{"dry_run": false, "check": check})
		return
	}

	if errors.Is(err, postgres.ErrTransferSameGroup) {
		check.OK = false
		check.refuse(refuseSameGroup, err.Error())
		writeJSON(w, http.StatusConflict, map[string]any{"dry_run": false, "check": check})
		return
	}

	if errors.Is(err, postgres.ErrNamespaceAlreadyDeleted) || errors.Is(err, postgres.ErrNamespaceNotPinned) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.RecordEvent("warn", req.TargetGroup, "namespace-transfer", "transfer "+t.ID+" of "+ns+" from "+t.SourceGroup+" to "+t.TargetGroup+" created")
	s.log.Info("namespace transfer created", "transfer", t.ID, "namespace", ns, "source", t.SourceGroup, "target", t.TargetGroup)
	writeJSON(w, http.StatusAccepted, map[string]any{"dry_run": false, "check": check, "transfer": t})
}

// handleTransferList: GET /api/v1/cluster/namespaces/{ns}/transfers.
func (s *Server) handleTransferList(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConsole(w, r) || !s.transfersEnabled(w) {
		return
	}

	list, err := s.transfers.TransfersOf(r.Context(), r.PathValue("ns"), 50)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if list == nil {
		list = []cluster.Transfer{}
	}

	writeJSON(w, http.StatusOK, map[string]any{"count": len(list), "transfers": list})
}

// handleTransferGet: GET /api/v1/cluster/transfers/{id}.
func (s *Server) handleTransferGet(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConsole(w, r) || !s.transfersEnabled(w) {
		return
	}

	t, found, err := s.transfers.TransferByID(r.Context(), r.PathValue("id"))
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !found {
		writeError(w, http.StatusNotFound, "unknown transfer")
		return
	}

	writeJSON(w, http.StatusOK, t)
}

// handleTransferCancel: POST /api/v1/cluster/transfers/{id}/cancel. It marks
// the transfer; the worker releases both groups, puts the cordon back and
// ends it as `cancelled`. Not allowed once the state is `switching` (409).
func (s *Server) handleTransferCancel(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeConsole(w, r) || !s.transfersEnabled(w) {
		return
	}

	t, err := s.transfers.RequestTransferCancel(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, cluster.ErrTransferNotFound):
		writeError(w, http.StatusNotFound, "unknown transfer")
	case errors.Is(err, cluster.ErrTransferTooLate):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "code": "transfer_switching", "transfer": t})
	case err != nil:
		s.writeInternal(w, r, err)
	default:
		s.log.Info("namespace transfer cancel requested", "transfer", t.ID, "namespace", t.Namespace)
		writeJSON(w, http.StatusAccepted, t)
	}
}
