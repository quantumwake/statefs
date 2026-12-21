// sponsors.go is the store half of sponsored agents (RFC-0031 phase 2).
//
// A sponsor is the seat that stands behind an agent or service seat
// (statefs_membership.sponsor_id; invitations.go has always set it for
// what an invitation creates). Two rules hang off it here:
//
//   - Sponsor activity. An organization admin who signed in through an
//     identity provider may enroll agents (api/idtoken.go). Each such seat
//     carries sponsor_signin and works only while its sponsor has signed
//     in (an id_token exchange or an account call, RecordSignIn and
//     RecordAccountSignIn) within the sponsor's issuer's sponsor_max_idle.
//     SponsorStateOf answers what the gate needs; the gate itself is the
//     API's, because the window is the trust file's.
//   - When a sponsor goes, every seat it stands behind goes, at every
//     level. Removing, retiring or disabling a seat, an account leaving,
//     or deleting an identity retires those seats and revokes every
//     unredeemed invitation and enrollment token they minted or sponsor,
//     in the same transaction as the departure (retireSponsoredBy).
//     Redemption refuses an invitation or token whose sponsor seat is
//     gone or retired, whatever was missed.
//   - Sponsored credentials (RFC-0034). An api key or a public key that an
//     identity-provider session mints names its minting seat
//     (statefs_authenticator.sponsor_id). AddSponsoredAuthenticator writes
//     it, and SponsorSeatStateOf answers what the exchange's gate reads
//     about that seat.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
)

// ErrSponsorRefused: a sponsored mint found the seat it was to sponsor
// retired, sponsored by another seat, or its sponsor seat gone. The
// caller answers a refusal, never a server fault.
var ErrSponsorRefused = errors.New("sponsor: this seat cannot be sponsored by the caller")

// ErrSponsoredKind: the identity is not an agent or a service. A person
// has no sponsor. The seat would not end when the sponsor leaves.
var ErrSponsoredKind = errors.New("only an agent or a service can be sponsored")

// signInRecordEvery is how stale last_signin_at must be before a sign-in
// writes it again: the window it feeds is measured in days, so a sign-in
// storm costs one write a minute per identity, not one per request.
const signInRecordEvery = "1 minute"

// SponsorState is what the sponsor-activity gate reads for one seat.
type SponsorState struct {
	// Required: the seat carries sponsor_signin. false = the gate does
	// not apply (every seat made any other way).
	Required bool
	// SeatLive: the seat itself is not retired.
	SeatLive bool
	// SponsorLive: the sponsor seat exists and is not retired.
	SponsorLive bool
	// Issuer: the issuer the sponsor signs in through ("" when it holds
	// no provider binding), whose sponsor_max_idle applies.
	Issuer string
	// LastSignIn: the sponsor's last sign-in (nil: never recorded).
	LastSignIn *time.Time
}

// SponsorStateOf answers the gate's facts for membershipID. ok=false: no
// such seat.
func (s *Store) SponsorStateOf(ctx context.Context, membershipID string) (SponsorState, bool, error) {
	var st SponsorState
	var last sql.NullTime
	var material sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT m.sponsor_signin, m.retired_at IS NULL, coalesce(sm.retired_at IS NULL, false), si.last_signin_at,
		        (SELECT a.material FROM statefs_authenticator a
		          WHERE a.identity_id = si.id AND a.kind = 'jwt_claims'
		          ORDER BY (a.material LIKE '%"account":%') DESC, a.created_at
		          LIMIT 1)
		   FROM statefs_membership m
		   LEFT JOIN statefs_membership sm ON sm.id = m.sponsor_id
		   LEFT JOIN statefs_identity si ON si.id = sm.identity_id
		  WHERE m.id = $1`, membershipID).Scan(&st.Required, &st.SeatLive, &st.SponsorLive, &last, &material)
	if errors.Is(err, sql.ErrNoRows) {
		return SponsorState{}, false, nil
	}

	if err != nil {
		return SponsorState{}, false, fmt.Errorf("sponsor state: %w", err)
	}

	if last.Valid {
		st.LastSignIn = &last.Time
	}

	st.Issuer = bindingIssuer(material.String)
	return st, true, nil
}

// bindingIssuer reads "iss" out of a jwt_claims binding's material ("" for
// none, or for material that is not the canonical JSON object).
func bindingIssuer(material string) string {
	if material == "" {
		return ""
	}

	var claims map[string]string
	if err := json.Unmarshal([]byte(material), &claims); err != nil {
		return ""
	}

	return claims["iss"]
}

// RecordSignIn stamps identityID's last sign-in (an id_token exchange).
// Best effort, at most once a minute per identity.
func (s *Store) RecordSignIn(ctx context.Context, identityID string) {
	_, _ = s.db.ExecContext(ctx,
		`UPDATE statefs_identity SET last_signin_at = now()
		  WHERE id = $1 AND (last_signin_at IS NULL OR last_signin_at < now() - $2::interval)`,
		identityID, signInRecordEvery)
}

// RecordAccountSignIn stamps the last sign-in of the account bound to
// material (an account call, which carries the id_token but resolves no
// seat). Best effort; nothing happens when no account is bound yet.
func (s *Store) RecordAccountSignIn(ctx context.Context, material string) {
	_, _ = s.db.ExecContext(ctx,
		`UPDATE statefs_identity i SET last_signin_at = now()
		   FROM statefs_authenticator a
		  WHERE a.identity_id = i.id AND a.kind = 'jwt_claims' AND a.material = $1
		    AND (i.last_signin_at IS NULL OR i.last_signin_at < now() - $2::interval)`,
		material, signInRecordEvery)
}

// CreateSponsoredEnrollmentToken is CreateEnrollmentToken for an
// identity-provider session: the seat the token enrolls becomes sponsored
// by sponsorID, with the sponsor-activity rule, when it is redeemed
// (ConsumeEnrollmentToken).
func (s *Store) CreateSponsoredEnrollmentToken(ctx context.Context, tokenHash, identityID, mintedInTenantID, createdBy, sponsorID string, caps []string, expiresAt time.Time, passphraseHash string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create sponsored enrollment token: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	live, err := lockSponsorSeat(ctx, tx, mintedInTenantID, createdBy, sponsorID)
	if err != nil {
		return fmt.Errorf("create sponsored enrollment token: sponsor: %w", err)
	}

	if !live {
		return ErrSponsorRefused
	}

	_, err = tx.ExecContext(ctx,
		`INSERT INTO statefs_enrollment_token
		   (token_hash, identity_id, minted_in_tenant_id, created_by, caps, expires_at, passphrase_hash, sponsor_id, sponsor_signin)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, true)`,
		tokenHash, identityID, mintedInTenantID, createdBy, strings.Join(caps, ","), expiresAt, passphraseHash, sponsorID)
	if err != nil {
		return fmt.Errorf("create sponsored enrollment token: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create sponsored enrollment token: %w", err)
	}

	return nil
}

// lockSponsorSeat reads one sponsor seat under a lock until the transaction
// commits. The order is the tenant, then each identity, then the seat.
// The seat must be live, in the tenant, and have no sponsor of its own.
// ok is false when any of those rows is missing.
func lockSponsorSeat(ctx context.Context, tx *sql.Tx, tenantID, callerID, sponsorID string) (bool, error) {
	if sponsorID == "" {
		return false, nil
	}

	var id string
	err := tx.QueryRowContext(ctx, `SELECT id FROM statefs_tenant WHERE id = $1 FOR KEY SHARE`, tenantID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	var sponsorIdentity string
	err = tx.QueryRowContext(ctx, `SELECT identity_id FROM statefs_membership WHERE id = $1`, sponsorID).Scan(&sponsorIdentity)
	if errors.Is(err, sql.ErrNoRows) {
		sponsorIdentity = ""
		err = nil
	}

	if err != nil {
		return false, err
	}

	ids := make([]string, 0, 2)
	for _, one := range []string{callerID, sponsorIdentity} {
		if one != "" {
			ids = append(ids, one)
		}
	}

	sort.Strings(ids)
	seen := map[string]bool{}
	for _, one := range ids {
		if seen[one] {
			continue
		}

		seen[one] = true
		err = tx.QueryRowContext(ctx, `SELECT id FROM statefs_identity WHERE id = $1 FOR KEY SHARE`, one).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}

		if err != nil {
			return false, err
		}
	}

	err = tx.QueryRowContext(ctx,
		`SELECT id FROM statefs_membership
		  WHERE id = $1 AND tenant_id = $2 AND retired_at IS NULL AND sponsor_id IS NULL
		  FOR SHARE`,
		sponsorID, tenantID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	return true, nil
}

// sponsorEnrolledSeat applies a sponsored enrollment token to the seat it
// enrolls, inside the redemption's transaction: the seat (identityID in
// tenantID, live) takes sponsorID as its sponsor with the activity rule.
// ok=false refuses the redemption: the sponsor seat is gone or retired,
// or the seat is gone, retired, or sponsored by somebody else.
func sponsorEnrolledSeat(ctx context.Context, tx *sql.Tx, identityID, tenantID string, sponsorID sql.NullString) (bool, error) {
	if !sponsorID.Valid {
		return false, nil
	}

	var callerID string
	err := tx.QueryRowContext(ctx, `SELECT identity_id FROM statefs_membership WHERE id = $1`, sponsorID.String).Scan(&callerID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("sponsor enrolled seat: %w", err)
	}

	live, err := lockSponsorSeat(ctx, tx, tenantID, callerID, sponsorID.String)
	if err != nil {
		return false, fmt.Errorf("sponsor enrolled seat: %w", err)
	}

	if !live {
		return false, nil
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE statefs_membership m SET sponsor_id = $3, sponsor_signin = true
		  WHERE m.identity_id = $1 AND m.tenant_id = $2 AND m.retired_at IS NULL
		    AND (m.sponsor_id IS NULL OR m.sponsor_id = $3)`,
		identityID, tenantID, sponsorID.String)
	if err != nil {
		return false, fmt.Errorf("sponsor enrolled seat: %w", err)
	}

	n, err := res.RowsAffected()
	return n == 1, err
}

// AddSponsoredMembership seats an agent or a service in a tenant and names
// sponsorID as its sponsor. sponsorID must be a live seat in that same
// tenant. sponsorSignIn is the sign-in rule. The route sets it only when
// the caller signed in through an identity provider. The seat ends when
// that sponsor leaves, with or without the sign-in rule.
// ErrSponsoredKind: the identity is not an agent or a service.
// ErrSponsorRefused: sponsorID is not a live seat in the tenant.
func (s *Store) AddSponsoredMembership(ctx context.Context, identityID, tenantID string, isAdmin bool, createdBy *string, sponsorID string, sponsorSignIn bool) (Membership, error) {
	if sponsorID == "" {
		return Membership{}, ErrSponsorRefused
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Membership{}, fmt.Errorf("add sponsored membership: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if err := keepPasswordHome(ctx, tx, identityID); err != nil {
		return Membership{}, fmt.Errorf("add sponsored membership: %w", err)
	}

	var kind string
	err = tx.QueryRowContext(ctx, `SELECT kind FROM statefs_identity WHERE id = $1`, identityID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return Membership{}, ErrSponsorRefused
	}

	if err != nil {
		return Membership{}, fmt.Errorf("add sponsored membership: identity: %w", err)
	}

	if kind != "agent" && kind != "service" {
		return Membership{}, ErrSponsoredKind
	}

	callerID := ""
	if createdBy != nil {
		callerID = *createdBy
	}

	live, err := lockSponsorSeat(ctx, tx, tenantID, callerID, sponsorID)
	if err != nil {
		return Membership{}, fmt.Errorf("add sponsored membership: sponsor: %w", err)
	}

	if !live {
		return Membership{}, ErrSponsorRefused
	}

	var mid string
	err = tx.QueryRowContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, created_by, sponsor_id, sponsor_signin)
		 VALUES ($1, $2, $3, $4, $5, $6)
		 RETURNING id`,
		identityID, tenantID, isAdmin, createdBy, sponsorID, sponsorSignIn).Scan(&mid)
	if errors.Is(err, sql.ErrNoRows) {
		return Membership{}, ErrSponsorRefused
	}

	if err != nil {
		return Membership{}, conflictOr(err, "add sponsored membership")
	}

	if err := tx.Commit(); err != nil {
		return Membership{}, conflictOr(err, "add sponsored membership: commit")
	}

	return s.MembershipByID(ctx, mid)
}

// retireSponsoredBy ends what one departing seat stands behind, inside
// the caller's transaction: membershipID is the
// seat, identityID its identity, tenantID its tenant.
//
//   - Every live agent or service seat it stands behind, at every level,
//     is retired the way RetireMembership retires one: retired_at stamped,
//     the identity's authenticators and unused enrollment tokens deleted,
//     so its keys no longer exchange and no new acting token or ticket is
//     minted (handleTicket re-reads a sponsored seat). Credentials minted
//     in another tenant survive only while the identity still holds a live
//     seat elsewhere.
//   - Every unredeemed invitation those seats sponsor or minted in this
//     tenant is revoked, and every unused enrollment token they sponsor
//     or minted in this tenant is deleted.
//
// The caller runs it BEFORE deleting the seat's row: deleting sets every
// sponsor_id that names it to NULL.
func retireSponsoredBy(ctx context.Context, tx *sql.Tx, membershipID, identityID, tenantID string) error {
	gone, err := retireSponsoredSeats(ctx, tx, membershipID)
	if err != nil {
		return err
	}

	seats := []string{membershipID}
	idents := []string{identityID}
	for _, seat := range gone {
		seats = append(seats, seat.id)
		idents = append(idents, seat.identity)
		if err := dropRetiredCredentials(ctx, tx, seat.identity, tenantID); err != nil {
			return err
		}
	}

	steps := []struct{ what, q string }{
		{"revoke invitations", `UPDATE statefs_invitation SET revoked_at = now()
		   WHERE revoked_at IS NULL AND (sponsor_id = ANY($1) OR (tenant_id = $2 AND created_by = ANY($3)))`},
		{"delete enrollment tokens", `DELETE FROM statefs_enrollment_token
		   WHERE used_at IS NULL AND (sponsor_id = ANY($1) OR (minted_in_tenant_id = $2 AND created_by = ANY($3)))`},
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, step.q, pq.Array(seats), tenantID, pq.Array(idents)); err != nil {
			return fmt.Errorf("sponsor departs: %s: %w", step.what, err)
		}
	}

	return nil
}

// sponsoredGone is one seat retired because a sponsor above it departed.
type sponsoredGone struct {
	id, identity string
}

// retireSponsoredSeats stamps retired_at on every live agent or service
// seat that membershipID stands behind, at every level, and answers
// their identities.
func retireSponsoredSeats(ctx context.Context, tx *sql.Tx, membershipID string) ([]sponsoredGone, error) {
	// Lock the seats in id order, then stamp them. Two departures that
	// share a chain then take the same seats in the same order.
	rows, err := tx.QueryContext(ctx,
		`WITH RECURSIVE tree AS (
		    SELECT m.id, m.identity_id, ARRAY[m.id] AS seen
		      FROM statefs_membership m
		      JOIN statefs_identity i ON i.id = m.identity_id
		     WHERE m.sponsor_id = $1 AND m.retired_at IS NULL
		       AND i.kind IN ('agent', 'service')
		    UNION ALL
		    SELECT m.id, m.identity_id, t.seen || m.id
		      FROM statefs_membership m
		      JOIN statefs_identity i ON i.id = m.identity_id
		      JOIN tree t ON m.sponsor_id = t.id
		     WHERE m.retired_at IS NULL
		       AND i.kind IN ('agent', 'service')
		       AND NOT m.id = ANY (t.seen)
		),
		locked AS (
		    SELECT m.id
		      FROM statefs_membership m
		      JOIN tree ON tree.id = m.id
		     WHERE m.retired_at IS NULL
		     ORDER BY m.id
		       FOR NO KEY UPDATE OF m
		)
		UPDATE statefs_membership m SET retired_at = now()
		  FROM locked
		 WHERE m.id = locked.id AND m.retired_at IS NULL
		 RETURNING m.id, m.identity_id`, membershipID)
	if err != nil {
		return nil, fmt.Errorf("sponsor departs: retire seats: %w", err)
	}

	defer rows.Close()
	var out []sponsoredGone
	for rows.Next() {
		var seat sponsoredGone
		if err := rows.Scan(&seat.id, &seat.identity); err != nil {
			return nil, fmt.Errorf("sponsor departs: retire seats: %w", err)
		}

		out = append(out, seat)
	}

	return out, rows.Err()
}

// dropRetiredCredentials deletes a just-retired agent's authenticators
// and unused enrollment tokens: those minted through tenantID, and every
// other one too once the identity holds no live seat anywhere.
func dropRetiredCredentials(ctx context.Context, tx *sql.Tx, identityID, tenantID string) error {
	var elsewhere bool
	if err := tx.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_membership WHERE identity_id = $1 AND retired_at IS NULL)`,
		identityID).Scan(&elsewhere); err != nil {
		return fmt.Errorf("sponsor departs: live seats: %w", err)
	}

	steps := []struct{ what, q string }{
		{"delete authenticators", `DELETE FROM statefs_authenticator
		   WHERE identity_id = $1 AND (NOT $3 OR minted_in_tenant_id = $2)`},
		{"delete enrollment tokens", `DELETE FROM statefs_enrollment_token
		   WHERE identity_id = $1 AND used_at IS NULL AND (NOT $3 OR minted_in_tenant_id = $2)`},
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, step.q, identityID, tenantID, elsewhere); err != nil {
			return fmt.Errorf("sponsor departs: %s: %w", step.what, err)
		}
	}

	return nil
}

// retireSponsoredByIdentity is retireSponsoredBy for every seat identityID
// holds (an identity deleted outright).
func retireSponsoredByIdentity(ctx context.Context, tx *sql.Tx, identityID string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, tenant_id FROM statefs_membership WHERE identity_id = $1 ORDER BY id`, identityID)
	if err != nil {
		return fmt.Errorf("sponsor departs: seats: %w", err)
	}

	type seat struct{ id, tenant string }
	var seats []seat
	for rows.Next() {
		var st seat
		if err := rows.Scan(&st.id, &st.tenant); err != nil {
			rows.Close()
			return fmt.Errorf("sponsor departs: seats: %w", err)
		}

		seats = append(seats, st)
	}

	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("sponsor departs: seats: %w", err)
	}

	for _, st := range seats {
		if err := retireSponsoredBy(ctx, tx, st.id, identityID, st.tenant); err != nil {
			return err
		}
	}

	return nil
}

// SponsorSeat is what the sponsored-credential gate (RFC-0034) reads for
// the seat that minted a credential.
type SponsorSeat struct {
	// TenantID: the sponsor seat's tenant. A sponsored credential acts in
	// no other tenant.
	TenantID string
	// Live: the seat is not retired.
	Live bool
	// Issuer: the issuer of the sponsor identity's ENABLED provider
	// binding ("" when it holds none: removed or disabled).
	Issuer string
	// LastSignIn: the sponsor identity's last sign-in (nil: never).
	LastSignIn *time.Time
}

// SponsorSeatStateOf answers the gate's facts for the sponsor seat
// membershipID. ok=false: no such seat.
func (s *Store) SponsorSeatStateOf(ctx context.Context, membershipID string) (SponsorSeat, bool, error) {
	var st SponsorSeat
	var last sql.NullTime
	var material sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT m.tenant_id, m.retired_at IS NULL, i.last_signin_at,
		        (SELECT a.material FROM statefs_authenticator a
		          WHERE a.identity_id = i.id AND a.kind = 'jwt_claims' AND a.disabled_at IS NULL
		          ORDER BY (a.material LIKE '%"account":%') DESC, a.created_at
		          LIMIT 1)
		   FROM statefs_membership m
		   JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE m.id = $1`, membershipID).Scan(&st.TenantID, &st.Live, &last, &material)
	if errors.Is(err, sql.ErrNoRows) {
		return SponsorSeat{}, false, nil
	}

	if err != nil {
		return SponsorSeat{}, false, fmt.Errorf("sponsor seat: %w", err)
	}

	if last.Valid {
		st.LastSignIn = &last.Time
	}

	st.Issuer = bindingIssuer(material.String)
	return st, true, nil
}

// SponsoredCredential is one api key or public key an identity-provider
// session mints (RFC-0034).
type SponsoredCredential struct {
	IdentityID string // whose credential it is
	TenantID   string // the tenant the mint happened in (the sponsor's)
	SponsorID  string // the minting seat
	CreatedBy  *string
	Kind       string // api_key | public_key
	Alg        string
	Material   string // the key hash (api_key) or the public key (public_key)
	KeyPrefix  string
	Label      string
	Caps       []string
	ExpiresAt  *time.Time
	// SponsorSeat: the credential is for another seat (an agent or a
	// service), which takes SponsorID as its sponsor with the sign-in
	// rule in the same transaction. false: the sponsor's own credential.
	SponsorSeat bool
}

// AddSponsoredAuthenticator writes a sponsored credential. With
// SponsorSeat, the target seat (live, in TenantID, unsponsored or already
// sponsored by SponsorID) is sponsored in the same transaction, or the
// mint is refused with ErrSponsorRefused.
func (s *Store) AddSponsoredAuthenticator(ctx context.Context, c SponsoredCredential) (Authenticator, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Authenticator{}, fmt.Errorf("sponsored credential: %w", err)
	}

	defer func() { _ = tx.Rollback() }()
	if err := sponsorTargetSeat(ctx, tx, c); err != nil {
		return Authenticator{}, err
	}

	var id string
	err = tx.QueryRowContext(ctx,
		`INSERT INTO statefs_authenticator
		   (identity_id, kind, alg, material, key_prefix, label, caps, minted_in_tenant_id, created_by, expires_at, sponsor_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11) RETURNING id`,
		c.IdentityID, c.Kind, c.Alg, c.Material, c.KeyPrefix, c.Label, strings.Join(c.Caps, ","), c.TenantID, c.CreatedBy, c.ExpiresAt, c.SponsorID).Scan(&id)
	if err != nil {
		return Authenticator{}, conflictOr(err, "add sponsored authenticator")
	}

	a, err := scanAuthenticator(tx.QueryRowContext(ctx, authenticatorSelect+` WHERE a.id = $1`, id))
	if err != nil {
		return Authenticator{}, fmt.Errorf("authenticator lookup: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return Authenticator{}, fmt.Errorf("sponsored credential: %w", err)
	}

	return a, nil
}

// sponsorTargetSeat applies the sponsorship a credential for another seat
// carries, or checks that the sponsor's own seat is live in TenantID.
func sponsorTargetSeat(ctx context.Context, tx *sql.Tx, c SponsoredCredential) error {
	if c.SponsorSeat {
		ok, err := sponsorEnrolledSeat(ctx, tx, c.IdentityID, c.TenantID, sql.NullString{String: c.SponsorID, Valid: true})
		if err != nil {
			return err
		}

		if !ok {
			return ErrSponsorRefused
		}

		return nil
	}

	live, err := lockSponsorSeat(ctx, tx, c.TenantID, c.IdentityID, c.SponsorID)
	if err != nil {
		return fmt.Errorf("sponsored credential: sponsor seat: %w", err)
	}

	if !live {
		return ErrSponsorRefused
	}

	// The seat must be the caller's own. The route sends that seat. The
	// store refuses any other seat by itself.
	var id string
	err = tx.QueryRowContext(ctx,
		`SELECT id FROM statefs_membership WHERE id = $1 AND identity_id = $2`,
		c.SponsorID, c.IdentityID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrSponsorRefused
	}

	if err != nil {
		return fmt.Errorf("sponsored credential: sponsor seat: %w", err)
	}

	return nil
}

// SponsoredCredentialLive answers whether the sponsored credential id
// still exists and has not expired: the ticket route's re-check of a
// token minted from one (RFC-0034). A revoked or expired credential
// answers false.
func (s *Store) SponsoredCredentialLive(ctx context.Context, id string) (bool, error) {
	var live bool
	err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM statefs_authenticator
		                 WHERE id = $1 AND sponsor_id IS NOT NULL
		                   AND (expires_at IS NULL OR expires_at > now()))`, id).Scan(&live)
	if err != nil {
		return false, fmt.Errorf("sponsored credential: %w", err)
	}

	return live, nil
}
