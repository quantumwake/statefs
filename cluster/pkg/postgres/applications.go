// applications.go — the RFC-0019 store surface: the reserved _cluster
// tenant, provenance on the tenants an application creates, replay
// memory for the signed-assertion exchange, and revoking an application
// without breaking what it made.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// ClusterTenantSlug is the reserved seat for cluster-plane automation
// (RFC-0015 §3, RFC-0019 §6.2): a membership here is a "cluster seat".
// Defined once in auth, where Identity.Can's seat-aware scope rule needs
// it, and re-exported here because every rule that hides or protects the
// ROW — ListTenants, DeleteTenant, the tenant lookups below — is a store
// concern, and the api package reads it from here beside Tenant.
const ClusterTenantSlug = auth.ClusterTenantSlug

// ErrClusterTenantProtected marks a refused attempt to delete the
// reserved _cluster tenant (I-6).
var ErrClusterTenantProtected = errors.New("the _cluster tenant cannot be deleted")

// TenantsCreatedBy answers every tenant a cluster seat (an application)
// created (RFC-0019 §6.2) — the confined view a scoped bearer without
// manage gets from GET /api/v1/cluster/tenants.
func (s *Store) TenantsCreatedBy(ctx context.Context, membershipID string) ([]Tenant, error) {
	rows, err := s.db.QueryContext(ctx, tenantSelect+` WHERE t.created_by_membership_id = $1 ORDER BY t.slug`, membershipID)
	if err != nil {
		return nil, fmt.Errorf("tenants created by: %w", err)
	}

	defer rows.Close()
	var out []Tenant
	for rows.Next() {
		t, err := scanTenant(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, t)
	}

	return out, rows.Err()
}

// RememberAssertionNonce inserts (sub, nonce) for the assertion's skew
// window; fresh=false means the pair was already there — a replay
// (RFC-0019 §6.3, D-A4). ON CONFLICT DO NOTHING makes this race-safe
// under Postgres row semantics: two directories racing the same replay
// resolve here, and exactly one of them sees fresh=true.
func (s *Store) RememberAssertionNonce(ctx context.Context, sub, nonce string, expiresAt time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_assertion_nonce (sub, nonce, expires_at) VALUES ($1, $2, $3)
		 ON CONFLICT (sub, nonce) DO NOTHING`, sub, nonce, expiresAt)
	if err != nil {
		return false, fmt.Errorf("remember assertion nonce: %w", err)
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("remember assertion nonce: rows affected: %w", err)
	}

	return rowsAffected > 0, nil
}

// TokenIssueRetention is how long an expired token's issue row is kept
// before the sweep removes it: long enough that a live-sessions view or an
// incident's audit reads back what a seat did last month, short enough
// that the table stops growing forever (DB-1: it never shrank, and every
// identity or tenant delete cascaded through all of it).
const TokenIssueRetention = 30 * 24 * time.Hour

// SweepTokenIssues deletes issue rows whose token expired more than
// TokenIssueRetention before now. Housekeeping on the sweeper's tick, next
// to the nonce sweep. Answers how many went.
func (s *Store) SweepTokenIssues(ctx context.Context, now time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM statefs_token_issue WHERE expires_at < $1`, now.Add(-TokenIssueRetention))
	if err != nil {
		return 0, fmt.Errorf("sweep token issues: %w", err)
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sweep token issues: rows affected: %w", err)
	}

	return int(rowsAffected), nil
}

// SweepAssertionNonces deletes rows whose window has passed — housekeeping
// only. RFC-0019 review F4: that window is remembered as
// max(now, iat).Add(skew) (identity.go's verifyAssertion), not now+skew —
// a future-dated (still within skew) assertion's own freshness check
// (|now-iat| ≤ skew, auth.VerifyAssertion) stays open until iat+skew, so
// remembering only now+skew would let it replay after the nonce swept but
// before the assertion itself went stale. With the corrected bound, a
// nonce past its own expiry can never be re-verified as fresh again, so a
// missed sweep changes no security property, only table size.
func (s *Store) SweepAssertionNonces(ctx context.Context, now time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM statefs_assertion_nonce WHERE expires_at < $1`, now)
	if err != nil {
		return 0, fmt.Errorf("sweep assertion nonces: %w", err)
	}

	rowsAffected, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("sweep assertion nonces: rows affected: %w", err)
	}

	return int(rowsAffected), nil
}

// RetireMembership ends one named seat without removing it: every
// authenticator on the identity is deleted (no further exchange can
// succeed) and the seat is stamped retired_at, kept as a name for
// ownership, grants and audit (RFC-0019 §6.3, Q6) — the same shape
// RetireExpiredIdentities uses for the sweep, applied to one seat by
// name instead of a lapsed batch. ok=false: no such live seat.
//
// Round three review (2026-09-13): an unused statefs_enrollment_token is a
// credential too — an `en_` token minted before revocation still redeems
// at /auth/enroll and hands the redeemer a fresh authenticator, which
// would otherwise outlive the very revoke meant to end this seat's
// reach. Deleting authenticators alone left it standing; both die in the
// same transaction now.
func (s *Store) RetireMembership(ctx context.Context, tenantID, username string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("retire membership: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var membershipID, identityID string
	err = tx.QueryRowContext(ctx,
		`UPDATE statefs_membership m SET retired_at = now()
		   FROM statefs_identity i
		  WHERE m.identity_id = i.id AND m.tenant_id = $1 AND i.username = $2 AND m.retired_at IS NULL
		  RETURNING m.id, m.identity_id`, tenantID, username).Scan(&membershipID, &identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("retire membership: %w", err)
	}

	if err := retireSponsoredBy(ctx, tx, membershipID, identityID, tenantID); err != nil {
		return false, fmt.Errorf("retire membership: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM statefs_authenticator WHERE identity_id = $1`, identityID); err != nil {
		return false, fmt.Errorf("retire membership: delete authenticators: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_enrollment_token WHERE identity_id = $1 AND used_at IS NULL`, identityID); err != nil {
		return false, fmt.Errorf("retire membership: delete enrollment tokens: %w", err)
	}

	if err := bumpSettingsEpochIfOriginsSet(ctx, tx, identityID); err != nil {
		return false, fmt.Errorf("retire membership: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("retire membership: %w", err)
	}

	return true, nil
}

// bumpSettingsEpochIfOriginsSet advances the cluster-wide settings epoch
// in THIS transaction when identityID is an application carrying a
// non-empty CORS origin list (RFC-0019 §15.10, D-A9 amended). Revoking
// or purging such an application drops its origins from the union and
// from the per-tenant map — but only on a member's NEXT pull, and
// nothing else about a revoke moves any group's own settings_version, so
// without this the revoked portal's origin would keep working on every
// member until some unrelated setting happened to change. Conditional
// only to avoid waking every member for a revoke that changes no origin;
// the bump is in the same transaction as the retire, so a member never
// sees a bumped epoch whose cause has not committed.
//
// One statement: the INSERT's SELECT produces no row at all when the
// identity is not an application or has no origins, so nothing is
// written and the ON CONFLICT branch is never reached.
func bumpSettingsEpochIfOriginsSet(ctx context.Context, tx *sql.Tx, identityID string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO statefs_cluster_settings (id, epoch)
		 SELECT 'singleton', 1 FROM statefs_identity
		  WHERE id = $1 AND kind = 'application' AND cors_origins <> ''
		 ON CONFLICT (id) DO UPDATE SET epoch = statefs_cluster_settings.epoch + 1`, identityID)
	if err != nil {
		return fmt.Errorf("bump settings epoch: %w", err)
	}

	return nil
}

// PurgeMembership removes a RETIRED seat's row outright (RFC-0019 review
// F6): revoking (RetireMembership) keeps the row so the tenants it made
// keep their provenance link (Q6); purging is the operator's explicit
// further step — ON DELETE SET NULL on statefs_tenant.created_by_membership_id
// then drops that link, and the row itself is gone, so a smoke that
// revokes an application on every run can also leave nothing behind in
// _cluster. Bounded to a LIVE seat is never the caller here: the handler
// refuses ?purge=true on one that is not yet retired (409) before this is
// ever called.
//
// Round three review: the handler ALSO refuses (409, tenants_still_linked)
// while any tenant still links to this seat, before ever reaching here —
// letting the link fall through to ON DELETE SET NULL would move every
// tenant this application created into the operator family, and D-A7 lets
// a credential the application already minted onto a person in one of
// those tenants follow that move (sameTenantFamily(nil, nil) is true), so
// the seat is a dangling name in _cluster right up until its tenants are
// gone. ok=false: no such retired seat.
func (s *Store) PurgeMembership(ctx context.Context, tenantID, username string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("purge membership: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var identityID string
	err = tx.QueryRowContext(ctx,
		`DELETE FROM statefs_membership m USING statefs_identity i
		  WHERE m.identity_id = i.id AND m.tenant_id = $1 AND i.username = $2 AND m.retired_at IS NOT NULL
		  RETURNING m.identity_id`, tenantID, username).Scan(&identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("purge membership: %w", err)
	}

	// The seat is gone, so the identity's origins leave the union and the
	// per-tenant map on the next pull — which has to be kicked, exactly as
	// it is on the revoke one step earlier (RFC-0019 §15.10). Purging
	// normally follows a revoke that already bumped, so this is usually a
	// no-op in effect; it is here so that "the epoch moves whenever an
	// application's origins stop counting" is true of the route, not only
	// of the usual order of the two calls.
	if err := bumpSettingsEpochIfOriginsSet(ctx, tx, identityID); err != nil {
		return false, fmt.Errorf("purge membership: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("purge membership: %w", err)
	}

	return true, nil
}
