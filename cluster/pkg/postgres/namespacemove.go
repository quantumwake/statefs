// namespacemove.go — RFC-0023: an operator's bulk move of namespaces
// between tenants. A move never reads, writes, copies or deletes a byte
// of namespace DATA (I-1): it rewrites exactly what RFC-0023 §1 names —
// the pin's tenant_id, owner_membership_id, the scope blob's "tenant"
// key, and the grant rows — plus one audit row per namespace, all in one
// transaction per batch. A team grant does not move. The move removes it
// and records it (RFC-0039 §6.2). Only a reversal of that move restores
// it. planNamespaceMove is the ONE function that
// builds the plan; MoveNamespaces runs it under row locks and, for a
// real run with no refusals, executes exactly what it found (I-3) in the
// same transaction; ReverseNamespaceMove reads the audit rows back and
// restores them exactly (I-5).
package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/lib/pq"
)

// SeatRef names a seat by identity AND tenant — never a bare username,
// because one username may hold a seat in both the source and the
// target tenant and the username alone does not say which is meant
// (RFC-0023 §1: "the owners map is a map of seats").
type SeatRef struct {
	Username string `json:"username"`
	Tenant   string `json:"tenant"`
}

// GrantOutcome is what a move (or the dry run that describes it) does to
// one grant on one moved namespace.
type GrantOutcome struct {
	Username string   `json:"username"`
	Access   string   `json:"access"`
	Kinds    []string `json:"kinds,omitempty"` // RFC-0035; they move with the grant
	MappedTo *SeatRef `json:"mapped_to,omitempty"`
	Dropped  bool     `json:"dropped"`
}

// NamespaceMoveItem is one namespace's plan — and, once a real run has
// executed it, its outcome (the two are the same shape, per I-3).
// Refusal is one of the stable codes RFC-0023 §6.3 names; "" = movable.
type NamespaceMoveItem struct {
	Namespace          string             `json:"namespace"`
	DisplayName        string             `json:"display_name,omitempty"`
	OldOwner           *SeatRef           `json:"old_owner,omitempty"`
	NewOwner           *SeatRef           `json:"new_owner,omitempty"`
	Grants             []GrantOutcome     `json:"grants,omitempty"`
	TeamGrants         []TeamGrantOutcome `json:"team_grants,omitempty"`
	Cordoned           bool               `json:"cordoned"`
	ApplicationCreated bool               `json:"application_created"`
	Refusal            string             `json:"refusal,omitempty"`
}

// NamespaceMoveTotals summarises a plan for the console's dry-run header.
type NamespaceMoveTotals struct {
	Namespaces        int `json:"namespaces"`
	Movable           int `json:"movable"`
	Refused           int `json:"refused"`
	GrantsMapped      int `json:"grants_mapped"`
	GrantsDropped     int `json:"grants_dropped"`
	TeamGrantsRemoved int `json:"team_grants_removed,omitempty"`
}

// TeamGrantOutcome is one team grant a move removes. A team stays in
// its organization, so the grant is not mapped. Dropped is always true.
type TeamGrantOutcome struct {
	TeamID  string   `json:"team_id"`
	Name    string   `json:"name"`
	Access  string   `json:"access"`
	Kinds   []string `json:"kinds,omitempty"`
	Dropped bool     `json:"dropped"`
}

// NamespaceMovePlan is what a dry run answers, and — byte for byte,
// modulo BatchID and DryRun — what a real run reports back (I-3).
type NamespaceMovePlan struct {
	BatchID    string              `json:"batch_id"`
	FromTenant string              `json:"from_tenant"`
	ToTenant   string              `json:"to_tenant"`
	DryRun     bool                `json:"dry_run"`
	Namespaces []NamespaceMoveItem `json:"namespaces"`
	Totals     NamespaceMoveTotals `json:"totals"`
}

// NamespaceMoveRequest is the planner's input — the wire request, plus
// the resolved actor name for the audit trail (RFC-0023 §6.2, moved_by).
type NamespaceMoveRequest struct {
	FromTenant   string
	ToTenant     string
	Namespaces   []string // ignored when All is true
	All          bool
	Owners       map[string]string // old username -> new username
	DefaultOwner string
	GrantsMode   string // "map" | "drop"
	DryRun       bool
	MovedBy      string
	// Note is a short free-text operator note (≤200 characters, enforced
	// at the API layer), stored on every audit row this call writes: the
	// operator console's login is one shared credential, not individual
	// accounts, so this is how "who/why" survives instead of an acting
	// identity.
	Note string
}

// Refusal codes (RFC-0023 §6.3) — a stable vocabulary a console or a
// script may switch on, never a free-form message.
const (
	MoveRefusalNotInFromTenant = "not_in_from_tenant"
	MoveRefusalNotFound        = "not_found"
	MoveRefusalNoOwner         = "no_owner"
	MoveRefusalOwnerNotSeated  = "owner_not_seated"
	MoveRefusalNameCollision   = "name_collision"
	MoveRefusalTargetIsCluster = "target_is_cluster_tenant"
	MoveRefusalSameTenant      = "same_tenant"
	// MoveRefusalNamespaceDeleted: the namespace is in the trash. A
	// move is a lifecycle change like any other, and every lifecycle
	// change waits for a restore (the API's 409 namespace_deleted uses
	// the same code). Read under the pin lock, so a delete committing
	// mid-plan cannot slip a trashed namespace into another tenant.
	MoveRefusalNamespaceDeleted = "namespace_deleted"
	// MoveRefusalTransferRunning: a transfer of the namespace to another
	// node group runs (RFC-0036 §4.3). A change of organization would race
	// with the switch; the operator cancels the transfer first.
	MoveRefusalTransferRunning = "transfer_running"
)

// ErrNamespaceMoveRefused marks a real run that refused the whole batch
// (I-4): plan.Totals.Refused > 0 and nothing was written. A dry run
// never returns this — it always answers its plan (RFC-0023 §6.3).
var ErrNamespaceMoveRefused = errors.New("namespace move: batch refused")

// ErrUnknownTenant marks a from_tenant/to_tenant slug that names no
// tenant at all — a caller mistake with no per-namespace plan to show,
// unlike every other refusal in this file.
var ErrUnknownTenant = errors.New("namespace move: unknown tenant")

// ErrTooManyNamespaces marks a batch over the operator console's proxy
// timeout budget (RFC-0023 §6.3, §8: 180s at the nginx layer) before any
// row is even locked.
var ErrTooManyNamespaces = errors.New("namespace move: too many namespaces in one batch")

// MaxMoveBatch bounds a single call (RFC-0023 §6.3): "refuse more than
// 5,000 namespaces in one call with a clear 400".
const MaxMoveBatch = 5000

// MoveNamespaces is the RFC-0023 move. planNamespaceMove runs under the
// SAME transaction and row locks for a dry run and a real run alike (one
// function, one code path, per I-3): a dry run rolls the transaction
// back the moment the plan is built and never writes; a real run with
// any refusal rolls back too (I-4, ErrNamespaceMoveRefused); a real run
// with none executes exactly the locked plan and commits, writing one
// audit row per namespace.
func (s *Store) MoveNamespaces(ctx context.Context, req NamespaceMoveRequest) (NamespaceMovePlan, error) {
	if req.All && len(req.Namespaces) > 0 {
		return NamespaceMovePlan{}, errors.New("namespace move: namespaces and all are mutually exclusive")
	}

	if !req.All && len(req.Namespaces) > MaxMoveBatch {
		return NamespaceMovePlan{}, ErrTooManyNamespaces
	}

	if req.GrantsMode == "" {
		req.GrantsMode = "map"
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return NamespaceMovePlan{}, fmt.Errorf("move namespaces: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	plan, err := planNamespaceMove(ctx, tx, req)
	if err != nil {
		return NamespaceMovePlan{}, err
	}

	if req.All && len(plan.Namespaces) > MaxMoveBatch {
		return NamespaceMovePlan{}, ErrTooManyNamespaces
	}

	if req.DryRun {
		return plan, nil
	}

	if plan.Totals.Refused > 0 {
		return plan, ErrNamespaceMoveRefused
	}

	if err := executeNamespaceMove(ctx, tx, req, &plan); err != nil {
		return NamespaceMovePlan{}, err
	}

	if err := tx.Commit(); err != nil {
		return NamespaceMovePlan{}, fmt.Errorf("move namespaces: commit: %w", err)
	}

	return plan, nil
}

// pinForMove is the row planNamespaceMove reads FOR UPDATE — the same
// twelve columns pinColumns names, so a moved pin never drifts from what
// every other reader of it expects.
type pinForMove struct {
	Namespace         string
	TenantID          sql.NullString
	OwnerMembershipID sql.NullString
	CreatedByID       sql.NullString
	DisplayName       string
	Scope             map[string]any
	Cordoned          bool
	Deleted           bool // in the trash (deleted_at set)
}

// planNamespaceMove is RFC-0023's one planning function (§6.1's C3
// "move planner"): it locks the candidate pins FOR UPDATE (so a
// concurrent claim, rename or delete cannot interleave — RFC-0023 §6.4),
// resolves the owners map into seats, maps or drops grants, and names
// every refusal — never resolving one by acting differently, only by
// recording why. It writes nothing; MoveNamespaces decides what to do
// with the plan it returns.
func planNamespaceMove(ctx context.Context, tx *sql.Tx, req NamespaceMoveRequest) (NamespaceMovePlan, error) {
	plan := NamespaceMovePlan{FromTenant: req.FromTenant, ToTenant: req.ToTenant, DryRun: req.DryRun}

	batchID, err := newRandomUUID()
	if err != nil {
		return plan, fmt.Errorf("move namespaces: %w", err)
	}

	plan.BatchID = batchID

	fromTenant, ok, err := tenantBySlugTx(ctx, tx, req.FromTenant)
	if err != nil {
		return plan, fmt.Errorf("move namespaces: from_tenant: %w", err)
	}

	if !ok {
		return plan, fmt.Errorf("move namespaces: from_tenant %q: %w", req.FromTenant, ErrUnknownTenant)
	}

	toTenant, ok, err := tenantBySlugTx(ctx, tx, req.ToTenant)
	if err != nil {
		return plan, fmt.Errorf("move namespaces: to_tenant: %w", err)
	}

	if !ok {
		return plan, fmt.Errorf("move namespaces: to_tenant %q: %w", req.ToTenant, ErrUnknownTenant)
	}

	pins, err := lockCandidatePins(ctx, tx, fromTenant.ID, req)
	if err != nil {
		return plan, fmt.Errorf("move namespaces: %w", err)
	}

	// Two batch-wide refusals (§6.3: "_cluster on either side" and "any
	// named namespace is not pinned to from_tenant" generalised to
	// "the two tenants are the same") are recorded on EVERY namespace
	// rather than answered as a single top-level error, so a dry run
	// still shows its full per-namespace table (§6.2's dry-run answer
	// shape) even when the whole batch is misdirected.
	blanket := ""
	switch {
	case fromTenant.Slug == ClusterTenantSlug || toTenant.Slug == ClusterTenantSlug:
		blanket = MoveRefusalTargetIsCluster
	case fromTenant.ID == toTenant.ID:
		blanket = MoveRefusalSameTenant
	}

	inBatchNames := map[string]string{} // display name -> first namespace claiming it (target-tenant collision within the batch itself)
	for _, pin := range pins {
		item := NamespaceMoveItem{Namespace: pin.Namespace, DisplayName: pin.DisplayName, Cordoned: pin.Cordoned}
		item.ApplicationCreated = pin.CreatedByID.Valid

		if blanket != "" {
			item.Refusal = blanket
			plan.Namespaces = append(plan.Namespaces, item)
			continue
		}

		if !pin.TenantID.Valid || pin.TenantID.String != fromTenant.ID {
			item.Refusal = MoveRefusalNotInFromTenant
			plan.Namespaces = append(plan.Namespaces, item)
			continue
		}

		if pin.Deleted {
			item.Refusal = MoveRefusalNamespaceDeleted
			plan.Namespaces = append(plan.Namespaces, item)
			continue
		}

		running, err := transferRunningTx(ctx, tx, pin.Namespace)
		if err != nil {
			return plan, fmt.Errorf("move namespaces: %w", err)
		}

		if running {
			item.Refusal = MoveRefusalTransferRunning
			plan.Namespaces = append(plan.Namespaces, item)
			continue
		}

		if pin.OwnerMembershipID.Valid {
			ref, err := seatRefOf(ctx, tx, pin.OwnerMembershipID.String)
			if err != nil {
				return plan, fmt.Errorf("move namespaces: old owner of %s: %w", pin.Namespace, err)
			}

			item.OldOwner = ref
		}

		newOwnerUsername := ""
		if item.OldOwner != nil {
			if mapped, ok := req.Owners[item.OldOwner.Username]; ok {
				newOwnerUsername = mapped
			}
		}

		if newOwnerUsername == "" {
			newOwnerUsername = req.DefaultOwner
		}

		if item.OldOwner != nil || newOwnerUsername != "" {
			if newOwnerUsername == "" {
				item.Refusal = MoveRefusalNoOwner
				plan.Namespaces = append(plan.Namespaces, item)
				continue
			}

			// Only liveness is proved HERE, under the lock; the membership id
			// itself is resolved again at execution time (executeNamespaceMove),
			// which runs under the same lock and so cannot see anything change.
			_, live, err := liveMembershipInTenant(ctx, tx, newOwnerUsername, toTenant.ID)
			if err != nil {
				return plan, fmt.Errorf("move namespaces: new owner of %s: %w", pin.Namespace, err)
			}

			if !live {
				item.Refusal = MoveRefusalOwnerNotSeated
				plan.Namespaces = append(plan.Namespaces, item)
				continue
			}

			item.NewOwner = &SeatRef{Username: newOwnerUsername, Tenant: toTenant.Slug}
		}

		if item.DisplayName != "" {
			collides, err := displayNameCollides(ctx, tx, toTenant.ID, item.DisplayName, pin.Namespace)
			if err != nil {
				return plan, fmt.Errorf("move namespaces: name collision check for %s: %w", pin.Namespace, err)
			}

			if !collides {
				if first, dup := inBatchNames[item.DisplayName]; dup && first != pin.Namespace {
					collides = true
				} else {
					inBatchNames[item.DisplayName] = pin.Namespace
				}
			}

			if collides {
				item.Refusal = MoveRefusalNameCollision
				plan.Namespaces = append(plan.Namespaces, item)
				continue
			}
		}

		grants, err := planGrantsForMove(ctx, tx, pin.Namespace, req, toTenant.ID, toTenant.Slug)
		if err != nil {
			return plan, fmt.Errorf("move namespaces: grants for %s: %w", pin.Namespace, err)
		}

		item.Grants = grants
		teamGrants, err := planTeamGrantsForMove(ctx, tx, pin.Namespace)
		if err != nil {
			return plan, fmt.Errorf("move namespaces: team grants for %s: %w", pin.Namespace, err)
		}

		item.TeamGrants = teamGrants
		plan.Namespaces = append(plan.Namespaces, item)
	}

	// Namespaces named explicitly but never pinned at all (no row to
	// lock) are refused too — lockCandidatePins only returns rows that
	// exist, so anything named and missing from that result is added
	// here as not_found.
	if !req.All {
		found := map[string]bool{}
		for _, p := range pins {
			found[p.Namespace] = true
		}

		for _, ns := range req.Namespaces {
			if found[ns] {
				continue
			}

			plan.Namespaces = append(plan.Namespaces, NamespaceMoveItem{Namespace: ns, Refusal: MoveRefusalNotFound})
		}
	}

	sort.SliceStable(plan.Namespaces, func(i, j int) bool { return plan.Namespaces[i].Namespace < plan.Namespaces[j].Namespace })

	for _, item := range plan.Namespaces {
		plan.Totals.Namespaces++
		if item.Refusal != "" {
			plan.Totals.Refused++
			continue
		}

		plan.Totals.Movable++
		for _, g := range item.Grants {
			if g.Dropped {
				plan.Totals.GrantsDropped++
			} else {
				plan.Totals.GrantsMapped++
			}
		}

		plan.Totals.TeamGrantsRemoved += len(item.TeamGrants)
	}

	return plan, nil
}

// lockCandidatePins locks (FOR UPDATE) and reads every pin the batch
// might touch: every pin of fromTenantID when req.All, or the named
// namespaces (whichever of them exist) otherwise. Locking here — rather
// than after the plan decides what to write — is what RFC-0023 §6.4
// means by "a concurrent rename, claim, or delete cannot interleave":
// two batches naming the same namespace serialise on this SELECT, and
// the loser's own read (of the row the winner already committed) is what
// turns its precondition check into a refusal.
func lockCandidatePins(ctx context.Context, tx *sql.Tx, fromTenantID string, req NamespaceMoveRequest) ([]pinForMove, error) {
	var rows *sql.Rows
	var err error
	if req.All {
		rows, err = tx.QueryContext(ctx,
			`SELECT namespace, tenant_id, owner_membership_id, created_by_membership_id, display_name, scope::text, cordoned, deleted_at IS NOT NULL
			   FROM statefs_cluster_namespace_pin WHERE tenant_id = $1 FOR UPDATE`, fromTenantID)
	} else {
		rows, err = tx.QueryContext(ctx,
			`SELECT namespace, tenant_id, owner_membership_id, created_by_membership_id, display_name, scope::text, cordoned, deleted_at IS NOT NULL
			   FROM statefs_cluster_namespace_pin WHERE namespace = ANY($1) FOR UPDATE`, pq.Array(req.Namespaces))
	}

	if err != nil {
		return nil, fmt.Errorf("lock candidate pins: %w", err)
	}

	defer rows.Close()
	var out []pinForMove
	for rows.Next() {
		var p pinForMove
		var scopeText string
		if err := rows.Scan(&p.Namespace, &p.TenantID, &p.OwnerMembershipID, &p.CreatedByID, &p.DisplayName, &scopeText, &p.Cordoned, &p.Deleted); err != nil {
			return nil, fmt.Errorf("lock candidate pins: scan: %w", err)
		}

		if err := json.Unmarshal([]byte(scopeText), &p.Scope); err != nil {
			return nil, fmt.Errorf("lock candidate pins: unmarshal scope of %s: %w", p.Namespace, err)
		}

		out = append(out, p)
	}

	return out, rows.Err()
}

// tenantBySlugTx is TenantBySlug against an open transaction, so the
// operator's chosen tenants are read under the SAME snapshot the pin
// locks are taken in.
func tenantBySlugTx(ctx context.Context, tx *sql.Tx, slug string) (Tenant, bool, error) {
	t, err := scanTenant(tx.QueryRowContext(ctx, tenantSelect+` WHERE t.slug = $1`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return Tenant{}, false, nil
	}

	if err != nil {
		return Tenant{}, false, err
	}

	return t, true, nil
}

// seatRefOf answers a membership's (username, tenant slug) pair.
func seatRefOf(ctx context.Context, tx *sql.Tx, membershipID string) (*SeatRef, error) {
	var ref SeatRef
	err := tx.QueryRowContext(ctx,
		`SELECT i.username, t.slug
		   FROM statefs_membership m
		   JOIN statefs_identity i ON i.id = m.identity_id
		   JOIN statefs_tenant t ON t.id = m.tenant_id
		  WHERE m.id = $1`, membershipID).Scan(&ref.Username, &ref.Tenant)
	if errors.Is(err, sql.ErrNoRows) {
		// The seat named by owner_membership_id has since been removed —
		// the pin still carries the id (no FK, §1), so answer a seat ref
		// with no tenant to be honest that it no longer resolves, rather
		// than failing the whole plan on a namespace whose only problem is
		// a dangling owner (the seat-removal hazard §7/S8 is a SEPARATE
		// refusal path — a namespace reaching this point already survived
		// item 8's guard on the seat that still owns it).
		return &SeatRef{Username: "", Tenant: ""}, nil
	}

	if err != nil {
		return nil, err
	}

	return &ref, nil
}

// liveMembershipInTenant answers a live (non-retired) seat's membership
// id for username in tenantID.
func liveMembershipInTenant(ctx context.Context, tx *sql.Tx, username, tenantID string) (membershipID string, live bool, err error) {
	err = tx.QueryRowContext(ctx,
		`SELECT m.id FROM statefs_membership m
		   JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE i.username = $1 AND m.tenant_id = $2 AND m.retired_at IS NULL`, username, tenantID).Scan(&membershipID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}

	if err != nil {
		return "", false, err
	}

	return membershipID, true, nil
}

// displayNameCollides answers whether name is already used by a DIFFERENT
// namespace in tenantID (uq_pin_tenant_display_name).
func displayNameCollides(ctx context.Context, tx *sql.Tx, tenantID, name, exceptNamespace string) (bool, error) {
	var exists int
	err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM statefs_cluster_namespace_pin
		  WHERE tenant_id = $1 AND display_name = $2 AND namespace <> $3 LIMIT 1`,
		tenantID, name, exceptNamespace).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	return err == nil, err
}

// planGrantsForMove answers what happens to every grant on namespace
// under req.GrantsMode: "drop" clears every one; "map" maps a grantee
// through req.Owners, else to a same-username LIVE seat in the target
// tenant if one exists, else drops it (RFC-0023 §6.3, Q1's recommended
// answer — "drop with a report").
//
// A grantee who IS the namespace's new owner KEEPS the grant, redundant
// though it is (an owner reaches its own namespace without one). Decided
// here rather than left implicit, because the alternative is worse in
// both directions: dropping it would make the move LOSSY in a way the
// reversal cannot undo faithfully — the audit's grants_before would
// record a grant that the restore then puts back, so a move followed by
// a reverse would not be the identity it is meant to be — and it would
// silently change the access graph on an operation whose whole contract
// is to preserve it. A move re-tenants namespaces; it does not tidy
// permissions, and an operator who wants the redundant grant gone can
// delete it afterwards as a separate, visible act.
// The grant rows are read to COMPLETION before a single seat is
// resolved. That is not a style choice: a *sql.Tx owns exactly one
// connection, and issuing liveMembershipInTenant's query while this
// SELECT's *sql.Rows is still open desynchronises the wire protocol —
// lib/pq answers `unexpected Parse response 'D'` and the whole move
// fails. Every namespace carrying at least one grant took that path, so
// nothing but a real database could have caught it (the API-level fake
// re-implements this function in Go and has no connection to share).
func planGrantsForMove(ctx context.Context, tx *sql.Tx, namespace string, req NamespaceMoveRequest, toTenantID, toTenantSlug string) ([]GrantOutcome, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT i.username, g.access, g.kinds::text FROM statefs_grant g
		   JOIN statefs_membership m ON m.id = g.membership_id
		   JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE g.namespace = $1 ORDER BY i.username`, namespace)
	if err != nil {
		return nil, err
	}

	var out []GrantOutcome
	for rows.Next() {
		var g GrantOutcome
		var kinds string
		if err := rows.Scan(&g.Username, &g.Access, &kinds); err != nil {
			_ = rows.Close()
			return nil, err
		}

		if g.Kinds, err = decodeKinds(kinds); err != nil {
			_ = rows.Close()
			return nil, err
		}

		out = append(out, g)
	}

	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}

	if err := rows.Close(); err != nil {
		return nil, err
	}

	if req.GrantsMode == "drop" {
		for i := range out {
			out[i].Dropped = true
		}

		return out, nil
	}

	// One lookup per DISTINCT target username, not per grant: a tenant
	// with thousands of namespaces sharing a handful of grantees would
	// otherwise re-ask the same question for every row.
	seatLive := map[string]bool{}
	for i := range out {
		mapped := req.Owners[out[i].Username]
		if mapped == "" {
			mapped = out[i].Username // a same-username seat in the target, if one is live
		}

		live, known := seatLive[mapped]
		if !known {
			_, resolved, err := liveMembershipInTenant(ctx, tx, mapped, toTenantID)
			if err != nil {
				return nil, err
			}

			live = resolved
			seatLive[mapped] = resolved
		}

		if !live {
			out[i].Dropped = true
			continue
		}

		out[i].MappedTo = &SeatRef{Username: mapped, Tenant: toTenantSlug}
	}

	return out, nil
}

// planTeamGrantsForMove lists the team grants a move removes. A team
// stays in its organization, so none of these rows are mapped. The dry
// run and the real run both show this list (RFC-0039 §6.2).
func planTeamGrantsForMove(ctx context.Context, tx *sql.Tx, namespace string) ([]TeamGrantOutcome, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT tg.team_id::text, t.name, tg.access, tg.kinds::text
		   FROM statefs_team_grant tg
		   JOIN statefs_team t ON t.id = tg.team_id
		  WHERE tg.namespace = $1
		  ORDER BY t.name COLLATE "C", tg.team_id
		    FOR UPDATE OF tg`, namespace)
	if err != nil {
		return nil, err
	}

	defer rows.Close()
	var out []TeamGrantOutcome
	for rows.Next() {
		var g TeamGrantOutcome
		var kinds string
		if err := rows.Scan(&g.TeamID, &g.Name, &g.Access, &kinds); err != nil {
			return nil, err
		}

		if g.Kinds, err = decodeKinds(kinds); err != nil {
			return nil, err
		}

		g.Dropped = true
		out = append(out, g)
	}

	return out, rows.Err()
}

// executeNamespaceMove performs exactly the locked plan's writes: per
// movable namespace, rewrite tenant_id/owner_membership_id, replace ONLY
// the scope blob's "tenant" key, re-point or delete its grants, and
// insert one audit row — all against the SAME rows planNamespaceMove
// just locked, in the same transaction (I-3, I-4).
func executeNamespaceMove(ctx context.Context, tx *sql.Tx, req NamespaceMoveRequest, plan *NamespaceMovePlan) error {
	toTenant, ok, err := tenantBySlugTx(ctx, tx, req.ToTenant)
	if err != nil {
		return fmt.Errorf("move namespaces: execute: to_tenant: %w", err)
	}

	if !ok {
		return fmt.Errorf("move namespaces: execute: to_tenant %q: %w", req.ToTenant, ErrUnknownTenant)
	}

	fromTenant, ok, err := tenantBySlugTx(ctx, tx, req.FromTenant)
	if err != nil {
		return fmt.Errorf("move namespaces: execute: from_tenant: %w", err)
	}

	if !ok {
		return fmt.Errorf("move namespaces: execute: from_tenant %q: %w", req.FromTenant, ErrUnknownTenant)
	}

	movedAt := time.Now().UTC()
	for i := range plan.Namespaces {
		item := &plan.Namespaces[i]

		var beforeScope string
		var beforeOwner sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT scope::text, owner_membership_id FROM statefs_cluster_namespace_pin WHERE namespace = $1`,
			item.Namespace).Scan(&beforeScope, &beforeOwner); err != nil {
			return fmt.Errorf("move namespaces: execute: read %s: %w", item.Namespace, err)
		}

		grantsBefore, err := grantRowsFor(ctx, tx, item.Namespace)
		if err != nil {
			return fmt.Errorf("move namespaces: execute: grants before %s: %w", item.Namespace, err)
		}

		var newOwnerID *string
		if item.NewOwner != nil {
			mid, live, err := liveMembershipInTenant(ctx, tx, item.NewOwner.Username, toTenant.ID)
			if err != nil {
				return fmt.Errorf("move namespaces: execute: new owner %s: %w", item.Namespace, err)
			}

			if !live {
				// The plan promised a live seat under the SAME lock; a
				// change here would mean something else wrote to this row
				// after the lock was taken, which FOR UPDATE precludes.
				return fmt.Errorf("move namespaces: execute: new owner for %s vanished under lock", item.Namespace)
			}

			newOwnerID = &mid
		}

		// `scope || jsonb_build_object(...)` replaces ONLY the "tenant"
		// key and leaves every other key byte-identical — including on a
		// scope of '{}' (the merge simply creates the key) and on one
		// whose "tenant" is not a string (it is overwritten with the
		// target slug AS a string, which is what every reader expects).
		updated, err := tx.ExecContext(ctx,
			`UPDATE statefs_cluster_namespace_pin
			    SET tenant_id = $2, owner_membership_id = $3,
			        scope = scope || jsonb_build_object('tenant', $4::text)
			  WHERE namespace = $1`,
			item.Namespace, toTenant.ID, newOwnerID, toTenant.Slug)
		if err != nil {
			return fmt.Errorf("move namespaces: execute: update pin %s: %w", item.Namespace, err)
		}

		// A pin that is no longer there must FAIL the batch, never be
		// skipped: the plan counted it, the audit row is about to claim
		// it moved, and I-4 says a batch is all or nothing. FOR UPDATE
		// should make this unreachable — which is exactly why it is
		// checked rather than assumed.
		if affected, err := updated.RowsAffected(); err != nil || affected != 1 {
			return fmt.Errorf("move namespaces: execute: pin %s updated %d rows (want 1): %w",
				item.Namespace, affected, err)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM statefs_grant WHERE namespace = $1`, item.Namespace); err != nil {
			return fmt.Errorf("move namespaces: execute: clear grants %s: %w", item.Namespace, err)
		}

		// Every team grant on the namespace goes, including one that
		// landed after the plan read it. The audit records the rows
		// this statement removed. A later forward move does not put
		// them back. Only a reversal of this move does.
		teamGrantsBefore, err := deleteTeamGrants(ctx, tx, item.Namespace)
		if err != nil {
			return fmt.Errorf("move namespaces: execute: clear team grants %s: %w", item.Namespace, err)
		}

		var moved []GrantRow
		for _, g := range item.Grants {
			if g.Dropped || g.MappedTo == nil {
				continue
			}

			mid, live, err := liveMembershipInTenant(ctx, tx, g.MappedTo.Username, toTenant.ID)
			if err != nil {
				return fmt.Errorf("move namespaces: execute: grantee %s of %s: %w", g.Username, item.Namespace, err)
			}

			if !live {
				continue // vanished under lock; the audit's grants_after simply omits it
			}

			moved = append(moved, GrantRow{MembershipID: mid, Access: g.Access, Kinds: g.Kinds})
		}

		for _, g := range mergeGrantRows(moved) {
			if err := insertGrantRow(ctx, tx, item.Namespace, g); err != nil {
				return fmt.Errorf("move namespaces: execute: grant to %s on %s: %w", g.MembershipID, item.Namespace, err)
			}
		}

		grantsAfter, err := grantRowsFor(ctx, tx, item.Namespace)
		if err != nil {
			return fmt.Errorf("move namespaces: execute: grants after %s: %w", item.Namespace, err)
		}

		grantsBeforeJSON, err := json.Marshal(grantsBefore)
		if err != nil {
			return err
		}

		grantsAfterJSON, err := json.Marshal(grantsAfter)
		if err != nil {
			return err
		}

		teamGrantsBeforeJSON, err := json.Marshal(teamGrantsBefore)
		if err != nil {
			return err
		}

		auditID, err := newRandomUUID()
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO statefs_namespace_move
			   (id, batch_id, namespace, from_tenant_id, to_tenant_id, from_tenant_slug, to_tenant_slug,
			    from_owner_membership_id, to_owner_membership_id, from_scope, grants_before, grants_after,
			    team_grants_before, moved_by, note, moved_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10::jsonb, $11::jsonb, $12::jsonb, $13::jsonb, $14, $15, $16)`,
			// beforeScope is Postgres's OWN rendering of the jsonb column,
			// handed straight back as jsonb. It is never round-tripped
			// through a Go map: json.Unmarshal turns every number into a
			// float64, so a scope carrying a large or high-precision number
			// would come back re-rendered, and a reversal restoring THIS
			// value is meant to restore the row byte for byte.
			auditID, plan.BatchID, item.Namespace, fromTenant.ID, toTenant.ID, fromTenant.Slug, toTenant.Slug,
			nullableString(beforeOwner), newOwnerID, beforeScope, string(grantsBeforeJSON), string(grantsAfterJSON),
			string(teamGrantsBeforeJSON), req.MovedBy, req.Note, movedAt); err != nil {
			return fmt.Errorf("move namespaces: execute: audit %s: %w", item.Namespace, err)
		}
	}

	return nil
}

// upsertGrantKeepingHigherAccess is the ONE statement both the move and
// the reversal write grants with. The ON CONFLICT clause is load-bearing
// rather than defensive: the plan may legitimately map TWO source
// grantees onto ONE target seat (an owners map naming them both, or two
// source usernames that happen to be one identity's two seats), and
// (membership_id, namespace) is the primary key, so they are one row.
//
// A plain `DO UPDATE SET access = $3` would let whichever grant the
// planner happened to write LAST decide — and the planner writes in
// username order, so an alphabetical accident would silently downgrade a
// writer to a reader, or promote a reader to a writer. write wins over
// read and over none. none does not become read: a direct none is a
// choice of no access, and both orders of none and read store none.
// The insert reads the pin's incarnation. The move and the reversal
// both update that pin before this statement, so the pin is there.
// A repeat write stores the current pin's incarnation.
const upsertGrantKeepingHigherAccess = `
	INSERT INTO statefs_grant (membership_id, namespace, access, kinds, incarnation)
	SELECT $1, $2, $3, $4::jsonb, p.incarnation
	  FROM statefs_cluster_namespace_pin p
	 WHERE p.namespace = $2
	ON CONFLICT (membership_id, namespace) DO UPDATE
	   SET access = CASE
	       WHEN statefs_grant.access = 'write' OR EXCLUDED.access = 'write' THEN 'write'
	       WHEN statefs_grant.access = 'none' OR EXCLUDED.access = 'none' THEN 'none'
	       ELSE EXCLUDED.access END,
	       incarnation = EXCLUDED.incarnation`

func insertGrantRow(ctx context.Context, tx *sql.Tx, namespace string, g GrantRow) error {
	_, err := tx.ExecContext(ctx, upsertGrantKeepingHigherAccess, g.MembershipID, namespace, g.Access, encodeKinds(g.Kinds))
	return err
}

// mergeGrantRows makes one row per seat before the write, because two
// source grantees can map onto one target seat. The higher access wins, as
// in upsertGrantKeepingHigherAccess, and the kinds (RFC-0035) come only
// from the grants that have that access. Without this rule, a read grant
// with kinds and a write grant with none would join into a write grant
// with kinds, which gives more than each of the two gave.
func mergeGrantRows(rows []GrantRow) []GrantRow {
	var out []GrantRow
	at := map[string]int{}
	for _, row := range rows {
		i, seen := at[row.MembershipID]
		if !seen {
			at[row.MembershipID] = len(out)
			out = append(out, row)
			continue
		}

		if out[i].Access == row.Access {
			out[i].Kinds = unionKinds(out[i].Kinds, row.Kinds)
			continue
		}

		// write wins. none does not become read. Both orders agree.
		switch {
		case out[i].Access == "write":
			// The stored row is already the winner.
		case row.Access == "write":
			out[i] = row
		case out[i].Access == "none" || row.Access == "none":
			out[i].Access = "none"
			out[i].Kinds = nil
		}
	}

	return out
}

func unionKinds(a, b []string) []string {
	out := slices.Concat(a, b)
	slices.Sort(out)
	return slices.Compact(out)
}

// GrantRow is one grant as an audit row records it — by membership id,
// which survives a username change and is what a reversal restores
// against (RFC-0023 §6.2).
type GrantRow struct {
	MembershipID string   `json:"membership_id"`
	Access       string   `json:"access"`
	Kinds        []string `json:"kinds,omitempty"` // RFC-0035; an audit row from before has none
}

// TeamGrantRow is one team grant as the audit records it. The team id
// is the key a reversal restores against. A new team that reused the
// name is a different id, and the old grant does not attach to it.
type TeamGrantRow struct {
	TeamID      string   `json:"team_id"`
	Access      string   `json:"access"`
	Kinds       []string `json:"kinds,omitempty"`
	Incarnation string   `json:"incarnation"`
}

// deleteTeamGrants removes every team grant on namespace and returns
// the rows it removed. The list is never nil, so the audit stores []
// and not null. Order is the team id, so two reads of one move agree.
func deleteTeamGrants(ctx context.Context, tx *sql.Tx, namespace string) ([]TeamGrantRow, error) {
	rows, err := tx.QueryContext(ctx,
		`DELETE FROM statefs_team_grant
		  WHERE namespace = $1
		 RETURNING team_id::text, access, kinds::text, incarnation::text`, namespace)
	if err != nil {
		return nil, err
	}

	defer rows.Close()
	out := []TeamGrantRow{}
	for rows.Next() {
		var g TeamGrantRow
		var kinds string
		if err := rows.Scan(&g.TeamID, &g.Access, &kinds, &g.Incarnation); err != nil {
			return nil, err
		}

		if g.Kinds, err = decodeKinds(kinds); err != nil {
			return nil, err
		}

		out = append(out, g)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	sort.Slice(out, func(i, j int) bool { return out[i].TeamID < out[j].TeamID })
	return out, nil
}

func grantRowsFor(ctx context.Context, tx *sql.Tx, namespace string) ([]GrantRow, error) {
	rows, err := tx.QueryContext(ctx, `SELECT membership_id, access, kinds::text FROM statefs_grant WHERE namespace = $1`, namespace)
	if err != nil {
		return nil, err
	}

	defer rows.Close()
	out := []GrantRow{}
	for rows.Next() {
		var g GrantRow
		var kinds string
		if err := rows.Scan(&g.MembershipID, &g.Access, &kinds); err != nil {
			return nil, err
		}

		if g.Kinds, err = decodeKinds(kinds); err != nil {
			return nil, err
		}

		out = append(out, g)
	}

	return out, rows.Err()
}

// restoreTeamGrant puts one recorded team grant back. The caller has
// already checked that the team exists.
func restoreTeamGrant(ctx context.Context, tx *sql.Tx, namespace string, g TeamGrantRow) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_team_grant (team_id, namespace, access, kinds, incarnation)
		 VALUES ($1, $2, $3, $4::jsonb, $5)`,
		g.TeamID, namespace, g.Access, encodeKinds(g.Kinds), g.Incarnation)
	return err
}

func nullableString(s sql.NullString) *string {
	if !s.Valid {
		return nil
	}

	v := s.String
	return &v
}

// ── audit + reversal ─────────────────────────────────────────────────

// NamespaceMoveAudit is one statefs_namespace_move row.
type NamespaceMoveAudit struct {
	ID                    string         `json:"id"`
	BatchID               string         `json:"batch_id"`
	Namespace             string         `json:"namespace"`
	FromTenantID          string         `json:"from_tenant_id"`
	ToTenantID            string         `json:"to_tenant_id"`
	FromTenantSlug        string         `json:"from_tenant_slug"`
	ToTenantSlug          string         `json:"to_tenant_slug"`
	FromOwnerMembershipID *string        `json:"from_owner_membership_id,omitempty"`
	ToOwnerMembershipID   *string        `json:"to_owner_membership_id,omitempty"`
	FromScope             map[string]any `json:"from_scope"`
	GrantsBefore          []GrantRow     `json:"grants_before"`
	GrantsAfter           []GrantRow     `json:"grants_after"`
	TeamGrantsBefore      []TeamGrantRow `json:"team_grants_before"`
	MovedBy               string         `json:"moved_by"`
	Note                  string         `json:"note,omitempty"`
	MovedAt               time.Time      `json:"moved_at"`
	ReversedAt            *time.Time     `json:"reversed_at,omitempty"`
	ReversedBy            *string        `json:"reversed_by,omitempty"`
	ReversedNote          string         `json:"reversed_note,omitempty"`
}

// NamespaceMoveReversalItem is one namespace's reversal outcome.
type NamespaceMoveReversalItem struct {
	Namespace       string   `json:"namespace"`
	Refusal         string   `json:"refusal,omitempty"`
	DroppedGrantees []string `json:"dropped_grantees,omitempty"`
	DroppedTeams    []string `json:"dropped_teams,omitempty"`
}

// Reversal refusal codes (RFC-0023 §6.3).
const (
	ReversalRefusalOldOwnerGone    = "old_owner_gone"
	ReversalRefusalMovedAgain      = "moved_again"
	ReversalRefusalNameCollision   = "name_collision"
	ReversalRefusalAlreadyReversed = "already_reversed"
	// ReversalRefusalNamespaceDeleted: the namespace went to the trash
	// after the move; restore it first (the same rule as a forward move).
	ReversalRefusalNamespaceDeleted = "namespace_deleted"
	// ReversalRefusalTransferRunning: see MoveRefusalTransferRunning.
	ReversalRefusalTransferRunning = "transfer_running"
)

// NamespaceMoveReversal is a completed (or refused) reversal.
type NamespaceMoveReversal struct {
	BatchID    string                      `json:"batch_id"`
	Namespaces []NamespaceMoveReversalItem `json:"namespaces"`
	ReversedAt time.Time                   `json:"reversed_at"`
}

// ErrNamespaceMoveBatchNotFound marks a reversal naming a batch id that
// names no audit row at all — 404, distinct from a refused reversal.
var ErrNamespaceMoveBatchNotFound = errors.New("namespace move: unknown batch")

// ErrNamespaceMoveReversalRefused marks a reversal that refused (409):
// see the item-level Refusal codes for why. Nothing was written.
var ErrNamespaceMoveReversalRefused = errors.New("namespace move: reversal refused")

// ReverseNamespaceMove restores every namespace of batchID to exactly
// what its audit row recorded (I-5): tenant, owner, the scope blob's
// tenant key (only that key: see the UPDATE below), and the recorded
// grants and the recorded team grants — in one transaction, refusing the whole
// reversal (RFC-0023 §6.3) if the batch is already reversed, any
// namespace has moved again since (no longer in its to_tenant), any old
// owner seat is gone, or a name collision now exists in the source
// tenant. A grantee whose seat is gone is dropped from the restore and
// listed, which does not by itself refuse anything (only the OWNER
// matters that much).
func (s *Store) ReverseNamespaceMove(ctx context.Context, batchID, reversedBy, note string) (NamespaceMoveReversal, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT `+namespaceMoveAuditColumns+`
		   FROM statefs_namespace_move WHERE batch_id = $1 FOR UPDATE`, batchID)
	if err != nil {
		return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: %w", err)
	}

	audits, err := scanMoveAudits(rows)
	if err != nil {
		return NamespaceMoveReversal{}, err
	}

	if len(audits) == 0 {
		return NamespaceMoveReversal{}, ErrNamespaceMoveBatchNotFound
	}

	result := NamespaceMoveReversal{BatchID: batchID}
	refused := false
	for _, a := range audits {
		item := NamespaceMoveReversalItem{Namespace: a.Namespace}
		refusal, err := reversalRefusalFor(ctx, tx, a)
		if err != nil {
			return NamespaceMoveReversal{}, err
		}

		item.Refusal = refusal

		if item.Refusal == "" {
			var displayName string
			err := tx.QueryRowContext(ctx,
				`SELECT display_name FROM statefs_cluster_namespace_pin WHERE namespace = $1`,
				a.Namespace).Scan(&displayName)
			// ErrNoRows is impossible here: reversalRefusalFor just read
			// and LOCKED this same row. Any other error is real and must
			// not be swallowed into "no collision".
			if err != nil {
				return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: display name %s: %w", a.Namespace, err)
			}

			if displayName != "" {
				collides, err := displayNameCollides(ctx, tx, a.FromTenantID, displayName, a.Namespace)
				if err != nil {
					return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: collision check %s: %w", a.Namespace, err)
				}

				if collides {
					item.Refusal = ReversalRefusalNameCollision
				}
			}
		}

		if item.Refusal != "" {
			refused = true
		}

		result.Namespaces = append(result.Namespaces, item)
	}

	if refused {
		return result, ErrNamespaceMoveReversalRefused
	}

	now := time.Now().UTC()
	for i, a := range audits {
		// The scope is restored from the audit row's OWN jsonb column,
		// read back inside the statement — never from the Go map this
		// process decoded it into. json.Unmarshal renders every JSON
		// number as a float64, so a round trip through Go could hand
		// back a re-formatted number and quietly break the one promise a
		// reversal makes: the row is what it was, byte for byte.
		// A reversal undoes what the move did and nothing else: of the scope
		// blob the move rewrote ONLY the tenant key, so only that key goes
		// back (to its old value, taken from the audit row inside the
		// statement, never through a Go map; removed if the pin had none).
		// Every other label keeps whatever it holds NOW: owners and clients
		// edit labels after a move (parley retitles a session), and restoring
		// the whole blob would silently throw those edits away.
		restored, err := tx.ExecContext(ctx,
			`UPDATE statefs_cluster_namespace_pin AS pin
			    SET tenant_id = $2, owner_membership_id = $3,
			        scope = CASE
			            WHEN audit.from_scope ? 'tenant'
			            THEN pin.scope || jsonb_build_object('tenant', audit.from_scope->'tenant')
			            ELSE pin.scope - 'tenant'
			        END
			   FROM statefs_namespace_move AS audit
			  WHERE pin.namespace = $1 AND audit.id = $4`,
			a.Namespace, a.FromTenantID, a.FromOwnerMembershipID, a.ID)
		if err != nil {
			return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: restore pin %s: %w", a.Namespace, err)
		}

		// Same rule the move itself follows: a pin that is not there any
		// more fails the reversal rather than being skipped past.
		if affected, err := restored.RowsAffected(); err != nil || affected != 1 {
			return NamespaceMoveReversal{}, fmt.Errorf(
				"reverse namespace move: pin %s restored %d rows (want 1): %w", a.Namespace, affected, err)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM statefs_grant WHERE namespace = $1`, a.Namespace); err != nil {
			return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: clear grants %s: %w", a.Namespace, err)
		}

		for _, g := range a.GrantsBefore {
			var exists int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM statefs_membership WHERE id = $1`, g.MembershipID).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				result.Namespaces[i].DroppedGrantees = append(result.Namespaces[i].DroppedGrantees, g.MembershipID)
				continue
			}

			if err != nil {
				return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: grantee %s: %w", g.MembershipID, err)
			}

			if err := insertGrantRow(ctx, tx, a.Namespace, g); err != nil {
				return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: restore grant %s: %w", a.Namespace, err)
			}
		}

		// A team grant made in the target organization after the move
		// is removed here. Then the recorded rows come back, each only
		// when its team still exists. A missing team does not refuse
		// the reversal.
		if _, err := tx.ExecContext(ctx, `DELETE FROM statefs_team_grant WHERE namespace = $1`, a.Namespace); err != nil {
			return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: clear team grants %s: %w", a.Namespace, err)
		}

		for _, g := range a.TeamGrantsBefore {
			// A failed insert aborts the transaction, so the missing
			// team is decided by a read. The same rule as a missing seat.
			var exists int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM statefs_team WHERE id = $1`, g.TeamID).Scan(&exists)
			if errors.Is(err, sql.ErrNoRows) {
				result.Namespaces[i].DroppedTeams = append(result.Namespaces[i].DroppedTeams, g.TeamID)
				continue
			}

			if err != nil {
				return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: team %s: %w", g.TeamID, err)
			}

			if err := restoreTeamGrant(ctx, tx, a.Namespace, g); err != nil {
				return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: restore team grant %s: %w", a.Namespace, err)
			}
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE statefs_namespace_move SET reversed_at = $2, reversed_by = $3, reversed_note = $4 WHERE id = $1`,
			a.ID, now, reversedBy, note); err != nil {
			return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: stamp %s: %w", a.Namespace, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: commit: %w", err)
	}

	result.ReversedAt = now
	return result, nil
}

// ListNamespaceMoves answers the audit rows for the console's history,
// newest first. limit <= 0 or > 500 takes 500 (this is a console history
// list, never a data export).
//
// moved_at alone is NOT a total order: every row of one batch is stamped
// with the same instant, so batch_id and namespace break the tie. Without
// them Postgres may return one batch's rows in a different order on every
// read, and a LIMIT could show a row twice and hide another.
func (s *Store) ListNamespaceMoves(ctx context.Context, limit int) ([]NamespaceMoveAudit, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+namespaceMoveAuditColumns+`
		   FROM statefs_namespace_move ORDER BY moved_at DESC, batch_id, namespace LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list namespace moves: %w", err)
	}

	return scanMoveAudits(rows)
}

// namespaceMoveAuditColumns is the one column list both the reversal
// and the history read. team_grants_before sits with the other grant
// snapshots. An older row stores [].
const namespaceMoveAuditColumns = `id, batch_id, namespace, from_tenant_id, to_tenant_id, from_tenant_slug, to_tenant_slug,
		        from_owner_membership_id, to_owner_membership_id, from_scope::text, grants_before::text,
		        grants_after::text, team_grants_before::text, moved_by, note, moved_at, reversed_at, reversed_by, reversed_note`

func scanMoveAudits(rows *sql.Rows) ([]NamespaceMoveAudit, error) {
	defer rows.Close()
	out := []NamespaceMoveAudit{}
	for rows.Next() {
		var a NamespaceMoveAudit
		var fromOwner, toOwner, reversedBy sql.NullString
		var reversedAt sql.NullTime
		var fromScope, grantsBefore, grantsAfter, teamGrantsBefore string
		if err := rows.Scan(&a.ID, &a.BatchID, &a.Namespace, &a.FromTenantID, &a.ToTenantID, &a.FromTenantSlug, &a.ToTenantSlug,
			&fromOwner, &toOwner, &fromScope, &grantsBefore, &grantsAfter, &teamGrantsBefore, &a.MovedBy, &a.Note, &a.MovedAt,
			&reversedAt, &reversedBy, &a.ReversedNote); err != nil {
			return nil, fmt.Errorf("scan namespace move audit: %w", err)
		}

		a.FromOwnerMembershipID = nullableString(fromOwner)
		a.ToOwnerMembershipID = nullableString(toOwner)
		a.ReversedBy = nullableString(reversedBy)
		if reversedAt.Valid {
			t := reversedAt.Time.UTC()
			a.ReversedAt = &t
		}

		if err := json.Unmarshal([]byte(fromScope), &a.FromScope); err != nil {
			return nil, fmt.Errorf("scan namespace move audit: from_scope: %w", err)
		}

		if err := json.Unmarshal([]byte(grantsBefore), &a.GrantsBefore); err != nil {
			return nil, fmt.Errorf("scan namespace move audit: grants_before: %w", err)
		}

		if err := json.Unmarshal([]byte(grantsAfter), &a.GrantsAfter); err != nil {
			return nil, fmt.Errorf("scan namespace move audit: grants_after: %w", err)
		}

		if err := json.Unmarshal([]byte(teamGrantsBefore), &a.TeamGrantsBefore); err != nil {
			return nil, fmt.Errorf("scan namespace move audit: team_grants_before: %w", err)
		}

		out = append(out, a)
	}

	return out, rows.Err()
}

// reversalRefusalFor answers WHY one audited namespace cannot be
// reversed, or "" when it can. An empty string plus a nil error is the
// only "go ahead" — every database failure comes back as an error, and
// is never folded into a refusal code.
//
// The pin is read FOR UPDATE, in the same order the forward move takes
// its locks (pins first, then grants), for two reasons. It is the
// precondition and the write under ONE lock, so a move committing
// between this check and the restore below cannot slip past
// `moved_again`; and taking the pin lock in the move's own order is what
// keeps a reversal and a move from ever forming a cycle.
func reversalRefusalFor(ctx context.Context, tx *sql.Tx, a NamespaceMoveAudit) (string, error) {
	if a.ReversedAt != nil {
		return ReversalRefusalAlreadyReversed, nil
	}

	var currentTenant string
	var deleted bool
	err := tx.QueryRowContext(ctx,
		`SELECT coalesce(tenant_id::text, ''), deleted_at IS NOT NULL FROM statefs_cluster_namespace_pin
		  WHERE namespace = $1 FOR UPDATE`, a.Namespace).Scan(&currentTenant, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return ReversalRefusalMovedAgain, nil // unpinned since the move
	}

	if err != nil {
		return "", fmt.Errorf("reverse namespace move: read %s: %w", a.Namespace, err)
	}

	if currentTenant != a.ToTenantID {
		return ReversalRefusalMovedAgain, nil
	}

	if deleted {
		return ReversalRefusalNamespaceDeleted, nil
	}

	running, err := transferRunningTx(ctx, tx, a.Namespace)
	if err != nil {
		return "", fmt.Errorf("reverse namespace move: %w", err)
	}

	if running {
		return ReversalRefusalTransferRunning, nil
	}

	if a.FromOwnerMembershipID == nil {
		return "", nil // it was unowned before the move; there is nothing to restore it to
	}

	var exists int
	err = tx.QueryRowContext(ctx,
		`SELECT 1 FROM statefs_membership WHERE id = $1`, *a.FromOwnerMembershipID).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return ReversalRefusalOldOwnerGone, nil
	}

	if err != nil {
		return "", fmt.Errorf("reverse namespace move: old owner %s: %w", a.Namespace, err)
	}

	return "", nil
}

// newRandomUUID mints a v4 UUID with the standard library only — the
// same shape cluster/pkg/api's newUUID renders, duplicated here so the
// store package does not import the api package for one helper.
func newRandomUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}

	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// transferRunningTx answers whether the namespace has a transfer that is not
// final (RFC-0036 §4.3). The caller holds the pin row lock, and the switch
// takes the same lock, so the two cannot interleave.
func transferRunningTx(ctx context.Context, tx *sql.Tx, namespace string) (bool, error) {
	var running bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_cluster_namespace_transfer
		                 WHERE namespace = $1 AND state IN ('checking','copying','comparing','switching'))`,
		namespace).Scan(&running)
	if err != nil {
		return false, fmt.Errorf("transfer running: %w", err)
	}

	return running, nil
}
