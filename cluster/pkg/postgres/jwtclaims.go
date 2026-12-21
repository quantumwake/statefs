// jwtclaims.go is the store half of the id_token exchange. An
// authenticator of kind jwt_claims holds no secret: its material is a
// canonical JSON object naming some claims of a verified id_token
// (auth.BindingMaterial: "iss", "tenant", "seat" and configured extras),
// and a token whose claims include all of them proves the identity it
// belongs to. Lookup is by exact material over every subset of claims the
// token carries (auth.OIDCIdentity.Bindings), so it is an index probe,
// never a scan.
//
// A caller the directory has never seen is seated on first sight
// (CreateJWTSeat): the identity, its binding and a non-admin membership
// in ONE transaction. The unique (kind, material) index is what keeps two
// racing first logins from both creating a seat: the loser's binding
// insert fails, its whole transaction rolls back, and the caller re-reads
// the winner's binding.
//
// Removal is a DISABLE, never a delete: the
// identity provider decides who has a seat, so a returning caller must get
// the SAME identity back, never a second one beside it. Removing such a
// member retires the membership and stamps the binding disabled_at
// (DisableJWTMembership); deleting the binding itself only stamps it
// (DeleteAuthenticator). The next valid token re-activates both
// (ActivateJWTSeat), grants and owned namespaces intact. Turning a seat
// off for good is the provider's: it stops issuing the token (or, with
// an issuer's scopes rule, the ":active" scope).
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// JWTBinding is a jwt_claims authenticator a token matched: who it
// proves, the caps bound to it, the tenant it was minted in (the same
// family data an api key carries), the material that matched, which the
// caller ranks by how many claims it pins, and whether it is disabled
// (a removal the next valid token undoes).
type JWTBinding struct {
	KeyMatch
	Material string
	Disabled bool
}

// ErrNoFreeUsername: every candidate username for a seat on first sight
// is taken by another identity. The exchange refuses rather than adopt
// one.
var ErrNoFreeUsername = errors.New("jwt seat: no free username")

// JWTBindingsByMaterial answers every unexpired jwt_claims authenticator
// whose material is one of materials, disabled ones included (flagged).
// last_used_at is left to the caller, which touches only the binding it
// chose.
func (s *Store) JWTBindingsByMaterial(ctx context.Context, materials []string) ([]JWTBinding, error) {
	if len(materials) == 0 {
		return nil, nil
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT a.id, a.caps, a.material, a.minted_in_tenant_id, a.disabled_at IS NOT NULL,
		        i.id, i.username, i.kind, i.created_by, i.created_at,
		        mt.slug, mt.created_by_membership_id, coalesce(mt.self_service, false)
		   FROM statefs_authenticator a
		   JOIN statefs_identity i ON i.id = a.identity_id
		   LEFT JOIN statefs_tenant mt ON mt.id = a.minted_in_tenant_id
		  WHERE a.kind = $1 AND a.material = ANY($2)
		    AND (a.expires_at IS NULL OR a.expires_at > now())`,
		auth.KindJWTClaims, pq.Array(materials))
	if err != nil {
		return nil, fmt.Errorf("jwt binding lookup: %w", err)
	}

	defer rows.Close()
	var out []JWTBinding
	for rows.Next() {
		b, err := scanJWTBinding(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, b)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("jwt binding lookup: %w", err)
	}

	return out, nil
}

func scanJWTBinding(rows *sql.Rows) (JWTBinding, error) {
	var b JWTBinding
	var caps string
	var mintedIn, mintedSlug, mintedCreatedBy sql.NullString
	err := rows.Scan(&b.AuthenticatorID, &caps, &b.Material, &mintedIn, &b.Disabled,
		&b.Identity.ID, &b.Identity.Username, &b.Identity.Kind, &b.Identity.CreatedBy, &b.Identity.CreatedAt,
		&mintedSlug, &mintedCreatedBy, &b.MintedInTenantSelfService)
	if err != nil {
		return JWTBinding{}, fmt.Errorf("jwt binding scan: %w", err)
	}

	b.Caps = SplitCaps(caps)
	b.MintedInTenantSlug = mintedSlug.String
	if mintedIn.Valid {
		b.MintedInTenantID = &mintedIn.String
	}

	if mintedCreatedBy.Valid {
		b.MintedInTenantCreatedByMembershipID = &mintedCreatedBy.String
	}

	return b, nil
}

// CreateJWTSeat is the seat on first sight: a person identity under the
// first free name of usernames (an existing identity is never adopted;
// all taken = ErrNoFreeUsername), its jwt_claims authenticator with
// material and caps, minted in tenantID, and a NON-admin membership in
// tenantID, all or nothing. A material already bound (a concurrent first
// login won) answers ErrConflict and creates nothing; the caller re-reads
// the binding.
func (s *Store) CreateJWTSeat(ctx context.Context, tenantID string, usernames []string, material, label string, caps []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("jwt seat: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	identityID, err := insertFreeUsername(ctx, tx, usernames)
	if err != nil {
		return err
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, alg, material, label, caps, minted_in_tenant_id)
		 VALUES ($1, $2, '', $3, $4, $5, $6)`,
		identityID, auth.KindJWTClaims, material, label, strings.Join(caps, ","), tenantID); err != nil {
		return conflictOr(err, "jwt seat: bind claims")
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin) VALUES ($1, $2, false)`,
		identityID, tenantID); err != nil {
		return conflictOr(err, "jwt seat: add membership")
	}

	if err := tx.Commit(); err != nil {
		return conflictOr(err, "jwt seat: commit")
	}

	return nil
}

// insertFreeUsername creates the person identity under the first free
// candidate and answers its id.
func insertFreeUsername(ctx context.Context, tx *sql.Tx, usernames []string) (string, error) {
	for _, name := range usernames {
		var id string
		err := tx.QueryRowContext(ctx,
			`INSERT INTO statefs_identity (username, kind) VALUES ($1, 'person')
			 ON CONFLICT (username) DO NOTHING RETURNING id`, name).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}

		if err != nil {
			return "", conflictOr(err, "jwt seat: create identity")
		}

		return id, nil
	}

	return "", fmt.Errorf("%w (tried %s)", ErrNoFreeUsername, strings.Join(usernames, ", "))
}

// ActivateJWTSeat undoes a disable: the binding loses its disabled_at and
// the identity's membership in tenantID, if retired, is live again.
// seated=false means the identity holds no membership in tenantID at all
// (a binding with no seat there), which the exchange refuses.
func (s *Store) ActivateJWTSeat(ctx context.Context, authenticatorID, identityID, tenantID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("jwt seat activate: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_authenticator SET disabled_at = NULL
		  WHERE id = $1 AND identity_id = $2 AND kind = $3 AND disabled_at IS NOT NULL`,
		authenticatorID, identityID, auth.KindJWTClaims); err != nil {
		return false, fmt.Errorf("jwt seat activate: binding: %w", err)
	}

	var seated bool
	if err := tx.QueryRowContext(ctx,
		`WITH woke AS (
		   UPDATE statefs_membership SET retired_at = NULL
		    WHERE identity_id = $1 AND tenant_id = $2 AND retired_at IS NOT NULL
		    RETURNING id)
		 SELECT EXISTS (SELECT 1 FROM statefs_membership WHERE identity_id = $1 AND tenant_id = $2)`,
		identityID, tenantID).Scan(&seated); err != nil {
		return false, fmt.Errorf("jwt seat activate: membership: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("jwt seat activate: %w", err)
	}

	return seated, nil
}

// DisableJWTMembership is RemoveMembership for a member whose identity
// signs in through an identity provider: the membership is RETIRED (kept,
// with its grants and the namespaces it owns), the jwt_claims bindings
// minted through this tenant are stamped disabled_at (kept), and every
// other credential and unused enrollment token minted through this tenant
// is deleted exactly as RemoveMembership deletes them. What the seat
// sponsors goes with it (retireSponsoredBy). Idempotent: an
// already-retired seat answers true. ok=false: no such member.
// allowEmpty is the same exception as RemoveMembership.
func (s *Store) DisableJWTMembership(ctx context.Context, tenantID, username string, allowEmpty ...bool) (bool, error) {
	permit := len(allowEmpty) > 0 && allowEmpty[0]
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("disable membership: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// Same first lock as leave, demotion and removal.
	var locked string
	err = tx.QueryRowContext(ctx, `SELECT id FROM statefs_tenant WHERE id = $1 FOR NO KEY UPDATE`, tenantID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("disable membership: tenant: %w", err)
	}

	var membershipID, identityID string
	err = tx.QueryRowContext(ctx,
		`SELECT m.id, m.identity_id
		   FROM statefs_membership m JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE m.tenant_id = $1 AND i.username = $2
		  FOR NO KEY UPDATE OF m`, tenantID, username).Scan(&membershipID, &identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("disable membership: %w", err)
	}

	before, err := workingAdmins(ctx, tx, tenantID)
	if err != nil {
		return false, fmt.Errorf("disable membership: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE statefs_membership SET retired_at = COALESCE(retired_at, now()) WHERE id = $1`,
		membershipID); err != nil {
		return false, fmt.Errorf("disable membership: %w", err)
	}

	// The next valid id_token re-activates this seat; it does not bring
	// back the agents it sponsored.
	if err := retireSponsoredBy(ctx, tx, membershipID, identityID, tenantID); err != nil {
		return false, fmt.Errorf("disable membership: %w", err)
	}

	steps := []struct{ what, q string }{
		{"disable bindings", `UPDATE statefs_authenticator SET disabled_at = COALESCE(disabled_at, now())
		   WHERE identity_id = $1 AND minted_in_tenant_id = $2 AND kind = 'jwt_claims'`},
		{"delete authenticators", `DELETE FROM statefs_authenticator
		   WHERE identity_id = $1 AND minted_in_tenant_id = $2 AND kind <> 'jwt_claims'`},
		{"delete enrollment tokens", `DELETE FROM statefs_enrollment_token
		   WHERE identity_id = $1 AND minted_in_tenant_id = $2 AND used_at IS NULL`},
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, step.q, identityID, tenantID); err != nil {
			return false, fmt.Errorf("disable membership: %s: %w", step.what, err)
		}
	}

	if err := keepAWorkingAdmin(ctx, tx, tenantID, before, permit); err != nil {
		if errors.Is(err, ErrLastAdmin) {
			return false, ErrLastAdmin
		}

		return false, fmt.Errorf("disable membership: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("disable membership: %w", err)
	}

	return true, nil
}
