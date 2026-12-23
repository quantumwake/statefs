// invitations.go — the policy-bound enrollment token (RFC-0011 amendment
// §12.5, 2026-09-07). A member-bound `en_` token registers a key on an identity
// an admin named in advance; an `in_` INVITATION carries a policy (kind,
// caps ceiling, name prefix, uses, ttl, ephemerality, sponsor, labels) and
// its redemption CREATES the identity, the seat, and the key in one
// transaction. That is what ephemeral agent sessions need: no admin is
// present to name a username per session.
//
// Two invariants live here and nowhere else:
//
//   - a use is consumed by the same UPDATE that reads the policy, so two
//     racing redemptions of a single-use invitation cannot both win;
//   - the identity, the membership and the authenticator are one
//     transaction, so a redemption never leaves a half-made principal.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Invitation is a policy an admin minted; the raw token is never stored
// (only its SHA-256) and never read back.
type Invitation struct {
	ID              string            `json:"id"`
	TenantID        string            `json:"tenant_id"`
	Kind            string            `json:"kind"` // service | agent
	Caps            []string          `json:"caps"` // the ceiling for every key it creates
	NamePrefix      string            `json:"name_prefix"`
	UsesLeft        int               `json:"uses_left"`  // -1 = unlimited until expiry
	UsesTotal       int               `json:"uses_total"` // -1 = unlimited
	EphemeralSecs   int               `json:"ephemeral_seconds"`
	SponsorID       *string           `json:"sponsor_id,omitempty"`
	SponsorUsername string            `json:"sponsor,omitempty"`
	SponsorAccess   string            `json:"sponsor_access"` // read | own
	Labels          map[string]string `json:"labels,omitempty"`
	CreatedBy       *string           `json:"created_by,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	ExpiresAt       time.Time         `json:"expires_at"`
	RevokedAt       *time.Time        `json:"revoked_at,omitempty"`
	Created         int               `json:"created_identities"` // identities it has made
	Live            int               `json:"live_identities"`    // of those, not yet retired

	// PassphraseRequired is the non-secret fact the console shows as a lock
	// mark; PassphraseHash is the argon2id verifier and never leaves the
	// store's own verification path (json:"-").
	PassphraseRequired bool   `json:"passphrase_required"`
	PassphraseHash     string `json:"-"`
	FailedAttempts     int    `json:"failed_attempts"`

	// SponsorSignIn (RFC-0031 phase 2): an identity-provider session
	// minted it, so every seat it creates works only while its sponsor
	// keeps signing in (sponsors.go).
	SponsorSignIn bool `json:"sponsor_signin"`
}

// Redemption is one host arriving with a key it generated.
type Redemption struct {
	TokenHash string
	Username  string
	Alg       string
	Material  string // base64 raw public key
	Label     string
	Caps      []string
}

// Enrollment is what a redemption creates, atomically.
type Enrollment struct {
	Identity      Identity      `json:"identity"`
	Membership    Membership    `json:"membership"`
	Authenticator Authenticator `json:"authenticator"`
}

// ErrInvitationSpent marks an invitation that no longer redeems — unknown,
// expired, revoked, or out of uses. The API answers 401 for all four so a
// prober cannot tell them apart.
var ErrInvitationSpent = errors.New("invitation: invalid, expired, revoked, or spent")

const invitationSelect = `
	SELECT v.id, v.tenant_id, v.kind, v.caps, v.name_prefix, v.uses_left, v.uses_total,
	       v.ephemeral_secs, v.sponsor_id, coalesce(si.username, ''), v.sponsor_access,
	       v.labels, v.created_by, v.created_at, v.expires_at, v.revoked_at,
	       v.passphrase_hash, v.failed_attempts, v.sponsor_signin
	  FROM statefs_invitation v
	  LEFT JOIN statefs_membership sm ON sm.id = v.sponsor_id
	  LEFT JOIN statefs_identity si ON si.id = sm.identity_id`

func scanInvitation(sc interface{ Scan(...any) error }) (Invitation, error) {
	var v Invitation
	var caps string
	var labels []byte
	var revoked sql.NullTime
	err := sc.Scan(&v.ID, &v.TenantID, &v.Kind, &caps, &v.NamePrefix, &v.UsesLeft, &v.UsesTotal,
		&v.EphemeralSecs, &v.SponsorID, &v.SponsorUsername, &v.SponsorAccess,
		&labels, &v.CreatedBy, &v.CreatedAt, &v.ExpiresAt, &revoked,
		&v.PassphraseHash, &v.FailedAttempts, &v.SponsorSignIn)
	if err != nil {
		return Invitation{}, err
	}

	v.PassphraseRequired = v.PassphraseHash != ""
	v.Caps = SplitCaps(caps)
	v.Labels = decodeLabels(labels)
	if revoked.Valid {
		v.RevokedAt = &revoked.Time
	}

	return v, nil
}

// decodeLabels parses a labels blob, answering nil for the empty object so
// the JSON response stays quiet.
func decodeLabels(raw []byte) map[string]string {
	if len(raw) == 0 {
		return nil
	}

	out := map[string]string{}
	if err := json.Unmarshal(raw, &out); err != nil || len(out) == 0 {
		return nil
	}

	return out
}

// encodeLabels renders labels for storage ('{}' when there are none).
func encodeLabels(labels map[string]string) []byte {
	if len(labels) == 0 {
		return []byte("{}")
	}

	b, err := json.Marshal(labels)
	if err != nil {
		return []byte("{}")
	}

	return b
}

// CreateInvitation stores a minted policy under its token hash. One
// minted with a sponsor is marked sponsored: it redeems only while that
// seat is live (sponsorLiveSQL).
func (s *Store) CreateInvitation(ctx context.Context, tokenHash string, v Invitation) (Invitation, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Invitation{}, fmt.Errorf("create invitation: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if v.SponsorID != nil && *v.SponsorID != "" {
		caller := ""
		if v.CreatedBy != nil {
			caller = *v.CreatedBy
		}

		live, err := lockSponsorSeat(ctx, tx, v.TenantID, caller, *v.SponsorID)
		if err != nil {
			return Invitation{}, fmt.Errorf("create invitation: sponsor: %w", err)
		}

		if !live {
			return Invitation{}, ErrSponsorRefused
		}
	}

	var id string
	err = tx.QueryRowContext(ctx,
		`INSERT INTO statefs_invitation
		   (tenant_id, token_hash, kind, caps, name_prefix, uses_left, uses_total,
		    ephemeral_secs, sponsor_id, sponsor_access, labels, created_by, expires_at, passphrase_hash,
		    sponsored, sponsor_signin)
		 VALUES ($1, $2, $3, $4, $5, $6, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15) RETURNING id`,
		v.TenantID, tokenHash, v.Kind, strings.Join(v.Caps, ","), v.NamePrefix, v.UsesLeft,
		v.EphemeralSecs, v.SponsorID, v.SponsorAccess, encodeLabels(v.Labels), v.CreatedBy, v.ExpiresAt,
		v.PassphraseHash, v.SponsorID != nil, v.SponsorSignIn).Scan(&id)
	if err != nil {
		return Invitation{}, conflictOr(err, "create invitation")
	}

	if err := tx.Commit(); err != nil {
		return Invitation{}, fmt.Errorf("create invitation: %w", err)
	}

	return s.invitationByID(ctx, id)
}

func (s *Store) invitationByID(ctx context.Context, id string) (Invitation, error) {
	v, err := scanInvitation(s.db.QueryRowContext(ctx, invitationSelect+` WHERE v.id = $1`, id))
	if err != nil {
		return Invitation{}, fmt.Errorf("invitation lookup: %w", err)
	}

	return v, nil
}

// ListInvitations answers a tenant's invitations with the identities each
// has created (and how many of those still hold a live seat).
func (s *Store) ListInvitations(ctx context.Context, tenantID string) ([]Invitation, error) {
	rows, err := s.db.QueryContext(ctx, invitationSelect+` WHERE v.tenant_id = $1 ORDER BY v.created_at DESC`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list invitations: %w", err)
	}

	defer rows.Close()
	var out []Invitation
	for rows.Next() {
		v, err := scanInvitation(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, v)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	return s.countInvited(ctx, tenantID, out)
}

// countInvited fills in the created/live identity counts per invitation.
func (s *Store) countInvited(ctx context.Context, tenantID string, list []Invitation) ([]Invitation, error) {
	if len(list) == 0 {
		return list, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT i.invited_by::text, count(*), count(*) FILTER (WHERE m.retired_at IS NULL)
		   FROM statefs_identity i JOIN statefs_membership m ON m.identity_id = i.id
		  WHERE m.tenant_id = $1 AND i.invited_by IS NOT NULL
		  GROUP BY i.invited_by`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("count invited: %w", err)
	}

	defer rows.Close()
	created, live := map[string]int{}, map[string]int{}
	for rows.Next() {
		var id string
		var c, l int
		if err := rows.Scan(&id, &c, &l); err != nil {
			return nil, err
		}

		created[id], live[id] = c, l
	}

	for i := range list {
		list[i].Created, list[i].Live = created[list[i].ID], live[list[i].ID]
	}

	return list, rows.Err()
}

// RevokeInvitation ends further redemptions, tenant-bounded. Identities it
// already created are untouched (the handoff, §1 "Revoke").
func (s *Store) RevokeInvitation(ctx context.Context, tenantID, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_invitation SET revoked_at = now()
		  WHERE id = $1 AND tenant_id = $2 AND revoked_at IS NULL`, id, tenantID)
	if err != nil {
		return false, fmt.Errorf("revoke invitation: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ReserveInvitationAttempt takes one of the invitation's five passphrase
// tries BEFORE the KDF runs (SR-34): the increment is the gate, so the
// sixth concurrent guess is refused without ever costing 64 MiB. ok is
// false when the invitation is gone, revoked, or out of tries.
func (s *Store) ReserveInvitationAttempt(ctx context.Context, tokenHash string, maxAttempts int) (ok bool, err error) {
	var attempts int
	err = s.db.QueryRowContext(ctx,
		`UPDATE statefs_invitation
		    SET failed_attempts = failed_attempts + 1
		  WHERE token_hash = $1 AND revoked_at IS NULL AND expires_at > now() AND failed_attempts < $2
		 RETURNING failed_attempts`, tokenHash, maxAttempts).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("reserve invitation attempt: %w", err)
	}

	return true, nil
}

// SettleInvitationAttempt closes a reserved try. A hit hands the try back
// (a correct passphrase is not a guess). A miss keeps it, and when the
// misses have reached the budget the invitation is revoked rather than
// losing a use: the point of the counter is to stop a guesser, and
// spending uses would let one exhaust a token instead. Answers whether
// this settlement revoked it.
func (s *Store) SettleInvitationAttempt(ctx context.Context, tokenHash string, maxAttempts int, hit bool) (revoked bool, err error) {
	if hit {
		_, err = s.db.ExecContext(ctx,
			`UPDATE statefs_invitation SET failed_attempts = GREATEST(failed_attempts - 1, 0) WHERE token_hash = $1`, tokenHash)
		if err != nil {
			return false, fmt.Errorf("release invitation attempt: %w", err)
		}

		return false, nil
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_invitation SET revoked_at = now()
		  WHERE token_hash = $1 AND revoked_at IS NULL AND failed_attempts >= $2`, tokenHash, maxAttempts)
	if err != nil {
		return false, fmt.Errorf("settle invitation attempt: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// sponsorLiveSQL is the redemption condition on an invitation aliased v:
// a sponsored invitation redeems only while its sponsor seat exists and is
// not retired (RFC-0031 phase 2). sponsor_id
// alone cannot say so, because removing the seat sets it to NULL.
const sponsorLiveSQL = `(NOT v.sponsored OR EXISTS (SELECT 1 FROM statefs_membership sp
	  WHERE sp.id = v.sponsor_id AND sp.tenant_id = v.tenant_id AND sp.retired_at IS NULL))`

// InvitationByTokenHash answers a LIVE invitation's policy — the caller
// needs it to name the identity and bound the caps before redeeming.
// Reading does not consume: the use is taken in RedeemInvitation.
func (s *Store) InvitationByTokenHash(ctx context.Context, tokenHash string) (Invitation, bool, error) {
	v, err := scanInvitation(s.db.QueryRowContext(ctx, invitationSelect+`
		 WHERE v.token_hash = $1 AND v.revoked_at IS NULL AND v.expires_at > now()
		   AND (v.uses_left > 0 OR v.uses_left = -1) AND `+sponsorLiveSQL, tokenHash))
	if errors.Is(err, sql.ErrNoRows) {
		return Invitation{}, false, nil
	}

	if err != nil {
		return Invitation{}, false, fmt.Errorf("invitation lookup: %w", err)
	}

	return v, true, nil
}

// RedeemInvitation takes one use and creates the identity, its seat, and
// its key — all or nothing. The use is consumed by the same UPDATE that
// re-reads the policy, so a replay of a spent single-use invitation and
// the loser of a race both get ErrInvitationSpent, and the policy the
// caller acts on is the one it paid for.
func (s *Store) RedeemInvitation(ctx context.Context, red Redemption) (Enrollment, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Enrollment{}, fmt.Errorf("redeem invitation: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// Lock the sponsor seat before the invitation row. A leave locks the
	// seat, then revokes the invitation. This path uses that order.
	var peekTenant string
	var peekSponsor, peekCreator sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT v.tenant_id, v.sponsor_id, v.created_by FROM statefs_invitation v
		  WHERE v.token_hash = $1 AND v.revoked_at IS NULL AND v.expires_at > now()
		    AND (v.uses_left > 0 OR v.uses_left = -1) AND `+sponsorLiveSQL, red.TokenHash).
		Scan(&peekTenant, &peekSponsor, &peekCreator)
	if errors.Is(err, sql.ErrNoRows) {
		return Enrollment{}, ErrInvitationSpent
	}

	if err != nil {
		return Enrollment{}, fmt.Errorf("redeem invitation: sponsor: %w", err)
	}

	if peekSponsor.Valid {
		caller := ""
		if peekCreator.Valid {
			caller = peekCreator.String
		}

		live, err := lockSponsorSeat(ctx, tx, peekTenant, caller, peekSponsor.String)
		if err != nil {
			return Enrollment{}, fmt.Errorf("redeem invitation: sponsor: %w", err)
		}

		if !live {
			return Enrollment{}, ErrInvitationSpent
		}
	}

	var invID, tenantID, kind, sponsorAccess string
	var sponsorID, invitationCreatedBy sql.NullString
	var ephemeral int
	var labels []byte
	var sponsorSignIn bool
	err = tx.QueryRowContext(ctx,
		`UPDATE statefs_invitation v
		    SET uses_left = CASE WHEN uses_left = -1 THEN -1 ELSE uses_left - 1 END
		  WHERE token_hash = $1 AND revoked_at IS NULL AND expires_at > now()
		    AND (uses_left > 0 OR uses_left = -1) AND `+sponsorLiveSQL+`
		 RETURNING id, tenant_id, kind, ephemeral_secs, sponsor_id, sponsor_access, labels, created_by, sponsor_signin`,
		red.TokenHash).Scan(&invID, &tenantID, &kind, &ephemeral, &sponsorID, &sponsorAccess, &labels, &invitationCreatedBy, &sponsorSignIn)
	if errors.Is(err, sql.ErrNoRows) {
		return Enrollment{}, ErrInvitationSpent
	}

	if err != nil {
		return Enrollment{}, fmt.Errorf("consume invitation: %w", err)
	}

	var expiresAt *time.Time
	if ephemeral > 0 {
		t := time.Now().Add(time.Duration(ephemeral) * time.Second)
		expiresAt = &t
	}

	// Round three review: an operator-minted invitation leaves created_by
	// NULL (unchanged — the operator owns what it names), but an
	// application-minted one must carry the minting application's identity
	// forward onto whoever redeems it. Without this, D-A6
	// (applicationMayNameIdentity, cluster/pkg/api/identity.go) sees a
	// redeemed identity as foreign to the very application that invited it
	// — created_by nil never equals the application's own identity id — so
	// the application can seat and invite, but never mint anything onto
	// its own invited agent again.
	var identityCreatedBy *string
	if invitationCreatedBy.Valid {
		identityCreatedBy = &invitationCreatedBy.String
	}

	var out Enrollment
	err = tx.QueryRowContext(ctx,
		`INSERT INTO statefs_identity (username, kind, created_by, invited_by, labels, idle_secs, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)
		 RETURNING id, username, kind, created_by, created_at`,
		red.Username, kind, identityCreatedBy, invID, labels, ephemeral, expiresAt).
		Scan(&out.Identity.ID, &out.Identity.Username, &out.Identity.Kind, &out.Identity.CreatedBy, &out.Identity.CreatedAt)
	if err != nil {
		return Enrollment{}, conflictOr(err, "invited identity")
	}

	var mid string
	err = tx.QueryRowContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, sponsor_id, sponsor_signin)
		 VALUES ($1, $2, false, $3, $4) RETURNING id`,
		out.Identity.ID, tenantID, sponsorID, sponsorSignIn).Scan(&mid)
	if err != nil {
		return Enrollment{}, conflictOr(err, "invited membership")
	}

	// F2 (RFC-0019 review): an `in_` redemption stamps the invitation's OWN
	// tenant onto the authenticator it creates, so the same _cluster-entry
	// rule applies uniformly no matter which mint path produced the key.
	var aid string
	err = tx.QueryRowContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, alg, material, label, caps, minted_in_tenant_id, expires_at)
		 VALUES ($1, 'public_key', $2, $3, $4, $5, $6, $7) RETURNING id`,
		out.Identity.ID, red.Alg, red.Material, red.Label, strings.Join(red.Caps, ","), tenantID, expiresAt).Scan(&aid)
	if err != nil {
		return Enrollment{}, conflictOr(err, "invited authenticator")
	}

	if out.Membership, err = scanMembership(tx.QueryRowContext(ctx, membershipSelect+` WHERE m.id = $1`, mid)); err != nil {
		return Enrollment{}, fmt.Errorf("invited membership lookup: %w", err)
	}

	if out.Authenticator, err = scanAuthenticator(tx.QueryRowContext(ctx, authenticatorSelect+` WHERE a.id = $1`, aid)); err != nil {
		return Enrollment{}, fmt.Errorf("invited authenticator lookup: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Enrollment{}, fmt.Errorf("redeem invitation: %w", err)
	}

	return out, nil
}

// ── sponsorship (handoff §2) ────────────────────────────────────────────

// SponsorOf answers the seat standing behind a membership and the access
// it was given (read | own), or "" when the seat has no sponsor. This is
// the one extra comparison in the namespace access path.
func (s *Store) SponsorOf(ctx context.Context, membershipID string) (sponsorID, access string, err error) {
	var sid sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT m.sponsor_id::text, coalesce(v.sponsor_access, 'own')
		   FROM statefs_membership m
		   LEFT JOIN statefs_identity i ON i.id = m.identity_id
		   LEFT JOIN statefs_invitation v ON v.id = i.invited_by
		  WHERE m.id = $1`, membershipID).Scan(&sid, &access)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}

	if err != nil {
		return "", "", fmt.Errorf("sponsor lookup: %w", err)
	}

	if !sid.Valid {
		return "", "", nil
	}

	return sid.String, access, nil
}

// ── ephemeral retirement (handoff §3) ───────────────────────────────────

// TouchIdentityExpiry pushes an ephemeral identity's lapse forward by its
// idle window — called on every exchange, best effort. A durable identity
// (idle_secs 0) is untouched.
func (s *Store) TouchIdentityExpiry(ctx context.Context, identityID string) {
	_, _ = s.db.ExecContext(ctx,
		`UPDATE statefs_identity SET expires_at = now() + (idle_secs || ' seconds')::interval
		  WHERE id = $1 AND idle_secs > 0`, identityID)
}

// expiredIdentityBefore runs for each candidate after the list and before
// that identity's transaction. It is nil in production. A test renews the
// identity here, or fails one identity.
var expiredIdentityBefore func(identityID string) error

// RetireExpiredIdentities is the sweeper: an ephemeral identity whose idle
// window has passed loses its authenticators (so no exchange can succeed
// again) and its seats are stamped retired_at. Nothing about the rows
// themselves is deleted — ownership, grants and audit still resolve to a
// name. Answers how many identities were retired.
//
// The candidate list is read with no transaction. Each identity then has
// its own short transaction. The identity row is locked first, as a
// deletion locks it, and the expiry is read again under that lock. A
// renewal that committed first keeps the identity. The seats are locked
// in id order, the same way the other departures lock them.
//
// An error at one identity is logged. The sweep goes on with the next
// one. A second sweep waits on the identity lock, then finds the keys
// already gone and retires nothing.
//
// Each lapsed identity first ends the seats it stands behind, the same
// way a departure does (retireSponsoredBy). Then its own keys and its
// own seats end.
//
// Round three review: an unused statefs_enrollment_token is the same live
// credential an authenticator is (RetireMembership's fix, applications.go)
// — a lapsed identity's `en_` token would otherwise still redeem after the
// sweep, handing the redeemer a fresh key onto an identity this very
// sweep meant to shut down. Swept in the same transaction.
func (s *Store) RetireExpiredIdentities(ctx context.Context) (int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id FROM statefs_identity
		  WHERE expires_at IS NOT NULL AND expires_at < now()
		    AND EXISTS (SELECT 1 FROM statefs_authenticator a WHERE a.identity_id = statefs_identity.id)
		  LIMIT 1000`)
	if err != nil {
		return 0, fmt.Errorf("retire identities: %w", err)
	}

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("retire identities: %w", err)
		}

		ids = append(ids, id)
	}

	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("retire identities: %w", err)
	}

	n := 0
	for _, id := range ids {
		if expiredIdentityBefore != nil {
			if err := expiredIdentityBefore(id); err != nil {
				slog.Warn("retire identities: one identity", "identity", id, "error", err)
				continue
			}
		}

		retired, err := s.retireOneExpiredIdentity(ctx, id)
		if err != nil {
			slog.Warn("retire identities: one identity", "identity", id, "error", err)
			continue
		}

		if retired {
			n++
		}
	}

	return n, nil
}

// retireOneExpiredIdentity retires one candidate, or retires nothing when
// the identity was renewed or another sweep already took its keys.
func (s *Store) retireOneExpiredIdentity(ctx context.Context, id string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("retire identities: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// The identity row first, as DeleteIdentity locks it. The expiry is
	// read again under that lock. A renewal waits, or it has committed
	// and this read sees it.
	var still bool
	err = tx.QueryRowContext(ctx,
		`SELECT expires_at IS NOT NULL AND expires_at < now()
		    AND EXISTS (SELECT 1 FROM statefs_authenticator a WHERE a.identity_id = statefs_identity.id)
		   FROM statefs_identity
		  WHERE id = $1
		    FOR UPDATE`, id).Scan(&still)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("retire identities: %w", err)
	}

	if !still {
		return false, nil
	}

	// The seat, then the seats below it. The same order as a removal.
	seatRows, err := tx.QueryContext(ctx,
		`SELECT id FROM statefs_membership
		  WHERE identity_id = $1 AND retired_at IS NULL
		  ORDER BY id
		    FOR NO KEY UPDATE`, id)
	if err != nil {
		return false, fmt.Errorf("retire identities: lock seats: %w", err)
	}

	for seatRows.Next() {
		var seat string
		if err := seatRows.Scan(&seat); err != nil {
			seatRows.Close()
			return false, fmt.Errorf("retire identities: lock seats: %w", err)
		}
	}

	seatRows.Close()
	if err := seatRows.Err(); err != nil {
		return false, fmt.Errorf("retire identities: lock seats: %w", err)
	}

	if err := retireSponsoredByIdentity(ctx, tx, id); err != nil {
		return false, fmt.Errorf("retire identities: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM statefs_authenticator WHERE identity_id = $1`, id); err != nil {
		return false, fmt.Errorf("retire identities: delete authenticators: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_enrollment_token WHERE identity_id = $1 AND used_at IS NULL`, id); err != nil {
		return false, fmt.Errorf("retire identities: delete enrollment tokens: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_membership SET retired_at = now()
		  WHERE identity_id = $1 AND retired_at IS NULL`, id); err != nil {
		return false, fmt.Errorf("retire identities: retire seats: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("retire identities: %w", err)
	}

	return true, nil
}
