// identity.go — the RFC-0011 v2 identity store: an IDENTITY (person or
// service) proves itself with N AUTHENTICATORS, sits in N tenants via
// MEMBERSHIPs, and is granted namespaces per membership. Enrollment
// tokens let a service register its own key. Every method that answers
// an acting principal answers exactly ONE (identity, tenant).
package postgres

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lib/pq"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// Tenant is one customer entity.
type Tenant struct {
	ID          string    `json:"id"`
	Slug        string    `json:"slug"`
	DisplayName string    `json:"display_name"`
	CreatedAt   time.Time `json:"created_at"`

	// Provenance (RFC-0019 §6.2): the seat that created this tenant — an
	// application's cluster seat, or nil for the operator (unchanged).
	// Application is the creating application's username, joined for
	// display; empty when the operator made it.
	CreatedByMembershipID *string `json:"created_by_membership_id,omitempty"`
	Application           string  `json:"application,omitempty"`

	// SelfService: an account created this tenant through the account
	// routes (RFC-0031). No identity provider's mapping ever seats into
	// such a tenant (api seatOnFirstSight/activateSeat). Not on the wire.
	SelfService bool `json:"-"`
}

// Identity is WHO — global, tenancy-free.
type Identity struct {
	ID        string    `json:"id"`
	Username  string    `json:"username"`
	Kind      string    `json:"kind"` // person | service | agent
	CreatedBy *string   `json:"created_by,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// Membership is an identity's seat in a tenant (joined with the
// identity and tenant handles for listings and exchange).
type Membership struct {
	ID         string    `json:"id"`
	IdentityID string    `json:"identity_id"`
	Username   string    `json:"username"`
	Kind       string    `json:"kind"`
	TenantID   string    `json:"tenant_id"`
	TenantSlug string    `json:"tenant"`
	IsAdmin    bool      `json:"is_admin"`
	CreatedBy  *string   `json:"created_by,omitempty"`
	CreatedAt  time.Time `json:"created_at"`

	// Invitation provenance (RFC-0011 amendment §12.5, 2026-09-07): the seat
	// that sponsors this one, the invitation that made the identity, and
	// the instant an ephemeral identity was swept. All nil for a seat an
	// admin created by hand.
	SponsorID       *string    `json:"sponsor_id,omitempty"`
	SponsorUsername string     `json:"sponsor,omitempty"`
	InvitedBy       *string    `json:"invited_by,omitempty"`
	RetiredAt       *time.Time `json:"retired_at,omitempty"`

	// TenantCreatedByMembershipID is the SEAT that created this
	// membership's OWN tenant (RFC-0019 §14 review, R2) — nil when the
	// tenant is operator-created.
	TenantCreatedByMembershipID *string `json:"tenant_created_by_membership_id,omitempty"`

	// TenantSelfService: this membership's tenant was created by an
	// account through the account routes (RFC-0031). Not on the wire.
	TenantSelfService bool `json:"-"`

	// ActAs is the RFC-0019 amendment §17 grant (D-A12): whether THIS
	// seat's own signed assertion may exchange for a token acting as an
	// identity it named (D-A6). Meaningful only on an application's
	// _cluster seat; false everywhere else and false by default there
	// too — a capability an operator must turn on by hand, never one
	// seating an application confers on its own. Read fresh off this row
	// on every exchange (identity.go's handleToken), never off a claim.
	ActAs bool `json:"act_as"`

	// SponsorSignIn: this seat was enrolled by an identity-provider
	// session (RFC-0031 phase 2) and works only while its sponsor keeps
	// signing in (sponsors.go). false on every other seat.
	SponsorSignIn bool `json:"sponsor_signin,omitempty"`

	// The identity's account display facts (RFC-0031), as the provider's
	// verified id_token last gave them: the verified email, the given and
	// family name, DisplayName (FullName: "given family", else the name
	// claim) and ProviderUsername (preferred_username, the provider's
	// handle). "" for every identity that is not an account or has not
	// signed in since they were recorded. Display only, written by
	// SetAccountProfile alone; Username stays the identity's name.
	Email            string `json:"email,omitempty"`
	GivenName        string `json:"given_name,omitempty"`
	FamilyName       string `json:"family_name,omitempty"`
	DisplayName      string `json:"display_name,omitempty"`
	ProviderUsername string `json:"provider_username,omitempty"`
}

// Authenticator is one way an identity proves itself — the public
// record (material never leaves the store's verification paths).
type Authenticator struct {
	ID         string   `json:"id"`
	IdentityID string   `json:"identity_id"`
	Username   string   `json:"username"`
	Kind       string   `json:"kind"` // password | api_key | public_key | jwt_claims
	Alg        string   `json:"alg"`
	Caps       []string `json:"caps"` // read | write | manage (narrowing only)
	KeyPrefix  string   `json:"key_prefix,omitempty"`
	// Fingerprint is the first 8 hex of SHA-256 over the raw key material
	// (RFC-0019 §6.2) — set only for kind public_key, so a console can
	// show operators which key is which without ever displaying the
	// material itself.
	Fingerprint string     `json:"fingerprint,omitempty"`
	Label       string     `json:"label"`
	CreatedBy   *string    `json:"created_by,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	// DisabledAt is set on a jwt_claims binding that was removed: it is
	// kept so the next valid id_token re-activates the same identity
	// (jwtclaims.go). Never set on any other kind.
	DisabledAt *time.Time `json:"disabled_at,omitempty"`

	// MintedInTenantID is the tenant this credential was minted THROUGH
	// (RFC-0019 review F2): the minting actor's own tenant. NULL for a row
	// that was made before the stamp existed. credentialhome.go says where
	// such a row signs in.
	MintedInTenantID *string `json:"minted_in_tenant_id,omitempty"`

	// SponsorID (RFC-0034) is the seat that minted this credential from an
	// identity-provider session: the credential works only while that
	// seat's provider sign-ins continue (api/sponsors.go). nil on every
	// credential minted any other way.
	SponsorID *string `json:"sponsor_id,omitempty"`
}

// PublicKey is a registered key WITH its material — for assertion
// verification only.
type PublicKey struct {
	ID               string
	Alg              string
	Material         string // base64 raw public key
	Caps             []string
	Expired          bool
	MintedInTenantID *string // F2: the tenant this key was minted through

	// HomeTenantID is the one tenant where this key signs in
	// (credentialhome.go). "" = not known, so it signs in nowhere.
	HomeTenantID string

	// SponsorID: the RFC-0034 sponsor seat, nil for an ordinary key.
	SponsorID *string
	// ExpiresAt: the key's expiry (nil = never).
	ExpiresAt *time.Time
}

// SplitCaps parses the stored comma list.
func SplitCaps(s string) []string {
	var out []string
	for _, c := range strings.Split(s, ",") {
		if c = strings.TrimSpace(c); c != "" {
			out = append(out, c)
		}
	}

	return out
}

// Grant widens one membership to one namespace.
type Grant struct {
	MembershipID string    `json:"membership_id"`
	Username     string    `json:"username"`
	Namespace    string    `json:"namespace"`
	Access       string    `json:"access"` // read | write | none. none is a direct grant and it is no access
	Kinds        []string  `json:"kinds"`  // by_grant kinds this seat also gets (RFC-0035); [] = none
	CreatedAt    time.Time `json:"created_at"`
	// Source is "direct" or the team name (RFC-0039). One list row is one
	// stored grant, not the combined effective grant.
	Source string `json:"source,omitempty"`
	// ReplacesTeam is true on a direct grant when a live team grant on
	// the same seat and namespace is hidden by this row.
	ReplacesTeam bool `json:"replaces_team,omitempty"`
}

// Actor is the resolved-principal shape (owned by the auth package).
type Actor = auth.Identity

// ErrConflict marks uniqueness refusals so the API can answer 409.
var ErrConflict = errors.New("identity: already exists")

// conflictOr maps PG unique violations to ErrConflict.
func conflictOr(err error, what string) error {
	var pqe *pq.Error
	if errors.As(err, &pqe) && pqe.Code == "23505" {
		return fmt.Errorf("%s: %w", what, ErrConflict)
	}

	return fmt.Errorf("%s: %w", what, err)
}

// ── tenants ─────────────────────────────────────────────────────────────

// tenantSelect joins to the creating application's username (RFC-0019
// §6.2), so a listing can show a tenant's provenance without a lookup
// per row. Application is "" for an operator-created tenant.
const tenantSelect = `
	SELECT t.id, t.slug, t.display_name, t.created_at, t.created_by_membership_id, coalesce(ai.username, ''), t.self_service
	  FROM statefs_tenant t
	  LEFT JOIN statefs_membership cm ON cm.id = t.created_by_membership_id
	  LEFT JOIN statefs_identity ai ON ai.id = cm.identity_id`

func scanTenant(sc interface{ Scan(...any) error }) (Tenant, error) {
	var t Tenant
	var createdBy sql.NullString
	if err := sc.Scan(&t.ID, &t.Slug, &t.DisplayName, &t.CreatedAt, &createdBy, &t.Application, &t.SelfService); err != nil {
		return Tenant{}, err
	}

	if createdBy.Valid {
		t.CreatedByMembershipID = &createdBy.String
	}

	return t, nil
}

// CreateTenant mints a tenant in ONE statement (RFC-0019 review F7): the
// original two-step INSERT-then-SELECT could leave a tenant committed in
// the database while CreateTenant itself reported failure (the follow-up
// join failing independently of the INSERT that already landed) — and a
// caller that sees an error never runs its unwind, because it believes
// nothing was created. A single INSERT ... RETURNING makes success and
// "the row exists" the same fact: either this call returns a Tenant and
// the handler's unwind (createTenant in cluster/pkg/api/identity.go) is
// live if anything after it fails, or it returns an error and nothing was
// written at all. createdByMembershipID names the cluster seat that made
// it (an application, RFC-0019 §6.2) — nil for the operator, unchanged.
// Application (the creating application's username, for display) is left
// "": the join that would fill it is exactly the second statement this
// fix removes, so the handler fills it from the actor it already has.
func (s *Store) CreateTenant(ctx context.Context, slug, displayName string, createdByMembershipID *string) (Tenant, error) {
	var t Tenant
	var createdBy sql.NullString
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_tenant (slug, display_name, created_by_membership_id) VALUES ($1, $2, $3)
		 RETURNING id, slug, display_name, created_at, created_by_membership_id`,
		slug, displayName, createdByMembershipID).Scan(&t.ID, &t.Slug, &t.DisplayName, &t.CreatedAt, &createdBy)
	if err != nil {
		return Tenant{}, conflictOr(err, "create tenant")
	}

	if createdBy.Valid {
		t.CreatedByMembershipID = &createdBy.String
	}

	return t, nil
}

// RenameTenant sets a tenant's display name and answers the record
// (ok=false: no such tenant). The slug is never touched: it is the
// tenant's identity in every URL, every token claim and every namespace's
// scope, so changing it is a migration, not a rename.
//
// Display names are deliberately NOT unique — two organisations may share
// one, and a tenant's identity is its slug — so this can never conflict.
func (s *Store) RenameTenant(ctx context.Context, slug, displayName string) (Tenant, bool, error) {
	// I-6 at the store as well as at the handler, exactly as DeleteTenant
	// keeps it: the reserved seat's name is structural, and a guard that
	// lives only in one HTTP handler is a guard the next caller skips.
	if slug == ClusterTenantSlug {
		return Tenant{}, false, ErrClusterTenantProtected
	}

	var t Tenant
	var createdBy sql.NullString
	err := s.db.QueryRowContext(ctx,
		`UPDATE statefs_tenant SET display_name = $2 WHERE slug = $1
		 RETURNING id, slug, display_name, created_at, created_by_membership_id`,
		slug, displayName).Scan(&t.ID, &t.Slug, &t.DisplayName, &t.CreatedAt, &createdBy)
	if errors.Is(err, sql.ErrNoRows) {
		return Tenant{}, false, nil
	}

	if err != nil {
		return Tenant{}, false, fmt.Errorf("rename tenant: %w", err)
	}

	if createdBy.Valid {
		t.CreatedByMembershipID = &createdBy.String
	}

	return t, true, nil
}

// ListTenants answers every tenant EXCEPT the reserved _cluster seat
// (RFC-0019 §6.2, I-6): it is never a tenant a caller may see, route to,
// or manage as one.
func (s *Store) ListTenants(ctx context.Context) ([]Tenant, error) {
	rows, err := s.db.QueryContext(ctx, tenantSelect+` WHERE t.slug <> $1 ORDER BY t.slug`, ClusterTenantSlug)
	if err != nil {
		return nil, fmt.Errorf("list tenants: %w", err)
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

// TenantBySlug resolves a tenant. Unlike ListTenants this still answers
// for _cluster — the callers that ask by exact slug (the operator's
// ?tenant=, the exchange's membership resolution) decide what to do with
// it; hiding it from every LISTING is the invariant, not from lookup.
func (s *Store) TenantBySlug(ctx context.Context, slug string) (Tenant, bool, error) {
	t, err := scanTenant(s.db.QueryRowContext(ctx, tenantSelect+` WHERE t.slug = $1`, slug))
	if errors.Is(err, sql.ErrNoRows) {
		return Tenant{}, false, nil
	}

	if err != nil {
		return Tenant{}, false, fmt.Errorf("tenant lookup: %w", err)
	}

	return t, true, nil
}

// TenantByID resolves a tenant by its id, including _cluster. Lookup by
// slug is TenantBySlug. A missing id answers ok=false.
func (s *Store) TenantByID(ctx context.Context, id string) (Tenant, bool, error) {
	t, err := scanTenant(s.db.QueryRowContext(ctx, tenantSelect+` WHERE t.id = $1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Tenant{}, false, nil
	}

	if err != nil {
		return Tenant{}, false, fmt.Errorf("tenant lookup: %w", err)
	}

	return t, true, nil
}

// ErrTenantHasNamespaces marks a refused tenant delete (SR-46): the
// tenant still holds namespaces. Deleting the row alone would leave every
// one of them — pin, WAL, blocks — owned by nobody, so the namespaces go
// first (deleted or moved) and the tenant after.
var ErrTenantHasNamespaces = errors.New("tenant still holds namespaces")

// tenantNamespacesShown caps how many namespace names a refused delete
// lists; the count is always exact.
const tenantNamespacesShown = 20

// DeleteTenant removes a tenant and (cascade) its memberships + grants.
// Identities survive — they may belong elsewhere. _cluster can never be
// deleted (I-6): a directory that lost its reserved seat would strand
// every application in it.
//
// A tenant that still holds namespaces is refused with
// ErrTenantHasNamespaces, naming them (SR-46). The check runs under the
// tenant row's lock, and the pin's tenant_id foreign key (schema.sql)
// refuses the delete in the database too, so a namespace created
// between the check and the delete cannot slip through.
func (s *Store) DeleteTenant(ctx context.Context, slug string) (bool, error) {
	if slug == ClusterTenantSlug {
		return false, ErrClusterTenantProtected
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("delete tenant: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var tenantID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM statefs_tenant WHERE slug = $1 FOR UPDATE`, slug).Scan(&tenantID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("delete tenant: %w", err)
	}

	var (
		held  int
		names pq.StringArray
	)
	if err := tx.QueryRowContext(ctx,
		`SELECT count(*), coalesce((array_agg(namespace ORDER BY namespace))[1:$2], '{}')
		   FROM statefs_cluster_namespace_pin WHERE tenant_id = $1`,
		tenantID, tenantNamespacesShown).Scan(&held, &names); err != nil {
		return false, fmt.Errorf("delete tenant: count namespaces: %w", err)
	}

	if held > 0 {
		return false, tenantNotEmpty(held, names)
	}

	// The cascade removes the members' seats, so their unstamped
	// credentials are settled first (settleUnstamped).
	if err := settleUnstamped(ctx, tx, tenantID, ""); err != nil {
		return false, fmt.Errorf("delete tenant: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM statefs_tenant WHERE id = $1`, tenantID); err != nil {
		var pqe *pq.Error
		if errors.As(err, &pqe) && pqe.Code == "23503" {
			return false, fmt.Errorf("%w: a namespace was created during the delete", ErrTenantHasNamespaces)
		}

		return false, fmt.Errorf("delete tenant: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("delete tenant: %w", err)
	}

	return true, nil
}

// tenantNotEmpty words a refused delete: the exact count, the first names,
// and what to do about it.
func tenantNotEmpty(held int, names []string) error {
	list := strings.Join(names, ", ")
	if held > len(names) {
		list += fmt.Sprintf(", and %d more", held-len(names))
	}

	return fmt.Errorf("%w: %d (%s); delete or move them first", ErrTenantHasNamespaces, held, list)
}

// ── identities ──────────────────────────────────────────────────────────

// CreateIdentity adds a global identity.
func (s *Store) CreateIdentity(ctx context.Context, username, kind string, createdBy *string) (Identity, error) {
	var id Identity
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_identity (username, kind, created_by) VALUES ($1, $2, $3)
		 RETURNING id, username, kind, created_by, created_at`,
		username, kind, createdBy).Scan(&id.ID, &id.Username, &id.Kind, &id.CreatedBy, &id.CreatedAt)
	if err != nil {
		return Identity{}, conflictOr(err, "create identity")
	}

	return id, nil
}

// IdentityByUsername resolves an identity.
func (s *Store) IdentityByUsername(ctx context.Context, username string) (Identity, bool, error) {
	var id Identity
	err := s.db.QueryRowContext(ctx,
		`SELECT id, username, kind, created_by, created_at FROM statefs_identity WHERE username = $1`,
		username).Scan(&id.ID, &id.Username, &id.Kind, &id.CreatedBy, &id.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, false, nil
	}

	if err != nil {
		return Identity{}, false, fmt.Errorf("identity lookup: %w", err)
	}

	return id, true, nil
}

// DeleteIdentity removes an identity everywhere (cascade: authenticators,
// memberships, grants) — operator power. Every seat it held retires what
// that seat sponsors first, in the same transaction (retireSponsoredBy).
func (s *Store) DeleteIdentity(ctx context.Context, username string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("delete identity: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var identityID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM statefs_identity WHERE username = $1 FOR UPDATE`, username).Scan(&identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("delete identity: %w", err)
	}

	if err := retireSponsoredByIdentity(ctx, tx, identityID); err != nil {
		return false, fmt.Errorf("delete identity: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM statefs_identity WHERE id = $1`, identityID); err != nil {
		return false, fmt.Errorf("delete identity: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("delete identity: %w", err)
	}

	return true, nil
}

// ── memberships ─────────────────────────────────────────────────────────

// membershipSelect is the ONE query every membership read in this package
// runs (MembershipByID, MembershipOf, MembershipsOf, ListMemberships) —
// which is why act_as needed adding here only, not at every call site the
// spec warned to go grep for: a column missing from THIS list is the one
// way act_as could silently read false down a single code path, and there
// is only one list.
const membershipSelect = `
	SELECT m.id, m.identity_id, i.username, i.kind, m.tenant_id, t.slug, m.is_admin, m.created_by, m.created_at,
	       m.sponsor_id, coalesce(si.username, ''), i.invited_by, m.retired_at, t.created_by_membership_id, m.act_as,
	       t.self_service, m.sponsor_signin, i.provider_email, i.provider_given_name, i.provider_family_name, i.provider_name, i.provider_username
	  FROM statefs_membership m
	  JOIN statefs_identity i ON i.id = m.identity_id
	  JOIN statefs_tenant t ON t.id = m.tenant_id
	  LEFT JOIN statefs_membership sm ON sm.id = m.sponsor_id
	  LEFT JOIN statefs_identity si ON si.id = sm.identity_id`

func scanMembership(sc interface{ Scan(...any) error }) (Membership, error) {
	var m Membership
	var retired sql.NullTime
	var tenantCreatedBy sql.NullString
	var name string
	err := sc.Scan(&m.ID, &m.IdentityID, &m.Username, &m.Kind, &m.TenantID, &m.TenantSlug, &m.IsAdmin, &m.CreatedBy, &m.CreatedAt,
		&m.SponsorID, &m.SponsorUsername, &m.InvitedBy, &retired, &tenantCreatedBy, &m.ActAs, &m.TenantSelfService, &m.SponsorSignIn,
		&m.Email, &m.GivenName, &m.FamilyName, &name, &m.ProviderUsername)
	m.DisplayName = FullName(m.GivenName, m.FamilyName, name)
	if retired.Valid {
		m.RetiredAt = &retired.Time
	}

	if tenantCreatedBy.Valid {
		m.TenantCreatedByMembershipID = &tenantCreatedBy.String
	}

	return m, err
}

// FullName is how a person is named for display: "given family" (either
// alone), else name, else "".
func FullName(given, family, name string) string {
	if full := strings.TrimSpace(given + " " + family); full != "" {
		return full
	}

	return name
}

// AddMembership seats an identity in a tenant. The identity's password
// keeps the tenant where it signs in (keepPasswordHome).
func (s *Store) AddMembership(ctx context.Context, identityID, tenantID string, isAdmin bool, createdBy *string) (Membership, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Membership{}, fmt.Errorf("add membership: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	if err := keepPasswordHome(ctx, tx, identityID); err != nil {
		return Membership{}, fmt.Errorf("add membership: %w", err)
	}

	var mid string
	err = tx.QueryRowContext(ctx,
		`INSERT INTO statefs_membership (identity_id, tenant_id, is_admin, created_by)
		 VALUES ($1, $2, $3, $4) RETURNING id`,
		identityID, tenantID, isAdmin, createdBy).Scan(&mid)
	if err != nil {
		return Membership{}, conflictOr(err, "add membership")
	}

	if err := tx.Commit(); err != nil {
		return Membership{}, conflictOr(err, "add membership: commit")
	}

	return s.MembershipByID(ctx, mid)
}

// MembershipByID answers one membership.
func (s *Store) MembershipByID(ctx context.Context, id string) (Membership, error) {
	m, err := scanMembership(s.db.QueryRowContext(ctx, membershipSelect+` WHERE m.id = $1`, id))
	if err != nil {
		return Membership{}, fmt.Errorf("membership lookup: %w", err)
	}

	return m, nil
}

// MembershipOf answers an identity's seat in a tenant.
func (s *Store) MembershipOf(ctx context.Context, identityID, tenantID string) (Membership, bool, error) {
	m, err := scanMembership(s.db.QueryRowContext(ctx,
		membershipSelect+` WHERE m.identity_id = $1 AND m.tenant_id = $2`, identityID, tenantID))
	if errors.Is(err, sql.ErrNoRows) {
		return Membership{}, false, nil
	}

	if err != nil {
		return Membership{}, false, fmt.Errorf("membership lookup: %w", err)
	}

	return m, true, nil
}

// MembershipsOf answers every LIVE tenant an identity belongs to (the
// exchange's menu) — a retired seat (RFC-0019 §6.3: a revoked
// application, or the ephemeral sweep) is absent, never offered as a
// choice and never picked as the only one.
func (s *Store) MembershipsOf(ctx context.Context, identityID string) ([]Membership, error) {
	return s.memberships(ctx, membershipSelect+` WHERE m.identity_id = $1 AND m.retired_at IS NULL ORDER BY t.slug`, identityID)
}

// ListMemberships answers a tenant's members.
func (s *Store) ListMemberships(ctx context.Context, tenantID string) ([]Membership, error) {
	return s.memberships(ctx, membershipSelect+` WHERE m.tenant_id = $1 ORDER BY i.username`, tenantID)
}

func (s *Store) memberships(ctx context.Context, q string, arg any) ([]Membership, error) {
	rows, err := s.db.QueryContext(ctx, q, arg)
	if err != nil {
		return nil, fmt.Errorf("list memberships: %w", err)
	}

	defer rows.Close()
	var out []Membership
	for rows.Next() {
		m, err := scanMembership(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, m)
	}

	return out, rows.Err()
}

// SetMembershipAdmin flips a seat's admin flag (tenant-bounded).
// Demoting returns ErrLastAdmin when the tenant had an administrator who
// can sign in and the demotion leaves none. A seat that is not a live
// administrator can still be set false. A promotion adds an administrator
// and takes no tenant lock.
func (s *Store) SetMembershipAdmin(ctx context.Context, tenantID, username string, isAdmin bool) (bool, error) {
	if isAdmin {
		// The predicate is the change. PostgreSQL counts a row whose
		// value is already the one asked for, and that row must not
		// count as a change.
		res, err := s.db.ExecContext(ctx,
			`UPDATE statefs_membership m SET is_admin = true FROM statefs_identity i
			  WHERE m.identity_id = i.id AND m.tenant_id = $1 AND i.username = $2
			    AND m.is_admin = false`,
			tenantID, username)
		if err != nil {
			return false, fmt.Errorf("set admin: %w", err)
		}

		n, _ := res.RowsAffected()
		return n > 0, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("set admin: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// Same first lock as LeaveAccountTenant, so a leave and a demotion
	// cannot both pass the count. FOR NO KEY UPDATE does not block an
	// insert of a seat.
	var locked string
	err = tx.QueryRowContext(ctx, `SELECT id FROM statefs_tenant WHERE id = $1 FOR NO KEY UPDATE`, tenantID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("set admin: tenant: %w", err)
	}

	var membershipID string
	var adminNow bool
	err = tx.QueryRowContext(ctx,
		`SELECT m.id, m.is_admin FROM statefs_membership m
		  JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE m.tenant_id = $1 AND i.username = $2
		  FOR NO KEY UPDATE OF m`,
		tenantID, username).Scan(&membershipID, &adminNow)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("set admin: %w", err)
	}

	// Already clear: nothing changed, and this is not a demotion of the
	// last administrator.
	if !adminNow {
		return false, nil
	}

	before, err := workingAdmins(ctx, tx, tenantID)
	if err != nil {
		return false, fmt.Errorf("set admin: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `UPDATE statefs_membership SET is_admin = false WHERE id = $1`, membershipID); err != nil {
		return false, fmt.Errorf("set admin: %w", err)
	}

	if err := keepAWorkingAdmin(ctx, tx, tenantID, before, false); err != nil {
		if errors.Is(err, ErrLastAdmin) {
			return false, ErrLastAdmin
		}

		return false, fmt.Errorf("set admin: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("set admin: %w", err)
	}

	return true, nil
}

// SetMembershipActAs sets a seat's act_as grant (RFC-0019 amendment §17,
// D-A12). ok is true only when the grant changes. The same value again,
// and a missing seat, answer false. The caller (identity.go's
// setMemberActAs) is the one place that decides WHO may call this and on
// WHICH kind of seat; this method only writes the column.
func (s *Store) SetMembershipActAs(ctx context.Context, tenantID, username string, allowed bool) (bool, error) {
	// IS DISTINCT FROM so the same value again changes no row.
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_membership m SET act_as = $3 FROM statefs_identity i
		  WHERE m.identity_id = i.id AND m.tenant_id = $1 AND i.username = $2
		    AND m.act_as IS DISTINCT FROM $3`,
		tenantID, username, allowed)
	if err != nil {
		return false, fmt.Errorf("set act_as: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// RemoveMembership unseats an identity from a tenant (cascade: its
// grants there — statefs_grant.membership_id is ON DELETE CASCADE). The
// identity row, its seats elsewhere, and credentials minted elsewhere
// survive.
//
// RFC-0019 §15.4 (D-A8, supporting change 2): removing a seat also takes,
// in the SAME transaction, every statefs_authenticator and unused
// statefs_enrollment_token this identity holds that was minted THROUGH
// this tenant (minted_in_tenant_id = tenantID). Without this a credential
// an application minted for the agent it just removed would work again the
// day somebody seats that agent here again. The rule
// applies to the ROUTE, not the caller (§15.12 Q13): an ordinary tenant
// admin removing a member gets the same tightening. Credentials minted
// in another tenant are untouched. A credential that was never stamped is
// settled first (settleUnstamped). A password stays: the person who gets a
// seat here again still signs in with it, here and nowhere else.
//
// RFC-0031 phase 2: what the seat sponsors
// goes with it, in the same transaction (retireSponsoredBy).
//
// allowEmpty, when true, is the application that created the tenant.
// That caller may leave no administrator who can sign in. It can seat
// another one afterwards. Every other caller omits it.
func (s *Store) RemoveMembership(ctx context.Context, tenantID, username string, allowEmpty ...bool) (bool, error) {
	permit := len(allowEmpty) > 0 && allowEmpty[0]
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("remove membership: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	// Same first lock as leave and demotion, so a removal cannot pass
	// the count while one of those is between its count and its commit.
	// FOR NO KEY UPDATE does not block an insert of a seat. The seat row
	// itself stays FOR UPDATE: this transaction deletes it.
	var locked string
	err = tx.QueryRowContext(ctx, `SELECT id FROM statefs_tenant WHERE id = $1 FOR NO KEY UPDATE`, tenantID).Scan(&locked)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("remove membership: tenant: %w", err)
	}

	// The seat is read (and locked) next: what it sponsors has to be
	// retired while sponsor_id still names it, because deleting the row
	// sets every sponsor_id that points at it to NULL.
	var membershipID, identityID string
	err = tx.QueryRowContext(ctx,
		`SELECT m.id, m.identity_id
		   FROM statefs_membership m JOIN statefs_identity i ON i.id = m.identity_id
		  WHERE m.tenant_id = $1 AND i.username = $2 FOR UPDATE OF m`,
		tenantID, username).Scan(&membershipID, &identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("remove membership: %w", err)
	}

	before, err := workingAdmins(ctx, tx, tenantID)
	if err != nil {
		return false, fmt.Errorf("remove membership: %w", err)
	}

	if err := retireSponsoredBy(ctx, tx, membershipID, identityID, tenantID); err != nil {
		return false, fmt.Errorf("remove membership: %w", err)
	}

	if err := settleUnstamped(ctx, tx, tenantID, identityID); err != nil {
		return false, fmt.Errorf("remove membership: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM statefs_membership WHERE id = $1`, membershipID); err != nil {
		return false, fmt.Errorf("remove membership: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_authenticator WHERE identity_id = $1 AND minted_in_tenant_id = $2 AND kind <> 'password'`,
		identityID, tenantID); err != nil {
		return false, fmt.Errorf("remove membership: delete authenticators: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_enrollment_token WHERE identity_id = $1 AND minted_in_tenant_id = $2 AND used_at IS NULL`,
		identityID, tenantID); err != nil {
		return false, fmt.Errorf("remove membership: delete enrollment tokens: %w", err)
	}

	if err := keepAWorkingAdmin(ctx, tx, tenantID, before, permit); err != nil {
		if errors.Is(err, ErrLastAdmin) {
			return false, ErrLastAdmin
		}

		return false, fmt.Errorf("remove membership: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("remove membership: %w", err)
	}

	return true, nil
}

// ── authenticators ──────────────────────────────────────────────────────

// authenticatorSelect reads the PUBLIC record of a credential. A
// public_key's material is public and travels only far enough to be
// fingerprinted (RFC-0019 §6.2); a password or api_key row's material is
// a hash, so the CASE leaves it in the database rather than carrying a
// secret through a listing path that has no use for it.
const authenticatorSelect = `
	SELECT a.id, a.identity_id, i.username, a.kind, a.alg,
	       CASE WHEN a.kind = 'public_key' THEN a.material ELSE '' END,
	       a.caps, a.key_prefix, a.label, a.created_by, a.created_at, a.expires_at, a.last_used_at,
	       a.minted_in_tenant_id, a.disabled_at, a.sponsor_id
	  FROM statefs_authenticator a JOIN statefs_identity i ON i.id = a.identity_id`

// scanAuthenticator reads one authenticator row. Guard clauses throughout
// (RFC-0019 review cleanup): each optional field is handled and returned
// on its own line rather than nested under the success path.
func scanAuthenticator(sc interface{ Scan(...any) error }) (Authenticator, error) {
	var a Authenticator
	var exp, used, disabled sql.NullTime
	var mintedIn sql.NullString
	var caps, publicKeyMaterial string
	err := sc.Scan(&a.ID, &a.IdentityID, &a.Username, &a.Kind, &a.Alg, &publicKeyMaterial, &caps, &a.KeyPrefix,
		&a.Label, &a.CreatedBy, &a.CreatedAt, &exp, &used, &mintedIn, &disabled, &a.SponsorID)
	if err != nil {
		return Authenticator{}, err
	}

	if disabled.Valid {
		a.DisabledAt = &disabled.Time
	}

	a.Caps = SplitCaps(caps)
	if publicKeyMaterial == "" {
		return finishAuthenticator(a, exp, used, mintedIn), nil
	}

	raw, err := base64.StdEncoding.DecodeString(publicKeyMaterial)
	if err != nil {
		return finishAuthenticator(a, exp, used, mintedIn), nil
	}

	a.Fingerprint = auth.Fingerprint(raw)
	return finishAuthenticator(a, exp, used, mintedIn), nil
}

// finishAuthenticator folds the nullable columns onto an otherwise-scanned
// row — the guard-clause split above leaves this the one place that does.
func finishAuthenticator(a Authenticator, exp, used sql.NullTime, mintedIn sql.NullString) Authenticator {
	if exp.Valid {
		a.ExpiresAt = &exp.Time
	}

	if used.Valid {
		a.LastUsedAt = &used.Time
	}

	if mintedIn.Valid {
		a.MintedInTenantID = &mintedIn.String
	}

	return a
}

// AddAuthenticator registers one way to prove an identity, with the
// capabilities it may exercise. mintedInTenantID is the tenant the mint
// happened in (RFC-0019 review F2): the credential signs in there and
// nowhere else (credentialhome.go). NULL only when an enrollment token
// from before the column existed is redeemed.
func (s *Store) AddAuthenticator(ctx context.Context, identityID, kind, alg, material, keyPrefix, label string, caps []string, mintedInTenantID, createdBy *string, expiresAt *time.Time) (Authenticator, error) {
	var id string
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, alg, material, key_prefix, label, caps, minted_in_tenant_id, created_by, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING id`,
		identityID, kind, alg, material, keyPrefix, label, strings.Join(caps, ","), mintedInTenantID, createdBy, expiresAt).Scan(&id)
	if err != nil {
		return Authenticator{}, conflictOr(err, "add authenticator")
	}

	a, err := scanAuthenticator(s.db.QueryRowContext(ctx, authenticatorSelect+` WHERE a.id = $1`, id))
	if err != nil {
		return Authenticator{}, fmt.Errorf("authenticator lookup: %w", err)
	}

	return a, nil
}

// SetPassword replaces (or creates) an identity's single password
// authenticator. tenantID is the tenant where the password is set, and
// createdBy who sets it (nil = the operator). The password signs in to
// that tenant only, so a password set in another tenant moves there.
func (s *Store) SetPassword(ctx context.Context, identityID, hash, tenantID string, createdBy *string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_authenticator (identity_id, kind, material, caps, created_by, minted_in_tenant_id, password_stamp)
		 SELECT $1::uuid, 'password', a.material, 'read,write,manage', $3::uuid, $4::uuid, `+passwordStampSQL+`
		   FROM (SELECT $2::text AS material) a
		 ON CONFLICT (identity_id) WHERE kind = 'password' DO UPDATE
		   SET material = excluded.material, created_by = excluded.created_by,
		       minted_in_tenant_id = excluded.minted_in_tenant_id, password_stamp = excluded.password_stamp`,
		identityID, hash, createdBy, tenantID)
	if err != nil {
		return fmt.Errorf("set password: %w", err)
	}

	return nil
}

// ListAuthenticators answers an identity's public authenticator records.
func (s *Store) ListAuthenticators(ctx context.Context, identityID string) ([]Authenticator, error) {
	rows, err := s.db.QueryContext(ctx, authenticatorSelect+` WHERE a.identity_id = $1 ORDER BY a.created_at`, identityID)
	if err != nil {
		return nil, fmt.Errorf("list authenticators: %w", err)
	}

	defer rows.Close()
	var out []Authenticator
	for rows.Next() {
		a, err := scanAuthenticator(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, a)
	}

	return out, rows.Err()
}

// DeleteAuthenticator revokes one, bounded to its identity. A jwt_claims
// binding is DISABLED instead (disabled_at stamped, row kept): the next
// valid id_token re-activates the same identity rather than seating a new
// one beside it (jwtclaims.go).
func (s *Store) DeleteAuthenticator(ctx context.Context, identityID, id string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_authenticator SET disabled_at = COALESCE(disabled_at, now())
		  WHERE identity_id = $1 AND id = $2 AND kind = 'jwt_claims'`, identityID, id)
	if err != nil {
		return false, fmt.Errorf("disable binding: %w", err)
	}

	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}

	res, err = s.db.ExecContext(ctx,
		`DELETE FROM statefs_authenticator WHERE identity_id = $1 AND id = $2`, identityID, id)
	if err != nil {
		return false, fmt.Errorf("delete authenticator: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// PasswordMatch is a username's password row: the login hash, whose it
// is, the row's id for the session log, and the tenant where it signs in.
type PasswordMatch struct {
	Hash            string
	Identity        Identity
	AuthenticatorID string
	// HomeTenantID: see PublicKey's field of the same name.
	HomeTenantID string
}

// PasswordOf answers the password row for a username; ok=false when the
// username is unknown or has no password.
func (s *Store) PasswordOf(ctx context.Context, username string) (PasswordMatch, bool, error) {
	var m PasswordMatch
	err := s.db.QueryRowContext(ctx,
		`SELECT a.material, a.id, coalesce(`+credentialHomeSQL+`::text, ''), i.id, i.username, i.kind, i.created_by, i.created_at
		   FROM statefs_authenticator a JOIN statefs_identity i ON i.id = a.identity_id
		  WHERE i.username = $1 AND a.kind = 'password'`,
		username).Scan(&m.Hash, &m.AuthenticatorID, &m.HomeTenantID, &m.Identity.ID, &m.Identity.Username, &m.Identity.Kind, &m.Identity.CreatedBy, &m.Identity.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return PasswordMatch{}, false, nil
	}

	if err != nil {
		return PasswordMatch{}, false, fmt.Errorf("password lookup: %w", err)
	}

	return m, true, nil
}

// KeyMatch is what a presented api key resolves to: the identity, the
// key's capabilities, and the key row itself (the session log names it).
type KeyMatch struct {
	Identity         Identity
	Caps             []string
	AuthenticatorID  string
	MintedInTenantID *string // F2: the tenant this key was minted through

	// HomeTenantID: see PublicKey's field of the same name. Always "" on a
	// jwt_claims binding (JWTBinding), which has no home.
	HomeTenantID string

	// SponsorID: the RFC-0034 sponsor seat, nil for an ordinary key.
	SponsorID *string
	// ExpiresAt: the key's expiry (nil = never).
	ExpiresAt *time.Time
}

// IdentityByAPIKeyHash resolves a presented key, honoring expiry; touches
// last_used_at (best effort).
func (s *Store) IdentityByAPIKeyHash(ctx context.Context, keyHash string) (KeyMatch, bool, error) {
	var m KeyMatch
	var caps string
	var expires sql.NullTime
	err := s.db.QueryRowContext(ctx,
		`SELECT a.id, a.caps, a.expires_at, a.minted_in_tenant_id, i.id, i.username, i.kind, i.created_by, i.created_at,
		        coalesce(`+credentialHomeSQL+`::text, ''), a.sponsor_id
		   FROM statefs_authenticator a
		   JOIN statefs_identity i ON i.id = a.identity_id
		  WHERE a.kind = 'api_key' AND a.material = $1`,
		keyHash).Scan(&m.AuthenticatorID, &caps, &expires, &m.MintedInTenantID, &m.Identity.ID, &m.Identity.Username, &m.Identity.Kind, &m.Identity.CreatedBy, &m.Identity.CreatedAt,
		&m.HomeTenantID, &m.SponsorID)
	if errors.Is(err, sql.ErrNoRows) {
		return KeyMatch{}, false, nil
	}

	if err != nil {
		return KeyMatch{}, false, fmt.Errorf("api key lookup: %w", err)
	}

	if expires.Valid && time.Now().After(expires.Time) {
		return KeyMatch{}, false, nil
	}

	_, _ = s.db.ExecContext(ctx, `UPDATE statefs_authenticator SET last_used_at = now() WHERE id = $1`, m.AuthenticatorID)
	if expires.Valid {
		m.ExpiresAt = &expires.Time
	}

	m.Caps = SplitCaps(caps)
	return m, true, nil
}

// PublicKeysOf answers an identity's registered keys WITH material (the
// assertion verifier's input) plus the identity itself.
func (s *Store) PublicKeysOf(ctx context.Context, username string) (Identity, []PublicKey, error) {
	id, ok, err := s.IdentityByUsername(ctx, username)
	if err != nil || !ok {
		return Identity{}, nil, err
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT a.id, a.alg, a.material, a.caps, a.expires_at IS NOT NULL AND a.expires_at < now(), a.expires_at, a.minted_in_tenant_id,
		        coalesce(`+credentialHomeSQL+`::text, ''), a.sponsor_id
		   FROM statefs_authenticator a
		  WHERE a.identity_id = $1 AND a.kind = 'public_key'`, id.ID)
	if err != nil {
		return Identity{}, nil, fmt.Errorf("public keys: %w", err)
	}

	defer rows.Close()
	var keys []PublicKey
	for rows.Next() {
		var k PublicKey
		var caps string
		if err := rows.Scan(&k.ID, &k.Alg, &k.Material, &caps, &k.Expired, &k.ExpiresAt, &k.MintedInTenantID, &k.HomeTenantID, &k.SponsorID); err != nil {
			return Identity{}, nil, err
		}

		k.Caps = SplitCaps(caps)
		keys = append(keys, k)
	}

	return id, keys, rows.Err()
}

// TouchAuthenticator stamps last_used_at (assertion logins).
func (s *Store) TouchAuthenticator(ctx context.Context, id string) {
	_, _ = s.db.ExecContext(ctx, `UPDATE statefs_authenticator SET last_used_at = now() WHERE id = $1`, id)
}

// ── grants ──────────────────────────────────────────────────────────────

// UpsertGrant attaches access to a membership. The kinds of a grant that
// exists stay when the access is write: an owner can call this, and an owner
// may not set kinds (RFC-0035). UpsertGrantKinds sets them.
//
// A read grant has no kinds, so a change to read clears them. If they
// stayed, an owner could set write again later and bring back a kind that
// an administrator took away. It is one statement, so it cannot undo a
// change that an administrator makes at the same time.
//
// ErrNamespaceNotPinned: see grantPin. The row stores that pin's
// incarnation. A later grant on a new pin of the same name stores the
// new pin's incarnation.
func (s *Store) UpsertGrant(ctx context.Context, membershipID, namespace, access string, createdBy *string) error {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_grant (membership_id, namespace, access, created_by, incarnation)
		 SELECT $1::uuid, $2, $3, $4::uuid, pin.incarnation FROM `+grantPin+`
		 ON CONFLICT (membership_id, namespace) DO UPDATE
		    SET access = EXCLUDED.access,
		        kinds = CASE WHEN EXCLUDED.access = 'write' THEN statefs_grant.kinds ELSE '[]'::jsonb END,
		        incarnation = EXCLUDED.incarnation`,
		membershipID, namespace, access, createdBy)
	if err != nil {
		return fmt.Errorf("upsert grant: %w", err)
	}

	return grantStored(res, namespace)
}

// grantPin is the pin that a grant to seat $1 on namespace $2 needs: a live
// one, in the tenant of that seat. It is one row, or none.
//
// The share lock makes the write wait for a tenant move, which holds the
// pin FOR UPDATE, and the pin is then judged again as the move left it. So
// a grant that the API checked before a move cannot land after it, and a
// move cannot overwrite a grant that it did not read.
const grantPin = `(SELECT p.incarnation FROM statefs_cluster_namespace_pin p
		         JOIN statefs_membership m ON m.tenant_id = p.tenant_id
		        WHERE p.namespace = $2 AND m.id = $1::uuid AND p.deleted_at IS NULL
		          FOR SHARE OF p) AS pin`

// grantStored turns "no row was written" into ErrNamespaceNotPinned.
func grantStored(res sql.Result, namespace string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("upsert grant: %w", err)
	}

	if n == 0 {
		return fmt.Errorf("upsert grant on %q: %w", namespace, ErrNamespaceNotPinned)
	}

	return nil
}

// DeleteGrant removes one grant.
//
// It takes the share lock of grantPin first, in its own statement: the
// DELETE then sees what a tenant move left. Without the lock, a move that
// has already read the grants could write back one that was just revoked.
func (s *Store) DeleteGrant(ctx context.Context, membershipID, namespace string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("delete grant: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM statefs_cluster_namespace_pin WHERE namespace = $1 FOR SHARE`, namespace); err != nil {
		return false, fmt.Errorf("delete grant: %w", err)
	}

	res, err := tx.ExecContext(ctx,
		`DELETE FROM statefs_grant WHERE membership_id = $1 AND namespace = $2`, membershipID, namespace)
	if err != nil {
		return false, fmt.Errorf("delete grant: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("delete grant: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListGrants answers a tenant's grants: each direct row on the live
// pin, then each team grant whose incarnation is that pin's. A direct
// none on a trashed pin of that same incarnation is included. The graph
// reads this list and drops the team edge that the none hides. A direct
// read or write on a trashed pin is absent. source is direct or the
// team name. replaces_team is set on a direct row when a team grant for
// that seat and namespace is hidden by it. A grant whose incarnation is
// not that pin's is absent.
func (s *Store) ListGrants(ctx context.Context, tenantID string) ([]Grant, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT membership_id, username, namespace, access, kinds, created_at, source, replaces_team
		   FROM (
		 SELECT g.membership_id, i.username, g.namespace, g.access, g.kinds::text AS kinds, g.created_at,
		        'direct' AS source,
		        EXISTS (
		          SELECT 1
		            FROM statefs_team_member tm
		            JOIN statefs_team t
		              ON t.id = tm.team_id AND t.tenant_id = tm.tenant_id AND t.name <> ''
		            JOIN statefs_team_grant tg
		              ON tg.team_id = t.id AND tg.namespace = g.namespace
		             AND tg.access IN ('read', 'write')
		            JOIN statefs_cluster_namespace_pin p
		              ON p.namespace = tg.namespace AND p.tenant_id = t.tenant_id
		             AND p.incarnation = tg.incarnation
		           WHERE tm.membership_id = g.membership_id
		        ) AS replaces_team
		   FROM statefs_grant g
		   JOIN statefs_membership m ON m.id = g.membership_id
		   JOIN statefs_identity i ON i.id = m.identity_id
		   JOIN statefs_cluster_namespace_pin gp
		     ON gp.namespace = g.namespace AND gp.incarnation = g.incarnation
		    AND (gp.deleted_at IS NULL OR g.access = 'none')
		  WHERE m.tenant_id = $1
		 UNION ALL
		 SELECT tm.membership_id, i.username, tg.namespace, tg.access,
		        CASE WHEN tg.access = 'write' THEN tg.kinds::text ELSE '[]' END,
		        tg.created_at, t.name, false
		   FROM statefs_team_grant tg
		   JOIN statefs_team t ON t.id = tg.team_id AND t.name <> ''
		   JOIN statefs_team_member tm ON tm.team_id = t.id AND tm.tenant_id = t.tenant_id
		   JOIN statefs_membership m ON m.id = tm.membership_id AND m.tenant_id = t.tenant_id
		   JOIN statefs_identity i ON i.id = m.identity_id
		   JOIN statefs_cluster_namespace_pin p
		     ON p.namespace = tg.namespace AND p.tenant_id = t.tenant_id
		    AND p.incarnation = tg.incarnation
		  WHERE m.tenant_id = $1 AND tg.access IN ('read', 'write')
		   ) listed
		  ORDER BY created_at DESC`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("list grants: %w", err)
	}

	defer rows.Close()
	var out []Grant
	for rows.Next() {
		var g Grant
		var kinds string
		if err := rows.Scan(&g.MembershipID, &g.Username, &g.Namespace, &g.Access, &kinds, &g.CreatedAt, &g.Source, &g.ReplacesTeam); err != nil {
			return nil, err
		}

		if g.Kinds, err = decodeKinds(kinds); err != nil {
			return nil, fmt.Errorf("list grants: %w", err)
		}

		out = append(out, g)
	}

	return out, rows.Err()
}

// GrantFor answers a membership's effective access to a namespace
// ("" = no access). A direct row wins, so access none and any other
// value that is not read or write are no access. With no direct row the
// team grants combine. A missing row is also no access. Owner,
// administrator, sponsor and operator-made-pin paths do not call this
// for the right to open the namespace.
func (s *Store) GrantFor(ctx context.Context, membershipID, namespace string) (string, error) {
	g, err := s.EffectiveGrant(ctx, membershipID, namespace)
	if err != nil {
		return "", fmt.Errorf("grant lookup: %w", err)
	}

	if !g.HasAccess() {
		return "", nil
	}

	return g.Access, nil
}

// ── enrollment tokens ───────────────────────────────────────────────────

// CreateEnrollmentToken stores a minted token's hash and, when the admin
// asked for one, the argon2id verifier for its passphrase (” = none).
// mintedInTenantID is the tenant the mint happened in (RFC-0019 review
// F2) — carried onto the authenticator an `en_` redemption creates, so
// the same _cluster-entry rule applies to enrolled keys as to pasted
// ones.
func (s *Store) CreateEnrollmentToken(ctx context.Context, tokenHash, identityID string, mintedInTenantID, createdBy *string, caps []string, expiresAt time.Time, passphraseHash string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_enrollment_token (token_hash, identity_id, minted_in_tenant_id, created_by, caps, expires_at, passphrase_hash)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		tokenHash, identityID, mintedInTenantID, createdBy, strings.Join(caps, ","), expiresAt, passphraseHash)
	if err != nil {
		return fmt.Errorf("create enrollment token: %w", err)
	}

	return nil
}

// EnrollmentTokenGate answers what a presented token demands BEFORE it is
// burnt: whether it exists and is live, and the passphrase verifier it
// carries. Peeking never consumes — the burn stays in
// ConsumeEnrollmentToken, which is still the atomic single-use gate.
func (s *Store) EnrollmentTokenGate(ctx context.Context, tokenHash string) (passphraseHash string, ok bool, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT passphrase_hash FROM statefs_enrollment_token
		  WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()`, tokenHash).Scan(&passphraseHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}

	if err != nil {
		return "", false, fmt.Errorf("enrollment token gate: %w", err)
	}

	return passphraseHash, true, nil
}

// ReserveEnrollmentAttempt takes one of the token's five passphrase tries
// BEFORE the KDF runs (SR-34), so a sixth concurrent guess is refused
// without ever costing 64 MiB. ok is false when the token is gone, burnt,
// or out of tries. A request with no passphrase at all is a question, not
// a guess, and the API does not reserve for it.
func (s *Store) ReserveEnrollmentAttempt(ctx context.Context, tokenHash string, maxAttempts int) (ok bool, err error) {
	var attempts int
	err = s.db.QueryRowContext(ctx,
		`UPDATE statefs_enrollment_token
		    SET failed_attempts = failed_attempts + 1
		  WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now() AND failed_attempts < $2
		 RETURNING failed_attempts`, tokenHash, maxAttempts).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("reserve enrollment attempt: %w", err)
	}

	return true, nil
}

// SettleEnrollmentAttempt closes a reserved try: a hit hands it back, a
// miss keeps it, and once the misses reach the budget the token is burnt.
// Answers whether this settlement burnt it.
func (s *Store) SettleEnrollmentAttempt(ctx context.Context, tokenHash string, maxAttempts int, hit bool) (burnt bool, err error) {
	if hit {
		_, err = s.db.ExecContext(ctx,
			`UPDATE statefs_enrollment_token SET failed_attempts = GREATEST(failed_attempts - 1, 0) WHERE token_hash = $1`, tokenHash)
		if err != nil {
			return false, fmt.Errorf("release enrollment attempt: %w", err)
		}

		return false, nil
	}

	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_enrollment_token SET used_at = now()
		  WHERE token_hash = $1 AND used_at IS NULL AND failed_attempts >= $2`, tokenHash, maxAttempts)
	if err != nil {
		return false, fmt.Errorf("settle enrollment attempt: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ConsumeEnrollmentToken burns a token atomically (single use, unexpired)
// and answers the identity it enrolls plus the tenant it was minted in
// (F2: an `en_` redemption copies this column onto the new authenticator
// unchanged — NULL for a legacy pre-column token). A sponsored token
// (CreateSponsoredEnrollmentToken) also sponsors the seat in the same
// transaction, or is refused (ok=false, still burnt) when its sponsor
// seat is gone or retired.
//
// R2 (RFC-0019 §14 review) deliberately does NOT widen this call with the
// minted tenant's slug and creator the way the two credential readers are
// widened: an `en_` redemption only copies the stamp onto the
// authenticator it creates, and the family data is recomputed fresh from
// THAT authenticator at its own next exchange, so nothing here would ever
// read it.
func (s *Store) ConsumeEnrollmentToken(ctx context.Context, tokenHash string) (identityID string, caps []string, mintedInTenantID *string, ok bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, nil, false, fmt.Errorf("consume enrollment token: %w", err)
	}

	defer func() { _ = tx.Rollback() }()

	var rawCaps string
	var mintedIn, sponsorID, createdBy sql.NullString
	var sponsored bool
	// Read the sponsor before the token row is locked. The seat lock is
	// taken before that row.
	err = tx.QueryRowContext(ctx,
		`SELECT identity_id, caps, minted_in_tenant_id, sponsor_id, sponsor_signin, created_by
		   FROM statefs_enrollment_token
		  WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()`, tokenHash).
		Scan(&identityID, &rawCaps, &mintedIn, &sponsorID, &sponsored, &createdBy)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil, false, nil
	}

	if err != nil {
		return "", nil, nil, false, fmt.Errorf("consume enrollment token: %w", err)
	}

	if sponsored && mintedIn.Valid && sponsorID.Valid {
		caller := ""
		if createdBy.Valid {
			caller = createdBy.String
		}

		live, err := lockSponsorSeat(ctx, tx, mintedIn.String, caller, sponsorID.String)
		if err != nil {
			return "", nil, nil, false, fmt.Errorf("consume enrollment token: sponsor: %w", err)
		}

		if !live {
			if err := burnEnrollmentToken(ctx, tx, tokenHash); err != nil {
				return "", nil, nil, false, err
			}

			return "", nil, nil, false, commitBurn(tx)
		}
	}

	err = tx.QueryRowContext(ctx,
		`UPDATE statefs_enrollment_token SET used_at = now()
		  WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()
		  RETURNING identity_id, caps, minted_in_tenant_id, sponsor_id, sponsor_signin`, tokenHash).
		Scan(&identityID, &rawCaps, &mintedIn, &sponsorID, &sponsored)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil, false, nil
	}

	if err != nil {
		return "", nil, nil, false, fmt.Errorf("consume enrollment token: %w", err)
	}

	// RFC-0031 phase 2: a token an identity-provider session minted
	// sponsors the seat it enrolls. A sponsor seat that is gone or retired
	// refuses it, and the token stays burnt.
	if sponsored && mintedIn.Valid {
		applied, err := sponsorEnrolledSeat(ctx, tx, identityID, mintedIn.String, sponsorID)
		if err != nil {
			return "", nil, nil, false, err
		}

		if !applied {
			return "", nil, nil, false, commitBurn(tx)
		}
	}

	if sponsored && !mintedIn.Valid {
		return "", nil, nil, false, commitBurn(tx)
	}

	if err := tx.Commit(); err != nil {
		return "", nil, nil, false, fmt.Errorf("consume enrollment token: %w", err)
	}

	if mintedIn.Valid {
		mintedInTenantID = &mintedIn.String
	}

	return identityID, SplitCaps(rawCaps), mintedInTenantID, true, nil
}

// burnEnrollmentToken marks a token used. Zero rows is not an error:
// a leave may already have deleted it.
func burnEnrollmentToken(ctx context.Context, tx *sql.Tx, tokenHash string) error {
	_, err := tx.ExecContext(ctx,
		`UPDATE statefs_enrollment_token SET used_at = now()
		  WHERE token_hash = $1 AND used_at IS NULL`, tokenHash)
	if err != nil {
		return fmt.Errorf("consume enrollment token: %w", err)
	}

	return nil
}

// commitBurn commits a redemption's transaction that only burnt the token
// (the refusal's own answer is ok=false, never an error).
func commitBurn(tx *sql.Tx) error {
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("consume enrollment token: %w", err)
	}

	return nil
}

// RevokeEnrollmentToken deletes an unused, unexpired token minted in the
// given tenant — the same precedent RemoveMembership set for tokens a
// removed seat still held. A used or expired token, or one minted in
// another tenant (or before the column existed), is left as it is.
func (s *Store) RevokeEnrollmentToken(ctx context.Context, tokenHash string, mintedInTenantID *string) (bool, error) {
	if mintedInTenantID == nil {
		return false, nil
	}

	res, err := s.db.ExecContext(ctx,
		`DELETE FROM statefs_enrollment_token
		  WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now() AND minted_in_tenant_id = $2`,
		tokenHash, *mintedInTenantID)
	if err != nil {
		return false, fmt.Errorf("revoke enrollment token: %w", err)
	}

	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ── namespace ownership + names ─────────────────────────────────────────

// SetNamespaceOwner stamps tenant + owning membership on an existing
// pin. owner nil = tenant-wide.
func (s *Store) SetNamespaceOwner(ctx context.Context, namespace, tenantID string, ownerMembershipID *string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin SET tenant_id = $2, owner_membership_id = $3 WHERE namespace = $1`,
		namespace, tenantID, ownerMembershipID)
	if err != nil {
		return fmt.Errorf("set namespace owner: %w", err)
	}

	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("namespace not pinned")
	}

	return nil
}

// NamespaceOwner answers a namespace's ownership (ok=false: not pinned;
// empty tenantID: operator-created, unowned).
func (s *Store) NamespaceOwner(ctx context.Context, namespace string) (tenantID string, ownerMembershipID *string, ok bool, err error) {
	pin, ok, err := s.NamespacePin(ctx, namespace)
	return pin.TenantID, pin.OwnerMembershipID, ok, err
}

// NamespacePin is who a namespace belongs to and which node group holds it.
type NamespacePin struct {
	NodeID            string  // the node group
	TenantID          string  // empty: operator-created
	OwnerMembershipID *string // nil: no owner
}

// NamespacePin reads a namespace's pin, all of it from one row (ok=false:
// not pinned).
func (s *Store) NamespacePin(ctx context.Context, namespace string) (pin NamespacePin, ok bool, err error) {
	var tid, oid sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT node_id, tenant_id, owner_membership_id FROM statefs_cluster_namespace_pin WHERE namespace = $1`,
		namespace).Scan(&pin.NodeID, &tid, &oid)
	if errors.Is(err, sql.ErrNoRows) {
		return NamespacePin{}, false, nil
	}

	if err != nil {
		return NamespacePin{}, false, fmt.Errorf("namespace pin lookup: %w", err)
	}

	pin.TenantID = tid.String
	if oid.Valid {
		pin.OwnerMembershipID = &oid.String
	}

	return pin, true, nil
}

// StampNamespaceCreator records the APPLICATION seat that created a fresh
// pin (RFC-0019 amendment: application-managed namespaces) —
// created_by_membership_id, the confinement key every application-
// namespace route checks before touching a pin (see appnamespaces.go's
// applicationOwnsNamespace). The WHERE clause makes this NEVER overwrite:
// a second call on a namespace that already carries a creator is a
// no-op, not an error and not a takeover — the column is stamped once,
// at birth, and reads that way for the namespace's whole life. The
// boolean says whether THIS call is the one that stamped it, which is how
// the create route tells "I made this" from "somebody made it between my
// existence check and my write" (the review's TOCTOU note).
// ClaimNamespace takes an UNCLAIMED pin in one statement: tenant, owner
// and creator land together, and only where all three are still empty.
// It answers whether THIS call took it.
//
// Why one statement rather than the three writes the create paths used to
// make: a pin is created by Resolve, and every
// stamp after it was a blind UPDATE, so two creates naming the SAME
// explicit name from different planes interleaved into a row that was
// nobody's — a tenant bearer's ownership stamped over an application's
// tenant, leaving created_by pointing at an application that could no
// longer manage it, or the reverse, wiping a member's just-made
// ownership. The claim is the whole identity of a namespace written at
// once, under the row lock the UPDATE takes anyway, so the loser of a
// race takes nothing and changes nothing.
//
// A pin that already carries any of the three is NOT claimable — that is
// what makes a create idempotent rather than a takeover, and it is the
// same rule StampNamespaceCreator had for its one column.
func (s *Store) ClaimNamespace(
	ctx context.Context,
	namespace string,
	tenantID string,
	// --
	ownerMembershipID *string,
	createdByMembershipID *string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin
		    SET tenant_id = $2, owner_membership_id = $3, created_by_membership_id = $4
		  WHERE namespace = $1
		    AND tenant_id IS NULL
		    AND owner_membership_id IS NULL
		    AND created_by_membership_id IS NULL`,
		namespace, tenantID, ownerMembershipID, createdByMembershipID)
	if err != nil {
		return false, fmt.Errorf("claim namespace: %w", err)
	}

	claimed, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim namespace: %w", err)
	}

	return claimed == 1, nil
}

// DeleteGrantsForNamespace removes every direct grant and every team
// grant on a namespace. The teardown calls it after the pin is released.
// Neither table has a foreign key to the pin, so this sweep is what
// removes a row the unpin left. Each row stores the pin's incarnation.
// A row this call leaves behind does not match a later pin of the same
// name.
func (s *Store) DeleteGrantsForNamespace(ctx context.Context, namespace string) (int64, error) {
	var removed int64
	err := s.db.QueryRowContext(ctx,
		`WITH direct AS (
		   DELETE FROM statefs_grant WHERE namespace = $1 RETURNING 1
		 ), team AS (
		   DELETE FROM statefs_team_grant WHERE namespace = $1 RETURNING 1
		 )
		 SELECT (SELECT count(*) FROM direct) + (SELECT count(*) FROM team)`,
		namespace).Scan(&removed)
	if err != nil {
		return 0, fmt.Errorf("delete grants for namespace: %w", err)
	}

	return removed, nil
}

func (s *Store) StampNamespaceCreator(ctx context.Context, namespace, membershipID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin SET created_by_membership_id = $2
		  WHERE namespace = $1 AND created_by_membership_id IS NULL`,
		namespace, membershipID)
	if err != nil {
		return false, fmt.Errorf("stamp namespace creator: %w", err)
	}

	stamped, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("stamp namespace creator: %w", err)
	}

	return stamped == 1, nil
}

// NamespaceCreator answers a namespace's tenant and creating application
// seat (RFC-0019 amendment) — ok=false: not pinned. createdBy nil means
// the operator created it, or it predates this amendment. Kept separate
// from NamespaceOwner (whose signature many callers already depend on)
// rather than widening it with a third return value.
func (s *Store) NamespaceCreator(ctx context.Context, namespace string) (tenantID string, createdBy *string, ok bool, err error) {
	var tid, cb sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT tenant_id, created_by_membership_id FROM statefs_cluster_namespace_pin WHERE namespace = $1`,
		namespace).Scan(&tid, &cb)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, false, nil
	}

	if err != nil {
		return "", nil, false, fmt.Errorf("namespace creator lookup: %w", err)
	}

	if cb.Valid {
		createdBy = &cb.String
	}

	return tid.String, createdBy, true, nil
}

// NamespacesCreatedBy answers the namespaces one application created in
// one tenant (RFC-0019 amendment) — GET /api/v1/tenant/namespaces' list.
// q optionally narrows by a case-insensitive substring match against
// display_name OR namespace (empty = everything). order is delta 14's
// "" | "last_append" (namespaceFindOrderBy — the SAME ordering
// FindByName/FindByScope use, never a second spelling of it). limit <= 0
// takes 500, matching TenantNamespaces' default — no unbounded scan.
func (s *Store) NamespacesCreatedBy(ctx context.Context, tenantID, membershipID, q, order string, limit int) ([]NamespaceMeta, error) {
	if limit <= 0 {
		limit = 500
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+pinColumns+`
		   FROM statefs_cluster_namespace_pin
		  WHERE tenant_id = $1 AND created_by_membership_id = $2
		    AND deleted_at IS NULL
		    AND ($3 = '' OR display_name ILIKE '%' || $3 || '%' OR namespace ILIKE '%' || $3 || '%')
		  ORDER BY `+namespaceFindOrderBy(order, "")+`
		  LIMIT $4`, tenantID, membershipID, q, limit)
	if err != nil {
		return nil, fmt.Errorf("namespaces created by: %w", err)
	}

	return collectPins(rows)
}

// SetNamespaceDisplayName names a namespace (unique within its tenant).
func (s *Store) SetNamespaceDisplayName(ctx context.Context, namespace, displayName string) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE statefs_cluster_namespace_pin SET display_name = $2 WHERE namespace = $1`, namespace, displayName)
	if err != nil {
		return conflictOr(err, "set display name")
	}

	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("namespace not pinned")
	}

	return nil
}

// ── sessions (RFC-0012 §4) ──────────────────────────────────────────────

// Session is one issued acting token's record.
type Session struct {
	JTI             string    `json:"jti"`
	IdentityID      string    `json:"identity_id"`
	Username        string    `json:"username"`
	MembershipID    string    `json:"membership_id"`
	AuthenticatorID *string   `json:"authenticator_id,omitempty"`
	Kind            string    `json:"kind"`
	IssuedAt        time.Time `json:"issued_at"`
	ExpiresAt       time.Time `json:"expires_at"`

	// ActMembershipID/ActUsername (RFC-0019 amendment §17, D-A12): the
	// application's own _cluster membership and username when this token
	// was minted by act_as — both empty for an ordinary exchange. A
	// session row answers "who acted, and as whom" on its own, with no
	// second lookup against statefs_membership.
	ActMembershipID *string `json:"act_membership_id,omitempty"`
	ActUsername     string  `json:"act,omitempty"`
}

// RecordTokenIssue logs a minted acting token. actMembershipID is nil for
// every ordinary exchange and the acting application's own _cluster
// membership id for one minted by act_as (RFC-0019 amendment §17) — the
// audit chain's other end from Claims' act_membership claim.
func (s *Store) RecordTokenIssue(ctx context.Context, jti, identityID, membershipID string, authenticatorID *string, kind string, expiresAt time.Time, actMembershipID, actUsername *string) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO statefs_token_issue (jti, identity_id, membership_id, authenticator_id, kind, expires_at, act_membership_id, act_username)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		jti, identityID, membershipID, authenticatorID, kind, expiresAt, actMembershipID, actUsername)
	if err != nil {
		return fmt.Errorf("record token issue: %w", err)
	}

	return nil
}

// TokenCredential answers the credential behind an acting token: its kind
// (password, api_key, public_key, jwt_claims) and the authenticator id ("" when
// the authenticator was removed since). found is false for a jti with no
// row (a swept token, or none). It is the audit chain of RFC-0019 §8: a
// change log line names the credential, never the secret.
func (s *Store) TokenCredential(ctx context.Context, jti string) (kind, authenticatorID string, found bool, err error) {
	var id sql.NullString
	err = s.db.QueryRowContext(ctx,
		`SELECT kind, authenticator_id::text FROM statefs_token_issue WHERE jti = $1`, jti).Scan(&kind, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}

	if err != nil {
		return "", "", false, fmt.Errorf("token credential: %w", err)
	}

	return kind, id.String, true, nil
}

// PageCap bounds every list the consoles page through (RFC-0012 §4):
// a canvas draws counts, a click opens a list one page at a time.
const PageCap = 1000

// clampPage normalises a page request: default 100, never above PageCap.
func clampPage(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = 100
	}

	if limit > PageCap {
		limit = PageCap
	}

	if offset < 0 {
		offset = 0
	}

	return limit, offset
}

// LiveSessions answers one page of a tenant's unexpired tokens (all
// seats, or one), newest expiry first.
func (s *Store) LiveSessions(ctx context.Context, tenantID, membershipID string, limit, offset int) ([]Session, error) {
	limit, offset = clampPage(limit, offset)
	rows, err := s.db.QueryContext(ctx,
		// The acting application's name comes from the ROW, not from the
		// join: the join answers nothing once the seat is purged, and a
		// purge is precisely when "who acted on this customer's data?" is
		// asked. coalesce prefers the stored name and falls back to the
		// live join for rows written before act_username existed.
		`SELECT t.jti, t.identity_id, i.username, t.membership_id, t.authenticator_id, t.kind, t.issued_at, t.expires_at,
		        t.act_membership_id, coalesce(t.act_username, ai.username, '')
		   FROM statefs_token_issue t
		   JOIN statefs_membership m ON m.id = t.membership_id
		   JOIN statefs_identity i ON i.id = t.identity_id
		   LEFT JOIN statefs_membership am ON am.id = t.act_membership_id
		   LEFT JOIN statefs_identity ai ON ai.id = am.identity_id
		  WHERE m.tenant_id = $1 AND ($2 = '' OR t.membership_id::text = $2) AND t.expires_at > now()
		  ORDER BY t.expires_at DESC LIMIT $3 OFFSET $4`, tenantID, membershipID, limit, offset)
	if err != nil {
		return nil, fmt.Errorf("live sessions: %w", err)
	}

	defer rows.Close()
	var out []Session
	for rows.Next() {
		var ss Session
		var aid sql.NullString
		var actMembershipID sql.NullString
		if err := rows.Scan(&ss.JTI, &ss.IdentityID, &ss.Username, &ss.MembershipID, &aid, &ss.Kind, &ss.IssuedAt, &ss.ExpiresAt,
			&actMembershipID, &ss.ActUsername); err != nil {
			return nil, err
		}

		if aid.Valid {
			ss.AuthenticatorID = &aid.String
		}

		if actMembershipID.Valid {
			ss.ActMembershipID = &actMembershipID.String
		}

		out = append(out, ss)
	}

	return out, rows.Err()
}

// CountLiveSessions answers live-token counts per membership — what the
// graph draws on a member's sessions node.
func (s *Store) CountLiveSessions(ctx context.Context, tenantID string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT t.membership_id::text, count(*)
		   FROM statefs_token_issue t JOIN statefs_membership m ON m.id = t.membership_id
		  WHERE m.tenant_id = $1 AND t.expires_at > now()
		  GROUP BY t.membership_id`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("count live sessions: %w", err)
	}

	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}

		out[id] = n
	}

	return out, rows.Err()
}

// TenantNamespaceStats answers how many namespaces a tenant holds and how
// many each member owns — the graph's namespaces node and "owns" labels.
func (s *Store) TenantNamespaceStats(ctx context.Context, tenantID string) (int, map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT coalesce(owner_membership_id::text, ''), count(*)
		   FROM statefs_cluster_namespace_pin WHERE tenant_id = $1 AND deleted_at IS NULL
		  GROUP BY owner_membership_id`, tenantID)
	if err != nil {
		return 0, nil, fmt.Errorf("namespace stats: %w", err)
	}

	defer rows.Close()
	total := 0
	owned := map[string]int{}
	for rows.Next() {
		var owner string
		var n int
		if err := rows.Scan(&owner, &n); err != nil {
			return 0, nil, err
		}

		total += n
		if owner != "" {
			owned[owner] = n
		}
	}

	return total, owned, rows.Err()
}

// TenantGrantCounts answers, per member, how many namespaces the seat
// can open by effective access (membership id → access → count). The
// graph's labels read only the read and write keys (user-ui
// ownership.js). Access none is no access, so it is not a key. The
// source of each grant is on the grant row, not a key here: a new key
// would show up as another access label.
func (s *Store) TenantGrantCounts(ctx context.Context, tenantID string) (map[string]map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT g.membership_id::text, g.access, count(*)
		   FROM statefs_effective_grant g
		   JOIN statefs_membership m ON m.id = g.membership_id
		  WHERE m.tenant_id = $1
		    AND g.access IN ('read', 'write')
		  GROUP BY g.membership_id, g.access`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("grant counts: %w", err)
	}

	defer rows.Close()
	out := map[string]map[string]int{}
	for rows.Next() {
		var member, access string
		var n int
		if err := rows.Scan(&member, &access, &n); err != nil {
			return nil, fmt.Errorf("grant counts: %w", err)
		}

		if out[member] == nil {
			out[member] = map[string]int{}
		}

		out[member][access] = n
	}

	return out, rows.Err()
}

// TenantAuthenticators answers every credential of every member of a
// tenant (the graph's credential layer) — public records only.
func (s *Store) TenantAuthenticators(ctx context.Context, tenantID string) ([]Authenticator, error) {
	rows, err := s.db.QueryContext(ctx, authenticatorSelect+`
		  WHERE a.identity_id IN (SELECT identity_id FROM statefs_membership WHERE tenant_id = $1)
		  ORDER BY i.username, a.created_at`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("tenant authenticators: %w", err)
	}

	defer rows.Close()
	var out []Authenticator
	for rows.Next() {
		a, err := scanAuthenticator(rows)
		if err != nil {
			return nil, err
		}

		out = append(out, a)
	}

	return out, rows.Err()
}

// TenantNamespaces answers every pin owned by a tenant (the graph's
// namespace layer).
func (s *Store) TenantNamespaces(ctx context.Context, tenantID string, limit int) ([]NamespaceMeta, error) {
	if limit <= 0 {
		limit = 500
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT `+pinColumns+` FROM statefs_cluster_namespace_pin WHERE tenant_id = $1 AND deleted_at IS NULL ORDER BY pinned_at DESC LIMIT $2`,
		tenantID, limit)
	if err != nil {
		return nil, fmt.Errorf("tenant namespaces: %w", err)
	}

	return collectPins(rows)
}

// NamespacesOwnedByCount answers how many pins a membership currently
// owns (RFC-0023 §7, item 8: the guard a member-delete route runs before
// removing a seat, so a namespace is never left owned by nothing while
// every grant on it cascades away).
func (s *Store) NamespacesOwnedByCount(ctx context.Context, membershipID string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM statefs_cluster_namespace_pin WHERE owner_membership_id = $1`,
		membershipID).Scan(&n); err != nil {
		return 0, fmt.Errorf("namespaces owned by count: %w", err)
	}

	return n, nil
}
