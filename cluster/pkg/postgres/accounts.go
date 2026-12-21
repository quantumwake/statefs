// accounts.go is the store half of RFC-0031's accounts: a person an
// identity provider that keys accounts vouches for (sign-up open or
// invite, or closed for accounts that already exist), who may hold seats
// in tenants it created itself or was invited to.
//
// An account is an ordinary person identity plus one jwt_claims binding
// whose material is {"iss","account"} (auth.OIDCIdentity.AccountMaterial):
// no tenant in it, so one identity carries every seat the person holds
// through that issuer. Its binding is minted in no tenant (NULL), so no
// tenant's member removal disables it (DisableJWTMembership disables only
// bindings minted through that tenant); the person's seats are retired
// one by one instead.
//
// Every write that could race is one transaction:
//
//   - EnsureAccount: the identity and its binding, or the existing ones.
//     Two racing first calls collide on the unique (kind, material) index;
//     the loser rolls back and re-reads the winner's.
//   - CreateAccountTenant: the account's identity row is locked FOR
//     UPDATE, its tenants counted against the quota, then the tenant and
//     its admin seat inserted, so the quota cannot be raced past.
//   - RedeemPersonInvitation: the invitation row is locked FOR UPDATE and
//     its uses_left decremented in the same transaction as the seat.
//   - RedeemPersonInvitationAsNewAccount (invite-only sign-up): the same,
//     with the account's identity and binding created inside that
//     transaction AFTER every check of the invitation passed, so a
//     refused invitation creates nothing.
//   - LeaveAccountTenant: the tenant row is locked FOR NO KEY UPDATE, so
//     two admins leaving at once cannot both see the other as the
//     remaining admin, and an insert of a seat does not wait on that lock.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// Account errors the routes turn into their answers.
var (
	ErrTenantQuota        = errors.New("account: tenant quota reached")
	ErrInvitationNotFound = errors.New("account: invitation not found") // unknown, expired, revoked, used up, or not redeemable here
	ErrInvitationEmail    = errors.New("account: invitation is for another email")
	ErrAlreadyMember      = errors.New("account: already a member")
	ErrNotMember          = errors.New("account: not a member")
	ErrLastAdmin          = errors.New("account: last admin")
)

// AccountTenant is one live seat of an account, as the account routes
// show it.
type AccountTenant struct {
	TenantID    string `json:"-"`
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
	IsAdmin     bool   `json:"is_admin"`
	CreatedByMe bool   `json:"created_by_me"`
}

// PersonInvitation is a tenant's invitation for a person (RFC-0031).
type PersonInvitation struct {
	ID        string     `json:"id"`
	TenantID  string     `json:"-"`
	Email     string     `json:"email"`
	IsAdmin   bool       `json:"is_admin"`
	UsesLeft  int        `json:"uses_left"`
	UsesTotal int        `json:"uses_total"`
	CreatedBy string     `json:"created_by"` // the minting identity's username ("" once it is gone)
	CreatedAt time.Time  `json:"created_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
}

// AccountByMaterial answers the account identity bound to material, a
// disabled binding included (an account binding is the person's, not a
// tenant's: the next EnsureAccount re-enables it). ok=false: no account.
func (s *Store) AccountByMaterial(ctx context.Context, material string) (Identity, bool, error) {
	var id Identity
	err := s.db.QueryRowContext(ctx,
		`SELECT i.id, i.username, i.kind, i.created_by, i.created_at
		   FROM statefs_authenticator a
		   JOIN statefs_identity i ON i.id = a.identity_id
		  WHERE a.kind = $1 AND a.material = $2`,
		auth.KindJWTClaims, material).Scan(&id.ID, &id.Username, &id.Kind, &id.CreatedBy, &id.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, false, nil
	}

	if err != nil {
		return Identity{}, false, fmt.Errorf("account lookup: %w", err)
	}

	return id, true, nil
}

// EnsureAccount answers the account bound to material, creating the
// person identity (under the first free name of usernames) and its
// binding when there is none. created reports whether this call made it.
// A disabled binding is re-enabled.
func (s *Store) EnsureAccount(ctx context.Context, material string, usernames []string, label string) (Identity, bool, error) {
	id, ok, err := s.AccountByMaterial(ctx, material)
	if err != nil {
		return Identity{}, false, err
	}

	if ok {
		return id, false, s.enableAccountBinding(ctx, material)
	}

	err = s.createAccount(ctx, material, usernames, label)
	created := err == nil
	if err != nil && !errors.Is(err, ErrConflict) {
		return Identity{}, false, err
	}

	// Made here, or by a concurrent first call that won the index: read it.
	id, ok, err = s.AccountByMaterial(ctx, material)
	if err != nil {
		return Identity{}, false, err
	}

	if !ok {
		return Identity{}, false, errors.New("account: binding missing after create")
	}

	return id, created, nil
}

func (s *Store) createAccount(ctx context.Context, material string, usernames []string, label string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("account create: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if _, err := insertAccount(ctx, tx, NewAccount{Material: material, Usernames: usernames, Label: label}); err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return conflictOr(err, "account create: commit")
	}

	return nil
}

// NewAccount is what creating an account needs: its binding's material,
// the names its identity may take (the first free one wins), and the
// binding's label.
type NewAccount struct {
	Material  string
	Usernames []string
	Label     string
}

// insertAccount creates the account's person identity and its binding
// inside tx, answering the identity's id. ErrConflict: another call bound
// the same material first.
func insertAccount(ctx context.Context, tx *sql.Tx, a NewAccount) (string, error) {
	identityID, err := insertFreeUsername(ctx, tx, a.Usernames)
	if err != nil {
		return "", err
	}

	// minted_in_tenant_id NULL: the binding belongs to no tenant. Caps are
	// every cap: the binding is no ceiling of its own; the seat decides.
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, alg, material, label, caps)
		 VALUES ($1, $2, '', $3, $4, $5)`,
		identityID, auth.KindJWTClaims, a.Material, a.Label, strings.Join(auth.AllCaps, ",")); err != nil {
		return "", conflictOr(err, "account create: bind")
	}

	return identityID, nil
}

func (s *Store) enableAccountBinding(ctx context.Context, material string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE statefs_authenticator SET disabled_at = NULL
		  WHERE kind = $1 AND material = $2 AND disabled_at IS NOT NULL`, auth.KindJWTClaims, material)
	if err != nil {
		return fmt.Errorf("account enable: %w", err)
	}

	return nil
}

// AccountProfile is what a verified id_token says about an account's
// person (RFC-0031 display facts): the email only when email_verified,
// the given, family and full name claims, and preferred_username.
type AccountProfile struct {
	Email      string
	GivenName  string
	FamilyName string
	Name       string
	Username   string // preferred_username: the provider's handle
}

// SetAccountProfile records an account's display facts from the id_token
// it just signed in with, writing only when one changed. The caller
// passes what the VERIFIED token proves and nothing else: no route body
// ever reaches here. changed reports whether a row was written.
func (s *Store) SetAccountProfile(ctx context.Context, identityID string, p AccountProfile) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_identity
		    SET provider_email = $2, provider_given_name = $3, provider_family_name = $4, provider_name = $5, provider_username = $6
		  WHERE id = $1 AND (provider_email <> $2 OR provider_given_name <> $3 OR provider_family_name <> $4
		                     OR provider_name <> $5 OR provider_username <> $6)`,
		identityID, p.Email, p.GivenName, p.FamilyName, p.Name, p.Username)
	if err != nil {
		return false, fmt.Errorf("account profile: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// AccountTenants answers the account's LIVE seats, by slug — never
// _cluster or a tenant an application created (the account path does not
// act there).
func (s *Store) AccountTenants(ctx context.Context, identityID string) ([]AccountTenant, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.id, t.slug, t.display_name, m.is_admin, coalesce(t.created_by_identity_id = m.identity_id, false)
		   FROM statefs_membership m
		   JOIN statefs_tenant t ON t.id = m.tenant_id
		  WHERE m.identity_id = $1 AND m.retired_at IS NULL
		    AND t.slug <> $2 AND t.created_by_membership_id IS NULL
		  ORDER BY t.slug`, identityID, ClusterTenantSlug)
	if err != nil {
		return nil, fmt.Errorf("account tenants: %w", err)
	}

	defer rows.Close()
	out := []AccountTenant{}
	for rows.Next() {
		var t AccountTenant
		if err := rows.Scan(&t.TenantID, &t.Slug, &t.DisplayName, &t.IsAdmin, &t.CreatedByMe); err != nil {
			return nil, fmt.Errorf("account tenants: %w", err)
		}

		out = append(out, t)
	}

	return out, rows.Err()
}

// TenantsCreatedByAccount counts the tenants the account created (the
// quota's "used").
func (s *Store) TenantsCreatedByAccount(ctx context.Context, identityID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM statefs_tenant WHERE created_by_identity_id = $1`, identityID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("account quota: %w", err)
	}

	return n, nil
}

// CreateAccountTenant creates a self-service tenant with the account as
// its admin, refusing ErrTenantQuota when the account already created
// quota tenants and ErrConflict when the slug is taken.
func (s *Store) CreateAccountTenant(ctx context.Context, identityID, slug, displayName string, quota int) (Tenant, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Tenant{}, fmt.Errorf("account tenant: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// The lock that makes the count and the insert one step per account.
	var locked string
	if err := tx.QueryRowContext(ctx, `SELECT id FROM statefs_identity WHERE id = $1 FOR UPDATE`, identityID).Scan(&locked); err != nil {
		return Tenant{}, fmt.Errorf("account tenant: lock account: %w", err)
	}

	var used int
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM statefs_tenant WHERE created_by_identity_id = $1`, identityID).Scan(&used); err != nil {
		return Tenant{}, fmt.Errorf("account tenant: count: %w", err)
	}

	if used >= quota {
		return Tenant{}, ErrTenantQuota
	}

	var t Tenant
	err = tx.QueryRowContext(ctx,
		`INSERT INTO statefs_tenant (slug, display_name, self_service, created_by_identity_id) VALUES ($1, $2, true, $3)
		 RETURNING id, slug, display_name, created_at`,
		slug, displayName, identityID).Scan(&t.ID, &t.Slug, &t.DisplayName, &t.CreatedAt)
	if err != nil {
		return Tenant{}, conflictOr(err, "account tenant: create")
	}

	if err := keepPasswordHome(ctx, tx, identityID); err != nil {
		return Tenant{}, fmt.Errorf("account tenant: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, created_by) VALUES ($1, $2, true, $1)`,
		identityID, t.ID); err != nil {
		return Tenant{}, conflictOr(err, "account tenant: seat")
	}

	if err := tx.Commit(); err != nil {
		return Tenant{}, conflictOr(err, "account tenant: commit")
	}

	return t, nil
}

// workingAdmins counts the administrators of tenantID who can sign in
// now. A seat counts when it is live and an administrator, and it is not
// behind a sponsor_signin gate whose sponsor is gone or retired. An agent
// or a service with no sponsor counts. The caller holds the tenant row.
func workingAdmins(ctx context.Context, tx *sql.Tx, tenantID string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx,
		`SELECT count(*) FROM statefs_membership m
		  WHERE m.tenant_id = $1 AND m.is_admin AND m.retired_at IS NULL
		    AND NOT (m.sponsor_signin AND NOT EXISTS (
		          SELECT 1 FROM statefs_membership sm
		           WHERE sm.id = m.sponsor_id AND sm.retired_at IS NULL))`,
		tenantID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("working admins: %w", err)
	}

	return n, nil
}

// keepAWorkingAdmin is the check before the commit of a leave, a
// demotion, a removal or a disable. before is the count taken after the
// tenant lock and before the writes. A tenant that had an administrator
// who can sign in must still have one. permitEmpty is the application
// that created the tenant: that caller may leave none, and can seat
// another administrator afterwards.
func keepAWorkingAdmin(ctx context.Context, tx *sql.Tx, tenantID string, before int, permitEmpty bool) error {
	if permitEmpty || before == 0 {
		return nil
	}

	after, err := workingAdmins(ctx, tx, tenantID)
	if err != nil {
		return err
	}

	if after == 0 {
		return ErrLastAdmin
	}

	return nil
}

// LeaveAccountTenant retires the account's own live seat in the tenant
// slug, and what that seat sponsors (retireSponsoredBy). ErrNotMember: no
// such tenant or no live seat of this account there. ErrLastAdmin: the
// tenant had an administrator who can sign in, and the leave leaves none.
func (s *Store) LeaveAccountTenant(ctx context.Context, identityID, slug string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("account leave: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// _cluster and an application's tenant are no account's to leave: the
	// same answer as a tenant the account is not in.
	var tenantID string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM statefs_tenant WHERE slug = $1 AND slug <> $2 AND created_by_membership_id IS NULL FOR NO KEY UPDATE`,
		slug, ClusterTenantSlug).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotMember
	}

	if err != nil {
		return fmt.Errorf("account leave: tenant: %w", err)
	}

	var membershipID string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM statefs_membership
		  WHERE identity_id = $1 AND tenant_id = $2 AND retired_at IS NULL
		  FOR NO KEY UPDATE`,
		identityID, tenantID).Scan(&membershipID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotMember
	}

	if err != nil {
		return fmt.Errorf("account leave: seat: %w", err)
	}

	before, err := workingAdmins(ctx, tx, tenantID)
	if err != nil {
		return fmt.Errorf("account leave: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE statefs_membership SET retired_at = now() WHERE id = $1`, membershipID); err != nil {
		return fmt.Errorf("account leave: retire: %w", err)
	}

	// A person who leaves takes the agents they sponsor with them.
	if err := retireSponsoredBy(ctx, tx, membershipID, identityID, tenantID); err != nil {
		return fmt.Errorf("account leave: %w", err)
	}

	if _, err := tx.ExecContext(ctx, revokeInvitationsBySQL, tenantID, identityID); err != nil {
		return fmt.Errorf("account leave: revoke invitations: %w", err)
	}

	if err := keepAWorkingAdmin(ctx, tx, tenantID, before, false); err != nil {
		if errors.Is(err, ErrLastAdmin) {
			return ErrLastAdmin
		}

		return fmt.Errorf("account leave: %w", err)
	}

	return tx.Commit()
}

// ── person invitations ──────────────────────────────────────────────────

// revokeInvitationsBySQL revokes every live invitation of a tenant that
// one identity minted.
const revokeInvitationsBySQL = `UPDATE statefs_person_invitation SET revoked_at = now()
	  WHERE tenant_id = $1 AND created_by = $2 AND revoked_at IS NULL`

// RevokePersonInvitationsBy revokes the live invitations identityID
// minted in tenantID: an admin who is removed, demoted or leaves takes
// their outstanding links with them. Answers
// how many it revoked.
func (s *Store) RevokePersonInvitationsBy(ctx context.Context, tenantID, identityID string) (int64, error) {
	res, err := s.db.ExecContext(ctx, revokeInvitationsBySQL, tenantID, identityID)
	if err != nil {
		return 0, fmt.Errorf("person invitation: revoke by creator: %w", err)
	}

	return res.RowsAffected()
}

const personInvitationSelect = `
	SELECT p.id, p.tenant_id, p.email, p.is_admin, p.uses_left, p.uses_total, coalesce(i.username, ''),
	       p.created_at, p.expires_at, p.revoked_at
	  FROM statefs_person_invitation p
	  LEFT JOIN statefs_identity i ON i.id = p.created_by`

func scanPersonInvitation(sc interface{ Scan(...any) error }) (PersonInvitation, error) {
	var p PersonInvitation
	var revoked sql.NullTime
	err := sc.Scan(&p.ID, &p.TenantID, &p.Email, &p.IsAdmin, &p.UsesLeft, &p.UsesTotal, &p.CreatedBy,
		&p.CreatedAt, &p.ExpiresAt, &revoked)
	if revoked.Valid {
		p.RevokedAt = &revoked.Time
	}

	return p, err
}

// CreatePersonInvitation stores an invitation under tokenHash (the raw
// token never reaches the store).
func (s *Store) CreatePersonInvitation(ctx context.Context, tenantID, tokenHash, email string, isAdmin bool, uses int, expiresAt time.Time, createdBy *string) (PersonInvitation, error) {
	var id string
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_person_invitation (tenant_id, token_hash, email, is_admin, uses_left, uses_total, expires_at, created_by, minted_by_seat)
		 VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8) RETURNING id`,
		tenantID, tokenHash, email, isAdmin, uses, expiresAt, createdBy, createdBy != nil).Scan(&id)
	if err != nil {
		return PersonInvitation{}, conflictOr(err, "person invitation: create")
	}

	p, err := scanPersonInvitation(s.db.QueryRowContext(ctx, personInvitationSelect+` WHERE p.id = $1`, id))
	if err != nil {
		return PersonInvitation{}, fmt.Errorf("person invitation: read back: %w", err)
	}

	return p, nil
}

// ListPersonInvitations answers ONE tenant's invitations, newest first.
func (s *Store) ListPersonInvitations(ctx context.Context, tenantID string) ([]PersonInvitation, error) {
	rows, err := s.db.QueryContext(ctx, personInvitationSelect+` WHERE p.tenant_id = $1 ORDER BY p.created_at DESC`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("person invitations: %w", err)
	}

	defer rows.Close()
	out := []PersonInvitation{}
	for rows.Next() {
		p, err := scanPersonInvitation(rows)
		if err != nil {
			return nil, fmt.Errorf("person invitations: %w", err)
		}

		out = append(out, p)
	}

	return out, rows.Err()
}

// RevokePersonInvitation revokes invitation id of tenantID only. false:
// no live invitation of that tenant has that id (another tenant's id is
// the same false). id must already be a UUID (the route checks).
func (s *Store) RevokePersonInvitation(ctx context.Context, tenantID, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_person_invitation SET revoked_at = now()
		  WHERE id = $1 AND tenant_id = $2 AND revoked_at IS NULL`, id, tenantID)
	if err != nil {
		return false, fmt.Errorf("person invitation: revoke: %w", err)
	}

	n, err := res.RowsAffected()
	return n == 1, err
}

// RedeemPersonInvitation seats the account in the invitation's own tenant
// (admin only when the invitation says so) and consumes one use.
// email/emailVerified are the redeeming token's. Refusals:
//
//   - ErrInvitationNotFound: unknown, revoked, expired, used up, a
//     creator who is no longer a live admin there, or a tenant no person
//     invitation may seat into (_cluster, or one an application created)
//     — one answer for all;
//   - ErrInvitationEmail: bound to an email the token does not prove
//     (a different one, or one not verified); no use consumed;
//   - ErrAlreadyMember: the account already holds a live seat there; no
//     use consumed.
//
// A RETIRED seat of the account there is re-activated (the invitation is
// the admin's fresh decision), with the invitation's admin flag.
func (s *Store) RedeemPersonInvitation(ctx context.Context, tokenHash, identityID, email string, emailVerified bool) (AccountTenant, error) {
	existing := func(context.Context, *sql.Tx) (string, error) { return identityID, nil }
	return s.redeemPersonInvitation(ctx, tokenHash, email, emailVerified, existing)
}

// RedeemPersonInvitationAsNewAccount is invite-only sign-up (RFC-0031,
// signup: invite): it creates the account AND seats it, in one
// transaction, only when the invitation redeems. Every check
// RedeemPersonInvitation makes (live, unexpired, unrevoked, uses left,
// a live minter, the email when bound) runs BEFORE the account is
// created, so any refusal leaves no identity, no binding and no seat.
// ErrConflict: a concurrent call created this account first (the caller
// redeems as that existing account instead).
func (s *Store) RedeemPersonInvitationAsNewAccount(ctx context.Context, tokenHash string, a NewAccount, email string, emailVerified bool) (Identity, AccountTenant, error) {
	create := func(ctx context.Context, tx *sql.Tx) (string, error) {
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM statefs_authenticator WHERE kind = $1 AND material = $2)`,
			auth.KindJWTClaims, a.Material).Scan(&exists); err != nil {
			return "", fmt.Errorf("account create: lookup: %w", err)
		}

		// Created since the caller looked: no second account (a racing
		// insert that slips past this is refused by the unique index).
		if exists {
			return "", fmt.Errorf("account create: %w", ErrConflict)
		}

		return insertAccount(ctx, tx, a)
	}
	seat, err := s.redeemPersonInvitation(ctx, tokenHash, email, emailVerified, create)
	if err != nil {
		return Identity{}, AccountTenant{}, err
	}

	id, ok, err := s.AccountByMaterial(ctx, a.Material)
	if err != nil {
		return Identity{}, AccountTenant{}, err
	}

	if !ok {
		return Identity{}, AccountTenant{}, errors.New("account: binding missing after an invitation created it")
	}

	return id, seat, nil
}

// redeemPersonInvitation is both redemptions: lock and check the
// invitation, then (only then) answer the redeeming identity through
// who, seat it, consume one use and record the redemption — one
// transaction.
func (s *Store) redeemPersonInvitation(ctx context.Context, tokenHash, email string, emailVerified bool,
	who func(context.Context, *sql.Tx) (string, error)) (AccountTenant, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AccountTenant{}, fmt.Errorf("person invitation: redeem: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	inv, tenant, createdBy, err := lockRedeemableInvitation(ctx, tx, tokenHash, email, emailVerified)
	if err != nil {
		return AccountTenant{}, err
	}

	identityID, err := who(ctx, tx)
	if err != nil {
		return AccountTenant{}, err
	}

	if err := seatFromInvitation(ctx, tx, identityID, inv, createdBy); err != nil {
		return AccountTenant{}, err
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_person_invitation SET uses_left = uses_left - 1 WHERE id = $1 AND uses_left > 0`, inv.ID); err != nil {
		return AccountTenant{}, fmt.Errorf("person invitation: consume: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_person_invitation_redemption (invitation_id, identity_id) VALUES ($1, $2)
		 ON CONFLICT (invitation_id, identity_id) DO UPDATE SET redeemed_at = now()`, inv.ID, identityID); err != nil {
		return AccountTenant{}, fmt.Errorf("person invitation: record: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return AccountTenant{}, conflictOr(err, "person invitation: commit")
	}

	return tenant, nil
}

// lockRedeemableInvitation locks the invitation row (FOR UPDATE) and
// answers it, the seat it would give, and its creator — or the refusal
// RedeemPersonInvitation documents. It writes nothing.
func lockRedeemableInvitation(ctx context.Context, tx *sql.Tx, tokenHash, email string, emailVerified bool) (PersonInvitation, AccountTenant, sql.NullString, error) {
	var inv PersonInvitation
	var tenant AccountTenant
	var createdBy sql.NullString
	var appCreated, cluster, creatorLiveAdmin, mintedBySeat bool
	err := tx.QueryRowContext(ctx,
		`SELECT p.id, p.tenant_id, p.email, p.is_admin, p.uses_left, p.created_by, p.minted_by_seat,
		        t.slug, t.display_name, t.created_by_membership_id IS NOT NULL, t.slug = $2,
		        EXISTS (SELECT 1 FROM statefs_membership cm
		                 WHERE cm.identity_id = p.created_by AND cm.tenant_id = p.tenant_id
		                   AND cm.is_admin AND cm.retired_at IS NULL)
		   FROM statefs_person_invitation p
		   JOIN statefs_tenant t ON t.id = p.tenant_id
		  WHERE p.token_hash = $1 AND p.revoked_at IS NULL AND p.expires_at > now() AND p.uses_left > 0
		    FOR UPDATE OF p`,
		tokenHash, ClusterTenantSlug).Scan(&inv.ID, &inv.TenantID, &inv.Email, &inv.IsAdmin, &inv.UsesLeft, &createdBy, &mintedBySeat,
		&tenant.Slug, &tenant.DisplayName, &appCreated, &cluster, &creatorLiveAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		return inv, tenant, createdBy, ErrInvitationNotFound
	}

	if err != nil {
		return inv, tenant, createdBy, fmt.Errorf("person invitation: redeem: %w", err)
	}

	// Defence in depth: the mint route refuses these tenants already.
	if appCreated || cluster {
		return inv, tenant, createdBy, ErrInvitationNotFound
	}

	// An invitation speaks for its creator only while the creator is still
	// a live admin of the tenant: a removed,
	// demoted or departed admin's links are dead even if the revocation
	// that should have accompanied it was missed. An admin invitation
	// needs a creator; an operator-minted one (no creator) seats members
	// only; and one a SEAT minted whose creator is gone (created_by SET
	// NULL when the identity was deleted) is dead too.
	if createdBy.Valid && !creatorLiveAdmin {
		return inv, tenant, createdBy, ErrInvitationNotFound
	}

	if !createdBy.Valid && (inv.IsAdmin || mintedBySeat) {
		return inv, tenant, createdBy, ErrInvitationNotFound
	}

	if inv.Email != "" && (!emailVerified || !strings.EqualFold(inv.Email, email)) {
		return inv, tenant, createdBy, ErrInvitationEmail
	}

	tenant.TenantID, tenant.IsAdmin = inv.TenantID, inv.IsAdmin
	return inv, tenant, createdBy, nil
}

// seatFromInvitation inserts the seat, or re-activates a retired one.
func seatFromInvitation(ctx context.Context, tx *sql.Tx, identityID string, inv PersonInvitation, createdBy sql.NullString) error {
	var retired sql.NullTime
	err := tx.QueryRowContext(ctx,
		`SELECT retired_at FROM statefs_membership WHERE identity_id = $1 AND tenant_id = $2 FOR UPDATE`,
		identityID, inv.TenantID).Scan(&retired)
	if errors.Is(err, sql.ErrNoRows) {
		if err := keepPasswordHome(ctx, tx, identityID); err != nil {
			return fmt.Errorf("person invitation: %w", err)
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, created_by) VALUES ($1, $2, $3, $4)`,
			identityID, inv.TenantID, inv.IsAdmin, createdBy); err != nil {
			// A concurrent redemption seated this account first.
			if errors.Is(conflictOr(err, "person invitation: seat"), ErrConflict) {
				return ErrAlreadyMember
			}

			return fmt.Errorf("person invitation: seat: %w", err)
		}

		return nil
	}

	if err != nil {
		return fmt.Errorf("person invitation: seat lookup: %w", err)
	}

	if !retired.Valid {
		return ErrAlreadyMember
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_membership SET retired_at = NULL, is_admin = $3 WHERE identity_id = $1 AND tenant_id = $2`,
		identityID, inv.TenantID, inv.IsAdmin); err != nil {
		return fmt.Errorf("person invitation: re-seat: %w", err)
	}

	return nil
}
