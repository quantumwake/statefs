// identity.go — the RFC-0011 v2 administration + credential surface.
//
// Three planes, one model:
//
//   - OPERATOR (cluster credential): provisions tenants + first admins;
//     may act inside any tenant with ?tenant=<slug> (§6a — direct
//     management, no impersonation).
//   - TENANT (acting token, is_admin): members, authenticators,
//     enrollment tokens, grants — tenant self-service.
//   - SELF (any acting token): own authenticators, own password.
//
// Plus the credential exchange (/auth/token — every authenticator kind
// converges here and leaves with ONE short-lived (identity, tenant)
// acting token), fleet enrollment (/auth/enroll), and the data-plane
// ticket mint (/auth/ticket).
package api

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/assertion"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// IdentityStore is the persistence surface (postgres.Store satisfies it).
type IdentityStore interface {
	CreateTenant(ctx context.Context, slug, displayName string, createdByMembershipID *string) (postgres.Tenant, error)
	RenameTenant(ctx context.Context, slug, displayName string) (postgres.Tenant, bool, error)
	ListTenants(ctx context.Context) ([]postgres.Tenant, error)
	TenantBySlug(ctx context.Context, slug string) (postgres.Tenant, bool, error)
	DeleteTenant(ctx context.Context, slug string) (bool, error)
	// TenantsCreatedBy answers a cluster seat's own tenants (RFC-0019
	// §6.2) — the confined listing a scoped application gets.
	TenantsCreatedBy(ctx context.Context, membershipID string) ([]postgres.Tenant, error)

	CreateIdentity(ctx context.Context, username, kind string, createdBy *string) (postgres.Identity, error)
	IdentityByUsername(ctx context.Context, username string) (postgres.Identity, bool, error)

	AddMembership(ctx context.Context, identityID, tenantID string, isAdmin bool, createdBy *string) (postgres.Membership, error)
	MembershipByID(ctx context.Context, id string) (postgres.Membership, error)
	MembershipOf(ctx context.Context, identityID, tenantID string) (postgres.Membership, bool, error)
	MembershipsOf(ctx context.Context, identityID string) ([]postgres.Membership, error)
	ListMemberships(ctx context.Context, tenantID string) ([]postgres.Membership, error)
	SetMembershipAdmin(ctx context.Context, tenantID, username string, isAdmin bool) (bool, error)
	// SetMembershipActAs flips a seat's act_as grant (RFC-0019 amendment
	// §17, D-A12) — mirrors SetMembershipAdmin's shape; ok=false when
	// there is no such seat.
	SetMembershipActAs(ctx context.Context, tenantID, username string, allowed bool) (bool, error)
	// RemoveMembership unseats one member. allowEmpty, when the first value
	// is true, lets the removal leave no administrator who can sign in.
	// The application that created the tenant passes true. Every other
	// caller omits it. DisableJWTMembership takes the same exception.
	RemoveMembership(ctx context.Context, tenantID, username string, allowEmpty ...bool) (bool, error)
	// RetireMembership ends one seat without removing it (RFC-0019 §6.3,
	// Q6): authenticators are deleted, retired_at is stamped, and the
	// tenants it created keep their link. Used to revoke an application.
	RetireMembership(ctx context.Context, tenantID, username string) (bool, error)
	// PurgeMembership removes an already-RETIRED seat's row outright
	// (RFC-0019 review F6) — the operator's explicit further step after a
	// revoke; the tenants it made lose their provenance link (ON DELETE
	// SET NULL).
	PurgeMembership(ctx context.Context, tenantID, username string) (bool, error)

	AddAuthenticator(ctx context.Context, identityID, kind, alg, material, keyPrefix, label string, caps []string, mintedInTenantID, createdBy *string, expiresAt *time.Time) (postgres.Authenticator, error)
	SetPassword(ctx context.Context, identityID, hash string, createdBy *string) error
	ListAuthenticators(ctx context.Context, identityID string) ([]postgres.Authenticator, error)
	DeleteAuthenticator(ctx context.Context, identityID, id string) (bool, error)
	PasswordOf(ctx context.Context, username string) (hash string, id postgres.Identity, authenticatorID string, ok bool, err error)
	IdentityByAPIKeyHash(ctx context.Context, keyHash string) (postgres.KeyMatch, bool, error)
	// JWTBindingsByMaterial, CreateJWTSeat, ActivateJWTSeat and
	// DisableJWTMembership are the id_token exchange's store half
	// (idtoken.go, postgres/jwtclaims.go): the jwt_claims bindings among a
	// token's candidate materials (disabled ones flagged), the seat on
	// first sight (identity under the first free username, binding,
	// non-admin membership in one transaction; ErrConflict when a
	// concurrent exchange bound the same material first,
	// ErrNoFreeUsername when every name is taken), undoing a disable,
	// and the disable a member removal becomes for such a seat.
	JWTBindingsByMaterial(ctx context.Context, materials []string) ([]postgres.JWTBinding, error)
	CreateJWTSeat(ctx context.Context, tenantID string, usernames []string, material, label string, caps []string) error
	ActivateJWTSeat(ctx context.Context, authenticatorID, identityID, tenantID string) (bool, error)
	DisableJWTMembership(ctx context.Context, tenantID, username string, allowEmpty ...bool) (bool, error)
	PublicKeysOf(ctx context.Context, username string) (postgres.Identity, []postgres.PublicKey, error)
	TouchAuthenticator(ctx context.Context, id string)
	// RememberAssertionNonce is the replay guard every signed-assertion
	// exchange runs (RFC-0019 §6.3, D-A4): fresh=false means (sub, nonce)
	// was already seen within the skew window.
	RememberAssertionNonce(ctx context.Context, sub, nonce string, expiresAt time.Time) (fresh bool, err error)

	UpsertGrant(ctx context.Context, membershipID, namespace, access string, createdBy *string) error
	DeleteGrant(ctx context.Context, membershipID, namespace string) (bool, error)
	ListGrants(ctx context.Context, tenantID string) ([]postgres.Grant, error)
	// GrantFor is the effective access: read, write, or "" for no access.
	// A direct row wins, so none is "". Team grants apply only when there
	// is no direct row. Owner, admin, sponsor and operator-made pins do
	// not use this for the right to open the namespace.
	GrantFor(ctx context.Context, membershipID, namespace string) (string, error)
	// UpsertGrant keeps the kinds of a write grant and clears them when
	// the access is read (RFC-0035); it never adds one.
	// UpsertGrantKinds replaces them, and only an administrator gets there.
	UpsertGrantKinds(ctx context.Context, membershipID, namespace, access string, kinds []string, createdBy *string) error
	// KindsFor reads the rules of a namespace (nil = none) and the kinds in
	// this seat's effective write grant, owners and administrators
	// included. A failed read is an error, never "no rules".
	KindsFor(ctx context.Context, membershipID, namespace string) (rules *cluster.AllowedKinds, granted []string, err error)

	CreateEnrollmentToken(ctx context.Context, tokenHash, identityID string, mintedInTenantID, createdBy *string, caps []string, expiresAt time.Time, passphraseHash string) error
	ConsumeEnrollmentToken(ctx context.Context, tokenHash string) (identityID string, caps []string, mintedInTenantID *string, ok bool, err error)
	EnrollmentTokenGate(ctx context.Context, tokenHash string) (passphraseHash string, ok bool, err error)
	ReserveEnrollmentAttempt(ctx context.Context, tokenHash string, maxAttempts int) (ok bool, err error)
	SettleEnrollmentAttempt(ctx context.Context, tokenHash string, maxAttempts int, hit bool) (burnt bool, err error)
	// RevokeEnrollmentToken removes an unused, unexpired token that was
	// minted in the given tenant; anything else is left alone and answers
	// false. Used or expired tokens are never touched, so an audit of a
	// redemption survives a later revoke.
	RevokeEnrollmentToken(ctx context.Context, tokenHash string, mintedInTenantID *string) (revoked bool, err error)

	// Invitations (RFC-0011 amendment §12.5, 2026-09-07): enrollment bound to a
	// policy, redeemed into a whole new principal. See invitations.go.
	CreateInvitation(ctx context.Context, tokenHash string, v postgres.Invitation) (postgres.Invitation, error)
	ListInvitations(ctx context.Context, tenantID string) ([]postgres.Invitation, error)
	RevokeInvitation(ctx context.Context, tenantID, id string) (bool, error)
	InvitationByTokenHash(ctx context.Context, tokenHash string) (postgres.Invitation, bool, error)
	RedeemInvitation(ctx context.Context, red postgres.Redemption) (postgres.Enrollment, error)
	ReserveInvitationAttempt(ctx context.Context, tokenHash string, maxAttempts int) (ok bool, err error)
	SettleInvitationAttempt(ctx context.Context, tokenHash string, maxAttempts int, hit bool) (revoked bool, err error)
	SponsorOf(ctx context.Context, membershipID string) (sponsorID, access string, err error)
	TouchIdentityExpiry(ctx context.Context, identityID string)

	// RecordTokenIssue's actMembershipID is nil for an ordinary exchange
	// and the acting application's own _cluster membership id for one
	// minted by act_as (RFC-0019 amendment §17).
	RecordTokenIssue(ctx context.Context, jti, identityID, membershipID string, authenticatorID *string, kind string, expiresAt time.Time, actMembershipID, actUsername *string) error
	// TokenCredential is the credential behind an acting token (audit.go).
	TokenCredential(ctx context.Context, jti string) (kind, authenticatorID string, found bool, err error)
	LiveSessions(ctx context.Context, tenantID, membershipID string, limit, offset int) ([]postgres.Session, error)
	CountLiveSessions(ctx context.Context, tenantID string) (map[string]int, error)
	TenantNamespaceStats(ctx context.Context, tenantID string) (total int, ownedBy map[string]int, err error)
	// TenantGrantCounts is membership id → access → count, for read and
	// write only. none is not a key. The source stays on the grant row.
	TenantGrantCounts(ctx context.Context, tenantID string) (map[string]map[string]int, error)
	TenantAuthenticators(ctx context.Context, tenantID string) ([]postgres.Authenticator, error)
	TenantNamespaces(ctx context.Context, tenantID string, limit int) ([]postgres.NamespaceMeta, error)

	SetNamespaceOwner(ctx context.Context, namespace, tenantID string, ownerMembershipID *string) error
	NamespaceOwner(ctx context.Context, namespace string) (tenantID string, ownerMembershipID *string, ok bool, err error)
	// NamespacePin is NamespaceOwner with the node group, from one row.
	NamespacePin(ctx context.Context, namespace string) (pin postgres.NamespacePin, ok bool, err error)
	// SeatAccess and NamespaceAccess are the facts of the access views
	// (access.go): one page of (seat, namespace) pairs the seat reaches.
	SeatAccess(ctx context.Context, tenantID, membershipID, after string, limit int) (postgres.AccessPage, error)
	NamespaceAccess(ctx context.Context, tenantID, namespace, username, after string, limit int) (postgres.AccessPage, error)
	SetNamespaceDisplayName(ctx context.Context, namespace, displayName string) error
	// order is delta 14 / RFC-0018 §11: "" (pinned_at desc, the historic
	// order) or "last_append" — validated by findOrderFromQuery before
	// findByName ever calls this.
	FindByName(ctx context.Context, tenantID, q, owner, viewer string, limit, offset int, order string) ([]postgres.NamespaceMeta, error)
	// FindTenantNamespaces and NamespaceClassCounts are the console's
	// namespace groups (namespaceclasses.go): FindByName's narrowed set
	// filtered to one class (or to none), and the size of each group.
	// Both are built on the same WHERE FindByName uses, so a group page
	// or a count never lists more than the plain search does.
	FindTenantNamespaces(ctx context.Context, f postgres.TenantNamespaceFilter) ([]postgres.NamespaceMeta, error)
	NamespaceClassCounts(ctx context.Context, f postgres.TenantNamespaceFilter) (postgres.NamespaceClassCounts, error)

	// StampNamespaceCreator/NamespaceCreator/NamespacesCreatedBy are the
	// RFC-0019 amendment's store surface (application-managed namespaces):
	// the confinement key (created_by_membership_id) an application's
	// namespace plane (appnamespaces.go) stamps once at creation and reads
	// on every route after. See postgres/identity.go for the no-overwrite
	// and ordering guarantees.
	// ClaimNamespace takes an unclaimed pin in ONE statement (tenant,
	// owner and creator together, only where all three are empty) and
	// answers whether this call took it — the create paths' race guard,
	// a review finding.
	ClaimNamespace(ctx context.Context, namespace, tenantID string, ownerMembershipID, createdByMembershipID *string) (bool, error)
	// DeleteGrantsForNamespace clears a deleted namespace's direct grants.
	// A row it leaves behind does not open a later pin of the same name:
	// the grant stores the pin's incarnation.
	DeleteGrantsForNamespace(ctx context.Context, namespace string) (int64, error)
	StampNamespaceCreator(ctx context.Context, namespace, membershipID string) (bool, error)
	NamespaceCreator(ctx context.Context, namespace string) (tenantID string, createdBy *string, ok bool, err error)
	NamespacesCreatedBy(ctx context.Context, tenantID, membershipID, q, order string, limit int) ([]postgres.NamespaceMeta, error)

	// ApplicationCORSOriginsOf/SetApplicationCORSOrigins are D-A9's
	// amended shape (RFC-0019 §15.5, 2026-09-13): each application owns
	// its OWN CORS origin allowlist on its identity row, managed through
	// its own cluster seat — never a single operator-wide knob. See
	// handleApplicationOrigins.
	ApplicationCORSOriginsOf(ctx context.Context, identityID string) (origins []string, isApplication, found bool, err error)
	SetApplicationCORSOrigins(ctx context.Context, identityID string, origins []string) (ok bool, err error)
	// ApplicationOrigins answers the settings pull's two CORS shapes: the
	// union of every LIVE application's origins, and the per-tenant map
	// (a tenant's slug -> the origins of the application that created
	// it) the member's per-request "tighter check" narrows to.
	ApplicationOrigins(ctx context.Context) (union []string, byTenant map[string][]string, err error)
	// BumpSettingsEpoch advances the cluster-wide settings epoch
	// (RFC-0019 §15.5/§15.10) by one, called whenever an application's
	// origin list changes or a non-empty one is revoked or purged, so a
	// change that moves no group's own settings_version still reaches
	// every member within one heartbeat.
	BumpSettingsEpoch(ctx context.Context) (int64, error)
	// SettingsEpoch reads the current epoch without changing it.
	SettingsEpoch(ctx context.Context) (int64, error)

	// MoveNamespaces/ReverseNamespaceMove/ListNamespaceMoves are RFC-0023's
	// operator bulk move between tenants (namespacemove.go). MoveNamespaces
	// builds the plan and, for a real run with no refusal, executes it in
	// the same transaction/lock it was planned under (see
	// postgres.MoveNamespaces's doc comment for the full contract).
	MoveNamespaces(ctx context.Context, req postgres.NamespaceMoveRequest) (postgres.NamespaceMovePlan, error)
	ReverseNamespaceMove(ctx context.Context, batchID, reversedBy, note string) (postgres.NamespaceMoveReversal, error)
	ListNamespaceMoves(ctx context.Context, limit int) ([]postgres.NamespaceMoveAudit, error)

	// NamespacesOwnedByCount answers how many namespaces a membership
	// still owns (item 8, RFC-0023 §7's seat-removal hazard): the guard a
	// member-delete route runs before it removes a seat, so a pin is
	// never left owning nothing that can reach it.
	NamespacesOwnedByCount(ctx context.Context, membershipID string) (int, error)

	// Teams (RFC-0039). A team, its seats and its grants stay in one
	// organization. TeamGrantNames is the team grants of this life on
	// one seat and namespace, in byte order of the team name. A trashed
	// pin of this life counts. A grant from another life does not.
	// Rule 8 reads it. UpsertTeamGrant with setKinds false keeps the
	// stored kinds of a write. setKinds true replaces them.
	CreateTeam(ctx context.Context, tenantID, name string, createdBy *string) (postgres.TeamRecord, error)
	RenameTeam(ctx context.Context, tenantID, name, newName string) error
	DeleteTeam(ctx context.Context, tenantID, name string) (bool, error)
	AddTeamSeat(ctx context.Context, tenantID, name, membershipID string, addedBy *string) error
	RemoveTeamSeat(ctx context.Context, tenantID, name, membershipID string) (bool, error)
	UpsertTeamGrant(ctx context.Context, tenantID, name, namespace, access string, kinds []string, setKinds bool, createdBy *string) error
	DeleteTeamGrant(ctx context.Context, tenantID, name, namespace string) (bool, error)
	ListTeams(ctx context.Context, tenantID, membershipID string) ([]postgres.TeamRecord, error)
	TeamGrantNames(ctx context.Context, membershipID, namespace string) ([]string, error)
}

// Acting-token lifetime (RFC-0011 §12.2, SR-22): every exchange, including
// a password, mints the same short-lived token, so a retired seat or a
// changed password loses caps within one lifetime rather than up to 12h.
const (
	ActingTokenTTL = 15 * time.Minute
	assertionSkew  = 30 * time.Second
	enrollmentTTL  = 15 * time.Minute
)

// Authenticator kinds and the algorithms this build verifies.
const (
	KindPassword  = "password"
	KindAPIKey    = "api_key"
	KindPublicKey = "public_key"
	KindJWTClaims = auth.KindJWTClaims // a verified id_token's claims (idtoken.go)
)

var supportedAlgs = map[string]int{"ed25519": 32} // alg -> raw public key size

// WithIdentity enables the identity surface, the exchange, and ticket
// minting. ticketTTL 0 → 5m (§10 #6).
func (s *Server) WithIdentity(store IdentityStore, signer vault.KeySigner, ticketTTL time.Duration) *Server {
	s.identity = store
	s.ticketSigner = signer
	// RFC-0031: the account routes ride the same store when it has them.
	if accounts, ok := store.(AccountStore); ok {
		s.accounts = accounts
	}

	// RFC-0031 phase 2: sponsored agents ride it too.
	if sponsors, ok := store.(SponsorStore); ok {
		s.sponsors = sponsors
	}

	if ticketTTL <= 0 {
		ticketTTL = 5 * time.Minute
	}

	s.ticketTTL = ticketTTL
	return s
}

// identityEnabled answers 503 when the deployment has no identity store.
func (s *Server) identityEnabled(w http.ResponseWriter) bool {
	if s.identity == nil {
		writeError(w, http.StatusServiceUnavailable, "identity not enabled")
		return false
	}

	return true
}

// slugRe bounds tenant slugs (claim values, path segments).
var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.@-]{0,62}$`)

// maxUsernameLen is the longest username. A username can be the name an
// identity chose, or, in an organization that an account made, the
// organization's slug, a dot, and that name. So it must hold a slug (63),
// a dot, and the 128 characters that the home console lets a plugin choose
// for its member: the Slack gateway's <slug>.slack-gateway-<slug> is up to
// 141 characters.
const maxUsernameLen = 192

// derivedUsernameLen bounds the names the directory makes up itself (a
// seat on first sight, an account's identity). They keep the length they
// had before usernames could be longer, so a new seat gets the same kind
// of name as the seats made before it.
const derivedUsernameLen = 63

// usernameRe bounds usernames: the slug alphabet, at most maxUsernameLen.
var usernameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.@-]{0,` + strconv.Itoa(maxUsernameLen-1) + `}$`)

// actor is the resolved administrative caller.
type actor struct {
	auth.Identity // zero IdentityID = operator
	tenant        postgres.Tenant
	operator      bool
}

// createdBy answers the audit actor (nil for the operator).
func (a actor) createdBy() *string {
	if a.operator {
		return nil
	}

	id := a.IdentityID
	return &id
}

// clusterSeated answers whether this actor's OWN seat — not necessarily
// the tenant it is presently confined to acting on — is the reserved
// _cluster tenant: an application (RFC-0019 §6.3, D-A5), never the true
// operator (which never carries an Identity.TenantSlug at all).
func (a actor) clusterSeated() bool {
	return !a.operator && a.TenantSlug == postgres.ClusterTenantSlug
}

// confinedApplication answers whether this actor is the narrower of the
// two cluster-seat shapes (RFC-0019 §14, D-A6 amendment): a cluster seat
// that does NOT hold manage — an application, never the RFC-0015 operator
// seat manage names. confinedTenant and applicationMayNameIdentity both
// gate on this ONE predicate so the two rules cannot drift apart: a
// manage-holding cluster seat is admitted everywhere by confinedTenant
// already, and D-A6's "may only name identities it created" narrowing
// must agree, not accidentally re-narrow the seat confinedTenant just
// widened.
func (a actor) confinedApplication() bool {
	return !a.operator && confinedApplicationIdentity(a.Identity)
}

// confinedApplicationIdentity is confinedApplication's rule on a bare
// auth.Identity, for the one caller (confinedTenant) that holds the
// resolved claims before any actor exists. Keeping the rule in a single
// function — rather than rebuilding a throwaway actor at that call site,
// whose operator field would then be false only by accident of where it
// is called — is what makes "one predicate, two callers" true in the
// code and not just in the comment.
func confinedApplicationIdentity(id auth.Identity) bool {
	return id.TenantSlug == postgres.ClusterTenantSlug && !id.Can(auth.CapManage)
}

// tenantActor resolves the acting context for tenant-plane handlers:
// the operator (cluster credential + ?tenant=) or an acting token.
// adminOnly additionally requires admin power. Refusals already written.
func (s *Server) tenantActor(w http.ResponseWriter, r *http.Request, adminOnly bool) (actor, bool) {
	return s.tenantActorCap(w, r, auth.CapManage, adminOnly)
}

// tenantActorCap is tenantActor with the capability the route needs
// (docs/cluster/PERMISSIONS.md §2): read for searches, own for what is
// mine, manage for the tenant plane. adminOnly additionally requires the
// admin seat — the plane is seat ∧ cap, never one alone.
func (s *Server) tenantActorCap(w http.ResponseWriter, r *http.Request, cap string, adminOnly bool) (actor, bool) {
	return s.actorForCap(w, r, func(auth.Identity) string { return cap }, adminOnly)
}

// teamDoorCap is the capability a team route and the member list ask
// for. An administrator who holds manage is admitted on manage. Every
// other bearer needs read. manage does not imply read (auth.Identity.Can).
// One function, so the two callers cannot drift. actorForCap validates
// the bearer once.
func teamDoorCap(id auth.Identity) string {
	if id.IsAdmin && id.Can(auth.CapManage) {
		return auth.CapManage
	}

	return auth.CapRead
}

// actorForCap resolves the tenant actor. capOf names the capability this
// bearer needs. The bearer is validated once. The operator is the cluster
// credential and does not use capOf. A cluster seat is gated by the
// route's scope.
func (s *Server) actorForCap(w http.ResponseWriter, r *http.Request, capOf func(auth.Identity) string, adminOnly bool) (actor, bool) {
	if s.cluster.Enabled() && clustercred.Presented(r) {
		return s.operatorActor(w, r)
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok {
		writeError(w, http.StatusUnauthorized, "acting token or cluster credential required")
		return actor{}, false
	}

	// A bearer whose OWN seat is _cluster is an application (RFC-0019
	// §6.3, C3): it never holds is_admin and never speaks the tenant
	// plane's read/write/own/manage vocabulary, so the ordinary cap and
	// admin-only checks below do not apply to it at all — the scope for
	// THIS route, resolved from the request itself, replaces them.
	if id.TenantSlug == postgres.ClusterTenantSlug {
		return s.clusterSeatActor(w, r, id)
	}

	cap := capOf(id)
	if !id.Can(cap) {
		writeError(w, http.StatusForbidden, "this credential lacks the "+cap+" capability")
		return actor{}, false
	}

	if adminOnly && !id.IsAdmin {
		writeError(w, http.StatusForbidden, "tenant admin required")
		return actor{}, false
	}

	return actor{Identity: id, tenant: postgres.Tenant{ID: id.TenantID, Slug: id.TenantSlug}}, true
}

// clusterSeatRoutes is the CLOSED list of tenant-plane routes a cluster
// seat may call and the RFC-0019 §6.2 scope each needs. A table, not a
// method rule: a route absent from it is refused, so every route added
// to the tenant plane later is shut to applications until somebody
// deliberately opens it. The listing routes an application needs to see
// what it seated are read; seating is member.create; minting an
// enrollment token or an invitation is enroll.mint. Everything else —
// admin flags, passwords, the identity graph, the sessions list, and
// every route of the OPERATOR namespace plane (§6.3: those need write or
// manage, which a cluster seat's scopes are not) — is outside the
// ceiling. RFC-0019 §16 (D-A11) adds four TENANT-plane namespace rows
// below: lifecycle on what an application created is the same kind of
// act as seating a member, and is scoped like one.
//
// RFC-0019 §15.4 (D-A8): seven rows added so an application can finish
// managing what it created — un-seat an agent, list and revoke its keys,
// register one, grant and revoke a namespace. No new scope: each reuses
// one of the four D-A2 already defines. Keyed by the registered mux
// PATTERN (§15.10), not the concrete request path, so a route carrying a
// path variable (the members and authenticators DELETEs) matches at all
// — see clusterScopeFor.
var clusterSeatRoutes = map[string]string{
	http.MethodGet + " /api/v1/tenant/members":                auth.ScopeTenantRead,
	http.MethodGet + " /api/v1/tenant/invitations":            auth.ScopeTenantRead,
	http.MethodPost + " /api/v1/tenant/members":               auth.ScopeMemberCreate,
	http.MethodPost + " /api/v1/tenant/enroll-tokens":         auth.ScopeEnrollMint,
	http.MethodPost + " /api/v1/tenant/enroll-tokens/revoke":  auth.ScopeEnrollMint,
	http.MethodPost + " /api/v1/tenant/invitations":           auth.ScopeEnrollMint,
	http.MethodDelete + " /api/v1/tenant/members/{name}":      auth.ScopeMemberCreate,
	http.MethodGet + " /api/v1/tenant/authenticators":         auth.ScopeTenantRead,
	http.MethodPost + " /api/v1/tenant/authenticators":        auth.ScopeEnrollMint,
	http.MethodDelete + " /api/v1/tenant/authenticators/{id}": auth.ScopeEnrollMint,
	http.MethodGet + " /api/v1/tenant/grants":                 auth.ScopeTenantRead,
	http.MethodPost + " /api/v1/tenant/grants":                auth.ScopeMemberCreate,
	http.MethodDelete + " /api/v1/tenant/grants":              auth.ScopeMemberCreate,

	// RFC-0019 amendment (application-managed namespaces): an application
	// may create and manage namespaces in a tenant it created, gated by the
	// same two scopes as everything else here — member.create for a write,
	// tenant.read for the list. No read or write scope exists in the
	// cluster-seat vocabulary at all (§6.2), which is exactly the point:
	// see appnamespaces.go's applicationActor for the further "this route is
	// for applications, not the operator" refusal these four rows do not
	// express on their own.
	http.MethodPost + " /api/v1/tenant/namespaces":        auth.ScopeMemberCreate,
	http.MethodGet + " /api/v1/tenant/namespaces":         auth.ScopeTenantRead,
	http.MethodPatch + " /api/v1/tenant/namespaces/{ns}":  auth.ScopeMemberCreate,
	http.MethodDelete + " /api/v1/tenant/namespaces/{ns}": auth.ScopeMemberCreate,
	// The trash (trash.go): restoring what it deleted is the same write.
	http.MethodPost + " /api/v1/tenant/namespaces/{ns}/restore": auth.ScopeMemberCreate,

	// Proposed extension (identity/verify-route, 2026-09-18; see
	// docs/cluster/PERMISSIONS.md §5.3.5): a confined application checks a
	// signature against an identity it created without copying the
	// directory's key-liveness rules — a READ (it decides nothing about
	// the key, only answers a yes/no), so tenant.read, the same scope the
	// other listing routes above already spend.
	http.MethodPost + " /api/v1/tenant/authenticators/verify": auth.ScopeTenantRead,
}

// clusterScopeFor answers the scope this request needs from a cluster
// seat. ok=false: the route is outside an application's ceiling
// altogether and the caller answers 403.
//
// RFC-0019 §15.10 (D-A8): keyed by r.Pattern — the registered ServeMux
// pattern — never r.URL.Path. A handler reached without being routed by
// the mux (r.Pattern empty) misses the table and the caller is refused:
// the door fails CLOSED, which is the property the closed table exists
// for, and it is why every unit test of these rules must drive the real
// mux rather than calling a handler directly.
func clusterScopeFor(r *http.Request) (string, bool) {
	if r.Pattern == "" {
		return "", false
	}

	scope, ok := clusterSeatRoutes[r.Pattern]
	return scope, ok
}

// clusterSeatActor resolves a bearer whose claims carry tenant: _cluster
// (an application) into an actor on the tenant plane (RFC-0019 §6.3):
// ?tenant=<slug> is required, the scope for THIS route gates it, and the
// named tenant must be one this seat created — unless the seat holds
// manage. ?tenant=_cluster is refused OUTRIGHT on this branch: the GETs
// this branch can reach (the member roster, the invitations) list the
// WHOLE tenant, not "my own record" — there is no handler shaped to
// answer only a self-lookup, so admitting ?tenant=_cluster here would
// hand any application holding tenant.read the full roster of every
// OTHER application's seat. Seating another application, revoking one,
// or inspecting _cluster at all stays the operator's job (or a future
// manage-holding operator seat via that door), never this one — a
// deliberate tightening of §6.3's literal "except a GET of its own
// record", which this build does not implement (see the handoff report).
func (s *Server) clusterSeatActor(w http.ResponseWriter, r *http.Request, id auth.Identity) (actor, bool) {
	scope, ok := clusterScopeFor(r)
	if !ok {
		writeError(w, http.StatusForbidden, "an application may not call this route")
		return actor{}, false
	}

	if !id.Can(scope) {
		writeError(w, http.StatusForbidden, "this credential lacks the "+scope+" capability")
		return actor{}, false
	}

	t, ok := s.confinedTenant(w, r, id)
	if !ok {
		return actor{}, false
	}

	return actor{Identity: id, tenant: t}, true
}

// confinedTenant resolves the ?tenant= a cluster seat named and applies
// D-A3 via confinedTenantSlug. Refusals already written.
func (s *Server) confinedTenant(w http.ResponseWriter, r *http.Request, id auth.Identity) (postgres.Tenant, bool) {
	slug := r.URL.Query().Get("tenant")
	if slug == "" {
		writeError(w, http.StatusBadRequest, "an application must name ?tenant=<slug>")
		return postgres.Tenant{}, false
	}

	return s.confinedTenantSlug(w, r, id, slug)
}

// confinedTenantSlug is confinedTenant's D-A3 rule on an ALREADY-RESOLVED
// slug: the tenant must be one THIS seat created, unless the seat holds
// manage (RFC-0019 §14, D-A6: confinedApplication is the shared
// predicate). Split out of confinedTenant (RFC-0019 amendment §17) so the
// act_as exchange — whose target tenant arrives in the JSON body, not the
// query string handleToken has no ?tenant= of its own to read — can share
// this one predicate instead of a second spelling of "a tenant this
// application created, unless it holds manage." Refusals already written.
// Takes the request rather than just its context so a store failure can
// be logged with the method and path that triggered it (SR-17).
func (s *Server) confinedTenantSlug(w http.ResponseWriter, r *http.Request, id auth.Identity, slug string) (postgres.Tenant, bool) {
	if slug == postgres.ClusterTenantSlug {
		writeError(w, http.StatusForbidden, "an application may not inspect or manage _cluster")
		return postgres.Tenant{}, false
	}

	t, ok, err := s.identity.TenantBySlug(r.Context(), slug)
	if err != nil {
		s.writeInternal(w, r, err)
		return postgres.Tenant{}, false
	}

	if !ok {
		writeError(w, http.StatusNotFound, "unknown tenant")
		return postgres.Tenant{}, false
	}

	if !confinedApplicationIdentity(id) {
		return t, true
	}

	if t.CreatedByMembershipID == nil || *t.CreatedByMembershipID != id.MembershipID {
		writeError(w, http.StatusForbidden, "not a tenant this application created")
		return postgres.Tenant{}, false
	}

	return t, true
}

// operatorActor is the cluster-credential branch: verify, then resolve
// the explicit ?tenant= slug.
//
// It verifies the MACHINE credential itself and never authorizeCluster,
// whose RFC-0019 bearer branch would otherwise let a cluster seat
// holding write or manage become the operator — unbounded on every
// tenant, _cluster included — simply by attaching any junk
// X-Cluster-Token beside its own token (tenantActorCap routes here on
// the header being PRESENTED, not on it being valid). I-4: this branch
// is the cluster token and nothing else, exactly as before RFC-0019.
func (s *Server) operatorActor(w http.ResponseWriter, r *http.Request) (actor, bool) {
	if !s.cluster.Verify(r) {
		writeError(w, http.StatusUnauthorized, "invalid cluster token")
		return actor{}, false
	}

	slug := r.URL.Query().Get("tenant")
	if slug == "" {
		writeError(w, http.StatusBadRequest, "operator calls must name ?tenant=<slug>")
		return actor{}, false
	}

	t, ok, err := s.identity.TenantBySlug(r.Context(), slug)
	if err != nil {
		s.writeInternal(w, r, err)
		return actor{}, false
	}

	if !ok {
		writeError(w, http.StatusNotFound, "unknown tenant")
		return actor{}, false
	}

	return actor{Identity: auth.Identity{TenantID: t.ID, TenantSlug: t.Slug, IsAdmin: true}, tenant: t, operator: true}, true
}

// errIdentityKindMismatch and errPersonNeedsPassword are R4's sentinels
// (RFC-0019 §14 review): ensureIdentity's two caller-fault refusals used
// to be ad hoc errors.New strings that conflictStatus fell through to
// http.StatusInternalServerError on — a 500 for a request that was wrong,
// never the server. conflictStatus maps them explicitly instead.
var (
	errIdentityKindMismatch = errors.New("identity exists with a different kind")
	errPersonNeedsPassword  = errors.New("a new person needs a password")
)

// errIdentityAlreadyExists marks a create_only member POST refused because the named username already exists
// — anywhere, not only in this tenant. Without create_only, POST
// /api/v1/tenant/members reuses a same-named identity whenever the caller
// may name it (ensureIdentity); for an application that mints every one
// of its own agents' usernames itself, a collision is otherwise
// indistinguishable from "seat my own agent again" — D-A6 does not catch
// it because the application created both identities, it just seats one
// organization's machine into another organization's tenant.
// conflictStatus maps it to 409; the handler additionally attaches the
// identity_exists code so a caller can tell this apart from an ordinary
// conflict.
//
// Telling a CONFINED application that a username exists is the flag's
// documented purpose, and it is no new disclosure: D-A6 already answers
// 403 (errApplicationForeignIdentity) for an existing identity the
// application did not create and 200 for one it did, so "does this name
// exist" was readable from the status either way. create_only only
// renames the answer, and the refusal carries the sentence below and
// nothing else — no kind, no tenant, no creator.
var errIdentityAlreadyExists = errors.New("an identity with this username already exists")

// writeStoreRefusal answers a store error at the status conflictStatus
// maps it to, with the error's own text — unless that status is 500, in
// which case the text is the store's (a driver message, a constraint
// name, a table) and a caller has no business seeing it (SR-17, reopened
// by the 2026-09-21 review as SEC-DIR-6): then it is an internal error,
// logged with the request, answered as "internal error".
func (s *Server) writeStoreRefusal(w http.ResponseWriter, r *http.Request, err error) {
	status := conflictStatus(err)
	if status == http.StatusInternalServerError {
		s.writeInternal(w, r, err)
		return
	}

	writeError(w, status, err.Error())
}

// writeStoreRefusalFor is writeStoreRefusal with the field the refusal is
// about ("display_name: …") in front of a mapped refusal's sentence; a 500
// still says only "internal error".
func (s *Server) writeStoreRefusalFor(w http.ResponseWriter, r *http.Request, field string, err error) {
	status := conflictStatus(err)
	if status == http.StatusInternalServerError {
		s.writeInternal(w, r, err)
		return
	}

	writeError(w, status, field+": "+err.Error())
}

// conflictStatus maps store refusals onto HTTP codes.
func conflictStatus(err error) int {
	// F1 (RFC-0019 review): an application named an identity it did not
	// create, or one an operator has since seated elsewhere — a request
	// about the caller, never a server fault.
	if errors.Is(err, errApplicationForeignIdentity) || errors.Is(err, errApplicationSharedIdentity) {
		return http.StatusForbidden
	}

	// R4 (RFC-0019 §14 review): both are the caller naming something that
	// does not hold — a conflicting kind, or a password missing where one
	// is required. Neither is a server fault.
	if errors.Is(err, errIdentityKindMismatch) {
		return http.StatusConflict
	}

	if errors.Is(err, errPersonNeedsPassword) {
		return http.StatusBadRequest
	}

	// Finding 11: a create_only POST that collided
	// with an existing identity is a caller fault, never a server one.
	if errors.Is(err, errIdentityAlreadyExists) {
		return http.StatusConflict
	}

	if errors.Is(err, postgres.ErrConflict) {
		return http.StatusConflict
	}

	// The reserved tenant refuses deletion in the store as well as at the
	// handler (I-6); it is a rule about the request, never a fault.
	if errors.Is(err, postgres.ErrClusterTenantProtected) {
		return http.StatusBadRequest
	}

	// SR-46: a tenant that still holds namespaces is refused; the body
	// names them so the caller knows what to delete or move first.
	if errors.Is(err, postgres.ErrTenantHasNamespaces) {
		return http.StatusConflict
	}

	return http.StatusInternalServerError
}

// liveSeatOnly and anySeat name memberOf's and selfOrAdmin's live
// argument at the call site, so a reader
// of handleGrants never has to come here to learn what a bare true meant.
// The rule they encode: a route that WRITES onto a seat takes
// liveSeatOnly; a route that only reads it, narrows it, or removes it
// takes anySeat.
const (
	liveSeatOnly = true
	anySeat      = false
)

// memberOf resolves a username to its membership in the actor's tenant.
// R6 (RFC-0019 §14 review): D-A6's naming check (applicationMayNameIdentity)
// runs HERE, between the identity lookup and the membership lookup — 403
// before 404, so a confined application naming a foreign identity is
// refused before memberOf reveals whether it even has a seat here — the
// single place every mint route (handleAuthenticators, handleEnrollTokens,
// sponsorMembership) that used to call applicationMayName separately now
// gets the check for free. The operator and a tenant admin's own calls are
// untouched (applicationMayNameIdentity is a no-op unless confinedApplication).
//
// live: liveSeatOnly refuses a RETIRED
// seat (404, "not a live member") in the same place every other refusal
// here is written, rather than leaving each write route to remember its
// own afterthought liveMember call — which is exactly how setMemberAdmin
// and handleGrants's POST branch went uncovered, both quietly writing
// onto a retired seat. anySeat answers a retired seat too, which the four
// routes that do not write onto the seat take: the DELETE (removeMember —
// F6's purge must see the very row it removes), listing a seat's
// authenticators, deleting one, and revoking a grant. Refusals already
// written.
func (s *Server) memberOf(w http.ResponseWriter, r *http.Request, a actor, username string, live bool) (postgres.Membership, bool) {
	id, ok, err := s.identity.IdentityByUsername(r.Context(), username)
	if err != nil {
		s.writeInternal(w, r, err)
		return postgres.Membership{}, false
	}

	if !ok {
		writeError(w, http.StatusNotFound, "unknown identity")
		return postgres.Membership{}, false
	}

	if err := s.applicationMayNameIdentity(r.Context(), a, id); err != nil {
		s.writeStoreRefusal(w, r, err)
		return postgres.Membership{}, false
	}

	m, ok, err := s.identity.MembershipOf(r.Context(), id.ID, a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return postgres.Membership{}, false
	}

	if !ok {
		writeError(w, http.StatusNotFound, "not a member of this tenant")
		return postgres.Membership{}, false
	}

	if live && !liveMember(w, m) {
		return postgres.Membership{}, false
	}

	return m, true
}

// tenantAdminPower answers whether this actor administers the WHOLE
// tenant it is presently acting on, rather than only its own seat: the
// operator, a tenant admin holding manage, or a confined cluster seat
// (RFC-0019 §15.4, D-A8). selfOrAdmin and handleGrants used to ask this in
// two separate spellings; both now share this one predicate so they
// cannot drift apart (the same reason confinedApplication is one
// predicate rather than two).
//
// The third term is safe precisely because it is never reached without
// clusterSeatActor having already resolved ?tenant= through
// confinedTenant (a tenant this seat created, or manage) and
// clusterScopeFor having already named the scope THIS route needs — and
// because D-A6 (applicationMayNameIdentity, reached through memberOf)
// still bounds WHOM a confined application may name inside that tenant.
// tenantAdminPower answers "may this actor act on the tenant", never "on
// whom" — that second question stays memberOf's alone.
func tenantAdminPower(a actor) bool {
	return a.operator || (a.IsAdmin && a.Can(auth.CapManage)) || a.clusterSeated()
}

// selfOrAdmin answers the membership a caller may manage: their own, or
// (tenant admins) any member's. "" username = self. live: see memberOf.
func (s *Server) selfOrAdmin(w http.ResponseWriter, r *http.Request, a actor, username string, live bool) (postgres.Membership, bool) {
	if username == "" || username == a.Username {
		if a.operator {
			writeError(w, http.StatusBadRequest, "operator calls must name username")
			return postgres.Membership{}, false
		}

		return s.memberOf(w, r, a, a.Username, live)
	}

	if !tenantAdminPower(a) {
		writeError(w, http.StatusForbidden, "only admins (with the manage capability) manage other members")
		return postgres.Membership{}, false
	}

	return s.memberOf(w, r, a, username, live)
}

// ── operator plane: tenants ─────────────────────────────────────────────

// handleTenants: GET (list) / POST {slug, display_name, admin:{username,
// password}} — creates the tenant AND seats its first admin (a new
// person identity, or an existing one joins as admin — its password is
// never overwritten). Gated by the cluster credential OR a bearer
// cluster seat holding the matching RFC-0019 scope (tenant.read /
// tenant.create) — the only two cluster-plane routes an application may
// call directly; every other one stays authorizeCluster-only (write or
// manage), never an application's narrower scopes.
//
// F10 (RFC-0019 review; R9, RFC-0019 §14 review): identityEnabled runs
// AFTER authorization (inside listTenants/createTenant), not before, so an
// anonymous caller gets 401 rather than a 503 that would leak, to a caller
// never authenticated in the first place, whether the identity subsystem
// is even configured. This order is deliberately LOCAL to the two
// cluster-plane tenant routes here and to handleTenantDelete, their
// cluster-plane sibling — every TENANT-plane handler (handleMembers and
// the rest) keeps its own existing order, identityEnabled first and the
// acting-token resolution after, which is correct there because those
// routes have no cluster-credential branch to authorize ahead of it.
func (s *Server) handleTenants(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.listTenants(w, r)
		return
	}

	s.createTenant(w, r)
}

// listTenants: GET /api/v1/cluster/tenants — every tenant for the
// operator and for a cluster seat holding manage; for a scoped
// application, ONLY the tenants it created (D-A3). _cluster is in
// neither answer (I-6: ListTenants omits it, and no seat ever created
// it).
func (s *Server) listTenants(w http.ResponseWriter, r *http.Request) {
	id, isOperator, ok := s.authorizeClusterScope(w, r, auth.ScopeTenantRead)
	if !ok {
		return
	}

	if !s.identityEnabled(w) {
		return
	}

	var tenants []postgres.Tenant
	var err error
	if isOperator || id.Can(auth.CapManage) {
		tenants, err = s.identity.ListTenants(r.Context())
	} else {
		tenants, err = s.identity.TenantsCreatedBy(r.Context(), id.MembershipID)
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if tenants == nil {
		tenants = []postgres.Tenant{}
	}

	writeJSON(w, http.StatusOK, map[string]any{"tenants": tenants})
}

// createTenant: POST /api/v1/cluster/tenants — the tenant AND its first
// admin, in one call, so the invariant "a tenant has an admin" never has
// a window in which it is false (the unwind below is that promise). An
// application's tenant records the seat that made it and may seat a
// passwordless admin (D-A5); the operator's records neither.
func (s *Server) createTenant(w http.ResponseWriter, r *http.Request) {
	id, isOperator, ok := s.authorizeClusterScope(w, r, auth.ScopeTenantCreate)
	if !ok {
		return
	}

	if !s.identityEnabled(w) {
		return
	}

	var req struct {
		Slug        string `json:"slug"`
		DisplayName string `json:"display_name"`
		Admin       struct {
			Username string `json:"username"`
			Password string `json:"password"`
		} `json:"admin"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {slug, display_name, admin:{username,password}}")
		return
	}

	// Before the slug shape, so the refusal says WHY: slugRe happens to
	// reject a leading underscore today, and this rule must not depend on
	// that (I-6).
	if req.Slug == postgres.ClusterTenantSlug {
		writeError(w, http.StatusBadRequest, "_cluster is reserved")
		return
	}

	if !slugRe.MatchString(req.Slug) || !usernameRe.MatchString(req.Admin.Username) {
		writeError(w, http.StatusBadRequest, "slug and admin.username must be lowercase slugs")
		return
	}

	a := actor{Identity: id, operator: isOperator}
	var createdByMembership *string
	if !isOperator {
		membershipID := id.MembershipID
		createdByMembership = &membershipID
	}

	// F7 (RFC-0019 review): CreateTenant is now one statement, so an error
	// here means nothing was written — no unwind is needed for it, unlike
	// the two calls below.
	t, err := s.identity.CreateTenant(r.Context(), req.Slug, req.DisplayName, createdByMembership)
	if err != nil {
		s.writeStoreRefusal(w, r, err)
		return
	}

	// F7: CreateTenant no longer joins to the creating application's
	// username (that join was the second statement the fix removes), so
	// the handler fills it here from the actor it already has.
	if !isOperator {
		t.Application = id.Username
	}

	// D-A5: an application's tenant needs no password on its first admin.
	// create_only is a members-route-only concern (finding 11): a fresh
	// tenant's first admin either doesn't exist yet or is reused by design.
	admin, err := s.ensureIdentity(r.Context(), req.Admin.Username, "person", req.Admin.Password, a, !isOperator, false)
	if err == nil {
		_, err = s.identity.AddMembership(r.Context(), admin.ID, t.ID, true, a.createdBy())
	}

	if err != nil {
		// Keep the invariant (a tenant has an admin): unwind the tenant.
		_, _ = s.identity.DeleteTenant(r.Context(), t.Slug)
		s.writeStoreRefusal(w, r, err)
		return
	}

	// jti ties this line to the statefs_token_issue row (schema.sql), and
	// that row names the authenticator — so the KEY behind an
	// application's tenant is one lookup away even though the claims
	// carry no authenticator id (RFC-0019 §8, operability).
	s.log.Info("tenant created", "tenant", t.Slug, "admin", admin.Username,
		"application", t.Application, "jti", s.bearerJTI(r))
	writeJSON(w, http.StatusOK, map[string]any{"tenant": t, "admin": admin})
}

// errApplicationForeignIdentity marks F1's first refusal (RFC-0019
// review): a cluster-seated application named an identity it did not
// create. conflictStatus maps it to 403.
var errApplicationForeignIdentity = errors.New("an application may only act on identities it created")

// errApplicationSharedIdentity marks F1's SECOND refusal (RFC-0019
// review): the application did create the named identity, but an
// operator has since seated it somewhere else. Creating an identity is
// not perpetual ownership of it — once it holds a seat in a tenant this
// application did not create, minting it a credential here would hand
// the application a way into that other tenant (a credential attaches to
// the IDENTITY, not the seat, so it exchanges into every seat the
// identity holds). conflictStatus maps it to 403.
var errApplicationSharedIdentity = errors.New("an application may only act on identities seated solely in tenants it created")

// ensureIdentity answers an existing identity by username (kind must
// match) or creates it — with a password authenticator when given. An
// existing identity's password is NEVER overwritten here.
//
//	passwordOptional lets a new person go without one (D-A5, RFC-0019
//	                  §6.3): true only when the caller is a cluster seat
//	                  (an application), which signs people in through
//	                  whatever identity provider it fronts.
//	createOnly       refuses outright (errIdentityAlreadyExists) when the
//	                  username already exists, rather than reusing it —
//	                  an application that
//	                  mints every one of its agents' usernames itself has
//	                  no other way to tell "seat my own agent again" apart
//	                  from a collision with someone else's machine.
//
// F1 (RFC-0019 review): when the caller is a cluster-seated application
// and the named identity already exists, applicationMayNameIdentity
// decides — never an existing person or another application's identity,
// which would let App B seat App A's (or the operator's) identity into a
// tenant App B controls and mint it a fresh credential there.
//
// R: applicationMayNameIdentity runs BEFORE the kind
// check, not after. A confined application naming a foreign identity with
// the wrong kind used to see errIdentityKindMismatch (409) before D-A6 ever
// ran — a caller-fault status that leaks a bit it has no business
// learning (this username exists, and here is its kind) to an application
// that does not own the identity. Swapping the order means the 403 always
// comes first, so a confined application never learns more about an
// identity it may not touch than "no".
func (s *Server) ensureIdentity(ctx context.Context, username, kind, password string, a actor, passwordOptional, createOnly bool) (postgres.Identity, error) {
	id, ok, err := s.identity.IdentityByUsername(ctx, username)
	if err != nil {
		return postgres.Identity{}, err
	}

	if ok {
		if createOnly {
			return postgres.Identity{}, errIdentityAlreadyExists
		}

		if err := s.applicationMayNameIdentity(ctx, a, id); err != nil {
			return postgres.Identity{}, err
		}

		if id.Kind != kind {
			return postgres.Identity{}, errIdentityKindMismatch
		}

		return id, nil
	}

	if kind == "person" && password == "" && !passwordOptional {
		return postgres.Identity{}, errPersonNeedsPassword
	}

	id, err = s.identity.CreateIdentity(ctx, username, kind, a.createdBy())
	if err != nil {
		return postgres.Identity{}, err
	}

	if password == "" {
		return id, nil
	}

	hash, err := auth.HashPassword(password)
	if err != nil {
		return postgres.Identity{}, err
	}

	return id, s.identity.SetPassword(ctx, id.ID, hash, a.createdBy())
}

// applicationMayNameIdentity is D-A6's whole rule (RFC-0019 §14
// amendment; originally F1, RFC-0019 review), folded into memberOf so
// every route that names an existing member (seating, minting, sponsor
// naming) runs it in one place. A cluster-seated actor that is
// confinedApplication (a cluster seat WITHOUT manage — an application)
// may name an EXISTING identity only when BOTH hold:
//
//  1. the application created it (statefs_identity.created_by), and
//  2. every live seat it holds is in a tenant this application created.
//
// Rule 1 alone was the first pass's check, and it leaves a way through:
// an operator who seats an application-created identity into a tenant of
// their OWN hands that application a route into that tenant, because the
// application may then mint the identity a manage credential — and a
// credential attaches to the identity, not to the seat, so it exchanges
// into every seat the identity holds. Rule 2 shuts that: creating an
// identity is not perpetual ownership of it, and the moment it is shared
// with a tenant outside the application's own the application loses the
// right to mint onto it. The operator, who owns both tenants, can still
// do anything here; only an application is narrowed.
//
// R1 (RFC-0019 §14 review): a cluster seat holding manage — the RFC-0015
// operator seat confinedTenant already admits everywhere — is not
// confinedApplication, so it is not narrowed either; only an application
// is. It is a no-op for every other actor, and nil means "allowed". Two
// extra reads, both on the refusable path only.
func (s *Server) applicationMayNameIdentity(ctx context.Context, a actor, id postgres.Identity) error {
	if !a.confinedApplication() {
		return nil
	}

	if id.CreatedBy == nil || *id.CreatedBy != a.IdentityID {
		return errApplicationForeignIdentity
	}

	return s.seatedOnlyInTenantsOf(ctx, a, id.ID)
}

// seatedOnlyInTenantsOf is F1's rule 2 on its own: every LIVE seat the
// identity holds is in a tenant this application created. Retired seats
// are out of scope by construction — MembershipsOf answers live ones
// only, and a retired seat grants nothing to reach through. nil means
// "allowed".
//
// Round three review: this used to fetch the application's own tenants
// with a second store call (TenantsCreatedBy) and build a set from their
// ids. Needless — MembershipsOf already carries each seat's own
// TenantCreatedByMembershipID (postgres.Membership; the store's
// membershipSelect joins it straight off statefs_tenant), so "is this
// seat in a tenant the application created" is a direct comparison
// against a.MembershipID, no extra query.
func (s *Server) seatedOnlyInTenantsOf(ctx context.Context, a actor, identityID string) error {
	seats, err := s.identity.MembershipsOf(ctx, identityID)
	if err != nil {
		return fmt.Errorf("seats of the named identity: %w", err)
	}

	// A freshly created, not-yet-seated identity passes trivially — the
	// ordinary case when an application seats the same person into a
	// second tenant of its own.
	if len(seats) == 0 {
		return nil
	}

	for _, seat := range seats {
		if seat.TenantCreatedByMembershipID == nil || *seat.TenantCreatedByMembershipID != a.MembershipID {
			return errApplicationSharedIdentity
		}
	}

	return nil
}

// maxTenantDisplayName bounds a rename. The body limit already stops
// anything absurd; this is the number a person would call unreasonable,
// and it exists so the answer is a clear 400 rather than a row nobody
// wanted.
const maxTenantDisplayName = 200

// handleTenantRename: PATCH /api/v1/cluster/tenants/{slug} {display_name}
//
// Who: the OPERATOR on any tenant, or an application holding
// `tenant.create` on a tenant it created (D-A3, the same predicate every
// other confined route uses). No new scope — renaming what you
// provisioned is part of provisioning, and a fifth scope would mean
// re-enrolling every application key that exists.
//
// What it does NOT do: the slug never changes (it is the tenant's
// identity in every URL, every token claim and every namespace's scope —
// changing it is a migration, not a rename), and nothing else on the
// record is touched. `_cluster` is refused for everyone, the operator
// included: the reserved seat's name is structural, not a label.
//
// Renaming to the value it already holds is a 200. Display names are not
// unique, by design, so there is no conflict to report.
//
// Refusal order, so nothing leaks: credential and scope, then _cluster,
// then the tenant's existence and D-A3, then the body.
func (s *Server) handleTenantRename(w http.ResponseWriter, r *http.Request) {
	id, isOperator, ok := s.authorizeClusterScope(w, r, auth.ScopeTenantCreate)
	if !ok || !s.identityEnabled(w) {
		return
	}

	slug := r.PathValue("slug")
	if slug == postgres.ClusterTenantSlug {
		writeError(w, http.StatusForbidden, "_cluster is reserved")
		return
	}

	// confinedTenantSlug resolves existence and D-A3 together, and admits
	// a manage-holding cluster seat exactly as it does everywhere else.
	// The operator skips it: it owns every tenant by definition, and
	// running it would refuse nothing while asking the store twice.
	if !isOperator {
		if _, ok := s.confinedTenantSlug(w, r, id, slug); !ok {
			return
		}
	}

	var req struct {
		DisplayName string `json:"display_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {display_name}")
		return
	}

	// Empty is refused on purpose. Creation allows a blank name, but a
	// RENAME to nothing is almost always a bug in the caller, and after
	// the fact the two are indistinguishable.
	name := strings.TrimSpace(req.DisplayName)
	if name == "" {
		writeError(w, http.StatusBadRequest, "display_name must not be empty")
		return
	}

	// Characters, not bytes: a limit stated as "200 characters" must not
	// refuse a seventy-character name written in a script that takes three
	// bytes per character.
	if utf8.RuneCountInString(name) > maxTenantDisplayName {
		writeError(w, http.StatusBadRequest, "display_name is too long")
		return
	}

	t, renamed, err := s.identity.RenameTenant(r.Context(), slug, name)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !renamed {
		writeError(w, http.StatusNotFound, "unknown tenant")
		return
	}

	// Re-read through TenantBySlug so the answer carries `application` like
	// every other tenant response does; the UPDATE's own RETURNING cannot
	// join it. The rename is already durable if this read fails, so a read
	// error falls back to the record the UPDATE answered rather than
	// reporting a completed rename as a failure.
	if full, found, err := s.identity.TenantBySlug(r.Context(), slug); err == nil && found {
		t = full
	}

	s.log.Info("tenant renamed", "tenant", slug, "display_name", name, "by_operator", isOperator)
	writeJSON(w, http.StatusOK, t)
}

// handleTenantDelete: DELETE /api/v1/cluster/tenants/{slug} — cascades
// memberships + grants; identities and namespace data survive. _cluster
// can never be deleted (I-6). F3 (RFC-0019 review): gated on manage
// specifically, never authorizeCluster's ordinary write-or-manage node
// door — destroying a tenant is a tenant-plane manage act, and a cluster
// seat holding only write (the node plane's own floor) must never reach
// it. Applications hold neither, so this stays out of their reach either
// way.
//
// R7 (RFC-0019 §14 review): the dedicated authorizeClusterManage door is
// gone — authorizeClusterScope with auth.CapManage says exactly the same
// thing, and folding this in means all three cluster doors (write/manage,
// scope, manage) share one implementation. The resolved Identity is
// discarded; this route needs only the yes/no.
func (s *Server) handleTenantDelete(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := s.authorizeClusterScope(w, r, auth.CapManage); !ok || !s.identityEnabled(w) {
		return
	}

	if r.PathValue("slug") == postgres.ClusterTenantSlug {
		writeError(w, http.StatusBadRequest, "_cluster cannot be deleted")
		return
	}

	removed, err := s.identity.DeleteTenant(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.writeStoreRefusal(w, r, err)
		return
	}

	if !removed {
		writeError(w, http.StatusNotFound, "unknown tenant")
		return
	}

	s.log.Info("tenant deleted", "tenant", r.PathValue("slug"))
	writeJSON(w, http.StatusOK, map[string]any{"deleted": r.PathValue("slug")})
}

// ── tenant plane: members ───────────────────────────────────────────────

// handleMembers: GET (list, listMembers) / POST {username, kind,
// password?, is_admin} — seats an identity in the tenant, creating it if
// new (this is how one identity joins N tenants). Service identities have
// no password and can never be admins (§10 #5). Seating is admin-only.
func (s *Server) handleMembers(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	if r.Method == http.MethodGet {
		s.listMembers(w, r)
		return
	}

	a, ok := s.tenantActor(w, r, true)
	if !ok {
		return
	}

	var req struct {
		Username string `json:"username"`
		Kind     string `json:"kind"`
		Password string `json:"password"`
		IsAdmin  bool   `json:"is_admin"`
		// CreateOnly: refuse (409,
		// identity_exists) rather than reuse when username already names an
		// identity anywhere — see ensureIdentity's doc comment.
		CreateOnly bool `json:"create_only"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, s.bodyLimit())).Decode(&req); err != nil || !usernameRe.MatchString(req.Username) {
		writeError(w, http.StatusBadRequest, "body must be {username, kind?, password?, is_admin?, create_only?}")
		return
	}

	if req.Kind == "" {
		req.Kind = "person"
	}

	if !validKind(req.Kind) {
		writeError(w, http.StatusBadRequest, "kind must be person, service, agent, or application")
		return
	}

	// A service or agent has no password (keys only); any kind may hold
	// an admin seat — EXCEPT an application, which never
	// holds is_admin and is seated nowhere but _cluster (RFC-0019 §6.3).
	if keysOnly(req.Kind) && req.Password != "" {
		writeError(w, http.StatusBadRequest, req.Kind+" identities have no password (keys only)")
		return
	}

	// A password is a durable credential: a session from an id_token may
	// seat a member, but not hand it one.
	if req.Password != "" && refuseIdentityProviderSession(w, a) {
		return
	}

	if req.Kind == kindApplication && req.IsAdmin {
		writeError(w, http.StatusBadRequest, "an application may never hold an admin seat")
		return
	}

	if req.Kind == kindApplication && a.tenant.Slug != postgres.ClusterTenantSlug {
		writeError(w, http.StatusBadRequest, "an application may only be seated in _cluster")
		return
	}

	// In a self-service tenant, or from an
	// account's session, seating NEVER reuses an identity
	// that exists elsewhere (it would pull a stranger's identity into this
	// tenant and break their sign-in), and the name is the tenant's own:
	// <slug>.<name>, the pattern seats on first sight already use, so no
	// global name can be squatted and an existing one never answers
	// differently from a free one outside this tenant's namespace.
	restricted, err := s.seatingRestricted(r.Context(), a)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if restricted {
		req.Username, req.CreateOnly = a.tenant.Slug+"."+req.Username, true
		if !usernameRe.MatchString(req.Username) {
			writeError(w, http.StatusBadRequest, "username too long: <tenant>.<username> must fit "+strconv.Itoa(maxUsernameLen)+" characters")
			return
		}
	}

	// D-A5: a person a cluster seat creates (the tenant it is seating
	// into) may go without a password — it signs in through whatever the
	// application's own identity provider is. ensureIdentity itself
	// enforces F1 when a is a cluster seat.
	id, err := s.ensureIdentity(r.Context(), req.Username, req.Kind, req.Password, a, a.clusterSeated(), req.CreateOnly)
	if err != nil {
		if errors.Is(err, errIdentityAlreadyExists) {
			writeErrorCode(w, http.StatusConflict, "identity_exists", err.Error())
			return
		}

		s.writeStoreRefusal(w, r, err)
		return
	}

	m, err := s.identity.AddMembership(r.Context(), id.ID, a.tenant.ID, req.IsAdmin, a.createdBy())
	if err != nil {
		s.writeStoreRefusal(w, r, err)
		return
	}

	// username is the FINAL name: where seating is restricted it is
	// <tenant>.<name>, never the name asked for, and the caller must show
	// that one (it is what the member signs in and is named by).
	s.logChange(r, "member added", seatChanger(a), "username", m.Username, "kind", m.Kind, "admin", m.IsAdmin)
	writeJSON(w, http.StatusOK, map[string]any{"member": m, "username": m.Username, "prefixed": restricted})
}

// memberEntry is one member as an ordinary (non-admin) seat sees the
// listing: who the person is, their role, and (for an agent or service)
// the member it acts for — nothing else: no seat or identity ids,
// provenance, credentials or sessions.
type memberEntry struct {
	Username         string `json:"username"`
	DisplayName      string `json:"display_name,omitempty"`
	GivenName        string `json:"given_name,omitempty"`
	FamilyName       string `json:"family_name,omitempty"`
	Email            string `json:"email,omitempty"`
	ProviderUsername string `json:"provider_username,omitempty"`
	Kind             string `json:"kind"`
	IsAdmin          bool   `json:"is_admin"`
	Sponsor          string `json:"sponsor,omitempty"` // the sponsoring member's username
}

// listMembers: GET /api/v1/tenant/members — the token's OWN tenant only.
// An admin seat holding manage, the operator (?tenant=) and an
// application (its tenant.read scope) get the full membership rows, as
// before. Every other seat of the tenant holding read gets the member
// directory (memberEntry, live seats only), so members can find each
// other by name or email to share a namespace.
// Nobody ever lists another tenant's members: a seat's tenant is its
// token's.
func (s *Server) listMembers(w http.ResponseWriter, r *http.Request) {
	// Same door as the team routes: teamDoorCap. The bearer is validated once.
	a, ok := s.actorForCap(w, r, teamDoorCap, false)
	if !ok {
		return
	}

	members, err := s.identity.ListMemberships(r.Context(), a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if members == nil {
		members = []postgres.Membership{}
	}

	if a.operator || a.clusterSeated() || (a.IsAdmin && a.Can(auth.CapManage)) {
		writeJSON(w, http.StatusOK, map[string]any{"members": members})
		return
	}

	directory := make([]memberEntry, 0, len(members))
	for _, m := range members {
		if m.RetiredAt != nil {
			continue
		}

		directory = append(directory, memberEntry{Username: m.Username, DisplayName: m.DisplayName, GivenName: m.GivenName,
			FamilyName: m.FamilyName, Email: m.Email, ProviderUsername: m.ProviderUsername, Kind: m.Kind, IsAdmin: m.IsAdmin,
			Sponsor: m.SponsorUsername})
	}

	writeJSON(w, http.StatusOK, map[string]any{"members": directory})
}

// seatingRestricted: the actor's tenant is self-service, or its session
// is an ACCOUNT seat (narrowed by a review): an admin who signs in through an issuer the operator
// mapped to an operator tenant keeps today's seating.
func (s *Server) seatingRestricted(ctx context.Context, a actor) (bool, error) {
	if a.Account {
		return true, nil
	}

	t, found, err := s.identity.TenantBySlug(ctx, a.tenant.Slug)
	if err != nil {
		return false, err
	}

	return found && t.SelfService, nil
}

// handleMember: PATCH {is_admin} / DELETE — /api/v1/tenant/members/{name}.
//
// Round three review (finding 6): the DELETE branch (removeMember, which
// dispatches to revokeApplication/purgeApplication) is the one write path
// that must still SEE a retired seat — that is the whole point of F6's
// two-step revoke-then-purge — so it looks the member up with anySeat;
// every other write here (PATCH, through setMemberAdmin) takes
// liveSeatOnly, so flipping is_admin on an already-retired seat now 404s
// instead of silently taking effect. anySeat on the DELETE also means an
// ORDINARY retired seat (a swept ephemeral agent, RetireExpiredIdentities)
// can still be removed outright and answer 200, which is right and
// unchanged: removal only takes a name away, and a retired row nobody can
// delete would be a permanent tombstone.
func (s *Server) handleMember(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActor(w, r, true)
	if !ok {
		return
	}

	name := r.PathValue("name")
	if !a.operator && name == a.Username {
		writeError(w, http.StatusConflict, "cannot change your own seat")
		return
	}

	if r.Method == http.MethodDelete {
		m, ok := s.memberOf(w, r, a, name, anySeat)
		if !ok {
			return
		}

		s.removeMember(w, r, a, m)
		return
	}

	m, ok := s.memberOf(w, r, a, name, liveSeatOnly)
	if !ok {
		return
	}

	s.setMemberAdmin(w, r, a, m)
}

// purgeFlag parses ?purge (R5, RFC-0019 §14):
// ABSENT means false; PRESENT — even as the empty string, ?purge= with no
// value — must be a value strconv.ParseBool accepts (so "1" and "TRUE"
// purge exactly like "true"/"purge=true") — anything else, including
// empty, is a caller mistake (ok=false), never silently treated as false.
// r.URL.Query().Get cannot tell "absent" from "present but empty" (both
// answer ""), which is exactly the distinction this contract needs, so
// the query values map is read directly instead.
func purgeFlag(r *http.Request) (purge, ok bool) {
	values, present := r.URL.Query()["purge"]
	if !present {
		return false, true
	}

	v, err := strconv.ParseBool(values[0])
	if err != nil {
		return false, false
	}

	return v, true
}

// removeMember: DELETE /api/v1/tenant/members/{name}[?purge=true]. Removing
// an ordinary seat cascades its grants; the identity survives elsewhere.
// Removing an APPLICATION's _cluster seat is different on purpose
// (RFC-0019 §6.3, Q6): it RETIRES instead of removing — every
// authenticator on the identity is deleted so no further exchange
// succeeds, and the seat is kept, so the tenants that application created
// keep their link and stay operator-administered until re-linked. The
// asymmetry is the kind, not the tenant: a person or service an operator
// seats in _cluster (a future RFC-0015 operator) loses that seat like any
// other, because deleting ITS authenticators would reach the credentials
// it uses in tenants that have nothing to do with the cluster plane.
//
// F6 (RFC-0019 review): revoking is now IDEMPOTENT — a DELETE on an
// already-retired application changes nothing and answers 200 with
// already_revoked, never 404 — and purging is EXPLICIT, gated on its own
// ?purge=true rather than inferred from a second identical call: purge on
// a live seat is refused (409, revoke first), purge while any tenant still
// links to the seat is refused too (409 tenants_still_linked — see
// purgeApplication), and purge on a retired, unlinked seat
// removes the row (R5, RFC-0019 §14 review: the flag's value is parsed by
// purgeFlag, not compared to the literal "true").
func (s *Server) removeMember(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership) {
	purge, ok := purgeFlag(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "purge must be a boolean (true/false, 1/0)")
		return
	}

	if m.Kind != kindApplication && purge {
		// Refused rather than ignored: only an application's DELETE has
		// the two steps (retire, then purge) the flag distinguishes, so a
		// ?purge=true anywhere else is a caller who believes something
		// about this seat that is not true, and silently doing an
		// ordinary removal would confirm that belief.
		writeError(w, http.StatusBadRequest, "?purge=true applies to applications only; every other seat is removed outright")
		return
	}

	if m.Kind != kindApplication {
		s.removeOrdinaryMember(w, r, a, m)
		return
	}

	if purge {
		s.purgeApplication(w, r, a, m)
		return
	}

	s.revokeApplication(w, r, a, m)
}

// removeOrdinaryMember is the non-application DELETE: an outright removal.
//
// RFC-0023 §7 (the seat-removal hazard S8): removing a seat that still
// OWNS namespaces used to cascade every grant on them away
// (statefs_grant.membership_id is ON DELETE CASCADE) while leaving the
// pin's owner_membership_id dangling (no FK on that column, by design —
// schema.sql). namespaceNeedsGrant then gates every one of those
// namespaces for every non-admin seat with no grant left able to satisfy
// it, so only a tenant admin could still reach them — silently, with no
// refusal at the moment that caused it. This guard is the fix: refused
// (409, seat_owns_namespaces) for EVERY caller of this route — the
// operator acting in a tenant, a tenant admin, or an application holding
// member.create — naming how many namespaces would be orphaned, before
// anything is removed. The runbook (RFC-0023 Appendix A) moves a seat's
// namespaces to their new owner FIRST and removes the legacy seat last,
// which is exactly the order this refusal enforces rather than merely
// documents.
func (s *Server) removeOrdinaryMember(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership) {
	viaIdP, err := s.heldThroughIdentityProvider(r.Context(), m)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if viaIdP {
		s.disableIdentityProviderMember(w, r, a, m)
		return
	}

	owned, err := s.identity.NamespacesOwnedByCount(r.Context(), m.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if owned > 0 {
		writeErrorCode(w, http.StatusConflict, "seat_owns_namespaces",
			fmt.Sprintf("this seat still owns %d namespace(s); move or reassign them before removing it", owned))
		return
	}

	removed, err := s.identity.RemoveMembership(r.Context(), a.tenant.ID, m.Username, a.confinedApplication())
	if err != nil {
		if errors.Is(err, postgres.ErrLastAdmin) {
			writeErrorCode(w, http.StatusConflict, "last_admin", "the tenant's last admin cannot be removed or demoted")
			return
		}

		s.writeInternal(w, r, err)
		return
	}

	if !removed {
		writeError(w, http.StatusNotFound, "not a member")
		return
	}

	s.revokeInvitationsOf(r.Context(), a.tenant.ID, m.IdentityID)
	s.log.Info("member removed", "tenant", a.tenant.Slug, "username", m.Username)
	writeJSON(w, http.StatusOK, map[string]any{"removed": m.Username})
}

// disableIdentityProviderMember is the DELETE for a seat its identity
// provider decides (idtoken.go): the membership
// is retired and its binding disabled, both kept, so the next valid
// id_token re-activates the SAME identity and membership, grants and
// owned namespaces included. Nothing is orphaned, so S8's
// seat_owns_namespaces refusal does not apply. A claim-based activation
// rule (an issuer's scopes pattern, e.g. statefs:{tenant}:{seat}:active)
// is how a seat stays off: the provider stops issuing it.
func (s *Server) disableIdentityProviderMember(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership) {
	disabled, err := s.identity.DisableJWTMembership(r.Context(), a.tenant.ID, m.Username, a.confinedApplication())
	if err != nil {
		if errors.Is(err, postgres.ErrLastAdmin) {
			writeErrorCode(w, http.StatusConflict, "last_admin", "the tenant's last admin cannot be removed or demoted")
			return
		}

		s.writeInternal(w, r, err)
		return
	}

	if !disabled {
		writeError(w, http.StatusNotFound, "not a member")
		return
	}

	s.revokeInvitationsOf(r.Context(), a.tenant.ID, m.IdentityID)
	s.log.Info("member disabled (identity provider seat)", "tenant", a.tenant.Slug, "username", m.Username)
	writeJSON(w, http.StatusOK, map[string]any{"removed": m.Username, "disabled": true})
}

// revokeApplication is the idempotent half of F6: a live seat is retired;
// an already-retired one is reported back unchanged, with no store write.
func (s *Server) revokeApplication(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership) {
	if m.RetiredAt != nil {
		writeJSON(w, http.StatusOK, map[string]any{"revoked": m.Username, "already_revoked": true})
		return
	}

	retired, err := s.identity.RetireMembership(r.Context(), a.tenant.ID, m.Username)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !retired {
		writeError(w, http.StatusNotFound, "not a member")
		return
	}

	s.log.Info("application revoked", "tenant", a.tenant.Slug, "username", m.Username)
	writeJSON(w, http.StatusOK, map[string]any{"revoked": m.Username})
}

// purgeApplication is the explicit half of F6: only ever a RETIRED seat.
//
// Round three review (finding 1): purging also drops the D-A7 fence.
// statefs_tenant.created_by_membership_id is ON DELETE SET NULL (schema.sql),
// so purging a seat with tenants still linked to it moves every one of
// those tenants into the operator family — sameTenantFamily(nil, nil) is
// true — and RetireMembership never touched the credentials this
// application already minted onto people IN those tenants (only the
// application's OWN authenticators die at revoke), so those credentials
// would start entering operator tenants. Refused (409,
// tenants_still_linked) while any tenant still links here; the caller
// deletes those tenants first.
//
// The count is read fresh rather than pinned inside PurgeMembership's own
// statement, which is safe because only a LIVE seat creates tenants and
// this one is already retired. The one window left is an operator token
// this application was issued BEFORE the revoke: the cluster door reads
// claims, never the seat's retired_at (authorizeClusterScope), so such a
// token creates tenants until it expires. That window is RFC-0015's
// token-revocation problem, not this fence's — and a tenant created
// through it after the purge fails on the foreign key to the removed
// membership rather than re-linking anything.
func (s *Server) purgeApplication(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership) {
	if m.RetiredAt == nil {
		writeError(w, http.StatusConflict, "revoke before purging")
		return
	}

	linked, err := s.identity.TenantsCreatedBy(r.Context(), m.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if len(linked) > 0 {
		writeErrorCode(w, http.StatusConflict, "tenants_still_linked",
			"this application still created tenants; delete those tenants before purging its seat")
		return
	}

	removed, err := s.identity.PurgeMembership(r.Context(), a.tenant.ID, m.Username)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !removed {
		writeError(w, http.StatusNotFound, "not a member")
		return
	}

	s.log.Info("application purged", "tenant", a.tenant.Slug, "username", m.Username)
	writeJSON(w, http.StatusOK, map[string]any{"removed": m.Username})
}

// setMemberAdmin: PATCH /api/v1/tenant/members/{name} {is_admin} |
// {act_as}. The body carries exactly one of the two — is_admin (tenant
// self-service, unchanged) or act_as (RFC-0019 amendment §17, D-A12,
// operator-only) — never both: one decision per call keeps the audit
// line unambiguous about which grant just changed.
func (s *Server) setMemberAdmin(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership) {
	var req struct {
		IsAdmin *bool `json:"is_admin"`
		ActAs   *bool `json:"act_as"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {is_admin} or {act_as}")
		return
	}

	if req.IsAdmin != nil && req.ActAs != nil {
		writeError(w, http.StatusBadRequest, "name one of is_admin or act_as, not both")
		return
	}

	// Naming NEITHER is a 400 too (a review finding): before both fields
	// were pointers an empty body could only mean is_admin:false, so that
	// is what it did — a PATCH that says nothing quietly removing someone's
	// admin seat. Now that "absent" is distinguishable from "false", say so
	// rather than act on a guess.
	if req.IsAdmin == nil && req.ActAs == nil {
		writeError(w, http.StatusBadRequest, "body must name is_admin or act_as")
		return
	}

	if req.ActAs != nil {
		s.setMemberActAs(w, r, a, m, *req.ActAs)
		return
	}

	isAdmin := *req.IsAdmin

	// I-1: an application never holds is_admin, on ANY seat. handleMembers
	// refuses it at seating; without this, the operator could grant it
	// afterwards on the very same seat and every later token would carry
	// is_admin: true.
	if isAdmin && m.Kind == kindApplication {
		writeError(w, http.StatusBadRequest, "an application may never hold an admin seat")
		return
	}

	if _, err := s.identity.SetMembershipAdmin(r.Context(), a.tenant.ID, m.Username, isAdmin); err != nil {
		if errors.Is(err, postgres.ErrLastAdmin) {
			writeErrorCode(w, http.StatusConflict, "last_admin", "the tenant's last admin cannot be removed or demoted")
			return
		}

		s.writeInternal(w, r, err)
		return
	}

	if !isAdmin {
		s.revokeInvitationsOf(r.Context(), a.tenant.ID, m.IdentityID)
	}

	writeJSON(w, http.StatusOK, map[string]any{"username": m.Username, "is_admin": isAdmin})
}

// setMemberActAs: PATCH /api/v1/tenant/members/{name} {act_as} — the
// operator-only door onto RFC-0019 amendment §17's grant (D-A12). "An
// application granting itself delegation is the whole thing the design
// forbids", so this never reaches a tenant admin or an application: the
// caller must BE the operator (handleMember's tenantActor(adminOnly=true)
// already lets a tenant admin through for is_admin's own sake, and
// clusterSeatRoutes carries no PATCH row for this path at all — see
// clusterScopeFor — so an application calling it is refused 403 before
// setMemberAdmin is ever reached; the a.operator check below is what
// shuts the tenant-admin door the route table cannot).
//
// ?tenant= must resolve to _cluster and the named seat's kind must be
// application — act_as means nothing anywhere else, and reads outside
// those two are refused rather than silently accepted.
func (s *Server) setMemberActAs(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership, allowed bool) {
	if !a.operator {
		writeError(w, http.StatusForbidden, "act_as may only be granted by the operator")
		return
	}

	if a.tenant.Slug != postgres.ClusterTenantSlug {
		writeError(w, http.StatusBadRequest, "act_as only applies to a _cluster seat")
		return
	}

	if m.Kind != kindApplication {
		writeError(w, http.StatusBadRequest, "act_as only applies to an application seat")
		return
	}

	if _, err := s.identity.SetMembershipActAs(r.Context(), a.tenant.ID, m.Username, allowed); err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.log.Info("act_as set", "tenant", a.tenant.Slug, "username", m.Username, "act_as", allowed)
	writeJSON(w, http.StatusOK, map[string]any{"username": m.Username, "act_as": allowed})
}

// credentialStopsAtTheTenantEdge (SR-41, security review 2026-09-25): an
// admin's power over ANOTHER member's credential — a password reset, an
// authenticator's revocation — ends at this tenant's edge. A password is
// global (one row per identity) and a key works wherever the identity is
// seated, so an admin who could reset them for an identity that also
// holds a seat in another tenant would hold that tenant: seat the victim
// here by username (SR-26), reset, sign in there as them, admin caps and
// all. The rule: an admin may touch another member's credential only
// while every live seat that identity holds is in the admin's own tenant.
// The person (self) and the operator are untouched by it; an
// authenticator this tenant minted itself is this tenant's to revoke
// regardless (handleAuthenticatorDelete). Answers the refusal text, or
// "" when the actor may proceed.
func (s *Server) credentialStopsAtTheTenantEdge(ctx context.Context, a actor, m postgres.Membership) (string, error) {
	// The operator, the RFC-0015 operator seat (a cluster seat holding
	// manage; a confined application is already fenced to the identities
	// it created by applicationMayNameIdentity), and the person acting on
	// their own credential are outside this rule.
	if a.operator || (a.clusterSeated() && !a.confinedApplication()) || m.IdentityID == a.IdentityID {
		return "", nil
	}

	seats, err := s.identity.MembershipsOf(ctx, m.IdentityID)
	if err != nil {
		return "", err
	}

	for _, seat := range seats {
		if seat.TenantID != a.tenant.ID {
			return "this identity holds a seat in another tenant; its credentials are its own, or the operator's, to change", nil
		}
	}

	return "", nil
}

// handlePassword: POST /api/v1/tenant/members/{name}/password {password}
// — admins reset any person's; anyone resets their own.
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActorCap(w, r, auth.CapOwn, false)
	if !ok {
		return
	}

	// A password signs in with the seat's full power. A narrowed credential
	// (a read,own key) must not mint one: that turns a narrow key into the
	// full seat. So the caller needs read, write and own, and manage too
	// when its seat is an admin.
	need := []string{auth.CapRead, auth.CapWrite, auth.CapOwn}
	if a.IsAdmin {
		need = auth.AllCaps
	}
	for _, c := range need {
		if !a.operator && !a.Can(c) {
			writeError(w, http.StatusForbidden, "setting a password needs a credential that is not narrowed ("+strings.Join(need, ", ")+"); this one lacks "+c)
			return
		}
	}

	if refuseIdentityProviderSession(w, a) {
		return
	}

	// F5 (RFC-0019 review): a password is a credential like any other, so
	// the same no-mint-onto-a-retired-seat rule applies here as at the two
	// key routes — the fourth mint site, easily missed. Folded into the
	// live lookup itself now rather than a
	// separate liveMember call after.
	m, ok := s.selfOrAdmin(w, r, a, r.PathValue("name"), liveSeatOnly)
	if !ok {
		return
	}

	if m.Kind != "person" {
		writeError(w, http.StatusBadRequest, "service identities have no password")
		return
	}

	// A password is a durable credential (idtoken.go).
	if s.refuseDurableCredential(w, r, m.IdentityID) {
		return
	}

	// SR-41: a password is global, so an admin resets only a member
	// seated nowhere else.
	if refusal, err := s.credentialStopsAtTheTenantEdge(r.Context(), a, m); err != nil {
		s.writeInternal(w, r, err)
		return
	} else if refusal != "" {
		writeError(w, http.StatusForbidden, refusal)
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || req.Password == "" {
		writeError(w, http.StatusBadRequest, "body must be {password}")
		return
	}

	hash, err := auth.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "hash failed")
		return
	}

	if err := s.identity.SetPassword(r.Context(), m.IdentityID, hash, a.createdBy()); err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.logChange(r, "password set", seatChanger(a), "username", m.Username)
	writeJSON(w, http.StatusOK, map[string]any{"username": m.Username})
}

// ── authenticators ──────────────────────────────────────────────────────

// handleAuthenticators: GET ?username= (list) / POST {username?, kind,
// public_key?, alg?, label, expires_days} — /api/v1/tenant/authenticators.
// Self-service for your own; admins for any member. An api_key answers
// the raw key EXACTLY ONCE; a public_key registers material the client
// generated (the private half never arrives here).
func (s *Server) handleAuthenticators(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	// My own credentials are "what is mine" (cap own); another member's
	// need the admin seat + manage (selfOrAdmin).
	a, ok := s.tenantActorCap(w, r, auth.CapOwn, false)
	if !ok {
		return
	}

	if r.Method == http.MethodGet {
		// A retired seat's own authenticators are already gone
		// (RetireMembership deletes them); listing does not itself write
		// anything, so this stays the "any" lookup a retired seat's audit
		// trail still needs.
		m, ok := s.selfOrAdmin(w, r, a, r.URL.Query().Get("username"), anySeat)
		if !ok {
			return
		}

		list, err := s.identity.ListAuthenticators(r.Context(), m.IdentityID)
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		// Another member who is ALSO seated in another tenant: only the
		// credentials minted through THIS tenant (narrowed by a
		// review to mirror credentialStopsAtTheTenantEdge).
		// A member seated only here keeps showing everything, passwords
		// and legacy unstamped keys included. The operator and the member
		// themself always see everything.
		if !a.operator && m.IdentityID != a.IdentityID {
			elsewhere, err := s.seatedOutside(r.Context(), m.IdentityID, a.tenant.ID)
			if err != nil {
				s.writeInternal(w, r, err)
				return
			}

			if elsewhere {
				list = mintedIn(list, a.tenant.ID)
			}
		}

		if list == nil {
			list = []postgres.Authenticator{}
		}

		writeJSON(w, http.StatusOK, map[string]any{"authenticators": list})
		return
	}

	// A session from an id_token mints no durable credential for anybody;
	// through the RFC-0034 door it mints a sponsored one (sponsors.go).
	sponsored, allowed := s.credentialMintSponsor(w, r, a)
	if !allowed {
		return
	}

	var req struct {
		Username    string   `json:"username"`
		Kind        string   `json:"kind"`
		PublicKey   string   `json:"public_key"`
		Alg         string   `json:"alg"`
		Label       string   `json:"label"`
		Caps        []string `json:"caps"`
		ExpiresDays int      `json:"expires_days"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {username?, kind, public_key?, alg?, label, caps?, expires_days}")
		return
	}

	clusterSeat := a.tenant.Slug == postgres.ClusterTenantSlug
	caps, ok := normalizeCaps(req.Caps, clusterSeat)
	if !ok {
		writeError(w, http.StatusBadRequest, capsRefusal(clusterSeat))
		return
	}

	if !s.withinCaps(w, a, caps) {
		return
	}

	if sponsored && refuseSponsoredCaps(w, caps) {
		return
	}

	// R6 (RFC-0019 §14 review): D-A6's naming check now runs inside
	// memberOf, which selfOrAdmin calls — one fewer call site to keep in
	// sync (it was defensive here anyway: selfOrAdmin/memberOf already
	// bound req.Username to a member of a.tenant, itself a tenant this
	// application created, confinedTenant).
	//
	// F5 (RFC-0019 review): no minting onto a retired seat — folded into
	// the live lookup itself.
	m, ok := s.selfOrAdmin(w, r, a, req.Username, liveSeatOnly)
	if !ok {
		return
	}

	// SR-41, the third door: a key an admin mints for a member is a
	// credential of the IDENTITY, so an admin mints for another member
	// only while that member is seated nowhere else.
	if refusal, err := s.credentialStopsAtTheTenantEdge(r.Context(), a, m); err != nil {
		s.writeInternal(w, r, err)
		return
	} else if refusal != "" {
		writeError(w, http.StatusForbidden, refusal)
		return
	}

	// A sponsored credential goes to the caller's own seat or to a seat it
	// may sponsor; it stops with the caller's sign-ins, so the
	// provider-only rule below is not its gate (sponsors.go).
	if sponsored && s.refuseSponsoredCredentialTarget(w, r, a, m) {
		return
	}

	// An identity that signs in only through its identity provider holds
	// no durable credential (idtoken.go).
	if !sponsored && s.refuseDurableCredential(w, r, m.IdentityID) {
		return
	}

	// An application proves itself by a public key only (RFC-0019 §6.2:
	// an application key IS a public_key authenticator), and its key
	// carries scopes only (I-1).
	if m.Kind == kindApplication && req.Kind != KindPublicKey {
		writeError(w, http.StatusBadRequest, "an application proves itself by a public key only")
		return
	}

	if caps, ok = applicationCaps(w, m, req.Caps, caps); !ok {
		return
	}

	mint := func(c postgres.SponsoredCredential) (postgres.Authenticator, bool) {
		if sponsored {
			return s.mintSponsoredCredential(w, r, a, m, c, req.ExpiresDays)
		}

		rec, err := s.identity.AddAuthenticator(r.Context(), m.IdentityID, c.Kind, c.Alg, c.Material, c.KeyPrefix, c.Label, c.Caps, mintedInTenant(a), a.createdBy(), c.ExpiresAt)
		if err != nil {
			s.writeStoreRefusal(w, r, err)
			return postgres.Authenticator{}, false
		}

		return rec, true
	}

	switch req.Kind {
	case KindAPIKey:
		raw, hash, prefix, err := auth.GenerateKey()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "keygen failed")
			return
		}

		rec, ok := mint(postgres.SponsoredCredential{Kind: KindAPIKey, Material: hash, KeyPrefix: prefix, Label: req.Label, Caps: caps, ExpiresAt: auth.KeyExpiry(req.ExpiresDays)})
		if !ok {
			return
		}

		s.log.Info("api key issued", "tenant", a.tenant.Slug, "username", m.Username, "prefix", prefix, "sponsored", sponsored)
		writeJSON(w, http.StatusOK, map[string]any{"authenticator": rec, "key": raw})

	case KindPublicKey:
		alg := req.Alg
		if alg == "" {
			alg = "ed25519"
		}

		if !validPublicKey(alg, req.PublicKey) {
			writeError(w, http.StatusBadRequest, "public_key must be base64 raw key material of a supported alg (ed25519)")
			return
		}

		rec, ok := mint(postgres.SponsoredCredential{Kind: KindPublicKey, Alg: alg, Material: req.PublicKey, Label: req.Label, Caps: caps, ExpiresAt: auth.KeyExpiry(req.ExpiresDays)})
		if !ok {
			return
		}

		s.log.Info("public key registered", "tenant", a.tenant.Slug, "username", m.Username, "alg", alg, "label", req.Label, "sponsored", sponsored)
		writeJSON(w, http.StatusOK, map[string]any{"authenticator": rec})

	default:
		writeError(w, http.StatusBadRequest, "kind must be api_key or public_key (passwords: .../password)")
	}
}

// liveMember is F5's guard (RFC-0019 review): minting onto a RETIRED seat
// is refused — an application already revoked must not be handed a fresh
// credential or enrollment token merely because its identity row still
// exists. Round three review (finding 6): every write route now reaches
// this through memberOf/selfOrAdmin's own live parameter — the one door —
// rather than a hand-placed call apiece, which is exactly how
// setMemberAdmin and handleGrants's POST branch went uncovered. Refusals
// are written to w.
func liveMember(w http.ResponseWriter, m postgres.Membership) bool {
	if m.RetiredAt != nil {
		writeError(w, http.StatusNotFound, "not a live member")
		return false
	}

	return true
}

// mintedInTenant answers the tenant a mint happened in (RFC-0019 review
// F2) — read back at /auth/token to refuse a credential minted elsewhere
// from ever exchanging into _cluster. It is always the acting seat's own
// tenant: an operator confined to ?tenant=X, a tenant admin's own seat, or
// a cluster seat's confined tenant are all, uniformly, "the tenant this
// mint happened in".
func mintedInTenant(a actor) *string {
	id := a.tenant.ID
	return &id
}

// normalizeCaps validates a requested capability set; empty means the
// least-privilege default for a machine credential (read + write + own —
// no manage, so a leaked notebook key cannot wipe data). clusterSeat
// additionally accepts the RFC-0019 §6.2 scope names — valid ONLY when
// the target seat is _cluster, refused (this answers ok=false) on any
// tenant seat, exactly as §6.3 requires.
func normalizeCaps(caps []string, clusterSeat bool) ([]string, bool) {
	if len(caps) == 0 {
		return append([]string(nil), auth.DefaultCaps...), true
	}

	return dedupValidCaps(caps, func(c string) bool {
		return auth.ValidCap(c) || (clusterSeat && auth.ValidScope(c))
	})
}

// dedupValidCaps is the cap-validation loop normalizeCaps and
// applicationKeyCaps both ran on their own (RFC-0019 review cleanup):
// every name must satisfy valid, and duplicates collapse silently, in
// the order first seen. ok=false on the first invalid name.
func dedupValidCaps(caps []string, valid func(string) bool) ([]string, bool) {
	seen := map[string]bool{}
	out := make([]string, 0, len(caps))
	for _, c := range caps {
		if !valid(c) {
			return nil, false
		}

		if seen[c] {
			continue
		}

		seen[c] = true
		out = append(out, c)
	}

	return out, true
}

// capsRefusal is normalizeCaps' refusal in words, naming the vocabulary
// that was actually in force: a _cluster seat also accepts the RFC-0019
// scope names, and a reader of the error should not have to know that
// the same message means two different sets on two different seats.
func capsRefusal(clusterSeat bool) string {
	msg := "caps must be a subset of " + strings.Join(auth.AllCaps, ", ")
	if clusterSeat {
		msg += " or of the cluster-seat scopes " + strings.Join(auth.ClusterScopes, ", ")
	}

	return msg
}

// applicationKeyCaps answers the capabilities an APPLICATION's key may
// carry (RFC-0019 §6.2, I-1): scopes only. The tenant-plane words —
// read, write, own, manage — are never minted to an application, because
// write or manage would open the node plane (authorizeCluster) and
// manage would lift confinement (confinedTenant); its reach must stay
// exactly its scopes. Empty asks for every scope, the least surprising
// default for a provisioning caller that an operator is enrolling.
func applicationKeyCaps(asked []string) ([]string, bool) {
	if len(asked) == 0 {
		return append([]string(nil), auth.ClusterScopes...), true
	}

	return dedupValidCaps(asked, auth.ValidScope)
}

// applicationKeyRefusal is applicationKeyCaps' refusal in words.
func applicationKeyRefusal() string {
	return "an application key carries scopes only: " + strings.Join(auth.ClusterScopes, ", ")
}

// applicationCaps narrows caps to the RFC-0019 §6.2 scope vocabulary when
// the target seat is an application (I-1) — shared by handleAuthenticators
// and handleEnrollTokens (RFC-0019 review cleanup: the two duplicated this
// branch verbatim). Any other kind keeps fallback unchanged. Refusals are
// written to w.
func applicationCaps(w http.ResponseWriter, m postgres.Membership, requested, fallback []string) ([]string, bool) {
	if m.Kind != kindApplication {
		return fallback, true
	}

	caps, ok := applicationKeyCaps(requested)
	if !ok {
		writeError(w, http.StatusBadRequest, applicationKeyRefusal())
		return nil, false
	}

	return caps, true
}

// validPublicKey checks alg support and raw key length.
func validPublicKey(alg, b64 string) bool {
	size, ok := supportedAlgs[alg]
	if !ok {
		return false
	}

	raw, err := base64.StdEncoding.DecodeString(b64)
	return err == nil && len(raw) == size
}

// handleAuthenticatorDelete: DELETE /api/v1/tenant/authenticators/{id}?username=
// — revoke one (self, or admins for any member).
func (s *Server) handleAuthenticatorDelete(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActorCap(w, r, auth.CapOwn, false)
	if !ok {
		return
	}

	// Removing a credential only narrows what a seat can do, retired or
	// not, so this stays the "any" lookup.
	m, ok := s.selfOrAdmin(w, r, a, r.URL.Query().Get("username"), anySeat)
	if !ok {
		return
	}

	// SR-41: a key works wherever the identity is seated, so an admin
	// revokes another member's only when that member is seated nowhere
	// else — except a key THIS tenant minted, which is this tenant's to
	// take back whatever else the identity holds.
	if refusal, err := s.credentialStopsAtTheTenantEdge(r.Context(), a, m); err != nil {
		s.writeInternal(w, r, err)
		return
	} else if refusal != "" {
		mintedHere, err := s.authenticatorMintedIn(r.Context(), a.tenant.ID, m.IdentityID, r.PathValue("id"))
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		if !mintedHere {
			writeError(w, http.StatusForbidden, refusal)
			return
		}
	}

	removed, err := s.identity.DeleteAuthenticator(r.Context(), m.IdentityID, r.PathValue("id"))
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !removed {
		writeError(w, http.StatusNotFound, "unknown authenticator")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"revoked": r.PathValue("id")})
}

// seatedOutside answers whether identityID holds a live seat in a
// tenant other than tenantID.
func (s *Server) seatedOutside(ctx context.Context, identityID, tenantID string) (bool, error) {
	seats, err := s.identity.MembershipsOf(ctx, identityID)
	if err != nil {
		return false, err
	}

	for _, seat := range seats {
		if seat.TenantID != tenantID {
			return true, nil
		}
	}

	return false, nil
}

// atTheTenantEdge narrows a credential list the way the authenticators
// listing does, for every member but the caller: a member also seated
// elsewhere shows only what was minted through tenantID.
func (s *Server) atTheTenantEdge(ctx context.Context, callerIdentityID, tenantID string, creds []postgres.Authenticator) ([]postgres.Authenticator, error) {
	elsewhere := map[string]bool{}
	checked := map[string]bool{}
	out := creds[:0]
	for _, c := range creds {
		if c.IdentityID == callerIdentityID {
			out = append(out, c)
			continue
		}

		if !checked[c.IdentityID] {
			e, err := s.seatedOutside(ctx, c.IdentityID, tenantID)
			if err != nil {
				return nil, err
			}

			checked[c.IdentityID], elsewhere[c.IdentityID] = true, e
		}

		if !elsewhere[c.IdentityID] || (c.MintedInTenantID != nil && *c.MintedInTenantID == tenantID) {
			out = append(out, c)
		}
	}

	return out, nil
}

// mintedIn keeps the authenticators minted through tenantID.
func mintedIn(list []postgres.Authenticator, tenantID string) []postgres.Authenticator {
	out := []postgres.Authenticator{}
	for _, c := range list {
		if c.MintedInTenantID != nil && *c.MintedInTenantID == tenantID {
			out = append(out, c)
		}
	}

	return out
}

// authenticatorMintedIn answers whether authenticator id, on identity
// identityID, was minted through tenant tenantID (SR-41: the one case an
// admin may revoke a credential of a member seated elsewhere).
func (s *Server) authenticatorMintedIn(ctx context.Context, tenantID, identityID, id string) (bool, error) {
	creds, err := s.identity.TenantAuthenticators(ctx, tenantID)
	if err != nil {
		return false, err
	}

	for _, c := range creds {
		if c.ID == id && c.IdentityID == identityID && c.MintedInTenantID != nil && *c.MintedInTenantID == tenantID {
			return true, nil
		}
	}

	return false, nil
}

// ── enrollment (fleet bootstrap) ────────────────────────────────────────

// handleEnrollTokens: POST /api/v1/tenant/enroll-tokens {username} —
// admin mints a single-use, short-lived token bound to a member identity;
// the service presents it ONCE at /auth/enroll with its own public key.
func (s *Server) handleEnrollTokens(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActor(w, r, true)
	if !ok {
		return
	}

	// An id_token session mints only agent enrollment, sponsored, in a
	// self-service tenant (sponsors.go); every other id_token session is
	// refused here as before.
	sponsored, allowed := s.agentMintSponsor(w, r, a)
	if !allowed {
		return
	}

	var req struct {
		Username string   `json:"username"`
		Caps     []string `json:"caps"`
		// §1a: an optional second secret that never travels in the URL.
		Passphrase         string `json:"passphrase"`
		GeneratePassphrase bool   `json:"generate_passphrase"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || req.Username == "" {
		writeError(w, http.StatusBadRequest, "body must be {username, caps?, passphrase?, generate_passphrase?}")
		return
	}

	// The admin binds the capabilities at mint; the enrolling host may
	// only narrow them. They become the enrolled key's caps and so the
	// caps of every acting token that key exchanges for. On a _cluster
	// seat these may be the RFC-0019 §6.2 scopes — how an operator mints
	// an application's own enrollment URL.
	clusterSeat := a.tenant.Slug == postgres.ClusterTenantSlug
	caps, ok := normalizeCaps(req.Caps, clusterSeat)
	if !ok {
		writeError(w, http.StatusBadRequest, capsRefusal(clusterSeat))
		return
	}

	if !s.withinCaps(w, a, caps) {
		return
	}

	if sponsored && refuseSponsoredCaps(w, caps) {
		return
	}

	// R6 (RFC-0019 §14 review): D-A6's naming check now runs inside
	// memberOf itself.
	//
	// F5 (RFC-0019 review): no minting onto a retired seat — folded into
	// the live lookup itself.
	m, ok := s.memberOf(w, r, a, req.Username, liveSeatOnly)
	if !ok {
		return
	}

	if sponsored && s.refuseSponsoredTarget(w, r, a, m) {
		return
	}

	// SR-41: an enrollment token becomes a key of the identity, so the
	// same edge as a mint applies.
	if refusal, err := s.credentialStopsAtTheTenantEdge(r.Context(), a, m); err != nil {
		s.writeInternal(w, r, err)
		return
	} else if refusal != "" {
		writeError(w, http.StatusForbidden, refusal)
		return
	}

	// An enrollment token becomes a durable key (idtoken.go). A sponsored
	// one enrolls a seat the caller sponsors (refuseSponsoredTarget), whose
	// key stops with its sponsor, so the provider-only rule is not its
	// gate: that seat may already hold a sponsored credential (RFC-0034).
	if !sponsored && s.refuseDurableCredential(w, r, m.IdentityID) {
		return
	}

	// An application's enrollment token binds scopes only (RFC-0019 §6.2,
	// I-1); empty means every scope.
	if caps, ok = applicationCaps(w, m, req.Caps, caps); !ok {
		return
	}

	shownPhrase, passHash, ok := resolvePassphrase(w, req.Passphrase, req.GeneratePassphrase)
	if !ok {
		return
	}

	raw, hash, err := randomToken("en_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "token generation failed")
		return
	}

	exp := time.Now().Add(enrollmentTTL)
	if err := s.createEnrollmentToken(r.Context(), a, m, sponsored, hash, caps, exp, passHash); err != nil {
		s.writeInternal(w, r, err)
		return
	}

	// The enrollment URL names the INSTALLATION (this directory) and
	// carries the token in the fragment — never in path or query, so no
	// server or proxy log sees it. One string is all a host needs:
	//   statefs enroll <url>
	// A passphrase (§1a), when one was set, is the second half and travels
	// by a second channel — never in this URL.
	protected := passHash != ""
	s.log.Info("enrollment token minted", "tenant", a.tenant.Slug, "username", m.Username, "caps", caps,
		"passphrase_required", protected)
	out := map[string]any{
		"token": raw, "enroll_url": protectedURL(s.publicBase(r), protected) + raw,
		"username": m.Username, "caps": caps, "expires_at": exp.Unix(),
		"passphrase_required": protected,
	}
	if shownPhrase != "" {
		out["passphrase"] = shownPhrase
	}

	if advice := mintAdvice(protected); advice != "" {
		out["advice"] = advice
	}

	writeJSON(w, http.StatusOK, out)
}

// createEnrollmentToken stores a minted token: sponsored by the minting
// seat when an identity-provider session minted it (sponsors.go), plain
// otherwise.
func (s *Server) createEnrollmentToken(ctx context.Context, a actor, m postgres.Membership, sponsored bool, hash string, caps []string, exp time.Time, passHash string) error {
	if !sponsored {
		return s.identity.CreateEnrollmentToken(ctx, hash, m.IdentityID, mintedInTenant(a), a.createdBy(), caps, exp, passHash)
	}

	return s.sponsors.CreateSponsoredEnrollmentToken(ctx, hash, m.IdentityID, a.tenant.ID, a.IdentityID, a.MembershipID, caps, exp, passHash)
}

// enrollRequest is the /auth/enroll body, shared by both token kinds.
// `username` and `proof` are the invitation fields (invitations.go);
// `proof` is REQUIRED for an `in_` token and ignored for an `en_` one,
// whose single use and short life are its own proof.
type enrollRequest struct {
	Token     string   `json:"token"`
	PublicKey string   `json:"public_key"`
	Alg       string   `json:"alg"`
	Label     string   `json:"label"`
	Caps      []string `json:"caps"`
	Username  string   `json:"username"`
	Proof     string   `json:"proof"`

	// Passphrase is the optional second secret (§1a). It rides in the
	// BODY, never in the URL, which is the whole point of it.
	Passphrase string `json:"passphrase"`
}

// handleEnrollTokenRevoke: POST /api/v1/tenant/enroll-tokens/revoke
// {token} — the holder of an enrollment URL that will not be used (a
// rollback: an application's failed workspace connect) takes it back
// before its fifteen minutes run out. The raw token is the handle, in the
// body and never the path or query, because the store keeps only its hash
// and that is exactly what a mint's caller holds. The gate is the mint's:
// the mint scope, the same acting rules, and only a token minted in the
// caller's own tenant. The answer is 204 whatever the token's state —
// revoked, unknown, used, expired, or another tenant's — so the route is
// idempotent for a rollback and tells nobody whether a token was redeemed.
// Two consequences worth saying: the operator, whose actor carries no
// tenant of its own unless confined with ?tenant=, revokes nothing and
// is answered the same 204; and a token minted before the minted-in
// column existed (NULL) cannot be revoked by anyone — its fifteen
// minutes are what bound it.
func (s *Server) handleEnrollTokenRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActor(w, r, true)
	if !ok {
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || req.Token == "" {
		writeError(w, http.StatusBadRequest, "body must be {token}")
		return
	}

	revoked, err := s.identity.RevokeEnrollmentToken(r.Context(), auth.HashKey(req.Token), mintedInTenant(a))
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if revoked {
		s.log.Info("enrollment token revoked", "tenant", a.tenant.Slug)
	}

	w.WriteHeader(http.StatusNoContent)
}

// handleEnroll: POST /auth/enroll {token, public_key, alg, label} —
// unauthenticated by design (the token IS the credential): burns the
// token and registers the presented public key on its identity. An
// invitation token (`in_…`) instead CREATES the principal — the server
// tells the kinds apart by prefix, never by guessing.
func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	var req enrollRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || req.Token == "" {
		writeError(w, http.StatusBadRequest, "body must be {token, public_key, alg?, label, caps?, username?, proof?}")
		return
	}

	if req.Alg == "" {
		req.Alg = "ed25519"
	}

	if !validPublicKey(req.Alg, req.PublicKey) {
		writeError(w, http.StatusBadRequest, "public_key must be base64 raw key material of a supported alg (ed25519)")
		return
	}

	if strings.HasPrefix(req.Token, invitationPrefix) {
		s.redeemInvitation(w, r, req)
		return
	}

	// The passphrase gate runs BEFORE the burn (§1a): unlike a caps
	// widening, a passphrase miss is retryable, so the token survives it.
	// The peek is not a consumption — the burn below is still the atomic
	// single-use gate, so nothing here opens a double-redemption window.
	tokenHash := auth.HashKey(req.Token)
	passHash, live, err := s.identity.EnrollmentTokenGate(r.Context(), tokenHash)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if live && !s.checkTokenPassphrase(w, r, passHash, req.Passphrase, passphraseAttempts{
		reserve: func(ctx context.Context) (bool, error) {
			return s.identity.ReserveEnrollmentAttempt(ctx, tokenHash, auth.MaxPassphraseAttempts)
		},
		settle: func(ctx context.Context, hit bool) (bool, error) {
			return s.identity.SettleEnrollmentAttempt(ctx, tokenHash, auth.MaxPassphraseAttempts, hit)
		},
	}) {
		return
	}

	// The redeemed authenticator copies the token's own minted-in tenant
	// (F2); R2's family data is recomputed fresh from THAT authenticator at
	// its own next exchange, so it is not needed here.
	identityID, bound, mintedInTenantID, ok, err := s.identity.ConsumeEnrollmentToken(r.Context(), tokenHash)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !ok {
		writeError(w, http.StatusUnauthorized, "invalid, expired, or used enrollment token")
		return
	}

	// The token's caps are the ceiling: the host takes them as-is or asks
	// for fewer. (The token is burnt either way — a refused widening is
	// not retryable, which is the point.)
	caps, ok := narrowCaps(bound, req.Caps)
	if !ok {
		writeError(w, http.StatusForbidden, "caps may only narrow what the enrollment token grants: "+strings.Join(bound, ","))
		return
	}

	// F2 (RFC-0019 review): an `en_` redemption copies the token's own
	// minted-in tenant onto the authenticator it creates — NULL for a
	// legacy pre-column token.
	rec, err := s.identity.AddAuthenticator(r.Context(), identityID, KindPublicKey, req.Alg, req.PublicKey, "", req.Label, caps, mintedInTenantID, nil, nil)
	if err != nil {
		s.writeStoreRefusal(w, r, err)
		return
	}

	s.log.Info("enrolled public key", "username", rec.Username, "alg", req.Alg, "label", req.Label)
	writeJSON(w, http.StatusOK, map[string]any{"authenticator": rec})
}

// randomToken mints a high-entropy token with a display prefix and its
// storage hash.
func randomToken(prefix string) (raw, hash string, err error) {
	var b [32]byte
	if _, err = rand.Read(b[:]); err != nil {
		return "", "", err
	}

	raw = prefix + base64.RawURLEncoding.EncodeToString(b[:])
	return raw, auth.HashKey(raw), nil
}

// ── grants ──────────────────────────────────────────────────────────────

// handleGrants: GET (list; ?namespace= and ?username= narrow it) / POST
// {username, namespace, access, kinds?} / DELETE ?username=&namespace= —
// admin-gated; grants attach to the member's SEAT in this tenant and the
// namespace must belong to the tenant.
func (s *Server) handleGrants(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	// Owners share what they own (cap own); admins share anything (cap
	// manage + the seat). PERMISSIONS.md §5 rule 3.
	a, ok := s.tenantActorCap(w, r, auth.CapOwn, false)
	if !ok {
		return
	}

	// RFC-0019 §15.4 (D-A8): tenantAdminPower folds the confined-cluster-
	// seat case in, so an application granting or listing its own tenant's
	// grants is the tenant's admin here exactly as it is in selfOrAdmin —
	// one predicate, not two spellings of the same rule.
	admin := tenantAdminPower(a)
	switch r.Method {
	case http.MethodGet:
		grants, err := s.identity.ListGrants(r.Context(), a.tenant.ID)
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		if !admin {
			grants = s.grantsOnMine(r, a, grants)
		}

		// The filters run AFTER the wall: they narrow what the caller may
		// already see, never widen it.
		grants = filterGrants(grants, r.URL.Query().Get("namespace"), r.URL.Query().Get("username"))
		if grants == nil {
			grants = []postgres.Grant{}
		}

		writeJSON(w, http.StatusOK, map[string]any{"grants": grants})

	case http.MethodDelete:
		ns := r.URL.Query().Get("namespace")
		if !admin && !s.ownsNamespace(w, r, a, ns) {
			return
		}

		// A retired seat can still lose a grant. Rule 8: when a team
		// grants this namespace, only an administrator with manage,
		// or the operator, may delete the direct row. The text names
		// the team.
		m, ok := s.memberOf(w, r, a, r.URL.Query().Get("username"), anySeat)
		if !ok {
			return
		}

		if s.refuseDirectOverTeam(w, r, a, m.ID, ns) {
			return
		}

		removed, err := s.identity.DeleteGrant(r.Context(), m.ID, ns)
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		if !removed {
			writeError(w, http.StatusNotFound, "unknown grant")
			return
		}

		s.logChange(r, "grant removed", seatChanger(a), "username", m.Username, "namespace", ns)
		writeJSON(w, http.StatusOK, map[string]any{"revoked": map[string]string{"username": m.Username, "namespace": ns}})

	default:
		var req struct {
			Username  string `json:"username"`
			Namespace string `json:"namespace"`
			Access    string `json:"access"`
			// Kinds (RFC-0035) is a pointer: no field keeps the kinds
			// that a write grant has, and [] removes them.
			Kinds *[]string `json:"kinds,omitempty"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<12)).Decode(&req); err != nil || req.Username == "" || req.Namespace == "" {
			writeError(w, http.StatusBadRequest, "body must be {username, namespace, access, kinds?}")
			return
		}

		if req.Access != ticket.VerbRead && req.Access != ticket.VerbWrite && req.Access != cluster.GrantNone {
			writeError(w, http.StatusBadRequest, "access must be read, write, or none")
			return
		}

		// A direct none stores no kinds. A list that is not empty is
		// refused here, so an owner who sends kinds gets 400, not the
		// administrator-only refusal. An omitted field or an empty list
		// is no kinds. PERMISSIONS.md §5.8.
		if req.Access == cluster.GrantNone {
			if req.Kinds != nil && len(*req.Kinds) > 0 {
				writeError(w, http.StatusBadRequest, "a grant of none has no kinds")
				return
			}

			req.Kinds = nil
		}

		if req.Kinds != nil && !s.mayGrantKinds(w, a, req.Access, *req.Kinds) {
			return
		}

		// An owner grants read or write only up to the caps they hold.
		// none grants nothing, so it needs no access cap. own is the
		// door above. PERMISSIONS.md §5.8.
		if req.Access == cluster.GrantNone {
			if !admin && !s.ownsNamespace(w, r, a, req.Namespace) {
				return
			}
		} else if !admin && (!s.ownsNamespace(w, r, a, req.Namespace) || !a.Can(req.Access)) {
			if a.Can(req.Access) {
				return
			}

			writeError(w, http.StatusForbidden, "this credential lacks the "+req.Access+" capability it would grant")
			return
		}

		// Round three review (finding 6): granting IS taking on a seat, so
		// this is a write path — a retired seat 404s instead of quietly
		// receiving a fresh grant it can never use but that outlives it in
		// the ledger.
		m, ok := s.memberOf(w, r, a, req.Username, liveSeatOnly)
		if !ok {
			return
		}

		tenantID, _, found, err := s.identity.NamespaceOwner(r.Context(), req.Namespace)
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		if !found || tenantID != a.tenant.ID {
			writeError(w, http.StatusNotFound, "namespace not in this tenant")
			return
		}

		// A deleted namespace takes no new grants: its grantees see
		// nothing while it is in the trash (trash.go).
		if s.refuseIfTrashed(w, r, req.Namespace) {
			return
		}

		if s.refuseDirectOverTeam(w, r, a, m.ID, req.Namespace) {
			return
		}

		err = s.putGrant(r.Context(), m.ID, req.Namespace, req.Access, req.Kinds, a.createdBy())
		if errors.Is(err, postgres.ErrNamespaceNotPinned) { // it moved or was deleted after the checks above
			writeError(w, http.StatusNotFound, "namespace not in this tenant")
			return
		}

		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		s.logChange(r, "grant set", seatChanger(a), "username", m.Username, "namespace", req.Namespace, "access", req.Access)
		if req.Access == cluster.GrantNone {
			// none stores no kinds. Say so, including when the old grant
			// had kinds. That change writes no "grant kinds set" line.
			s.logChange(r, "grant kinds cleared", seatChanger(a), "username", m.Username, "namespace", req.Namespace)
		} else if req.Kinds != nil {
			s.logChange(r, "grant kinds set", seatChanger(a), "username", m.Username, "namespace", req.Namespace, "kinds", *req.Kinds)
		}

		writeJSON(w, http.StatusOK, map[string]any{"granted": req})
	}
}

// kindApplication is the RFC-0019 identity kind: a non-human caller at
// the cluster plane, seated ONLY in _cluster, proven by application keys
// (ordinary public_key authenticators) whose caps are its scopes. Named
// separately from "service" because the repo already uses that word for
// a different identity kind and for the limited Service cluster
// credential (server.go).
const kindApplication = "application"

// The identity kinds (RFC-0011 §12, §13; RFC-0019 for application). A
// person signs in and may be an admin; a service, agent, or application
// is KEYS-ONLY — it proves itself with an api key or a public key
// (enrolled or registered), never a password. An agent differs from a
// service by intent — it acts for someone — and gains delegation
// (acts_for, actor claim) when §13 lands. An application differs from
// both by WHERE it is seated (only _cluster) and never holds is_admin.
func validKind(kind string) bool {
	return kind == "person" || kind == "service" || kind == "agent" || kind == kindApplication
}

func keysOnly(kind string) bool {
	return kind != "person"
}

// withinCaps refuses minting a credential stronger than the minter's
// own: a narrowed key never escalates by issuing itself a wider one.
// Operators are unbounded. An application acting on a tenant IT CREATED
// is unbounded too, for the same reason an admin creating a brand-new
// tenant is: the confinement in clusterSeatActor (own it, or hold
// manage) is the real gate here, and a scope vocabulary (tenant.create,
// enroll.mint, …) has no read/write/own/manage member to compare
// against — an application minting a member's enrollment token could
// otherwise never grant it read or write at all. Minting caps ONTO the
// _cluster seat itself (another application's key) stays bounded by
// what this seat actually holds (RFC-0019 §6.3: "a cluster seat mints no
// scope it does not hold"). Refusals are written to w.
func (s *Server) withinCaps(w http.ResponseWriter, a actor, caps []string) bool {
	if a.operator || (a.clusterSeated() && a.tenant.Slug != postgres.ClusterTenantSlug) {
		return true
	}

	for _, c := range caps {
		if !a.Can(c) {
			writeError(w, http.StatusForbidden, "cannot mint the "+c+" capability: this credential does not hold it")
			return false
		}
	}

	return true
}

// ownsNamespace answers whether the actor's seat owns a namespace in its
// tenant; refusals are written to w.
func (s *Server) ownsNamespace(w http.ResponseWriter, r *http.Request, a actor, ns string) bool {
	tenantID, owner, found, err := s.identity.NamespaceOwner(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return false
	}

	if !found || tenantID != a.tenant.ID {
		writeError(w, http.StatusNotFound, "namespace not in this tenant")
		return false
	}

	if owner == nil || (*owner != a.MembershipID && !s.sponsorOwns(r, a, owner)) {
		writeError(w, http.StatusForbidden, "only the namespace's owner, its sponsor, or a tenant admin may share it")
		return false
	}

	return true
}

// filterGrants keeps the grants on one namespace and/or to one member;
// an empty filter keeps everything.
func filterGrants(grants []postgres.Grant, namespace, username string) []postgres.Grant {
	if namespace == "" && username == "" {
		return grants
	}

	var out []postgres.Grant
	for _, g := range grants {
		if namespace != "" && g.Namespace != namespace {
			continue
		}

		if username != "" && g.Username != username {
			continue
		}

		out = append(out, g)
	}

	return out
}

// grantsOnMine keeps the grants on namespaces the actor owns.
func (s *Server) grantsOnMine(r *http.Request, a actor, grants []postgres.Grant) []postgres.Grant {
	mine := map[string]bool{}
	var out []postgres.Grant
	for _, g := range grants {
		own, seen := mine[g.Namespace]
		if !seen {
			_, owner, found, err := s.identity.NamespaceOwner(r.Context(), g.Namespace)
			own = err == nil && found && owner != nil && *owner == a.MembershipID
			mine[g.Namespace] = own
		}

		if own {
			out = append(out, g)
		}
	}

	return out
}

// narrowCaps answers the caps an enrolling host ends up with: the
// token's own when it asks for nothing, else its subset request. The
// name-validity pass always allows RFC-0019 scope names here — safe
// regardless of which seat this token belongs to, because the SUBSET
// check right below is the real gate: nothing not already in `bound`
// (validated seat-aware at MINT time) ever survives it.
func narrowCaps(bound, asked []string) ([]string, bool) {
	if len(asked) == 0 {
		return bound, true
	}

	allowed := map[string]bool{}
	for _, c := range bound {
		allowed[c] = true
	}

	out, ok := normalizeCaps(asked, true)
	if !ok {
		return nil, false
	}

	for _, c := range out {
		if !allowed[c] {
			return nil, false
		}
	}

	return out, true
}

// publicBase is the directory's address as clients reach it: PublicURL
// when configured, else what the ingress forwarded (scheme + host).
func (s *Server) publicBase(r *http.Request) string {
	if s.PublicURL != "" {
		return strings.TrimRight(s.PublicURL, "/")
	}

	scheme := r.Header.Get("X-Forwarded-Proto")
	if scheme == "" {
		scheme = "http"
		if r.TLS != nil {
			scheme = "https"
		}
	}

	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}

	return scheme + "://" + host
}

// ── the identity graph (RFC-0012 §4) ────────────────────────────────────

// handleGraph: GET /api/v1/tenant/graph — one aggregate read for the
// console's canvas (RFC-0012 §4, revised): members, credentials and
// grants as lists (bounded by seats and keys); namespaces and sessions as
// COUNTS — a tenant may hold millions of either, so the canvas draws one
// node per kind and a click pages through /namespaces?q= and /sessions.
// Admins (and the operator with ?tenant=) see every seat; a non-admin sees
// their own seat, credentials, grants and counts, and namespace_count is
// the namespaces they can open, not the tenant's total.
func (s *Server) handleGraph(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActorCap(w, r, auth.CapRead, false)
	if !ok {
		return
	}

	ctx := r.Context()
	members, err := s.identity.ListMemberships(ctx, a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	nsTotal, owned, err := s.identity.TenantNamespaceStats(ctx, a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	sessionCounts, err := s.identity.CountLiveSessions(ctx, a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	granted, err := s.identity.TenantGrantCounts(ctx, a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	grants, err := s.identity.ListGrants(ctx, a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	var creds []postgres.Authenticator
	if a.IsAdmin {
		creds, err = s.identity.TenantAuthenticators(ctx, a.tenant.ID)
		// The same tenant edge as the authenticators listing: another tenant's credentials of a member seated there
		// too never show in this tenant's graph.
		if err == nil && !a.operator {
			creds, err = s.atTheTenantEdge(ctx, a.IdentityID, a.tenant.ID, creds)
		}
	} else {
		// Own seat only: the member list narrows to self, credentials are
		// the caller's, grants and counts are those on the caller's seat.
		self := members[:0]
		for _, m := range members {
			if m.ID == a.MembershipID {
				self = append(self, m)
			}
		}

		members = self
		mine := grants[:0]
		for _, g := range grants {
			if g.MembershipID == a.MembershipID {
				mine = append(mine, g)
			}
		}

		grants = mine

		// The namespaces node counts what this seat can open: the same
		// narrowed set its namespace search lists (tenantNamespaceBase,
		// D-A10: owned, granted, sponsored, operator-made). The tenant's
		// total would both disagree with every page the member can open
		// and tell them how many namespaces they are not shown.
		visible, cerr := s.identity.NamespaceClassCounts(ctx, postgres.TenantNamespaceFilter{TenantID: a.tenant.ID, Viewer: viewerFor(a)})
		if cerr != nil {
			s.writeInternal(w, r, cerr)
			return
		}

		nsTotal = visible.All
		owned = map[string]int{a.MembershipID: owned[a.MembershipID]}
		granted = map[string]map[string]int{a.MembershipID: granted[a.MembershipID]}
		sessionCounts = map[string]int{a.MembershipID: sessionCounts[a.MembershipID]}
		creds, err = s.identity.ListAuthenticators(ctx, a.IdentityID)
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if members == nil {
		members = []postgres.Membership{}
	}

	if creds == nil {
		creds = []postgres.Authenticator{}
	}

	// A direct none is not an edge. Neither is a team grant on that seat
	// and namespace: the none is the whole access, and the edge would
	// name a namespace the seat cannot open. This holds when the pin is
	// in the trash, because the list still contains that none. The grant
	// list still returns those rows. Counts keep only read and write.
	grants = graphGrantEdges(grants)
	for _, byAccess := range granted {
		delete(byAccess, cluster.GrantNone)
		delete(byAccess, "")
	}

	if grants == nil {
		grants = []postgres.Grant{}
	}

	// A seat with no grants still gets an entry, so the console reads
	// {read: 0, write: 0} rather than a missing key.
	for _, m := range members {
		if granted[m.ID] == nil {
			granted[m.ID] = map[string]int{}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"tenant": a.tenant, "members": members, "authenticators": creds, "grants": grants,
		"namespace_count": nsTotal, "owned_counts": owned, "granted_counts": granted, "session_counts": sessionCounts,
		"page_cap": postgres.PageCap, "viewer": a.Identity,
	})
}

// graphGrantEdges is the graph's grant edges. A direct none drops out,
// and so does every team grant on that seat and namespace. A direct
// read or write stays, and a team grant beside it stays: the seat can
// open that namespace.
func graphGrantEdges(grants []postgres.Grant) []postgres.Grant {
	hidden := map[string]bool{}
	for _, g := range grants {
		if g.Source == cluster.GrantSourceDirect && (g.Access == cluster.GrantNone || g.Access == "") {
			hidden[g.MembershipID+"\x00"+g.Namespace] = true
		}
	}

	out := make([]postgres.Grant, 0, len(grants))
	for _, g := range grants {
		if g.Access == cluster.GrantNone || g.Access == "" {
			continue
		}

		if hidden[g.MembershipID+"\x00"+g.Namespace] {
			continue
		}

		out = append(out, g)
	}

	return out
}

// handleSessions: GET /api/v1/tenant/sessions?membership=&limit=&offset=
// — one page of live sessions (the click behind a member's sessions
// node). A non-admin only ever sees their own seat's.
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActorCap(w, r, auth.CapRead, false)
	if !ok {
		return
	}

	membership := r.URL.Query().Get("membership")
	if !a.IsAdmin {
		membership = a.MembershipID
	}

	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	sessions, err := s.identity.LiveSessions(r.Context(), a.tenant.ID, membership, limit, offset)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if sessions == nil {
		sessions = []postgres.Session{}
	}

	writeJSON(w, http.StatusOK, map[string]any{"sessions": sessions, "count": len(sessions), "limit": limit, "offset": offset, "page_cap": postgres.PageCap})
}

// ── the credential exchange ─────────────────────────────────────────────

// tokenExchangeRequest is POST /auth/token's body. ActAs/Admin/Caps
// (RFC-0019 amendment §17, D-A12) mean something only together with
// ActAs; an ordinary exchange that never sets it behaves exactly as
// before — Tenant keeps its ordinary meaning (which of the caller's own
// memberships to pick) unless ActAs is set, in which case it names the
// TARGET tenant instead, since an application's own seat needs no
// disambiguation (it is _cluster, always).
type tokenExchangeRequest struct {
	APIKey    string   `json:"api_key"`
	Username  string   `json:"username"`
	Password  string   `json:"password"`
	Assertion string   `json:"assertion"`
	IDToken   string   `json:"id_token"`
	Tenant    string   `json:"tenant"`
	ActAs     string   `json:"act_as"`
	Admin     bool     `json:"admin"`
	Caps      []string `json:"caps"`
}

// handleToken: POST /auth/token — EVERY authenticator kind converges
// here and leaves with one acting token for one tenant:
//
//	{"api_key": "sk_…"}                         service or person key
//	{"username": …, "password": …}              person login
//	{"assertion": "<signed>"}                   registered keypair
//	{"id_token": "<jwt>"}                       an id_token from a trusted OIDC issuer (idtoken.go)
//	+ optional "tenant": <slug>                 required when in >1 tenant
//	                                            (an id_token: one its claims map to)
//	+ optional "act_as": <username>, "admin", "caps"   RFC-0019 §17 (D-A12)
//
// Answers {token, expires_in, tenant, memberships}; a caller in several
// tenants without a choice gets 400 + the list. act_as leaves this
// function entirely to exchangeActAs once the presented credential has
// resolved to an identity — see its doc for the refusal order.
func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) || s.minter == nil {
		if s.minter == nil {
			writeError(w, http.StatusServiceUnavailable, "auth not enabled")
		}

		return
	}

	// The cap fits the largest id_token the validator reads
	// (auth.OIDCMaxTokenLen, 16 KiB) with room for the JSON around it.
	var req tokenExchangeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*auth.OIDCMaxTokenLen)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {api_key} | {username,password} | {assertion} | {id_token} (+ tenant?)")
		return
	}

	s.exchangeCredential(w, r, req)
}

// exchangeCredential is the exchange itself, after the body is read: the
// one function every route that mints an acting token from a presented
// credential calls — POST /auth/token, and POST /auth/oidc/code with the
// id_token it redeemed (oidccode.go) — so their verification, seating,
// sign-up and tenant rules can never drift apart. The caller has checked
// identityEnabled and the minter.
func (s *Server) exchangeCredential(w http.ResponseWriter, r *http.Request, req tokenExchangeRequest) {
	var id postgres.Identity
	var caps []string
	var credID, kind string
	// mintedInTenantSlug and mintedInTenantCreatedByMembershipID are R2's
	// family data (RFC-0019 §14 review): "" and nil for a password, which
	// carries no mint tenant by construction.
	var mintedInTenantSlug string
	var mintedInTenantCreatedByMembershipID *string
	// tokenTenants is an id_token's mapped tenants: the hard bound on the
	// seat the exchange may pick (nil for every other kind).
	var tokenTenants []string
	// viaAccount: the id_token's seat came through the account path.
	var viaAccount bool
	// sponsorSeat: the seat that minted this credential from an identity
	// provider session (RFC-0034); "" for every other credential.
	// credExpires: that credential's hard expiry.
	var sponsorSeat string
	var credExpires *time.Time
	var ok bool
	var err error
	ttl := ActingTokenTTL
	switch {
	case req.APIKey != "":
		var m postgres.KeyMatch
		m, ok, err = s.identity.IdentityByAPIKeyHash(r.Context(), auth.HashKey(req.APIKey))
		id, caps, credID, kind = m.Identity, m.Caps, m.AuthenticatorID, KindAPIKey
		mintedInTenantSlug = m.MintedInTenantSlug
		mintedInTenantCreatedByMembershipID = mintFamily(m.MintedInTenantCreatedByMembershipID, m.MintedInTenantSelfService, m.MintedInTenantID)
		sponsorSeat, credExpires = orEmpty(m.SponsorID), m.ExpiresAt
	case req.Assertion != "":
		var k postgres.PublicKey
		id, k, ok, err = s.verifyAssertion(r.Context(), req.Assertion)
		caps, credID, kind = k.Caps, k.ID, KindPublicKey
		mintedInTenantSlug = k.MintedInTenantSlug
		mintedInTenantCreatedByMembershipID = mintFamily(k.MintedInTenantCreatedByMembershipID, k.MintedInTenantSelfService, k.MintedInTenantID)
		sponsorSeat, credExpires = orEmpty(k.SponsorID), k.ExpiresAt
	case req.IDToken != "":
		// act_as needs the application's own signed assertion; an id_token
		// never acts for anyone else (refused before the token is read).
		if req.ActAs != "" {
			writeError(w, http.StatusBadRequest, "act_as requires the application's own signed assertion")
			return
		}

		var m idTokenMatch
		m, ok, err = s.resolveIDToken(r.Context(), req.IDToken, req.Tenant)
		var choose errChooseTenant
		if errors.As(err, &choose) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "choose a tenant", "memberships": choose.tenants})
			return
		}

		if errors.Is(err, errNoSeat) {
			writeErrorCode(w, http.StatusForbidden, "no_seat",
				"signed in, but this account holds no seat yet: create a tenant or redeem an invitation (/api/v1/account)")
			return
		}

		if errors.Is(err, errSignupByInvitation) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": signupInviteMsg, "code": "signup_closed", "signup": auth.SignupInvite})
			return
		}

		id, caps, credID, kind = m.Identity, m.Caps, m.AuthenticatorID, KindJWTClaims
		mintedInTenantSlug = m.MintedInTenantSlug
		mintedInTenantCreatedByMembershipID = mintFamily(m.MintedInTenantCreatedByMembershipID, m.MintedInTenantSelfService, m.MintedInTenantID)
		tokenTenants, req.Tenant = m.tenants, m.seat.Tenant
		viaAccount = m.account
		// The acting token never outlives the id_token it came from
		// (resolveIDToken computed it before touching the store).
		if ok {
			ttl = m.ttl
		}
	case req.Username != "" && req.Password != "":
		id, credID, ok, err = s.verifyPassword(r.Context(), req.Username, req.Password)
		caps, kind = auth.AllCaps, KindPassword
	default:
		writeError(w, http.StatusBadRequest, "no authenticator presented")
		return
	}

	if err != nil {
		writeError(w, http.StatusInternalServerError, "exchange failed")
		return
	}

	if !ok {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	memberships, err := s.identity.MembershipsOf(r.Context(), id.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	// A sponsored credential (RFC-0034) never acts for anyone else.
	if sponsorSeat != "" && req.ActAs != "" {
		writeError(w, http.StatusBadRequest, "act_as requires the application's own signed assertion")
		return
	}

	// act_as (RFC-0019 amendment §17, D-A12) is a wholly separate exchange
	// shape once the presented credential has resolved to an identity —
	// see exchangeActAs for the refusal order. The ordinary exchange below
	// is untouched when act_as is empty.
	if req.ActAs != "" {
		s.exchangeActAs(w, r, req, id, kind, credID, caps, memberships)
		return
	}

	m, ok := pickMembership(memberships, req.Tenant)
	if !ok {
		slugs := make([]string, 0, len(memberships))
		for _, mm := range memberships {
			slugs = append(slugs, mm.TenantSlug)
		}

		if len(slugs) == 0 {
			writeError(w, http.StatusForbidden, "identity belongs to no tenant")
			return
		}

		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "choose a tenant", "memberships": slugs})
		return
	}

	// The hard bound: an id_token acts only in a tenant its
	// own mapping produced, whatever else its identity is seated in.
	if kind == KindJWTClaims && !withinTokenTenants(tokenTenants, m.TenantSlug) {
		writeError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	if !clusterCredentialBound(w, m, kind, mintedInTenantSlug, mintedInTenantCreatedByMembershipID) {
		return
	}

	// An application's tenant takes only that application's credentials
	// (applicationTenantAcceptsCredential): a password or an API key set
	// up from outside the application never signs in there.
	if !applicationTenantAcceptsCredential(kind, m) {
		writeErrorCode(w, http.StatusForbidden, "application_tenant",
			"this tenant is managed by an application; sign in through the application")
		return
	}

	// RFC-0031 phase 2: a sponsored agent exchanges only while its sponsor
	// keeps signing in (sponsors.go).
	if m.SponsorSignIn && s.refuseInactiveSponsor(w, r, m.ID) {
		return
	}

	// RFC-0034: a sponsored credential acts only in its sponsor's tenant,
	// and only while its sponsor keeps signing in (sponsors.go).
	if sponsorSeat != "" && s.refuseSponsoredCredential(w, r, sponsorSeat, m.TenantID) {
		return
	}

	caps = exchangeCaps(kind, m, caps)
	acting := auth.Identity{IdentityID: id.ID, Username: id.Username, Kind: id.Kind,
		TenantID: m.TenantID, TenantSlug: m.TenantSlug, MembershipID: m.ID, IsAdmin: m.IsAdmin, Caps: caps,
		SponsorSignIn: m.SponsorSignIn}
	if sponsorSeat != "" {
		acting.Via = auth.ViaSponsored // mints no credential (idtoken.go)
		acting.SponsorSeat, acting.SponsoredCredential = sponsorSeat, credID
		// The acting token never outlives the credential's hard expiry.
		if ttl, ok = sponsoredTTL(ttl, credExpires); !ok {
			writeError(w, http.StatusUnauthorized, "invalid credentials")
			return
		}
	}

	if kind == KindJWTClaims {
		acting.Via = auth.ViaIDToken // no durable credential from this session (idtoken.go)
		acting.Account = viaAccount  // an account's own seat (RFC-0031): narrower seating (seatingRestricted)
	}
	jti, _, err := randomToken("jti_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "mint failed")
		return
	}

	claims := acting.Claims()
	claims["jti"] = jti
	token, err := s.minter.Mint(claims, ttl)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "mint failed")
		return
	}

	// The session log (RFC-0012 §4): visibility now, revocation later.
	var cred *string
	if credID != "" {
		cred = &credID
	}

	if err := s.identity.RecordTokenIssue(r.Context(), jti, id.ID, m.ID, cred, kind, time.Now().Add(ttl), nil, nil); err != nil {
		s.log.Warn("session log failed", "error", err)
	}

	// An ephemeral identity's lapse is measured from its LAST exchange
	// (handoff §3): a session still working never goes out from under
	// itself. A durable identity is untouched.
	s.identity.TouchIdentityExpiry(r.Context(), id.ID)

	// A provider sign-in keeps the agents this person sponsors working
	// (sponsors.go).
	if kind == KindJWTClaims {
		s.recordSignIn(r.Context(), id.ID)
	}

	slugs := make([]string, 0, len(memberships))
	for _, mm := range memberships {
		slugs = append(slugs, mm.TenantSlug)
	}

	// jti and the authenticator id make this line the head of the audit
	// chain (RFC-0019 §8): every later line that carries jti resolves,
	// through statefs_token_issue, to the exact key that acted.
	s.log.Info("token issued", "sub", id.Username, "tenant", m.TenantSlug, "kind", id.Kind,
		"jti", jti, "authenticator", credID)
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token, "expires_in": int(ttl.Seconds()), "tenant": m.TenantSlug,
		"memberships": slugs, "claims": acting.Claims(),
	})
}

// exchangeActAs is POST /auth/token's act_as branch (RFC-0019 amendment
// §17, D-A12): "the application should be able to do anything on behalf
// of the user, provided it was granted access" — an application's OWN
// signed assertion exchanges for a token acting as an identity it named,
// carrying that identity's own seat exactly as if it had authenticated
// itself. asserting/kind/credID/callerCaps are what handleToken's
// credential switch already resolved; assertingMemberships is the
// asserting identity's own MembershipsOf.
//
// Order matters, and it is the order below: every refusal must be
// answerable WITHOUT revealing anything about the TARGET, so the
// application's own eligibility (1-4) is judged before the target is
// ever named (5-6) — an unauthorized caller learns nothing more by
// naming a real username than a made-up one.
func (s *Server) exchangeActAs(w http.ResponseWriter, r *http.Request, req tokenExchangeRequest, asserting postgres.Identity, kind, credID string, callerCaps []string, assertingMemberships []postgres.Membership) {
	// 1. Only a signed assertion may act_as — an api key or a password is
	// refused outright. This is what makes chaining impossible: a token
	// MINTED by act_as is a JWT, never an assertion (assertion.Parse's
	// two-part base64.base64 shape), so it can never itself satisfy this
	// check and mint a second one.
	if kind != KindPublicKey {
		writeError(w, http.StatusBadRequest, "act_as requires the application's own signed assertion")
		return
	}

	// 2. The asserting identity must be an APPLICATION, resolved to its
	// own _cluster seat — never a person or service that happens to hold
	// some other _cluster membership.
	actorSeat, ok := pickMembership(assertingMemberships, postgres.ClusterTenantSlug)
	if !ok || asserting.Kind != kindApplication {
		writeError(w, http.StatusForbidden, "only an application may act on behalf of an identity")
		return
	}

	// Confinement must not lean on a rule kept in
	// another file. confinedApplicationIdentity and
	// applicationMayNameIdentity both EXEMPT a cluster seat holding
	// manage — the RFC-0015 operator seat — which on THIS route would mean
	// naming any tenant and any identity. It is unreachable today only
	// because an application key may carry scopes and never manage
	// (applicationKeyCaps), which nothing here would notice changing. So
	// the route refuses manage itself: an assertion carrying it is not an
	// application's, whatever the seat row says.
	for _, c := range callerCaps {
		if c == auth.CapManage {
			writeError(w, http.StatusForbidden, "only an application may act on behalf of an identity")
			return
		}
	}

	// 3. The grant, read FRESH off the row this exchange just fetched —
	// never off a claim (§1: a grant on the seat, not a power baked into
	// the key). Revoking it therefore ends new exchanges at once; a token
	// already minted lives to its TTL, the standing revocation lag.
	if !actorSeat.ActAs {
		writeError(w, http.StatusForbidden, "this application does not hold the act.as grant")
		return
	}

	// 4. The target tenant: required, never _cluster, and must be one
	// this application created — D-A3 via confinedTenantSlug, the same
	// predicate confinedTenant applies to a ?tenant= query.
	if req.Tenant == "" {
		writeError(w, http.StatusBadRequest, "act_as requires tenant")
		return
	}

	actorIdentity := auth.Identity{IdentityID: asserting.ID, Username: asserting.Username, Kind: asserting.Kind,
		TenantID: actorSeat.TenantID, TenantSlug: actorSeat.TenantSlug, MembershipID: actorSeat.ID,
		IsAdmin: actorSeat.IsAdmin, Caps: callerCaps}
	targetTenant, ok := s.confinedTenantSlug(w, r, actorIdentity, req.Tenant)
	if !ok {
		return
	}

	// 5. The target identity: D-A6, exactly as every other route applies
	// it (applicationMayNameIdentity: created or invited by this
	// application, and seatedOnlyInTenantsOf every tenant it is live in).
	// An unknown username refuses with the SAME status and message as one
	// this application did not create — the refusal must not tell a
	// caller with no rights to either which usernames exist.
	target, ok, err := s.identity.IdentityByUsername(r.Context(), req.ActAs)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !ok {
		writeError(w, http.StatusForbidden, errApplicationForeignIdentity.Error())
		return
	}

	actingActor := actor{Identity: actorIdentity, tenant: targetTenant}
	if err := s.applicationMayNameIdentity(r.Context(), actingActor, target); err != nil {
		s.writeStoreRefusal(w, r, err)
		return
	}

	// 6. The target must hold a LIVE membership in that tenant — a
	// retired or purged seat (or simply never seated there) is refused.
	targetMembership, ok, err := s.identity.MembershipOf(r.Context(), target.ID, targetTenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !ok {
		writeError(w, http.StatusNotFound, "not seated in that tenant")
		return
	}

	if !liveMember(w, targetMembership) {
		return
	}

	// A sponsored agent is gated on its sponsor whoever asks for it
	// (sponsors.go); act_as never reaches past that.
	if targetMembership.SponsorSignIn && s.refuseInactiveSponsor(w, r, targetMembership.ID) {
		return
	}

	// is_admin is false unless the request ASKED for it, and asking for it
	// on a seat that does not hold it is REFUSED rather than quietly
	// narrowed: a caller that believes it holds admin and does not will
	// discover it halfway through whatever it came to do, and the whole
	// point of this exchange is that the caller is a program. Default is
	// no admin rights, since most act_as work is a background job and an
	// accidental admin token is the expensive kind of accident.
	if req.Admin && !targetMembership.IsAdmin {
		writeError(w, http.StatusForbidden, "that identity's seat is not an admin seat")
		return
	}

	isAdmin := req.Admin

	// The target's own caps, as if it had authenticated itself — but the
	// ADMIN ceiling only where the admin power was actually asked for.
	//
	// exchangeCaps hands an admin seat AllCaps, which
	// includes `manage`, and dropping is_admin alone left an UNASKED
	// exchange carrying manage while the code beside it said "default is
	// no admin rights". Nothing exploits that today — every tenant-plane
	// manage check pairs with IsAdmin, and the manage-only checks live on
	// _cluster seats act_as can never target — but it is a trap for the
	// next route that reads manage on its own, and a caller could ask for
	// caps:["manage"] and be handed it. An unasked exchange takes the
	// ordinary ceiling, whatever the seat holds.
	ceiling := auth.DefaultCaps
	if isAdmin {
		ceiling = exchangeCaps(KindPassword, targetMembership, auth.AllCaps)
	}

	caps, ok := narrowCaps(ceiling, req.Caps)
	if !ok {
		writeError(w, http.StatusBadRequest, capsRefusal(false))
		return
	}

	actingAsTarget := auth.Identity{
		IdentityID: target.ID, Username: target.Username, Kind: target.Kind,
		TenantID: targetTenant.ID, TenantSlug: targetTenant.Slug, MembershipID: targetMembership.ID,
		IsAdmin: isAdmin, Caps: caps, SponsorSignIn: targetMembership.SponsorSignIn,
		// Actor/ActorMembership (RFC-0019 amendment §17): the APPLICATION's
		// own name and _cluster seat, never the target's — the audit
		// trail's other half. Never an authorization input (identity.go's
		// handleTicket doc): the target's own grants are the only thing
		// that opens a namespace.
		Actor: asserting.Username, ActorMembership: actorSeat.ID,
	}

	jti, _, err := randomToken("jti_")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "mint failed")
		return
	}

	claims := actingAsTarget.Claims()
	claims["jti"] = jti
	token, err := s.minter.Mint(claims, ActingTokenTTL)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "mint failed")
		return
	}

	var cred *string
	if credID != "" {
		cred = &credID
	}

	actMembershipID := actorSeat.ID
	if err := s.identity.RecordTokenIssue(r.Context(), jti, target.ID, targetMembership.ID, cred, kind, time.Now().Add(ActingTokenTTL), &actMembershipID, &asserting.Username); err != nil {
		s.log.Warn("session log failed", "error", err)
	}

	// The target identity's own ephemeral lapse, measured the same way an
	// ordinary exchange would (handoff §3): act_as is genuine use of the
	// identity, never merely a lookup.
	s.identity.TouchIdentityExpiry(r.Context(), target.ID)

	s.log.Info("token issued", "sub", target.Username, "tenant", targetTenant.Slug, "kind", target.Kind,
		"jti", jti, "authenticator", credID, "act", asserting.Username, "act_membership", actorSeat.ID)
	writeJSON(w, http.StatusOK, map[string]any{
		"token": token, "expires_in": int(ActingTokenTTL.Seconds()), "tenant": targetTenant.Slug,
		"memberships": []string{targetTenant.Slug}, "claims": actingAsTarget.Claims(),
	})
}

// exchangeCaps narrows what a PASSWORD carries into the seat it picked.
// A minted credential (api key, public key) keeps the caps bound to it at
// mint time and passes through untouched; only a password, which carries
// the whole person, is cut down to what the seat justifies:
//
//   - a non-admin _cluster seat answers read alone (RFC-0015 §3 "read:
//     see everything"), never write/own/manage, which would open the node
//     plane through authorizeCluster or the tenant plane through manage's
//     own-implying rule — to a mere password (RFC-0019 review F2);
//   - a non-admin tenant seat answers read, write, own: manage exists
//     only on admin seats (PERMISSIONS.md §5);
//   - an admin seat, in either plane, keeps the password's full power.
func exchangeCaps(kind string, m postgres.Membership, caps []string) []string {
	if kind != KindPassword || m.IsAdmin {
		return caps
	}

	if m.TenantSlug == postgres.ClusterTenantSlug {
		return []string{auth.CapRead}
	}

	return auth.DefaultCaps
}

// clusterCredentialBound is F2's exchange gate (RFC-0019 review), applied
// after pickMembership because it is the PICKED seat, not the asked-for
// tenant, that decides. It is the HTTP skin over credentialEntersSeat:
// the whole rule lives there as a pure predicate, and the one refusal
// this function can write reads exactly like a bad credential — every
// branch of the rule refuses with the same 401 and the same wording on
// purpose, so the answer never tells a caller WHICH way its credential
// was out of bounds. Needs no store call: every input is already on the
// rows the exchange read.
func clusterCredentialBound(w http.ResponseWriter, m postgres.Membership, kind, mintedInTenantSlug string, mintedInTenantCreatedByMembershipID *string) bool {
	if credentialEntersSeat(kind, m.TenantSlug, tenantFamily(m.TenantCreatedByMembershipID, m.TenantSelfService, m.TenantID), mintedInTenantSlug, mintedInTenantCreatedByMembershipID) {
		return true
	}

	writeError(w, http.StatusUnauthorized, "invalid credentials")
	return false
}

// credentialEntersSeat is F2's rule plus R2's widening (RFC-0019 §14
// review) as ONE pure predicate over the five values that decide it: the
// credential's kind, the picked seat's tenant (slug and creator), and the
// tenant the credential was minted in (slug and creator). Pure so the
// whole truth table can be asserted directly — TestCredentialEntersSeat
// walks every row — rather than only through an exchange that has to
// stage a database to reach each one. It binds a credential in both
// directions:
//
//   - INTO _cluster — clusterSeatAcceptsCredential;
//   - OUT OF _cluster — tenantSeatAcceptsCredential, which since R2
//     additionally keeps a credential inside the tenant FAMILY it was
//     minted in.
//
// Tenant-to-tenant is UNCHANGED when both tenants share a family (both
// operator-created, or created by the same seat): a key minted in one
// ordinary tenant still enters every other tenant seat its identity
// holds there, which the identity smoke's "one identity in two tenants"
// oracle relies on.
func credentialEntersSeat(kind, seatSlug string, seatCreatedByMembershipID *string, mintedInTenantSlug string, mintedInTenantCreatedByMembershipID *string) bool {
	if seatSlug == postgres.ClusterTenantSlug {
		return clusterSeatAcceptsCredential(kind, mintedInTenantSlug)
	}

	return tenantSeatAcceptsCredential(seatCreatedByMembershipID, mintedInTenantSlug, mintedInTenantCreatedByMembershipID)
}

// clusterSeatAcceptsCredential is F2 inbound: a credential enters the
// cluster plane only if it was minted THROUGH ?tenant=_cluster. An
// unstamped credential (a legacy pre-column row: mintedInTenantSlug "")
// or a stamp naming any other tenant is refused, so a key minted in an
// ordinary tenant can never reach the cluster plane by merely asking for
// tenant: _cluster — the release review's exact chain was a non-admin
// _cluster person who is admin elsewhere, minting themselves a manage key
// there and exchanging it here.
//
// A PASSWORD is exempt because it carries no mint tenant by
// construction; exchangeCaps narrows it to read instead, unless the seat
// is is_admin.
func clusterSeatAcceptsCredential(kind, mintedInTenantSlug string) bool {
	if kind == KindPassword {
		return true
	}

	return mintedInTenantSlug == postgres.ClusterTenantSlug
}

// tenantSeatAcceptsCredential is F2 outbound, the symmetric half, widened
// by R2 (RFC-0019 §14 review) to close the residual leak D-A6 left open:
// a credential minted through ?tenant=_cluster is a CLUSTER credential
// and nothing else — it never enters an ordinary tenant seat the same
// identity happens to hold (F2, unchanged). And now, a credential minted
// in a tenant an APPLICATION created may enter only tenant seats whose
// tenant that SAME application created — the two tenants' creators must
// be the same non-nil seat, or both nil (both operator-created). Without
// this an application could mint a credential onto its own person while
// that person is seated only in the application's own tenants (allowed,
// D-A6's naming rule is satisfied), then the operator could later seat
// that SAME person into an operator tenant, and the credential — attached
// to the identity, not the seat it was minted for — would follow them in.
//
// An unstamped credential (mintedInTenantSlug ""; a password, or a row
// minted before the column existed) keeps its old reach — the migration
// cannot invent a provenance it never recorded, and refusing it here
// would lock every pre-existing key out of its own tenant. Every input
// already came off the membership and credential rows the exchange read
// (Membership.TenantCreatedByMembershipID; the credential's own
// MintedInTenantSlug/MintedInTenantCreatedByMembershipID).
func tenantSeatAcceptsCredential(seatCreatedByMembershipID *string, mintedInTenantSlug string, mintedInTenantCreatedByMembershipID *string) bool {
	if mintedInTenantSlug == "" {
		return true
	}

	if mintedInTenantSlug == postgres.ClusterTenantSlug {
		return false
	}

	return sameTenantFamily(mintedInTenantCreatedByMembershipID, seatCreatedByMembershipID)
}

// sameTenantFamily answers whether two tenants share a creator (R2,
// RFC-0019 §14 review): both operator-created (both nil), or both
// created by the same cluster seat.
//
// SR-41 (security review 2026-09-25) leaves this rule as it is, on
// purpose: an admin can no longer mint, reset or revoke a credential for
// a member seated elsewhere (credentialStopsAtTheTenantEdge), which is
// what the takeover needed. Whether a key minted in one operator tenant
// should keep entering another the identity is seated in (pinned by
// TestOperatorMintedKeyStillEntersASecondOperatorTenant and its
// siblings) is a design ruling, tracked on the SR-41 row.
func sameTenantFamily(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}

	return *a == *b
}

// applicationTenant answers whether a tenant was created by an
// APPLICATION (RFC-0019 D-A3): its created_by_membership_id names the
// application's _cluster seat. Operator tenants, self-service tenants
// (RFC-0031) and _cluster itself carry nil. It is the one predicate
// behind every "this tenant belongs to an application" rule: the
// exchange below, personInvitationAdmin and accountSeats (accounts.go).
func applicationTenant(createdByMembershipID *string) bool {
	return createdByMembershipID != nil
}

// applicationTenantAcceptsCredential is the exchange's rule for a seat in
// an application's tenant: the application issues its people keypair
// identities (enrollment → public key) and acts for them with its own
// signed assertion, so only those reach such a seat. A password or an
// API key that exists there anyway — set up from outside the
// application, e.g. by the operator — is refused with 403
// application_tenant. Every other tenant keeps passwords and keys, and
// public keys and id_tokens are untouched everywhere.
//
// Refusing at exchange is enough: an acting token lives ActingTokenTTL
// and is never renewed without a fresh exchange.
func applicationTenantAcceptsCredential(kind string, m postgres.Membership) bool {
	if kind != KindPassword && kind != KindAPIKey {
		return true
	}

	return !applicationTenant(m.TenantCreatedByMembershipID)
}

// pickMembership chooses the acting tenant: the named one, or the only
// one.
func pickMembership(ms []postgres.Membership, slug string) (postgres.Membership, bool) {
	if slug == "" && len(ms) == 1 {
		return ms[0], true
	}

	for _, m := range ms {
		if m.TenantSlug == slug {
			return m, true
		}
	}

	return postgres.Membership{}, false
}

// verifyPassword checks a person's password authenticator; answers the
// password row id for the session log.
func (s *Server) verifyPassword(ctx context.Context, username, password string) (postgres.Identity, string, bool, error) {
	hash, id, credID, ok, err := s.identity.PasswordOf(ctx, username)
	if err != nil {
		return postgres.Identity{}, "", false, err
	}

	if !ok {
		// An unknown username costs the same bcrypt compare a wrong
		// password does (SEC-DIR-5 / SR-35):
		// answering at once told a caller which usernames exist by the
		// response time alone. The result is discarded; the refusal is
		// the same "invalid credentials" either way.
		s.passwordMatches(unknownUserHash, password)
		return postgres.Identity{}, "", false, nil
	}

	return id, credID, s.passwordMatches(hash, password), nil
}

// unknownUserHash is a bcrypt hash of nothing anyone presents, made once
// at startup at the same cost as a stored one, so the unknown-username
// path spends what a real compare spends.
var unknownUserHash = func() string {
	h, err := auth.HashPassword("statefs-unknown-user-" + fmt.Sprint(time.Now().UnixNano()))
	if err != nil {
		panic(err) // bcrypt with the default cost cannot fail on a short input
	}

	return h
}()

// passwordMatches is auth.CheckPassword behind a seam, so a test can count
// compares without waiting on bcrypt.
func (s *Server) passwordMatches(hash, password string) bool {
	if s.checkPassword != nil {
		return s.checkPassword(hash, password)
	}

	return auth.CheckPassword(hash, password)
}

// verifyAssertion checks a signed assertion against the subject's
// registered keys (any live key with a matching signature — several may
// be registered at once, which is how rotation overlaps) and answers
// the matching key: its capabilities, the tenant it was minted in (F2)
// and its RFC-0034 sponsor seat.
// Once a key verifies, the assertion's (sub, nonce) must never have been
// seen before within the skew window (RFC-0019 §6.3, D-A4) — a captured,
// still-fresh assertion replays exactly once and no more, for every kind
// of subject, not only applications. The refusal is uniform: a replay
// reads exactly like a bad signature.
//
// F4 (RFC-0019 review): the nonce is remembered until
// max(now, iat).Add(skew), not now.Add(skew) — auth.VerifyAssertion
// accepts any iat within skew of now, so a future-dated assertion (iat =
// now+25s, still within a 30s skew) stays independently verifiable until
// iat+skew; remembering only to now+skew would let the sweeper clear its
// nonce before that, opening a replay window between the two bounds.
func (s *Server) verifyAssertion(ctx context.Context, raw string) (postgres.Identity, postgres.PublicKey, bool, error) {
	a, body, sig, err := assertion.Parse(raw)
	if err != nil {
		return postgres.Identity{}, postgres.PublicKey{}, false, nil
	}

	id, keys, err := s.identity.PublicKeysOf(ctx, a.Sub)
	if err != nil {
		return postgres.Identity{}, postgres.PublicKey{}, false, err
	}

	now := time.Now()
	nonceExpiry := now
	if iat := time.Unix(a.IAT, 0); iat.After(nonceExpiry) {
		nonceExpiry = iat
	}

	nonceExpiry = nonceExpiry.Add(assertionSkew)
	for _, k := range keys {
		if k.Expired || auth.VerifyAssertion(a, body, sig, k.Alg, k.Material, now, assertionSkew) != nil {
			continue
		}

		fresh, err := s.identity.RememberAssertionNonce(ctx, a.Sub, a.Nonce, nonceExpiry)
		if err != nil {
			return postgres.Identity{}, postgres.PublicKey{}, false, err
		}

		if !fresh {
			return postgres.Identity{}, postgres.PublicKey{}, false, nil
		}

		s.identity.TouchAuthenticator(ctx, k.ID)
		return id, k, true, nil
	}

	return postgres.Identity{}, postgres.PublicKey{}, false, nil
}

// ── the data-plane handshake ────────────────────────────────────────────

// handleTicket: GET /auth/ticket?ns=<namespace>&verbs=read,write — the
// mint (RFC-0011 §7, O-B+). Authorization at mint time: the namespace
// belongs to the acting tenant AND (tenant-wide | the acting membership
// owns it | admin | the membership holds a grant covering the verbs).
// namespaceNeedsGrant answers whether this caller must hold a grant (or
// sponsorship) to reach a namespace, given its owner:
//
//	owned by someone else     → yes, unless admin (the standing rule)
//	created by an APPLICATION → yes, unless admin (RFC-0019 §16, I-A11.6)
//	unowned, no creator       → no: an operator-created pin stays
//	                            tenant-wide, exactly as before
//
// The middle row is what makes the application ruling true in the data
// plane. An application-created namespace deliberately has NO seated
// owner (the application holds no data rights and must not become one),
// and without this an ownerless pin would be readable and writable by
// EVERY seat in the tenant — so the grants the application hands out
// would decide nothing, and a customer's team conversation would be open
// to every identity that application ever seated there. The creator
// lookup costs one extra read, and only on the ownerless path.
func (s *Server) namespaceNeedsGrant(ctx context.Context, ns string, owner *string, membershipID string) (bool, error) {
	if owner != nil {
		return cluster.NeedsGrant(owner, false, membershipID), nil
	}

	_, createdBy, _, err := s.identity.NamespaceCreator(ctx, ns)
	if err != nil {
		return false, err
	}

	return cluster.NeedsGrant(nil, createdBy != nil, membershipID), nil
}

func (s *Server) handleTicket(w http.ResponseWriter, r *http.Request) {
	if s.identity == nil || s.ticketSigner == nil {
		writeError(w, http.StatusNotFound, "ticket minting not enabled")
		return
	}

	id, ok := auth.IdentityFromClaims(s.bearerClaims(r))
	if !ok {
		writeError(w, http.StatusUnauthorized, "acting token required")
		return
	}

	// RFC-0031 phase 2: a sponsored agent's ticket is re-checked against
	// its sponsor, and its own seat, every time (sponsors.go).
	if id.SponsorSignIn && s.refuseInactiveSponsor(w, r, id.MembershipID) {
		return
	}

	// RFC-0034: a token from a sponsored credential is re-checked against
	// the seat that minted that credential, every time (sponsors.go).
	if id.SponsorSeat != "" && s.refuseSponsoredCredential(w, r, id.SponsorSeat, id.TenantID) {
		return
	}

	// ... and against the credential itself: revoked or past its hard
	// expiry, the token mints no ticket.
	if id.SponsoredCredential != "" && s.refuseEndedCredential(w, r, id.SponsoredCredential) {
		return
	}

	// F8 (RFC-0019 review): a cluster seat is never a tenant for
	// namespaces — the reserved _cluster row holds application/service
	// seats, not data. Reachable only when such a seat's key carries the
	// tenant-plane read/write words literally (never true for an
	// application; possible for a future RFC-0015 operator seated with a
	// service identity), which would otherwise let it mint tickets scoped
	// to "tenant: _cluster". Round three review (cleanup): this used to
	// re-implement refuseClusterSeatAsNamespaceTenant's own check verbatim
	// (namespaces.go) instead of calling it — the two had already drifted
	// apart once (§14's own refusal wording) and would again.
	if s.refuseClusterSeatAsNamespaceTenant(w, r) {
		return
	}

	ns := r.URL.Query().Get("ns")
	if ns == "" {
		writeError(w, http.StatusBadRequest, "ns is required")
		return
	}

	// The trash (trash.go): a deleted namespace mints READ tickets only —
	// with no ?verbs= the default narrows to read, an explicit write is
	// refused below, once the caller is known to be allowed to see it.
	trashed, err := s.namespaceTrashed(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	verbs := []string{ticket.VerbRead, ticket.VerbWrite}
	if trashed {
		verbs = []string{ticket.VerbRead}
	}

	if v := r.URL.Query().Get("verbs"); v != "" {
		verbs = strings.Split(v, ",")
		for _, verb := range verbs {
			if verb != ticket.VerbRead && verb != ticket.VerbWrite {
				writeError(w, http.StatusBadRequest, "verbs must be read and/or write")
				return
			}
		}
	}

	for _, verb := range verbs {
		if !id.Can(verb) { // ticket verbs read|write are capability names too
			writeError(w, http.StatusForbidden, "this credential lacks the "+verb+" capability")
			return
		}
	}

	// Is a transfer running? This is read BEFORE the pin, on purpose. A write
	// ticket must never name a group that is not the owner when it is minted,
	// and no transfer may run. Two orders are possible:
	//   - the transfer is created after this read: the switch cannot commit
	//     before TicketsEndAt = creation + ticket lifetime + skews, and this
	//     ticket ends before that, so a ticket naming the old group is
	//     already ended when the group changes (§4.1);
	//   - the transfer was done before this read: the pin read below is
	//     after it, so it names the new group.
	// Reading the pin first would leave a gap: pin read (old group), switch
	// commits, transfer check finds nothing running, ticket names the old
	// group. The answer is acted on after the tenant check below, so a
	// caller outside the tenant learns nothing about a move.
	// The mint instant is taken HERE, before that read: a transfer created
	// after the read has tickets_end_at after this instant plus the ttl.
	mintedAt := time.Now()
	var moving cluster.Transfer
	if s.transfers != nil && slices.Contains(verbs, ticket.VerbWrite) {
		t, running, err := s.transfers.ActiveTransferOf(r.Context(), ns)
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		if running {
			moving = t
		}
	}

	// One read answers the organization, the owner and the node group, so
	// the group in the ticket (RFC-0036) is from the same row as the checks.
	pin, found, err := s.identity.NamespacePin(r.Context(), ns)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !found {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	nsTenant, owner := pin.TenantID, pin.OwnerMembershipID
	if nsTenant != id.TenantID {
		writeError(w, http.StatusForbidden, "namespace not in your tenant")
		return
	}

	if moving.ID != "" && slices.Contains(verbs, ticket.VerbWrite) {
		writeErrorCode(w, http.StatusLocked, "namespace_moving",
			"namespace is being moved to another group ("+moving.ID+"); writes are refused until it ends")
		return
	}

	// In the trash only the owner, the owner's sponsor and the tenant's
	// admins read; a grantee or any other member gets the same 404 as a
	// name that does not exist. Nobody writes.
	if trashed && !s.trashVisibleTo(r, nsTenant, owner) {
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	if trashed && slices.Contains(verbs, ticket.VerbWrite) {
		writeErrorCode(w, http.StatusLocked, "namespace_deleted", "namespace is deleted; writes are refused until it is restored")
		return
	}

	// Who must hold a grant to open this namespace: see
	// namespaceNeedsGrant, which the meta route reads the same way.
	gated, err := s.namespaceNeedsGrant(r.Context(), ns, owner, id.MembershipID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if gated && !id.IsAdmin {
		// Sponsorship first (handoff §2): the seat that stands behind an
		// invited principal reaches what that principal owns without a
		// grant per namespace — read always, write when the invitation
		// gave the sponsor `own`. It has nothing to say about an
		// application-created namespace, which has no owner to sponsor;
		// sponsorAccess simply answers nothing there. The grant can give
		// more than a sponsorship that only reads, never less. seatAccess
		// is the one rule; the access views (access.go) apply it too.
		access, err := cluster.SeatAccess(gated, id.IsAdmin,
			func() string { return cluster.SponsorGrant(s.sponsorAccess(r, actor{Identity: id}, owner)) },
			func() (string, error) { return s.identity.GrantFor(r.Context(), id.MembershipID, ns) })
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		refusal := "namespace is owned by another member"
		if owner == nil {
			refusal = "this namespace is shared by grant"
		}

		for _, verb := range verbs {
			if access == "" || (verb == ticket.VerbWrite && access != ticket.VerbWrite) {
				writeError(w, http.StatusForbidden, refusal+" (no grant covers "+verb+")")
				return
			}
		}
	}

	// The kinds that this account may write (RFC-0035). A failed read
	// stops here: a ticket with no list has no limit.
	kinds, err := s.ticketKinds(r.Context(), id.MembershipID, ns, verbs)
	if errors.Is(err, postgres.ErrNamespaceNotPinned) { // it moved or was deleted after the checks above
		writeError(w, http.StatusNotFound, "namespace not pinned")
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	// A ticket never outlives the acting token it was minted with: an
	// acting token from an id_token ends at that id_token's exp, so the
	// data plane (and an SSE stream, which ends at the ticket's exp) stops
	// with it (idtoken.go).
	exp := mintedAt.Add(s.ticketTTL)
	if bearerExp, ok := s.bearerExpiry(r); ok && bearerExp.Before(exp) {
		exp = bearerExp
	}

	// Act/ActMembership (RFC-0019 amendment §17): empty unless id itself
	// carries them — true only when this bearer was minted by act_as
	// (handleToken). The ticket is what a member's write ends up logging
	// against, so the acting application's name must ride along with the
	// identity's, never decide anything here (D-A12: "the actor is for
	// the record, not for the gate").
	raw, err := ticket.MintSigned(r.Context(), s.ticketSigner, ticket.Payload{
		Sub: id.Username, User: id.MembershipID, Tenant: id.TenantSlug, Namespace: ns, Verbs: verbs, Exp: exp.Unix(),
		Act: id.Actor, ActMembership: id.ActorMembership, Kinds: kinds, Group: pin.NodeID,
	})
	if err != nil {
		s.log.Error("ticket mint failed", "error", err)
		writeError(w, http.StatusInternalServerError, "mint failed")
		return
	}

	// kinds lets a client show only the actions that are allowed. The
	// member reads the signed ticket, not this field.
	answer := map[string]any{"ticket": raw, "verbs": verbs, "exp": exp.Unix()}
	if kinds != nil {
		answer["kinds"] = kinds
	}

	writeJSON(w, http.StatusOK, answer)
}

// handleTicketPubkey: GET /auth/ticket/pubkey — the verify key members
// fetch at boot, alg-tagged (§12.6). 404 = minting disabled = open data
// plane.
func (s *Server) handleTicketPubkey(w http.ResponseWriter, r *http.Request) {
	if s.ticketSigner == nil {
		writeError(w, http.StatusNotFound, "ticket minting not enabled")
		return
	}

	pub, err := s.ticketSigner.PublicKey(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "public key unavailable")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"alg": "ed25519", "public_key": base64std(pub)})
}
