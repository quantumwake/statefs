package api_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/assertion"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// fakeIdentity is an in-memory api.IdentityStore with the Postgres
// store's semantics (uniqueness, cascades, single-use tokens).
type fakeIdentity struct {
	// claimLoses[namespace] makes ClaimNamespace answer "somebody else got
	// here first" for that name — the create race, on demand.
	claimLoses  map[string]bool
	seq         int
	tenants     map[string]postgres.Tenant     // slug -> tenant
	identities  map[string]postgres.Identity   // username -> identity
	memberships map[string]postgres.Membership // id -> membership
	byIDReads   int
	byIDErr     error
	auths       map[string]fakeAuth   // id -> authenticator (+material)
	grants      map[string]string     // membershipID|ns -> access
	grantKinds  map[string][]string   // membershipID|ns -> by_grant kinds (RFC-0035)
	enroll      map[string]fakeEnroll // hash -> token
	owners      map[string][2]string  // ns -> {tenantID, ownerMembershipID}
	names       map[string]string     // ns -> display name
	// createdBy mirrors created_by_membership_id (RFC-0019 amendment,
	// application-managed namespaces): ns -> the creating application's
	// membership id; absent = operator-created (nil on the wire).
	createdBy map[string]string
	sessions  []postgres.Session    // the token-issue log
	invites   map[string]fakeInvite // hash -> invitation
	idleSecs  map[string]int        // identityID -> ephemeral idle window
	expiries  map[string]time.Time  // identityID -> lapse instant
	nonces    map[string]bool       // "sub|nonce" seen (RFC-0019 §6.3, D-A4)

	// personInvites is RFC-0031's person invitations (accounts_fake_test.go).
	personInvites map[string]fakePersonInvitation
	personInviteN int

	// appOrigins and settingsEpoch mirror D-A9's amended shape (RFC-0019
	// §15.5, 2026-09-13): each application's own CORS origin list, keyed
	// by identity id, and the cluster-wide epoch every mutation bumps.
	appOrigins    map[string][]string
	settingsEpoch int64

	// head and lastAppendAt are delta 14's activity signal (RFC-0018
	// §11), set directly by a test — FindByName's oracle here is about
	// ORDERING, not the stamping path (RecordAppends), which node/ and
	// cluster/pkg/postgres already cover.
	head         map[string]int64
	lastAppendAt map[string]time.Time

	// teamGrantErr, when set, is the error DeleteTeamGrant returns.
	// A route test uses it for the store-failure answer.
	teamGrantErr error

	// passwordErr, when set, is the error both password store methods return.
	passwordErr error
	// recordIssueErr, when set, is the error RecordTokenIssue returns.
	// The exchange then answers 503 and returns no token.
	recordIssueErr error
	// teamErr, when set, is the error every team store method returns
	// before it reads a row. A route test uses it for the 500 answer.
	teamErr error

	// listMembershipsErr makes ListMemberships answer a store failure on
	// demand (SR-17: a 500 must never echo it to the caller).
	listMembershipsErr error

	// kindsErr makes KindsFor fail, so a test can prove that a failed read
	// of the rules mints no ticket (RFC-0035).
	kindsErr error

	// tokenCredErr makes TokenCredential fail (audit.go).
	tokenCredErr error
	// grantErr makes GrantFor fail, so a test can prove that a failed
	// grant read mints no ticket.
	grantErr error

	// These make one store call fail, so a test can reach that
	// handler's error answer.
	listGrantsErr  error
	deleteGrantErr error
	upsertGrantErr error
	ownerErr       error
	creatorErr     error
	// tenantsCreatedErr makes TenantsCreatedBy fail (the route's
	// application check refuses then).
	tenantsCreatedErr error
	accessErr         error // SeatAccess and NamespaceAccess (access_fake_test.go)
	// identityErr and membershipErr fail the lookup of one named seat
	// (by username, by identity id), so a handler's store error answer
	// can be reached without failing the rest of the request.
	identityErr   map[string]error
	membershipErr map[string]error

	// grantCountsErr makes TenantGrantCounts fail. The graph answers 500.
	grantCountsErr error

	// sponsorErr makes SponsorOf fail. A failed lookup gives the caller
	// no sponsor access.
	sponsorErr error

	// deleteGrantsErr makes DeleteGrantsForNamespace fail. The teardown
	// has already removed the namespace, so the route still answers 200.
	deleteGrantsErr error

	// teams is RFC-0039. GrantFor, KindsFor, ListGrants and
	// TenantGrantCounts apply ResolveGrant. No team rows leaves every
	// answer as it was.
	teams          map[string]*fakeTeam
	pinIncarnation map[string]int64

	// scopes, when wired by the harness, lets MoveNamespaces rewrite the
	// scope blob's "tenant" key and read cordoned/scope the way the real
	// store's single table would — RFC-0023's move touches both the pin's
	// ownership (this fake) and its scope (fakeScopes) in what the real store keeps
	// is one row and one transaction; the test doubles are two Go structs,
	// so this is the seam that keeps them in step (mirrors fakeScopes.ids,
	// wired the other way).
	scopes *fakeScopes

	// trash is the namespace trash (trash_fake_test.go), shared with
	// fakeScopes; the listings below skip what it holds. nil-safe.
	trash *fakeTrash

	// moveMu guards moveAudit and every map this fake's MoveNamespaces/
	// ReverseNamespaceMove touch, so two concurrent moves of the same
	// batch serialise the way a real transaction's row locks would
	// (RFC-0023 §6.4) instead of racing on Go maps.
	moveMu    sync.Mutex
	moveAudit []postgres.NamespaceMoveAudit
}

// fakeInvite mirrors statefs_invitation: the policy plus the counter the
// store decrements atomically.
type fakeInvite struct {
	postgres.Invitation
	hash string
}

type fakeAuth struct {
	postgres.Authenticator
	material string
}

type fakeEnroll struct {
	identityID       string
	caps             []string
	expires          time.Time
	used             bool
	passHash         string
	failed           int
	mintedInTenantID *string
}

func newFakeIdentity() *fakeIdentity {
	f := &fakeIdentity{tenants: map[string]postgres.Tenant{}, identities: map[string]postgres.Identity{},
		memberships: map[string]postgres.Membership{}, auths: map[string]fakeAuth{}, grants: map[string]string{}, grantKinds: map[string][]string{},
		enroll: map[string]fakeEnroll{}, owners: map[string][2]string{}, names: map[string]string{},
		invites: map[string]fakeInvite{}, idleSecs: map[string]int{}, expiries: map[string]time.Time{},
		appOrigins: map[string][]string{}, head: map[string]int64{}, lastAppendAt: map[string]time.Time{},
		createdBy: map[string]string{}, claimLoses: map[string]bool{}}

	// The reserved _cluster tenant (RFC-0019 §6.2) exists from boot in the
	// real store's migration; the fake seeds it the same way.
	f.tenants[postgres.ClusterTenantSlug] = postgres.Tenant{ID: f.id("t"), Slug: postgres.ClusterTenantSlug, DisplayName: "cluster"}
	return f
}

// ── invitations (RFC-0011 amendment §12.5, 2026-09-07) ──────────────────

func (f *fakeIdentity) CreateInvitation(_ context.Context, hash string, v postgres.Invitation) (postgres.Invitation, error) {
	v.ID = f.id("v")
	v.UsesTotal = v.UsesLeft
	v.CreatedAt = time.Now()
	v.PassphraseRequired = v.PassphraseHash != "" // the store derives this on read
	f.invites[hash] = fakeInvite{Invitation: v, hash: hash}
	return v, nil
}

func (f *fakeIdentity) ListInvitations(_ context.Context, tenantID string) ([]postgres.Invitation, error) {
	var out []postgres.Invitation
	for _, v := range f.invites {
		if v.TenantID != tenantID {
			continue
		}

		for _, m := range f.memberships {
			if m.InvitedBy != nil && *m.InvitedBy == v.ID {
				v.Created++
				if m.RetiredAt == nil {
					v.Live++
				}
			}
		}

		out = append(out, v.Invitation)
	}

	return out, nil
}

func (f *fakeIdentity) RevokeInvitation(_ context.Context, tenantID, id string) (bool, error) {
	for hash, v := range f.invites {
		if v.ID != id || v.TenantID != tenantID || v.RevokedAt != nil {
			continue
		}

		now := time.Now()
		v.RevokedAt = &now
		f.invites[hash] = v
		return true, nil
	}

	return false, nil
}

// invitationLive mirrors the store's liveness predicate.
func (v fakeInvite) live() bool {
	return v.RevokedAt == nil && time.Now().Before(v.ExpiresAt) && (v.UsesLeft > 0 || v.UsesLeft == -1)
}

func (f *fakeIdentity) InvitationByTokenHash(_ context.Context, hash string) (postgres.Invitation, bool, error) {
	v, ok := f.invites[hash]
	if !ok || !v.live() {
		return postgres.Invitation{}, false, nil
	}

	return v.Invitation, true, nil
}

func (f *fakeIdentity) RedeemInvitation(ctx context.Context, red postgres.Redemption) (postgres.Enrollment, error) {
	v, ok := f.invites[red.TokenHash]
	if !ok || !v.live() {
		return postgres.Enrollment{}, postgres.ErrInvitationSpent
	}

	if v.UsesLeft > 0 {
		v.UsesLeft--
		f.invites[red.TokenHash] = v
	}

	// Round three review (finding 4): the invited identity's created_by
	// copies the invitation's own — the minting application's identity id,
	// or nil for an operator-minted invitation — so D-A6
	// (applicationMayNameIdentity) recognizes an identity the application
	// itself invited into being.
	id, err := f.CreateIdentity(ctx, red.Username, v.Kind, v.CreatedBy)
	if err != nil {
		return postgres.Enrollment{}, err
	}

	if v.EphemeralSecs > 0 {
		f.idleSecs[id.ID] = v.EphemeralSecs
		f.expiries[id.ID] = time.Now().Add(time.Duration(v.EphemeralSecs) * time.Second)
	}

	m, err := f.AddMembership(ctx, id.ID, v.TenantID, false, nil)
	if err != nil {
		return postgres.Enrollment{}, err
	}

	invID := v.ID
	m.SponsorID, m.InvitedBy = v.SponsorID, &invID
	f.memberships[m.ID] = m
	// F2: an `in_` redemption stamps the invitation's own tenant.
	tenantID := v.TenantID
	a, err := f.AddAuthenticator(ctx, id.ID, "public_key", red.Alg, red.Material, "", red.Label, red.Caps, &tenantID, nil, nil)
	if err != nil {
		return postgres.Enrollment{}, err
	}

	return postgres.Enrollment{Identity: id, Membership: m, Authenticator: a}, nil
}

func (f *fakeIdentity) ReserveInvitationAttempt(_ context.Context, hash string, maxAttempts int) (bool, error) {
	v, ok := f.invites[hash]
	if !ok || v.RevokedAt != nil || v.FailedAttempts >= maxAttempts {
		return false, nil
	}

	v.FailedAttempts++
	f.invites[hash] = v
	return true, nil
}

func (f *fakeIdentity) SettleInvitationAttempt(_ context.Context, hash string, maxAttempts int, hit bool) (bool, error) {
	v, ok := f.invites[hash]
	if !ok {
		return false, nil
	}

	if hit {
		v.FailedAttempts = max(v.FailedAttempts-1, 0)
		f.invites[hash] = v
		return false, nil
	}

	if v.RevokedAt != nil || v.FailedAttempts < maxAttempts {
		return false, nil
	}

	now := time.Now()
	v.RevokedAt = &now
	f.invites[hash] = v
	return true, nil
}

func (f *fakeIdentity) SponsorOf(_ context.Context, membershipID string) (string, string, error) {
	if f.sponsorErr != nil {
		return "", "", f.sponsorErr
	}

	m, ok := f.memberships[membershipID]
	if !ok || m.SponsorID == nil {
		return "", "", nil
	}

	access := "own"
	for _, v := range f.invites {
		if m.InvitedBy != nil && v.ID == *m.InvitedBy {
			access = v.SponsorAccess
		}
	}

	return *m.SponsorID, access, nil
}

func (f *fakeIdentity) TouchIdentityExpiry(_ context.Context, identityID string) {
	if secs := f.idleSecs[identityID]; secs > 0 {
		f.expiries[identityID] = time.Now().Add(time.Duration(secs) * time.Second)
	}
}

func (f *fakeIdentity) id(kind string) string { f.seq++; return fmt.Sprintf("%s-%d", kind, f.seq) }

// applicationOf answers the username of the application whose seat
// created this tenant ("" when the operator did) — mirrors the store's
// tenantSelect join, for a listing's `application` field.
func (f *fakeIdentity) applicationOf(t postgres.Tenant) string {
	if t.CreatedByMembershipID == nil {
		return ""
	}

	m, ok := f.memberships[*t.CreatedByMembershipID]
	if !ok {
		return ""
	}

	return m.Username
}

func (f *fakeIdentity) CreateTenant(_ context.Context, slug, display string, createdByMembershipID *string) (postgres.Tenant, error) {
	if _, dup := f.tenants[slug]; dup {
		return postgres.Tenant{}, postgres.ErrConflict
	}

	t := postgres.Tenant{ID: f.id("t"), Slug: slug, DisplayName: display, CreatedByMembershipID: createdByMembershipID}
	t.Application = f.applicationOf(t)
	f.tenants[slug] = t
	return t, nil
}

// RenameTenant mirrors the store: the display name changes, the slug and
// everything else do not, and an unknown slug answers ok=false.
func (f *fakeIdentity) RenameTenant(_ context.Context, slug, displayName string) (postgres.Tenant, bool, error) {
	t, ok := f.tenants[slug]
	if !ok {
		return postgres.Tenant{}, false, nil
	}

	t.DisplayName = displayName
	f.tenants[slug] = t
	return t, true, nil
}

func (f *fakeIdentity) ListTenants(context.Context) ([]postgres.Tenant, error) {
	var out []postgres.Tenant
	for _, t := range f.tenants {
		if t.Slug == postgres.ClusterTenantSlug {
			continue
		}

		out = append(out, t)
	}

	return out, nil
}

func (f *fakeIdentity) TenantsCreatedBy(_ context.Context, membershipID string) ([]postgres.Tenant, error) {
	if f.tenantsCreatedErr != nil {
		return nil, f.tenantsCreatedErr
	}

	var out []postgres.Tenant
	for _, t := range f.tenants {
		if t.CreatedByMembershipID != nil && *t.CreatedByMembershipID == membershipID {
			out = append(out, t)
		}
	}

	return out, nil
}

func (f *fakeIdentity) TenantBySlug(_ context.Context, slug string) (postgres.Tenant, bool, error) {
	t, ok := f.tenants[slug]
	return t, ok, nil
}

func (f *fakeIdentity) TenantByID(_ context.Context, id string) (postgres.Tenant, bool, error) {
	for _, t := range f.tenants {
		if t.ID == id {
			return t, true, nil
		}
	}

	return postgres.Tenant{}, false, nil
}

// DeleteTenant mirrors the store's cascades: memberships (FK ON DELETE
// CASCADE), and every authenticator and
// enrollment token minted THROUGH this tenant, now that minted_in_tenant_id
// is ON DELETE CASCADE rather than SET NULL (schema.sql): a credential
// dies with the tenant it was minted in instead of quietly losing its
// D-A7 fence and reading as a legacy (NULL-stamped) mint from then on.
func (f *fakeIdentity) DeleteTenant(_ context.Context, slug string) (bool, error) {
	if slug == postgres.ClusterTenantSlug {
		return false, postgres.ErrClusterTenantProtected
	}

	t, ok := f.tenants[slug]
	if !ok {
		return false, nil
	}

	// SR-46: the store refuses a tenant that still holds namespaces.
	for _, o := range f.owners {
		if o[0] == t.ID {
			return false, postgres.ErrTenantHasNamespaces
		}
	}

	for _, m := range f.memberships {
		if m.TenantID == t.ID {
			f.settleUnstamped(m.IdentityID)
		}
	}

	delete(f.tenants, slug)
	for id, m := range f.memberships {
		if m.TenantID == t.ID {
			delete(f.memberships, id)
		}
	}

	for id, a := range f.auths {
		if a.MintedInTenantID != nil && *a.MintedInTenantID == t.ID {
			delete(f.auths, id)
		}
	}

	for hash, e := range f.enroll {
		if e.mintedInTenantID != nil && *e.mintedInTenantID == t.ID {
			delete(f.enroll, hash)
		}
	}

	return true, nil
}

func (f *fakeIdentity) CreateIdentity(_ context.Context, username, kind string, createdBy *string) (postgres.Identity, error) {
	if _, dup := f.identities[username]; dup {
		return postgres.Identity{}, postgres.ErrConflict
	}

	id := postgres.Identity{ID: f.id("i"), Username: username, Kind: kind, CreatedBy: createdBy, CreatedAt: time.Now()}
	f.identities[username] = id
	return id, nil
}

func (f *fakeIdentity) IdentityByUsername(_ context.Context, username string) (postgres.Identity, bool, error) {
	if err := f.identityErr[username]; err != nil {
		return postgres.Identity{}, false, err
	}

	id, ok := f.identities[username]
	return id, ok, nil
}

func (f *fakeIdentity) identityByID(id string) (postgres.Identity, bool) {
	for _, i := range f.identities {
		if i.ID == id {
			return i, true
		}
	}

	return postgres.Identity{}, false
}

func (f *fakeIdentity) tenantByID(id string) postgres.Tenant {
	for _, t := range f.tenants {
		if t.ID == id {
			return t
		}
	}

	return postgres.Tenant{}
}

func (f *fakeIdentity) AddSponsoredMembership(ctx context.Context, identityID, tenantID string, isAdmin bool, createdBy *string, sponsorID string, sponsorSignIn bool) (postgres.Membership, error) {
	if sponsorID == "" {
		return postgres.Membership{}, postgres.ErrSponsorRefused
	}

	i, ok := f.identityByID(identityID)
	if !ok {
		return postgres.Membership{}, postgres.ErrSponsorRefused
	}

	if i.Kind != "agent" && i.Kind != "service" {
		return postgres.Membership{}, postgres.ErrSponsoredKind
	}

	sponsor, ok := f.memberships[sponsorID]
	if !ok || sponsor.TenantID != tenantID || sponsor.RetiredAt != nil {
		return postgres.Membership{}, postgres.ErrSponsorRefused
	}

	m, err := f.AddMembership(ctx, identityID, tenantID, isAdmin, createdBy)
	if err != nil {
		return postgres.Membership{}, err
	}

	m.SponsorID = &sponsorID
	m.SponsorUsername = sponsor.Username
	m.SponsorSignIn = sponsorSignIn
	f.memberships[m.ID] = m
	return m, nil
}

func (f *fakeIdentity) AddMembership(_ context.Context, identityID, tenantID string, isAdmin bool, createdBy *string) (postgres.Membership, error) {
	for _, m := range f.memberships {
		if m.IdentityID == identityID && m.TenantID == tenantID {
			return postgres.Membership{}, postgres.ErrConflict
		}
	}

	f.keepPasswordHome(identityID)
	i, _ := f.identityByID(identityID)
	t := f.tenantByID(tenantID)
	m := postgres.Membership{ID: f.id("m"), IdentityID: identityID, Username: i.Username, Kind: i.Kind,
		TenantID: tenantID, TenantSlug: t.Slug, IsAdmin: isAdmin, CreatedBy: createdBy, CreatedAt: time.Now(),
		TenantCreatedByMembershipID: t.CreatedByMembershipID}
	f.memberships[m.ID] = m
	return m, nil
}

func (f *fakeIdentity) MembershipByID(_ context.Context, id string) (postgres.Membership, error) {
	f.byIDReads++
	if f.byIDErr != nil {
		return postgres.Membership{}, f.byIDErr
	}

	m, ok := f.memberships[id]
	if !ok {
		return postgres.Membership{}, fmt.Errorf("membership lookup: %w", sql.ErrNoRows)
	}

	return m, nil
}

// putLiveSeat stores a live seat for a token minted without the member
// routes. The tenant wall harness uses it.
func (f *fakeIdentity) putLiveSeat(id, tenantID string, admin bool) {
	f.memberships[id] = postgres.Membership{
		ID: id, IdentityID: "i-" + id, Username: id, TenantID: tenantID, IsAdmin: admin,
	}
}

func (f *fakeIdentity) MembershipOf(_ context.Context, identityID, tenantID string) (postgres.Membership, bool, error) {
	if err := f.membershipErr[identityID]; err != nil {
		return postgres.Membership{}, false, err
	}

	for _, m := range f.memberships {
		if m.IdentityID == identityID && m.TenantID == tenantID {
			return m, true, nil
		}
	}

	return postgres.Membership{}, false, nil
}

func (f *fakeIdentity) MembershipsOf(_ context.Context, identityID string) ([]postgres.Membership, error) {
	var out []postgres.Membership
	for _, m := range f.memberships {
		if m.IdentityID == identityID && m.RetiredAt == nil {
			out = append(out, m)
		}
	}

	return out, nil
}

// RetireMembership mirrors the store's shape: authenticators of the
// identity are deleted (no further exchange succeeds), the named seat is
// stamped retired_at and kept (RFC-0019 §6.3, Q6). Round three review
// (finding 3): unused enrollment tokens die alongside the authenticators —
// an `en_` token minted before revocation must not still redeem after.
func (f *fakeIdentity) RetireMembership(_ context.Context, tenantID, username string) (bool, error) {
	for id, m := range f.memberships {
		if m.TenantID != tenantID || m.Username != username || m.RetiredAt != nil {
			continue
		}

		for aid, a := range f.auths {
			if a.IdentityID == m.IdentityID {
				delete(f.auths, aid)
			}
		}

		for hash, e := range f.enroll {
			if e.identityID == m.IdentityID && !e.used {
				delete(f.enroll, hash)
			}
		}

		now := time.Now()
		m.RetiredAt = &now
		f.memberships[id] = m
		f.bumpEpochIfOriginsSet(m.IdentityID)
		return true, nil
	}

	return false, nil
}

// PurgeMembership mirrors the store's shape (F6): removes a RETIRED
// seat's row outright; ON DELETE SET NULL becomes "clear the tenant's
// created_by_membership_id" here.
func (f *fakeIdentity) PurgeMembership(_ context.Context, tenantID, username string) (bool, error) {
	for id, m := range f.memberships {
		if m.TenantID != tenantID || m.Username != username || m.RetiredAt == nil {
			continue
		}

		delete(f.memberships, id)
		for slug, t := range f.tenants {
			if t.CreatedByMembershipID != nil && *t.CreatedByMembershipID == id {
				t.CreatedByMembershipID = nil
				t.Application = ""
				f.tenants[slug] = t
			}
		}

		f.bumpEpochIfOriginsSet(m.IdentityID)
		return true, nil
	}

	return false, nil
}

// bumpEpochIfOriginsSet mirrors the store's own rule (RFC-0019 §15.5,
// D-A9 amended): revoking or purging an application that had registered
// a non-empty origin list bumps the settings epoch, exactly as
// SetApplicationCORSOrigins does — a mutation nobody else would
// otherwise notice until an unrelated settings change.
func (f *fakeIdentity) bumpEpochIfOriginsSet(identityID string) {
	if len(f.appOrigins[identityID]) > 0 {
		f.settingsEpoch++
	}
}

// ApplicationCORSOriginsOf/SetApplicationCORSOrigins/ApplicationOrigins/
// BumpSettingsEpoch/SettingsEpoch mirror the store's D-A9 amended shape
// (RFC-0019 §15.5/§15.10): each application's own list, keyed by
// identity id, and the cluster-wide epoch every mutation bumps.
func (f *fakeIdentity) ApplicationCORSOriginsOf(_ context.Context, identityID string) (origins []string, isApplication, found bool, err error) {
	id, ok := f.identityByID(identityID)
	if !ok {
		return nil, false, false, nil
	}

	return append([]string(nil), f.appOrigins[identityID]...), id.Kind == "application", true, nil
}

func (f *fakeIdentity) SetApplicationCORSOrigins(_ context.Context, identityID string, origins []string) (bool, error) {
	id, ok := f.identityByID(identityID)
	if !ok || id.Kind != "application" {
		return false, nil
	}

	f.appOrigins[identityID] = append([]string(nil), origins...)
	return true, nil
}

func (f *fakeIdentity) ApplicationOrigins(_ context.Context) (union []string, byTenant map[string][]string, err error) {
	byTenant = map[string][]string{}
	seen := map[string]bool{}
	for _, m := range f.memberships {
		if m.TenantID != f.tenants[postgres.ClusterTenantSlug].ID || m.RetiredAt != nil {
			continue
		}

		id, ok := f.identityByID(m.IdentityID)
		if !ok || id.Kind != "application" {
			continue
		}

		for _, o := range f.appOrigins[id.ID] {
			if !seen[o] {
				seen[o] = true
				union = append(union, o)
			}
		}
	}

	for slug, t := range f.tenants {
		if t.CreatedByMembershipID == nil {
			continue
		}

		creator, ok := f.memberships[*t.CreatedByMembershipID]
		if !ok || creator.RetiredAt != nil {
			continue
		}

		id, ok := f.identityByID(creator.IdentityID)
		if !ok || id.Kind != "application" {
			continue
		}

		// An entry even when the list is empty: absence means "fall back
		// to the union", which would let another application's origin
		// reach this tenant. See Store.ApplicationOrigins.
		byTenant[slug] = append([]string(nil), f.appOrigins[id.ID]...)
	}

	return union, byTenant, nil
}

func (f *fakeIdentity) BumpSettingsEpoch(context.Context) (int64, error) {
	f.settingsEpoch++
	return f.settingsEpoch, nil
}

func (f *fakeIdentity) SettingsEpoch(context.Context) (int64, error) {
	return f.settingsEpoch, nil
}

// RememberAssertionNonce mirrors the store's ON CONFLICT DO NOTHING
// insert: fresh=false on a repeat (sub, nonce) pair.
func (f *fakeIdentity) RememberAssertionNonce(_ context.Context, sub, nonce string, expiresAt time.Time) (bool, error) {
	if f.nonces == nil {
		f.nonces = map[string]bool{}
	}

	key := sub + "|" + nonce
	if f.nonces[key] {
		return false, nil
	}

	f.nonces[key] = true
	return true, nil
}

func (f *fakeIdentity) ListMemberships(_ context.Context, tenantID string) ([]postgres.Membership, error) {
	if f.listMembershipsErr != nil {
		return nil, f.listMembershipsErr
	}

	var out []postgres.Membership
	for _, m := range f.memberships {
		if m.TenantID == tenantID {
			out = append(out, m)
		}
	}

	return out, nil
}

func (f *fakeIdentity) SetMembershipAdmin(_ context.Context, tenantID, username string, isAdmin bool) (bool, error) {
	for id, m := range f.memberships {
		if m.TenantID == tenantID && m.Username == username {
			if m.IsAdmin == isAdmin {
				return false, nil
			}

			m.IsAdmin = isAdmin
			f.memberships[id] = m
			return true, nil
		}
	}

	return false, nil
}

func (f *fakeIdentity) SetMembershipActAs(_ context.Context, tenantID, username string, allowed bool) (bool, error) {
	for id, m := range f.memberships {
		if m.TenantID == tenantID && m.Username == username {
			if m.ActAs == allowed {
				return false, nil
			}

			m.ActAs = allowed
			f.memberships[id] = m
			return true, nil
		}
	}

	return false, nil
}

// RemoveMembership mirrors the store's RFC-0019 §15.4 (D-A8) shape: the
// membership and its grants go, and so do every authenticator and unused
// enrollment token this identity holds that was minted THROUGH this
// tenant — credentials minted elsewhere, and the identity row itself,
// survive.
func (f *fakeIdentity) RemoveMembership(_ context.Context, tenantID, username string, _ ...bool) (bool, error) {
	for id, m := range f.memberships {
		if m.TenantID != tenantID || m.Username != username {
			continue
		}

		f.settleUnstamped(m.IdentityID)
		delete(f.memberships, id)
		for k := range f.grants {
			if strings.HasPrefix(k, id+"|") {
				f.dropGrant(k)
			}
		}

		for aid, a := range f.auths {
			if a.IdentityID == m.IdentityID && a.Kind != "password" && a.MintedInTenantID != nil && *a.MintedInTenantID == tenantID {
				delete(f.auths, aid)
			}
		}

		for hash, e := range f.enroll {
			if e.identityID == m.IdentityID && !e.used && e.mintedInTenantID != nil && *e.mintedInTenantID == tenantID {
				delete(f.enroll, hash)
			}
		}

		return true, nil
	}

	return false, nil
}

func (f *fakeIdentity) AddAuthenticator(_ context.Context, identityID, kind, alg, material, keyPrefix, label string, caps []string, mintedInTenantID, createdBy *string, expiresAt *time.Time) (postgres.Authenticator, error) {
	for _, a := range f.auths {
		if a.Kind == kind && a.material == material && kind != "password" {
			return postgres.Authenticator{}, postgres.ErrConflict
		}
	}

	i, _ := f.identityByID(identityID)
	a := postgres.Authenticator{ID: f.id("a"), IdentityID: identityID, Username: i.Username, Kind: kind, Alg: alg,
		Caps: caps, KeyPrefix: keyPrefix, Label: label, CreatedBy: createdBy, CreatedAt: time.Now(), ExpiresAt: expiresAt, MintedInTenantID: mintedInTenantID}
	f.auths[a.ID] = fakeAuth{Authenticator: a, material: material}
	return a, nil
}

func (f *fakeIdentity) SetPassword(_ context.Context, identityID, hash, tenantID string, createdBy *string) error {
	if f.passwordErr != nil {
		return f.passwordErr
	}

	for id, a := range f.auths {
		if a.IdentityID == identityID && a.Kind == "password" {
			a.material, a.MintedInTenantID, a.CreatedBy = hash, &tenantID, createdBy
			f.auths[id] = a
			return nil
		}
	}

	_, err := f.AddAuthenticator(context.Background(), identityID, "password", "", hash, "", "", auth.AllCaps, &tenantID, createdBy, nil)
	return err
}

func (f *fakeIdentity) ListAuthenticators(_ context.Context, identityID string) ([]postgres.Authenticator, error) {
	var out []postgres.Authenticator
	for _, a := range f.auths {
		if a.IdentityID == identityID {
			out = append(out, a.Authenticator)
		}
	}

	return out, nil
}

// DeleteAuthenticator mirrors the store: a jwt_claims binding is
// disabled (kept, stamped), every other kind deleted.
func (f *fakeIdentity) DeleteAuthenticator(_ context.Context, identityID, id string) (bool, error) {
	a, ok := f.auths[id]
	if !ok || a.IdentityID != identityID {
		return false, nil
	}

	if a.Kind == auth.KindJWTClaims {
		if a.DisabledAt == nil {
			now := time.Now()
			a.DisabledAt = &now
		}

		f.auths[id] = a
		return true, nil
	}

	delete(f.auths, id)
	// Postgres sets authenticator_id NULL when the key row goes (ON DELETE
	// SET NULL). A later TokenCredential then sees an empty id.
	for i, ss := range f.sessions {
		if ss.AuthenticatorID != nil && *ss.AuthenticatorID == id {
			ss.AuthenticatorID = nil
			f.sessions[i] = ss
		}
	}

	return true, nil
}

func (f *fakeIdentity) PasswordOf(_ context.Context, username string) (postgres.PasswordMatch, bool, error) {
	if f.passwordErr != nil {
		return postgres.PasswordMatch{}, false, f.passwordErr
	}

	i, ok := f.identities[username]
	if !ok {
		return postgres.PasswordMatch{}, false, nil
	}

	for _, a := range f.auths {
		if a.IdentityID == i.ID && a.Kind == "password" {
			return postgres.PasswordMatch{Hash: a.material, Identity: i, AuthenticatorID: a.ID, HomeTenantID: f.homeOf(a.Authenticator)}, true, nil
		}
	}

	return postgres.PasswordMatch{}, false, nil
}

func (f *fakeIdentity) IdentityByAPIKeyHash(_ context.Context, hash string) (postgres.KeyMatch, bool, error) {
	for _, a := range f.auths {
		if a.Kind == "api_key" && a.material == hash {
			if a.ExpiresAt != nil && !a.ExpiresAt.After(time.Now()) {
				return postgres.KeyMatch{}, false, nil
			}

			i, ok := f.identityByID(a.IdentityID)
			return postgres.KeyMatch{Identity: i, Caps: a.Caps, AuthenticatorID: a.ID, MintedInTenantID: a.MintedInTenantID,
				HomeTenantID: f.homeOf(a.Authenticator), ExpiresAt: a.ExpiresAt}, ok, nil
		}
	}

	return postgres.KeyMatch{}, false, nil
}

// TokenCredential reads the session the fake recorded for jti.
func (f *fakeIdentity) TokenCredential(_ context.Context, jti string) (string, string, bool, error) {
	if f.tokenCredErr != nil {
		return "", "", false, f.tokenCredErr
	}

	for _, ss := range f.sessions {
		if ss.JTI != jti {
			continue
		}

		id := ""
		if ss.AuthenticatorID != nil {
			id = *ss.AuthenticatorID
		}

		return ss.Kind, id, true, nil
	}

	return "", "", false, nil
}

func (f *fakeIdentity) RecordTokenIssue(_ context.Context, jti, identityID, membershipID string, authenticatorID *string, kind string, expiresAt time.Time, actMembershipID, actUsername *string) error {
	if f.recordIssueErr != nil {
		return f.recordIssueErr
	}

	i, _ := f.identityByID(identityID)
	ss := postgres.Session{JTI: jti, IdentityID: identityID, Username: i.Username, MembershipID: membershipID, AuthenticatorID: authenticatorID, Kind: kind, IssuedAt: time.Now(), ExpiresAt: expiresAt, ActMembershipID: actMembershipID}
	// The acting NAME comes from the argument, exactly as the store writes
	// it into its own column (I-A12.5) — never derived from the membership
	// map here. Deriving it would make this fake answer correctly for a
	// handler that passed nil, which is precisely the wiring the tests
	// exist to hold.
	if actUsername != nil {
		ss.ActUsername = *actUsername
	}

	f.sessions = append(f.sessions, ss)
	return nil
}

func (f *fakeIdentity) LiveSessions(_ context.Context, tenantID, membershipID string, limit, offset int) ([]postgres.Session, error) {
	var out []postgres.Session
	for _, ss := range f.sessions {
		m := f.memberships[ss.MembershipID]
		if m.TenantID == tenantID && (membershipID == "" || ss.MembershipID == membershipID) && ss.ExpiresAt.After(time.Now()) {
			out = append(out, ss)
		}
	}

	if offset > len(out) {
		offset = len(out)
	}

	out = out[offset:]
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}

	return out, nil
}

func (f *fakeIdentity) CountLiveSessions(ctx context.Context, tenantID string) (map[string]int, error) {
	all, _ := f.LiveSessions(ctx, tenantID, "", 0, 0)
	out := map[string]int{}
	for _, ss := range all {
		out[ss.MembershipID]++
	}

	return out, nil
}

func (f *fakeIdentity) TenantNamespaceStats(_ context.Context, tenantID string) (int, map[string]int, error) {
	total := 0
	owned := map[string]int{}
	for ns, rec := range f.owners {
		if rec[0] != tenantID || f.trash.isDeleted(ns) {
			continue
		}

		total++
		if rec[1] != "" {
			owned[rec[1]]++
		}
	}

	return total, owned, nil
}

func (f *fakeIdentity) TenantAuthenticators(_ context.Context, tenantID string) ([]postgres.Authenticator, error) {
	var out []postgres.Authenticator
	for _, a := range f.auths {
		for _, m := range f.memberships {
			if m.TenantID == tenantID && m.IdentityID == a.IdentityID {
				out = append(out, a.Authenticator)
				break
			}
		}
	}

	return out, nil
}

func (f *fakeIdentity) TenantNamespaces(_ context.Context, tenantID string, _ int) ([]postgres.NamespaceMeta, error) {
	var out []postgres.NamespaceMeta
	for ns, rec := range f.owners {
		if rec[0] == tenantID && !f.trash.isDeleted(ns) {
			out = append(out, postgres.NamespaceMeta{Namespace: ns, DisplayName: f.names[ns], TenantID: tenantID})
		}
	}

	return out, nil
}

func (f *fakeIdentity) PublicKeysOf(_ context.Context, username string) (postgres.Identity, []postgres.PublicKey, error) {
	i, ok := f.identities[username]
	if !ok {
		return postgres.Identity{}, nil, nil
	}

	var keys []postgres.PublicKey
	for _, a := range f.auths {
		if a.IdentityID == i.ID && a.Kind == "public_key" {
			// Mirrors the real store's `expires_at IS NOT NULL AND
			// expires_at < now()` (postgres/identity.go) — without this the
			// fake answered every key live regardless of ExpiresAt, and a
			// test minting an already-expired key to prove a route refuses
			// it would pass for the wrong reason.
			expired := a.ExpiresAt != nil && a.ExpiresAt.Before(time.Now())
			keys = append(keys, postgres.PublicKey{ID: a.ID, Alg: a.Alg, Material: a.material, Caps: a.Caps, Expired: expired, ExpiresAt: a.ExpiresAt, MintedInTenantID: a.MintedInTenantID,
				HomeTenantID: f.homeOf(a.Authenticator)})
		}
	}

	return i, keys, nil
}

// TouchAuthenticator stamps last_used_at as the real store's UPDATE does,
// so a route that must NOT touch it (the verify route: last_used_at means
// "exchanged at statefs") can be told apart from the exchange that must.
func (f *fakeIdentity) TouchAuthenticator(_ context.Context, id string) {
	a, ok := f.auths[id]
	if !ok {
		return
	}

	now := time.Now()
	a.LastUsedAt = &now
	f.auths[id] = a
}

func (f *fakeIdentity) UpsertGrant(_ context.Context, membershipID, namespace, access string, _ *string) error {
	if f.upsertGrantErr != nil {
		return f.upsertGrantErr
	}

	// The store's grantPin takes no grant on a trashed pin.
	if f.trash.isDeleted(namespace) {
		return postgres.ErrNamespaceNotPinned
	}

	f.grants[membershipID+"|"+namespace] = access
	if access != "write" {
		delete(f.grantKinds, membershipID+"|"+namespace)
	}

	return nil
}

func (f *fakeIdentity) UpsertGrantKinds(ctx context.Context, membershipID, namespace, access string, kinds []string, createdBy *string) error {
	if f.trash.isDeleted(namespace) {
		return postgres.ErrNamespaceNotPinned
	}

	f.grantKinds[membershipID+"|"+namespace] = kinds
	return f.UpsertGrant(ctx, membershipID, namespace, access, createdBy)
}

// KindsFor mirrors the store's one statement: the rules on the pin, and
// the kinds of an effective WRITE grant only. A team grant is part of
// that effective grant.
func (f *fakeIdentity) KindsFor(_ context.Context, membershipID, namespace string) (*cluster.AllowedKinds, []string, error) {
	if f.kindsErr != nil {
		return nil, nil, f.kindsErr
	}

	// The store joins the pin to the seat's tenant. A miss is the same
	// error a moved namespace returns, so the mint stops.
	rec, pinned := f.owners[namespace]
	m, seated := f.memberships[membershipID]
	if !pinned || !seated || m.TenantID != rec[0] {
		return nil, nil, fmt.Errorf("kinds for %q: %w", namespace, postgres.ErrNamespaceNotPinned)
	}

	rules := f.scopes.rulesOf(namespace)
	g := f.effective(membershipID, namespace)
	if g.Access != cluster.GrantWrite {
		return rules, nil, nil
	}

	return rules, append([]string{}, g.Kinds...), nil
}

// dropGrant removes the grant row: the access and the kinds together.
func (f *fakeIdentity) dropGrant(key string) {
	delete(f.grants, key)
	delete(f.grantKinds, key)
}

// kindsOfGrant answers the kinds of a grant as the store does: never nil.
func (f *fakeIdentity) kindsOfGrant(key string) []string {
	return append([]string{}, f.grantKinds[key]...)
}

func (f *fakeIdentity) DeleteGrant(_ context.Context, membershipID, namespace string) (bool, error) {
	if f.deleteGrantErr != nil {
		return false, f.deleteGrantErr
	}

	_, ok := f.grants[membershipID+"|"+namespace]
	f.dropGrant(membershipID + "|" + namespace)
	return ok, nil
}

// ListGrants answers the tenant's grants the way the Postgres store does:
// one row per (seat, namespace), the member's username joined in.
func (f *fakeIdentity) ListGrants(_ context.Context, tenantID string) ([]postgres.Grant, error) {
	if f.listGrantsErr != nil {
		return nil, f.listGrantsErr
	}

	var out []postgres.Grant
	for key, access := range f.grants {
		parts := strings.SplitN(key, "|", 2)
		m, ok := f.memberships[parts[0]]
		if !ok || m.TenantID != tenantID {
			continue
		}

		out = append(out, postgres.Grant{
			MembershipID: m.ID, Username: m.Username, Namespace: parts[1], Access: access,
			Kinds: f.kindsOfGrant(key), Source: cluster.GrantSourceDirect,
			ReplacesTeam: f.liveTeamGrant(m.ID, parts[1]),
		})
	}

	for _, team := range f.teams {
		if team.tenantID != tenantID || team.name == "" {
			continue
		}

		for ns, g := range team.grants {
			if !f.teamGrantLive(team, ns, g) {
				continue
			}

			kinds := []string{}
			if g.access == cluster.GrantWrite {
				kinds = append([]string{}, g.kinds...)
			}

			for memberID := range team.members {
				m, ok := f.memberships[memberID]
				if !ok || m.TenantID != tenantID {
					continue
				}

				out = append(out, postgres.Grant{
					MembershipID: m.ID, Username: m.Username, Namespace: ns, Access: g.access,
					Kinds: kinds, Source: team.name,
				})
			}
		}
	}

	return out, nil
}

func (f *fakeIdentity) TenantGrantCounts(_ context.Context, tenantID string) (map[string]map[string]int, error) {
	if f.grantCountsErr != nil {
		return nil, f.grantCountsErr
	}

	seen := map[string]map[string]struct{}{}
	add := func(member, ns string) {
		m, ok := f.memberships[member]
		// The view joins live pins only: a grant on a trashed pin is no
		// row, so the count matches the listing (PERMISSIONS.md §5.8).
		if !ok || m.TenantID != tenantID || f.trash.isDeleted(ns) {
			return
		}

		if seen[member] == nil {
			seen[member] = map[string]struct{}{}
		}

		seen[member][ns] = struct{}{}
	}

	for key := range f.grants {
		parts := strings.SplitN(key, "|", 2)
		add(parts[0], parts[1])
	}

	for _, team := range f.teams {
		for ns, g := range team.grants {
			if !f.teamGrantLive(team, ns, g) {
				continue
			}

			for memberID := range team.members {
				add(memberID, ns)
			}
		}
	}

	out := map[string]map[string]int{}
	for member, nss := range seen {
		for ns := range nss {
			g := f.effective(member, ns)
			if !g.HasAccess() {
				continue
			}

			if out[member] == nil {
				out[member] = map[string]int{}
			}

			out[member][g.Access]++
		}
	}

	return out, nil
}

func (f *fakeIdentity) GrantFor(_ context.Context, membershipID, namespace string) (string, error) {
	if f.grantErr != nil {
		return "", f.grantErr
	}

	g := f.effective(membershipID, namespace)
	if !g.HasAccess() {
		return "", nil
	}

	return g.Access, nil
}

// fakeTeam is one team. Its grants are the rows the view would read.
// incarnation 0 matches a pin a test has not moved.
type fakeTeam struct {
	id, tenantID, name string
	createdAt          time.Time
	members            map[string]struct{}
	grants             map[string]fakeTeamGrant
}

type fakeTeamGrant struct {
	access      string
	kinds       []string
	incarnation int64
}

func (f *fakeIdentity) addTeam(tenantID, name string, memberIDs ...string) string {
	if f.teams == nil {
		f.teams = map[string]*fakeTeam{}
	}

	members := map[string]struct{}{}
	for _, id := range memberIDs {
		members[id] = struct{}{}
	}

	teamID := f.id("team")
	f.teams[teamID] = &fakeTeam{
		id: teamID, tenantID: tenantID, name: name, members: members, grants: map[string]fakeTeamGrant{},
	}
	return teamID
}

func (f *fakeIdentity) grantTeam(teamID, namespace, access string, kinds []string, incarnation int64) {
	f.teams[teamID].grants[namespace] = fakeTeamGrant{access: access, kinds: append([]string{}, kinds...), incarnation: incarnation}
}

// teamGrantOutcomes is the dry-run list. A move drops every team grant.
// Name, then team id, so two runs list the same rows.
func (f *fakeIdentity) teamGrantOutcomes(namespace string) []postgres.TeamGrantOutcome {
	var out []postgres.TeamGrantOutcome
	for _, team := range f.teams {
		g, ok := team.grants[namespace]
		if !ok {
			continue
		}

		out = append(out, postgres.TeamGrantOutcome{
			TeamID: team.id, Name: team.name, Access: g.access,
			Kinds: append([]string{}, g.kinds...), Dropped: true,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}

		return out[i].TeamID < out[j].TeamID
	})
	return out
}

// teamGrantRows is the audit snapshot. An empty list is [], not null.
func (f *fakeIdentity) teamGrantRows(namespace string) []postgres.TeamGrantRow {
	out := []postgres.TeamGrantRow{}
	for _, team := range f.teams {
		g, ok := team.grants[namespace]
		if !ok {
			continue
		}

		out = append(out, postgres.TeamGrantRow{
			TeamID: team.id, Access: g.access, Kinds: append([]string{}, g.kinds...),
			Incarnation: fmt.Sprintf("%d", g.incarnation),
		})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].TeamID < out[j].TeamID })
	return out
}

func (f *fakeIdentity) clearTeamGrants(namespace string) {
	for _, team := range f.teams {
		delete(team.grants, namespace)
	}
}

func (f *fakeIdentity) seatByUsername(username string) (postgres.Membership, bool) {
	for _, m := range f.memberships {
		if m.Username == username {
			return m, true
		}
	}

	return postgres.Membership{}, false
}

// sponsorSeat makes sponsorID the sponsor of childID. access is the
// invitation's sponsor_access: read, own, or any other word.
func (f *fakeIdentity) sponsorSeat(childID, sponsorID, access string) {
	m := f.memberships[childID]
	m.SponsorID = &sponsorID
	invID := f.id("v")
	m.InvitedBy = &invID
	f.memberships[childID] = m
	f.invites["sp|"+invID] = fakeInvite{Invitation: postgres.Invitation{ID: invID, SponsorAccess: access, TenantID: m.TenantID}}
}

func (f *fakeIdentity) pinTenant(namespace string) (string, bool) {
	rec, ok := f.owners[namespace]
	if !ok {
		return "", false
	}

	return rec[0], true
}

func (f *fakeIdentity) teamGrantLive(team *fakeTeam, namespace string, g fakeTeamGrant) bool {
	if team.name == "" || (g.access != cluster.GrantRead && g.access != cluster.GrantWrite) {
		return false
	}

	tenantID, ok := f.pinTenant(namespace)
	return ok && tenantID == team.tenantID && g.incarnation == f.pinIncarnation[namespace]
}

func (f *fakeIdentity) liveTeamGrants(membershipID, namespace string) []cluster.TeamGrant {
	var out []cluster.TeamGrant
	for _, team := range f.teams {
		if _, member := team.members[membershipID]; !member {
			continue
		}

		g, ok := team.grants[namespace]
		if !ok || !f.teamGrantLive(team, namespace, g) {
			continue
		}

		out = append(out, cluster.TeamGrant{Name: team.name, Access: g.access, Kinds: append([]string{}, g.kinds...)})
	}

	return out
}

func (f *fakeIdentity) liveTeamGrant(membershipID, namespace string) bool {
	return len(f.liveTeamGrants(membershipID, namespace)) > 0
}

func canonTeamName(name string) (string, error) {
	canon, ok := cluster.CanonicalTeamName(name)
	if !ok {
		return "", postgres.ErrTeamName
	}

	return canon, nil
}

func (f *fakeIdentity) teamByName(tenantID, name string) *fakeTeam {
	for _, team := range f.teams {
		if team.tenantID == tenantID && team.name == name {
			return team
		}
	}

	return nil
}

func (f *fakeIdentity) CreateTeam(_ context.Context, tenantID, name string, _ *string) (postgres.TeamRecord, error) {
	if f.teamErr != nil {
		return postgres.TeamRecord{}, f.teamErr
	}

	name, err := canonTeamName(name)
	if err != nil {
		return postgres.TeamRecord{}, err
	}

	if f.teamByName(tenantID, name) != nil {
		return postgres.TeamRecord{}, postgres.ErrConflict
	}

	if f.teams == nil {
		f.teams = map[string]*fakeTeam{}
	}

	teamID := f.id("team")
	now := time.Now().UTC()
	f.teams[teamID] = &fakeTeam{
		id: teamID, tenantID: tenantID, name: name, createdAt: now,
		members: map[string]struct{}{}, grants: map[string]fakeTeamGrant{},
	}
	return postgres.TeamRecord{Name: name, CreatedAt: now, Seats: []string{}, Grants: []postgres.TeamGrantRecord{}}, nil
}

func (f *fakeIdentity) RenameTeam(_ context.Context, tenantID, name, newName string) error {
	if f.teamErr != nil {
		return f.teamErr
	}

	var err error
	name, err = canonTeamName(name)
	if err != nil {
		return err
	}

	newName, err = canonTeamName(newName)
	if err != nil {
		return err
	}

	team := f.teamByName(tenantID, name)
	if team == nil {
		return postgres.ErrTeamNotFound
	}

	if other := f.teamByName(tenantID, newName); other != nil && other != team {
		return postgres.ErrConflict
	}

	team.name = newName
	return nil
}

func (f *fakeIdentity) DeleteTeam(_ context.Context, tenantID, name string) (bool, error) {
	if f.teamErr != nil {
		return false, f.teamErr
	}

	name, err := canonTeamName(name)
	if err != nil {
		return false, err
	}

	team := f.teamByName(tenantID, name)
	if team == nil {
		return false, nil
	}

	delete(f.teams, team.id)
	return true, nil
}

func (f *fakeIdentity) AddTeamSeat(_ context.Context, tenantID, name, membershipID string, _ *string) error {
	if f.teamErr != nil {
		return f.teamErr
	}

	name, err := canonTeamName(name)
	if err != nil {
		return err
	}

	team := f.teamByName(tenantID, name)
	if team == nil {
		return postgres.ErrTeamNotFound
	}

	m, ok := f.memberships[membershipID]
	if !ok || m.TenantID != tenantID {
		return fmt.Errorf("add team seat: %w", postgres.ErrSeatNotInTenant)
	}

	if team.members == nil {
		team.members = map[string]struct{}{}
	}

	team.members[membershipID] = struct{}{}
	return nil
}

func (f *fakeIdentity) RemoveTeamSeat(_ context.Context, tenantID, name, membershipID string) (bool, error) {
	if f.teamErr != nil {
		return false, f.teamErr
	}

	name, err := canonTeamName(name)
	if err != nil {
		return false, err
	}

	team := f.teamByName(tenantID, name)
	if team == nil {
		return false, postgres.ErrTeamNotFound
	}

	if _, ok := team.members[membershipID]; !ok {
		return false, nil
	}

	delete(team.members, membershipID)
	return true, nil
}

func (f *fakeIdentity) UpsertTeamGrant(_ context.Context, tenantID, name, namespace, access string, kinds []string, setKinds bool, _ *string) error {
	if f.teamErr != nil {
		return f.teamErr
	}

	name, err := canonTeamName(name)
	if err != nil {
		return err
	}

	if access != cluster.GrantRead && access != cluster.GrantWrite {
		return fmt.Errorf("team grant access must be read or write")
	}

	team := f.teamByName(tenantID, name)
	if team == nil {
		return postgres.ErrTeamNotFound
	}

	pinTenant, pinned := f.pinTenant(namespace)
	if !pinned || pinTenant != tenantID || (f.trash != nil && f.trash.isDeleted(namespace)) {
		return fmt.Errorf("team grant on %q: %w", namespace, postgres.ErrNamespaceNotPinned)
	}

	if team.grants == nil {
		team.grants = map[string]fakeTeamGrant{}
	}

	if access != cluster.GrantWrite {
		kinds = nil
	} else if !setKinds {
		if had, ok := team.grants[namespace]; ok {
			kinds = append([]string{}, had.kinds...)
		} else {
			kinds = nil
		}
	}

	var inc int64
	if f.pinIncarnation != nil {
		inc = f.pinIncarnation[namespace]
	}

	team.grants[namespace] = fakeTeamGrant{access: access, kinds: append([]string{}, kinds...), incarnation: inc}
	return nil
}

func (f *fakeIdentity) DeleteTeamGrant(_ context.Context, tenantID, name, namespace string) (bool, error) {
	if f.teamErr != nil {
		return false, f.teamErr
	}

	if f.teamGrantErr != nil {
		return false, f.teamGrantErr
	}

	name, err := canonTeamName(name)
	if err != nil {
		return false, err
	}

	team := f.teamByName(tenantID, name)
	if team == nil {
		return false, postgres.ErrTeamNotFound
	}

	if _, ok := team.grants[namespace]; !ok {
		return false, nil
	}

	delete(team.grants, namespace)
	return true, nil
}

func (f *fakeIdentity) ListTeams(_ context.Context, tenantID, membershipID string) ([]postgres.TeamRecord, error) {
	if f.teamErr != nil {
		return nil, f.teamErr
	}

	var out []postgres.TeamRecord
	for _, team := range f.teams {
		if team.tenantID != tenantID || team.name == "" {
			continue
		}

		if membershipID != "" {
			if _, member := team.members[membershipID]; !member {
				continue
			}
		}

		seats := []string{}
		for id := range team.members {
			if m, ok := f.memberships[id]; ok {
				seats = append(seats, m.Username)
			}
		}

		sort.Strings(seats)
		var grants []postgres.TeamGrantRecord
		for ns, g := range team.grants {
			if !f.teamGrantLive(team, ns, g) {
				continue
			}

			if membershipID != "" {
				if _, hides := f.grants[membershipID+"|"+ns]; hides {
					continue
				}
			}

			kinds := []string{}
			if g.access == cluster.GrantWrite {
				kinds = append([]string{}, g.kinds...)
			}

			grants = append(grants, postgres.TeamGrantRecord{Namespace: ns, Access: g.access, Kinds: kinds})
		}

		sort.Slice(grants, func(i, j int) bool { return grants[i].Namespace < grants[j].Namespace })
		if grants == nil {
			grants = []postgres.TeamGrantRecord{}
		}

		out = append(out, postgres.TeamRecord{
			Name: team.name, CreatedAt: team.createdAt, Seats: seats, Grants: grants,
		})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if out == nil {
		out = []postgres.TeamRecord{}
	}

	return out, nil
}

func (f *fakeIdentity) TeamGrantNames(_ context.Context, membershipID, namespace string) ([]string, error) {
	if f.teamErr != nil {
		return nil, f.teamErr
	}

	var names []string
	for _, g := range f.liveTeamGrants(membershipID, namespace) {
		names = append(names, g.Name)
	}

	sort.Strings(names)
	if names == nil {
		names = []string{}
	}

	return names, nil
}

func (f *fakeIdentity) directOf(membershipID, namespace string) cluster.DirectGrant {
	key := membershipID + "|" + namespace
	access, ok := f.grants[key]
	if !ok {
		return cluster.DirectGrant{}
	}

	return cluster.DirectGrant{Exists: true, Access: access, Kinds: append([]string{}, f.grantKinds[key]...)}
}

func (f *fakeIdentity) effective(membershipID, namespace string) cluster.EffectiveGrant {
	return cluster.ResolveGrant(f.directOf(membershipID, namespace), f.liveTeamGrants(membershipID, namespace))
}

func (f *fakeIdentity) CreateEnrollmentToken(_ context.Context, hash, identityID string, mintedInTenantID, _ *string, caps []string, expiresAt time.Time, passphraseHash string) error {
	f.enroll[hash] = fakeEnroll{identityID: identityID, caps: caps, expires: expiresAt, passHash: passphraseHash, mintedInTenantID: mintedInTenantID}
	return nil
}

func (f *fakeIdentity) EnrollmentTokenGate(_ context.Context, hash string) (string, bool, error) {
	e, ok := f.enroll[hash]
	if !ok || e.used || time.Now().After(e.expires) {
		return "", false, nil
	}

	return e.passHash, true, nil
}

func (f *fakeIdentity) ReserveEnrollmentAttempt(_ context.Context, hash string, maxAttempts int) (bool, error) {
	e, ok := f.enroll[hash]
	if !ok || e.used || e.failed >= maxAttempts {
		return false, nil
	}

	e.failed++
	f.enroll[hash] = e
	return true, nil
}

func (f *fakeIdentity) SettleEnrollmentAttempt(_ context.Context, hash string, maxAttempts int, hit bool) (bool, error) {
	e, ok := f.enroll[hash]
	if !ok {
		return false, nil
	}

	if hit {
		e.failed = max(e.failed-1, 0)
		f.enroll[hash] = e
		return false, nil
	}

	if e.used || e.failed < maxAttempts {
		return false, nil
	}

	e.used = true
	f.enroll[hash] = e
	return true, nil
}

func (f *fakeIdentity) RevokeEnrollmentToken(_ context.Context, hash string, mintedInTenantID *string) (bool, error) {
	e, ok := f.enroll[hash]
	if !ok || e.used || time.Now().After(e.expires) || mintedInTenantID == nil || e.mintedInTenantID == nil || *e.mintedInTenantID != *mintedInTenantID {
		return false, nil
	}

	delete(f.enroll, hash)
	return true, nil
}

func (f *fakeIdentity) ConsumeEnrollmentToken(_ context.Context, hash string) (string, []string, *string, bool, error) {
	e, ok := f.enroll[hash]
	if !ok || e.used || time.Now().After(e.expires) {
		return "", nil, nil, false, nil
	}

	e.used = true
	f.enroll[hash] = e
	return e.identityID, e.caps, e.mintedInTenantID, true, nil
}

func (f *fakeIdentity) SetNamespaceOwner(_ context.Context, namespace, tenantID string, owner *string) error {
	o := ""
	if owner != nil {
		o = *owner
	}

	f.owners[namespace] = [2]string{tenantID, o}
	return nil
}

func (f *fakeIdentity) NamespaceOwner(_ context.Context, namespace string) (string, *string, bool, error) {
	if f.ownerErr != nil {
		return "", nil, false, f.ownerErr
	}

	rec, ok := f.owners[namespace]
	if !ok {
		return "", nil, false, nil
	}

	if rec[1] == "" {
		return rec[0], nil, true, nil
	}

	o := rec[1]
	return rec[0], &o, true, nil
}

// NamespacePin adds the node group: the rig's directory knows it, and a
// namespace that a test only wrote into owners is on "fake-group".
func (f *fakeIdentity) NamespacePin(ctx context.Context, namespace string) (postgres.NamespacePin, bool, error) {
	tenantID, owner, ok, err := f.NamespaceOwner(ctx, namespace)
	if err != nil || !ok {
		return postgres.NamespacePin{}, false, err
	}

	pin := postgres.NamespacePin{NodeID: "fake-group", TenantID: tenantID, OwnerMembershipID: owner}
	if f.trash == nil || f.trash.dir == nil {
		return pin, true, nil
	}

	if group, pinned, _ := f.trash.dir.Lookup(ctx, namespace); pinned {
		pin.NodeID = group
	}

	return pin, true, nil
}

// StampNamespaceCreator mirrors the store's no-overwrite rule (RFC-0019
// amendment): a second stamp on a namespace that already has a creator is
// a no-op.
func (f *fakeIdentity) StampNamespaceCreator(_ context.Context, namespace, membershipID string) (bool, error) {
	if _, already := f.createdBy[namespace]; already {
		return false, nil
	}

	f.createdBy[namespace] = membershipID
	return true, nil
}

// ClaimNamespace mirrors the store's single-statement claim: tenant,
// owner and creator land together, and only on a pin that carries none of
// the three.
func (f *fakeIdentity) ClaimNamespace(_ context.Context, namespace, tenantID string, ownerMembershipID, createdByMembershipID *string) (bool, error) {
	// claimLoses is the seam for the one state a test cannot otherwise
	// reach: another caller claiming the SAME name in the window between
	// a create's existence guard and its own claim. Without it the reuse
	// guard answers first and the claim is never exercised at all.
	if f.claimLoses[namespace] {
		return false, nil
	}

	rec, pinned := f.owners[namespace]
	if _, created := f.createdBy[namespace]; created {
		return false, nil
	}

	if pinned && (rec[0] != "" || rec[1] != "") {
		return false, nil
	}

	owner := ""
	if ownerMembershipID != nil {
		owner = *ownerMembershipID
	}

	f.owners[namespace] = [2]string{tenantID, owner}
	if createdByMembershipID != nil {
		f.createdBy[namespace] = *createdByMembershipID
	}

	return true, nil
}

// DeleteGrantsForNamespace mirrors the teardown's grant sweep. It is the
// teardown's last step, so the fake also drops the rules here: in the store
// they are on the pin row, which the teardown deletes.
func (f *fakeIdentity) DeleteGrantsForNamespace(_ context.Context, namespace string) (int64, error) {
	if f.deleteGrantsErr != nil {
		return 0, f.deleteGrantsErr
	}

	if f.scopes != nil {
		delete(f.scopes.allowedKinds, namespace)
	}

	var removed int64
	for key := range f.grants {
		if strings.HasSuffix(key, "|"+namespace) {
			f.dropGrant(key)
			removed++
		}
	}

	for _, team := range f.teams {
		if _, ok := team.grants[namespace]; ok {
			delete(team.grants, namespace)
			removed++
		}
	}

	return removed, nil
}

// NamespaceCreator mirrors the store's read: ok=false means unpinned
// (f.owners carries no row), never merely uncreated-by-an-application.
func (f *fakeIdentity) NamespaceCreator(_ context.Context, namespace string) (string, *string, bool, error) {
	if f.creatorErr != nil {
		return "", nil, false, f.creatorErr
	}

	rec, ok := f.owners[namespace]
	if !ok {
		return "", nil, false, nil
	}

	cb, has := f.createdBy[namespace]
	if !has {
		return rec[0], nil, true, nil
	}

	return rec[0], &cb, true, nil
}

// NamespacesCreatedBy mirrors the store's list: tenant AND creator both
// match, q narrows by a case-insensitive substring of the display name or
// the namespace itself, order reuses the same helper FindByName's fake
// does.
func (f *fakeIdentity) NamespacesCreatedBy(_ context.Context, tenantID, membershipID, q, order string, _ int) ([]postgres.NamespaceMeta, error) {
	var out []postgres.NamespaceMeta
	for ns, rec := range f.owners {
		if rec[0] != tenantID || f.createdBy[ns] != membershipID || f.trash.isDeleted(ns) {
			continue
		}

		name := f.names[ns]
		if q != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(q)) && !strings.Contains(strings.ToLower(ns), strings.ToLower(q)) {
			continue
		}

		cb := membershipID
		head := f.head[ns]
		meta := postgres.NamespaceMeta{Namespace: ns, DisplayName: name, TenantID: tenantID, Head: &head, CreatedByMembershipID: &cb}
		if f.scopes != nil {
			meta.AllowedKinds = f.scopes.rulesOf(ns)
		}

		if rec[1] != "" {
			o := rec[1]
			meta.OwnerMembershipID = &o
		}

		if at, ok := f.lastAppendAt[ns]; ok {
			t := at
			meta.LastAppendAt = &t
		}

		out = append(out, meta)
	}

	sortNamespaceMetasByOrder(out, order)
	return out, nil
}

func (f *fakeIdentity) SetNamespaceDisplayName(_ context.Context, namespace, name string) error {
	tenant := f.owners[namespace][0]
	for ns, n := range f.names {
		if n == name && f.owners[ns][0] == tenant && ns != namespace {
			return postgres.ErrConflict
		}
	}

	f.names[namespace] = name
	return nil
}

// visibleTo mirrors FindByName's viewer narrowing (RFC-0019 §15.6,
// §15.10, D-A10) — handleTicket's own rule, re-read as a set: the pin is
// unowned AND has no creator, or the viewer owns it, or holds a grant on
// it, or the owner's seat sponsors it back to the viewer. An empty viewer
// means no narrowing at all (the fake's caller already answers "" for the
// operator and any IsAdmin seat, mirroring viewerFor).
//
// RFC-0019 §16 (I-A11.6): an APPLICATION-created pin is unowned by design
// and grant-gated at ticket time, so "unowned" alone no longer means
// visible — otherwise find would list a namespace the caller could never
// open, which is exactly the parity this rule exists to keep.
func (f *fakeIdentity) visibleTo(viewer, ns, ownerMembershipID string) bool {
	if viewer == "" || ownerMembershipID == viewer {
		return true
	}

	if ownerMembershipID == "" {
		if _, created := f.createdBy[ns]; !created {
			return true
		}
	}

	if f.effective(viewer, ns).HasAccess() {
		return true
	}

	owner, ok := f.memberships[ownerMembershipID]
	return ok && owner.SponsorID != nil && *owner.SponsorID == viewer
}

func (f *fakeIdentity) FindByName(_ context.Context, tenantID, q, owner, viewer string, _, _ int, order string) ([]postgres.NamespaceMeta, error) {
	var out []postgres.NamespaceMeta
	for ns, n := range f.names {
		rec := f.owners[ns]
		if rec[0] != tenantID || !strings.Contains(strings.ToLower(n), strings.ToLower(q)) || f.trash.isDeleted(ns) {
			continue
		}

		if owner != "" && rec[1] != owner {
			continue
		}

		if !f.visibleTo(viewer, ns, rec[1]) {
			continue
		}

		head := f.head[ns]
		meta := postgres.NamespaceMeta{Namespace: ns, DisplayName: n, TenantID: tenantID, Head: &head}
		if f.scopes != nil {
			meta.AllowedKinds = f.scopes.rulesOf(ns)
		}

		if rec[1] != "" {
			o := rec[1]
			meta.OwnerMembershipID = &o
		}

		if at, ok := f.lastAppendAt[ns]; ok {
			t := at
			meta.LastAppendAt = &t
		}

		out = append(out, meta)
	}

	sortNamespaceMetasByOrder(out, order)
	return out, nil
}

// FindTenantNamespaces mirrors the store's class page over FindByName's
// own narrowed set — the store builds both from one WHERE clause, so the
// fake builds one from the other. The REAL narrowing is pinned against
// Postgres by namespaceclasses_pg_test.go; this fake only keeps the
// fake-backed rigs compiling and answering the plain ?q= search.
func (f *fakeIdentity) FindTenantNamespaces(ctx context.Context, filt postgres.TenantNamespaceFilter) ([]postgres.NamespaceMeta, error) {
	metas, err := f.FindByName(ctx, filt.TenantID, filt.Query, filt.Owner, filt.Viewer, filt.Limit, filt.Offset, filt.Order)
	if err != nil || (filt.Class == "" && !filt.Unclassified) {
		return metas, err
	}

	var out []postgres.NamespaceMeta
	for _, m := range metas {
		classes := f.fakeClassesOf(m.Namespace)
		if filt.Unclassified && len(classes) == 0 || classes[filt.Class] {
			out = append(out, m)
		}
	}

	return out, nil
}

// NamespaceClassCounts mirrors the store's counts over the same set.
func (f *fakeIdentity) NamespaceClassCounts(ctx context.Context, filt postgres.TenantNamespaceFilter) (postgres.NamespaceClassCounts, error) {
	all := filt
	all.Class, all.Unclassified = "", false
	metas, err := f.FindTenantNamespaces(ctx, all)
	if err != nil {
		return postgres.NamespaceClassCounts{}, err
	}

	selected, err := f.FindTenantNamespaces(ctx, filt)
	if err != nil {
		return postgres.NamespaceClassCounts{}, err
	}

	out := postgres.NamespaceClassCounts{All: len(metas), Total: len(selected), Classes: []postgres.ClassCount{}}
	per := map[string]int{}
	for _, m := range metas {
		classes := f.fakeClassesOf(m.Namespace)
		if len(classes) == 0 {
			out.Unclassified++
		}

		for c := range classes {
			per[c]++
		}
	}

	for c, n := range per {
		out.Classes = append(out.Classes, postgres.ClassCount{Class: c, Count: n})
	}

	return out, nil
}

// fakeClassesOf reads scope.class from the fake scope store (nil-safe).
func (f *fakeIdentity) fakeClassesOf(ns string) map[string]bool {
	out := map[string]bool{}
	if f.scopes == nil {
		return out
	}

	list, _ := f.scopes.scopes[ns]["class"].([]any)
	for _, c := range list {
		if s, ok := c.(string); ok && s != "" {
			out[s] = true
		}
	}

	return out
}

// identityHarness: acting-token chain (JWT only) + vault signer + scope
// authorizer, one registered node.
func identityHarness(t *testing.T) (*httptest.Server, *fakeIdentity, *vault.StaticEd25519) {
	t.Helper()
	ts, ids, signer, _ := identityHarnessWithConsole(t, "")
	return ts, ids, signer
}

// identityHarnessWithConsole is identityHarness plus the *api.Server
// itself and a configurable ConsoleToken (RFC-0023's authorizeConsole
// gate) — the one thing identityHarness's
// three-value return has no room for. identityHarness is defined in
// terms of this with consoleToken="" (the gate's fail-closed default),
// so every existing call site is untouched.
func identityHarnessWithConsole(t *testing.T, consoleToken string) (*httptest.Server, *fakeIdentity, *vault.StaticEd25519, *api.Server) {
	t.Helper()
	return identityHarnessLogging(t, consoleToken, discard())
}

// identityHarnessLogging is identityHarnessWithConsole with the server's
// logger, so a test can read the lines a route writes (audit_test.go).
func identityHarnessLogging(t *testing.T, consoleToken string, log *slog.Logger) (*httptest.Server, *fakeIdentity, *vault.StaticEd25519, *api.Server) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", log)
	srv.AllowPrivateNodes = true
	srv.Read = clustercredStatic("op-token")
	srv.ConsoleToken = consoleToken
	scopes := newFakeScopes()
	srv.WithScopes(scopes)

	ids := newFakeIdentity()
	scopes.ids = ids    // so the scope search can mirror the viewer narrowing
	ids.scopes = scopes // so a namespace move can rewrite scope.tenant and read cordoned (RFC-0023)
	trash := newFakeTrash(scopes, ids, dir)
	scopes.trash, ids.trash = trash, trash // the listings hide what is in the trash
	srv.WithTrash(trash)
	minter := auth.NewJWT([]byte("test-secret"), nil)
	srv.WithAuth(auth.Chain{minter}, minter, 0)
	srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})

	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	srv.WithIdentity(ids, signer, 0)
	_ = reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive})
	// These rigs predate the chosen-id rule and name namespaces by
	// hand; the rule itself is pinned by namespacename_test.go.
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, ids, signer, srv
}

// opCall sends an operator-plane request (cluster credential).
func opCall(t *testing.T, ts *httptest.Server, method, path, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("X-Cluster-Token", "op-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// decode unmarshals a response body.
func decode(t *testing.T, resp *http.Response, into any) {
	t.Helper()
	if err := json.NewDecoder(resp.Body).Decode(into); err != nil {
		t.Fatal(err)
	}
}

// exchange posts to /auth/token and answers the acting token (fatal on
// non-200 unless wantStatus says otherwise).
func exchange(t *testing.T, ts *httptest.Server, body string, wantStatus int) (string, map[string]any) {
	t.Helper()
	resp := call(t, ts, http.MethodPost, "/auth/token", "", body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("exchange %s: %d, want %d", body, resp.StatusCode, wantStatus)
	}

	var out map[string]any
	decode(t, resp, &out)
	tok, _ := out["token"].(string)
	return tok, out
}

// TestIdentityV2Lifecycle drives RFC-0011 v2 end to end: operator →
// tenant+admin → password exchange → members (person + service) →
// authenticators (api key, registered keypair, enrollment) → every
// exchange kind → multi-tenant identity + tenant choice → named
// namespace → tickets by ownership/grant → member-side verify.
func TestIdentityV2Lifecycle(t *testing.T) {
	ts, ids, signer := identityHarness(t)

	// Operator provisions two tenants; alice admins acme.
	resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"s3cret"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant create: %d", resp.StatusCode)
	}

	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","admin":{"username":"mallory","password":"pw"}}`)

	// Password exchange (console form) — single membership picks itself.
	alice, out := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	if out["tenant"] != "acme" {
		t.Fatalf("exchange picked %v, want acme", out["tenant"])
	}

	if _, _ = exchange(t, ts, `{"username":"alice","password":"nope"}`, http.StatusUnauthorized); false {
		t.Fatal()
	}

	// Admin seats bob (person) and pipeline (service); service admins refused.
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"bob","password":"hunter2"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("member add: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"pipeline","kind":"service"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("service member add: %d", resp.StatusCode)
	}

	// An agent is keys-only like a service: seated fine, refused a password.
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"crawler","kind":"agent"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("seat agent: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"agent2","kind":"agent","password":"x"}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("agent with password must be refused: %d", resp.StatusCode)
	}

	// Any kind may hold an admin seat (2026-09-07).
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, `{"username":"svc2","kind":"service","is_admin":true}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("service admin seat: %d, want 200", resp.StatusCode)
	}

	// Non-admin cannot seat members.
	bob, _ := exchange(t, ts, `{"username":"bob","password":"hunter2"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", bob, `{"username":"eve","password":"x"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("non-admin member add: %d, want 403", resp.StatusCode)
	}

	// Admin issues the service an api key; the key exchanges for a token.
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice, `{"username":"pipeline","kind":"api_key","label":"etl"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("api key issue: %d", resp.StatusCode)
	}

	var issued struct {
		Key string `json:"key"`
	}
	decode(t, resp, &issued)
	pipeline, out := exchange(t, ts, `{"api_key":"`+issued.Key+`"}`, http.StatusOK)
	if out["tenant"] != "acme" || int(out["expires_in"].(float64)) != int(api.ActingTokenTTL.Seconds()) {
		t.Fatalf("api-key exchange: %v", out)
	}

	// The api key is NOT a bearer any more (authenticators-only, §12.9 #7).
	if resp = call(t, ts, http.MethodGet, "/api/v1/tenant/authenticators", issued.Key, ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("api key accepted as a bearer: %d", resp.StatusCode)
	}

	// Bob registers his own keypair (public half only) and exchanges by assertion.
	pub, priv, _ := ed25519.GenerateKey(nil)
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", bob, `{"kind":"public_key","public_key":"`+pubB64+`","label":"laptop"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("pubkey register: %d", resp.StatusCode)
	}

	signed := assertion.Sign(priv, "bob", time.Now())
	bobByKey, _ := exchange(t, ts, `{"assertion":"`+signed+`"}`, http.StatusOK)
	if bobByKey == "" {
		t.Fatal("assertion exchange minted no token")
	}

	// A stranger's key signing as bob is refused.
	_, strangerPriv, _ := ed25519.GenerateKey(nil)
	exchange(t, ts, `{"assertion":"`+assertion.Sign(strangerPriv, "bob", time.Now())+`"}`, http.StatusUnauthorized)

	// Enrollment: admin mints a single-use token; the service enrolls its
	// own key; a second use is refused.
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"pipeline","caps":["read"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enroll token: %d", resp.StatusCode)
	}

	var en struct {
		Token     string   `json:"token"`
		EnrollURL string   `json:"enroll_url"`
		Caps      []string `json:"caps"`
	}
	decode(t, resp, &en)
	if len(en.Caps) != 1 || en.Caps[0] != "read" {
		t.Fatalf("mint must echo the bound caps: %v", en.Caps)
	}

	// A host asking for MORE than the token grants is refused (and the
	// token is burnt — so mint another for the honest enrollment below).
	widenPub, _, _ := ed25519.GenerateKey(nil)
	widen := `{"token":"` + en.Token + `","public_key":"` + base64.StdEncoding.EncodeToString(widenPub) + `","label":"greedy","caps":["read","write"]}`
	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", widen); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("widening caps at enrollment must be 403: %d", resp.StatusCode)
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/enroll-tokens", alice, `{"username":"pipeline","caps":["read"]}`)
	decode(t, resp, &en)
	if !strings.HasPrefix(en.EnrollURL, "http://") || !strings.HasSuffix(en.EnrollURL, "/enroll#"+en.Token) {
		t.Fatalf("enroll_url must be <installation>/enroll#<token>: %q", en.EnrollURL)
	}

	svcPub, svcPriv, _ := ed25519.GenerateKey(nil)
	enrollBody := `{"token":"` + en.Token + `","public_key":"` + base64.StdEncoding.EncodeToString(svcPub) + `","label":"host-1"}`
	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", enrollBody); resp.StatusCode != http.StatusOK {
		t.Fatalf("enroll: %d", resp.StatusCode)
	}

	var enrolled struct {
		Authenticator struct {
			Caps []string `json:"caps"`
		} `json:"authenticator"`
	}
	decode(t, resp, &enrolled)
	if len(enrolled.Authenticator.Caps) != 1 || enrolled.Authenticator.Caps[0] != "read" {
		t.Fatalf("enrolled key must carry the token's caps: %v", enrolled.Authenticator.Caps)
	}

	if resp = call(t, ts, http.MethodPost, "/auth/enroll", "", enrollBody); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("enrollment token reused: %d", resp.StatusCode)
	}

	exchange(t, ts, `{"assertion":"`+assertion.Sign(svcPriv, "pipeline", time.Now())+`"}`, http.StatusOK)

	// Multi-tenant identity: other's admin seats bob too (existing
	// identity joins — password untouched). bob's password was set in
	// acme: it still signs in there with no choice to make, and in other
	// bob needs a credential made in other.
	malloryTok, _ := exchange(t, ts, `{"username":"mallory","password":"pw"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", malloryTok, `{"username":"bob"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("cross-tenant seat: %d", resp.StatusCode)
	}

	_, out = exchange(t, ts, `{"username":"bob","password":"hunter2"}`, http.StatusOK)
	if ms, _ := out["memberships"].([]any); out["tenant"] != "acme" || len(ms) != 1 || ms[0] != "acme" {
		t.Fatalf("expected acme alone, got %v", out)
	}

	exchange(t, ts, `{"username":"bob","password":"hunter2","tenant":"other"}`, http.StatusBadRequest)
	bobOther := keypairToken(t, ts, "", "other", "bob", nil)

	bob, _ = exchange(t, ts, `{"username":"bob","password":"hunter2","tenant":"acme"}`, http.StatusOK)

	// Bob (acme) creates a NAMED namespace — creator-owned; duplicate name refused.
	if resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"bobs-ns","display_name":"Trades 2026"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("namespace create: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"bobs-ns-2","display_name":"Trades 2026"}`); resp.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate display name: %d, want 409", resp.StatusCode)
	}

	resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=trades", bob, "")
	var found struct {
		Count int `json:"count"`
	}
	decode(t, resp, &found)
	if found.Count != 1 {
		t.Fatalf("name search found %d, want 1", found.Count)
	}

	// Tickets: owner mints; admin mints; pipeline (peer) refused until a
	// read grant; read grant never mints write; bob-in-other is a
	// different tenant and answers as a name that is not pinned.
	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs-ns", bob, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner ticket: %d", resp.StatusCode)
	}

	var minted struct {
		Ticket string `json:"ticket"`
	}
	decode(t, resp, &minted)

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs-ns", alice, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("admin ticket: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs-ns", pipeline, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("ungranted peer ticket: %d, want 403", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/grants", alice, `{"username":"pipeline","namespace":"bobs-ns","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("grant: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs-ns&verbs=read", pipeline, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("granted read ticket: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs-ns&verbs=write", pipeline, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read grant minted write: %d", resp.StatusCode)
	}

	crossCode, crossBody := answerOf(t, ts, http.MethodGet, "/auth/ticket?ns=bobs-ns", bobOther, "")
	missCode, missBody := answerOf(t, ts, http.MethodGet, "/auth/ticket?ns=no-such-ns", bobOther, "")
	sameAnswer(t, http.MethodGet, "/auth/ticket", missBody, crossBody, missCode, crossCode)

	// Removing pipeline's seat cascades its grant.
	if resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/members/pipeline", alice, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("member remove: %d", resp.StatusCode)
	}

	if _, ok := ids.grants[ids.memberships["m-3"].ID+"|bobs-ns"]; ok {
		t.Fatal("grant survived membership removal")
	}

	// Capabilities (per-key narrowing): a READ-ONLY key of bob's cannot
	// create namespaces, mint write tickets, or touch the tenant plane —
	// while bob's password session can do all three.
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", bob, `{"kind":"api_key","label":"ro","caps":["read"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read-only key issue: %d", resp.StatusCode)
	}

	var ro struct {
		Key string `json:"key"`
	}
	decode(t, resp, &ro)
	roTok, out := exchange(t, ts, `{"api_key":"`+ro.Key+`","tenant":"acme"}`, http.StatusOK)
	if caps, _ := out["claims"].(map[string]any)["caps"].([]any); len(caps) != 1 || caps[0] != "read" {
		t.Fatalf("read-only key exchanged with caps %v", out["claims"])
	}

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs-ns&verbs=read", roTok, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("read-only key read ticket: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs-ns&verbs=write", roTok, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only key minted write: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", roTok, `{"namespace":"ro-ns"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only key created a namespace: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", roTok, `{"kind":"api_key","label":"escalate"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read-only key minted a credential: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", bob, `{"kind":"api_key","caps":["root"]}`); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown capability accepted: %d", resp.StatusCode)
	}

	// Key rotation: a second registered key works alongside the first;
	// revoking the first leaves only the second.
	pub2, priv2, _ := ed25519.GenerateKey(nil)
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", bob, `{"kind":"public_key","public_key":"`+base64.StdEncoding.EncodeToString(pub2)+`","label":"laptop-2"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second pubkey register: %d", resp.StatusCode)
	}

	exchange(t, ts, `{"assertion":"`+assertion.Sign(priv, "bob", time.Now())+`","tenant":"acme"}`, http.StatusOK)
	exchange(t, ts, `{"assertion":"`+assertion.Sign(priv2, "bob", time.Now())+`","tenant":"acme"}`, http.StatusOK)

	resp = call(t, ts, http.MethodGet, "/api/v1/tenant/authenticators", bob, "")
	var listed struct {
		Authenticators []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		} `json:"authenticators"`
	}
	decode(t, resp, &listed)
	for _, a := range listed.Authenticators {
		if a.Label == "laptop" {
			if resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/authenticators/"+a.ID, bob, ""); resp.StatusCode != http.StatusOK {
				t.Fatalf("revoke first key: %d", resp.StatusCode)
			}
		}
	}

	exchange(t, ts, `{"assertion":"`+assertion.Sign(priv, "bob", time.Now())+`","tenant":"acme"}`, http.StatusUnauthorized)
	exchange(t, ts, `{"assertion":"`+assertion.Sign(priv2, "bob", time.Now())+`","tenant":"acme"}`, http.StatusOK)

	// The graph (RFC-0012): alice (admin) sees every member, credential,
	// grant, session, namespace; bob sees his own seat only. Sessions
	// exist because the exchange logged them.
	resp = call(t, ts, http.MethodGet, "/api/v1/tenant/graph", alice, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("graph: %d", resp.StatusCode)
	}

	var graph struct {
		Members        []map[string]any `json:"members"`
		SessionCounts  map[string]int   `json:"session_counts"`
		NamespaceCount int              `json:"namespace_count"`
		Grants         []map[string]any `json:"grants"`
	}
	decode(t, resp, &graph)
	live := 0
	for _, n := range graph.SessionCounts {
		live += n
	}

	if len(graph.Members) < 2 || live == 0 {
		t.Fatalf("admin graph too small: %d members, %d live sessions", len(graph.Members), live)
	}

	// The lists behind the counts page: sessions for the tenant, one page.
	resp = call(t, ts, http.MethodGet, "/api/v1/tenant/sessions?limit=1", alice, "")
	var page struct {
		Sessions []map[string]any `json:"sessions"`
		PageCap  int              `json:"page_cap"`
	}
	decode(t, resp, &page)
	if len(page.Sessions) != 1 || page.PageCap != 1000 {
		t.Fatalf("sessions page: %d rows, cap %d", len(page.Sessions), page.PageCap)
	}

	resp = call(t, ts, http.MethodGet, "/api/v1/tenant/graph", bob, "")
	decode(t, resp, &graph)
	if len(graph.Members) != 1 || graph.Members[0]["username"] != "bob" {
		t.Fatalf("non-admin graph must be own seat only: %v", graph.Members)
	}

	// The minted ticket satisfies a member-side verifier.
	pubOut := call(t, ts, http.MethodGet, "/auth/ticket/pubkey", "", "")
	var pk struct {
		Alg       string `json:"alg"`
		PublicKey string `json:"public_key"`
	}
	decode(t, pubOut, &pk)
	verifyKey, err := vault.DecodePublicKey(pk.PublicKey)
	if err != nil || pk.Alg != "ed25519" {
		t.Fatalf("pubkey endpoint: %v %q", err, pk.Alg)
	}

	wantPub, _ := signer.PublicKey(context.Background())
	if base64.StdEncoding.EncodeToString(verifyKey) != base64.StdEncoding.EncodeToString(wantPub) {
		t.Fatal("advertised pubkey mismatch")
	}

	v := ticket.NewVerifier(verifyKey, 30*time.Second)
	body := []byte(`[{"x":1}]`)
	now := time.Now()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/state/bobs-ns", strings.NewReader(string(body)))
	if err := ticket.SignRequest(req, minted.Ticket, body, now); err != nil {
		t.Fatal(err)
	}

	if err := v.Authorize(req, "bobs-ns", ticket.VerbWrite, body, now); err != nil {
		t.Fatalf("member verify of minted ticket failed: %v", err)
	}
}

// TestPasswordExchangeMintsActingTTL — SR-22: a password exchange at
// /auth/token must mint the same short acting token as every other
// authenticator, not the 12-hour console token it used to carry.
func TestPasswordExchangeMintsActingTTL(t *testing.T) {
	ts, _, _ := identityHarness(t)

	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"s3cret"}}`)

	_, out := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	if got, want := int(out["expires_in"].(float64)), int(api.ActingTokenTTL.Seconds()); got != want {
		t.Fatalf("password exchange expires_in = %d, want %d (ActingTokenTTL)", got, want)
	}

	if got := int(api.ActingTokenTTL.Seconds()); got != 900 {
		t.Fatalf("ActingTokenTTL = %ds, want 900s (15m)", got)
	}
}

// TestInternalErrorHidesStoreText — SR-17: a store failure at a 500 site
// must reach the caller as a generic body, never the driver/store text,
// which the store may carry (DSN fragments, table names, driver errors).
func TestInternalErrorHidesStoreText(t *testing.T) {
	ts, ids, _ := identityHarness(t)

	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"s3cret"}}`)

	ids.listMembershipsErr = fmt.Errorf("dial tcp 10.0.0.7:5432: connect: connection refused")

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/tenant/members?tenant=acme", nil)
	req.Header.Set("X-Cluster-Token", "op-token")
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}

	var out map[string]string
	decode(t, resp, &out)
	if out["error"] != "internal error" {
		t.Fatalf("body = %+v, want {\"error\":\"internal error\"} — the store text must not reach the caller", out)
	}
}

// TestOwnCapabilityAndOwnerGrants — docs/cluster/PERMISSIONS.md §5: an
// owner with cap own manages and shares what they created; a key
// without own cannot; a read key searches by name; grants never exceed
// the grantor's caps; a service may hold an admin seat.
func TestOwnCapabilityAndOwnerGrants(t *testing.T) {
	ts, _, _ := identityHarness(t)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"s3cret"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant create: %d", resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	for _, body := range []string{`{"username":"bob","password":"hunter2"}`, `{"username":"carol","password":"pw"}`, `{"username":"bot","kind":"agent","is_admin":true}`} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, body); resp.StatusCode != http.StatusOK {
			t.Fatalf("seat %s: %d", body, resp.StatusCode)
		}
	}

	// A password login carries own; bob creates and therefore owns.
	bob, out := exchange(t, ts, `{"username":"bob","password":"hunter2"}`, http.StatusOK)
	if caps := fmt.Sprint(out["claims"].(map[string]any)["caps"]); !strings.Contains(caps, "own") {
		t.Fatalf("password login lacks own: %s", caps)
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"bobs","display_name":"Bobs"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create: %d", resp.StatusCode)
	}

	// Owner grants read to carol (G1 closed); carol then mints a read ticket, never write.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants", bob, `{"username":"carol","namespace":"bobs","access":"read"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner grant: %d", resp.StatusCode)
	}

	carol, _ := exchange(t, ts, `{"username":"carol","password":"pw"}`, http.StatusOK)
	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", carol, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("granted read ticket: %d", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=write", carol, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read grant minted write: %d", resp.StatusCode)
	}

	// A peer (carol) cannot grant bob's namespace, nor re-scope it.
	if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants", carol, `{"username":"alice","namespace":"bobs","access":"read"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("peer grant: %d, want 403", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/bobs", carol, `{"scope":{"x":"y"}}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("peer enrich: %d, want 403", resp.StatusCode)
	}

	// The owner's grant list shows only grants on what they own.
	resp := call(t, ts, http.MethodGet, "/api/v1/tenant/grants", carol, "")
	var listed struct {
		Grants []map[string]any `json:"grants"`
	}
	decode(t, resp, &listed)
	if len(listed.Grants) != 0 {
		t.Fatalf("carol sees grants she does not own: %v", listed.Grants)
	}

	// A key WITHOUT own (read,write) cannot delete or re-scope even its own namespace (G2 by design).
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", bob, `{"kind":"api_key","label":"rw","caps":["read","write"]}`)
	var minted struct {
		Key string `json:"key"`
	}
	decode(t, resp, &minted)
	rw, _ := exchange(t, ts, `{"api_key":"`+minted.Key+`"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/bobs", rw, `{"scope":{"x":"y"}}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rw key re-scoped without own: %d, want 403", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/grants", rw, `{"username":"carol","namespace":"bobs","access":"write"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("rw key granted without own: %d, want 403", resp.StatusCode)
	}

	// Default caps for a minted key are read,write,own; find-by-name runs on read alone (G3 closed).
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", bob, `{"kind":"api_key","label":"dflt"}`)
	var dflt struct {
		Authenticator struct {
			Caps []string `json:"caps"`
		} `json:"authenticator"`
	}
	decode(t, resp, &dflt)
	if fmt.Sprint(dflt.Authenticator.Caps) != "[read write own]" {
		t.Fatalf("default caps %v", dflt.Authenticator.Caps)
	}

	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", bob, `{"kind":"api_key","label":"ro","caps":["read"]}`)
	decode(t, resp, &minted)
	ro, _ := exchange(t, ts, `{"api_key":"`+minted.Key+`"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?q=bobs", ro, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("read key name search: %d", resp.StatusCode)
	}

	// An owner cannot grant more than their credential holds: the read key grants nothing.
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/grants", ro, `{"username":"carol","namespace":"bobs","access":"read"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read key granted: %d, want 403", resp.StatusCode)
	}

	// The agent admin seat works: bot's enrolled key with manage can seat members.
	resp = call(t, ts, http.MethodPost, "/api/v1/tenant/authenticators", alice, `{"username":"bot","kind":"api_key","label":"bot","caps":["read","write","own","manage"]}`)
	decode(t, resp, &minted)
	bot, _ := exchange(t, ts, `{"api_key":"`+minted.Key+`"}`, http.StatusOK)
	if resp = call(t, ts, http.MethodPost, "/api/v1/tenant/members", bot, `{"username":"dave","password":"x"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("agent admin seats a member: %d", resp.StatusCode)
	}

	// Owner revokes; carol's read ticket is gone.
	if resp = call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=carol&namespace=bobs", bob, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("owner revoke: %d", resp.StatusCode)
	}

	if resp = call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", carol, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("revoked grant still mints: %d", resp.StatusCode)
	}
}

// TestOwnershipViewFilters — the console's "who owns what, who is granted
// what" reads: ?owner= on find-by-name, ?namespace=/?username= on the
// grant list (applied AFTER the wall), and granted_counts on the graph.
// None of them widens what a caller may see.
func TestOwnershipViewFilters(t *testing.T) {
	ts, _, _ := identityHarness(t)

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"s3cret"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("tenant create: %d", resp.StatusCode)
	}

	alice, _ := exchange(t, ts, `{"username":"alice","password":"s3cret"}`, http.StatusOK)
	for _, body := range []string{`{"username":"bob","password":"hunter2"}`, `{"username":"carol","password":"pw"}`, `{"username":"dave","password":"pw"}`} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/members", alice, body); resp.StatusCode != http.StatusOK {
			t.Fatalf("seat %s: %d", body, resp.StatusCode)
		}
	}

	// bob owns two namespaces, carol one; bob shares with carol (read) and
	// dave (write); carol shares hers with bob (read).
	bob, bobOut := exchange(t, ts, `{"username":"bob","password":"hunter2"}`, http.StatusOK)
	carol, carolOut := exchange(t, ts, `{"username":"carol","password":"pw"}`, http.StatusOK)
	bobSeat := bobOut["claims"].(map[string]any)["membership"].(string)
	carolSeat := carolOut["claims"].(map[string]any)["membership"].(string)
	for _, c := range []struct{ tok, body string }{
		{bob, `{"namespace":"bobs-1","display_name":"Bobs one"}`}, {bob, `{"namespace":"bobs-2","display_name":"Bobs two"}`},
		{carol, `{"namespace":"carols","display_name":"Carols"}`},
	} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", c.tok, c.body); resp.StatusCode != http.StatusOK {
			t.Fatalf("create %s: %d", c.body, resp.StatusCode)
		}
	}

	for _, g := range []struct{ tok, body string }{
		{bob, `{"username":"carol","namespace":"bobs-1","access":"read"}`}, {bob, `{"username":"dave","namespace":"bobs-2","access":"write"}`},
		{carol, `{"username":"bob","namespace":"carols","access":"read"}`},
	} {
		if resp := call(t, ts, http.MethodPost, "/api/v1/tenant/grants", g.tok, g.body); resp.StatusCode != http.StatusOK {
			t.Fatalf("grant %s: %d", g.body, resp.StatusCode)
		}
	}

	// ?owner= narrows find-by-name to one seat's namespaces; the search
	// term still applies within it.
	names := func(tok, query string) []string {
		resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces?"+query, tok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("find %s: %d", query, resp.StatusCode)
		}

		var out struct {
			Namespaces []struct {
				Namespace string  `json:"namespace"`
				Owner     *string `json:"owner_membership_id"`
			} `json:"namespaces"`
			Owner string `json:"owner"`
		}
		decode(t, resp, &out)
		if out.Owner != "" && out.Owner != bobSeat && out.Owner != carolSeat {
			t.Fatalf("owner echoed wrong: %q", out.Owner)
		}

		var ids []string
		for _, n := range out.Namespaces {
			if out.Owner != "" && (n.Owner == nil || *n.Owner != out.Owner) {
				t.Fatalf("%s listed under owner %s", n.Namespace, out.Owner)
			}

			ids = append(ids, n.Namespace)
		}

		sort.Strings(ids)
		return ids
	}
	if got := names(alice, "q=&owner="+bobSeat); fmt.Sprint(got) != "[bobs-1 bobs-2]" {
		t.Fatalf("bob owns: %v", got)
	}

	if got := names(alice, "q=two&owner="+bobSeat); fmt.Sprint(got) != "[bobs-2]" {
		t.Fatalf("bob owns matching 'two': %v", got)
	}

	if got := names(carol, "q=&owner="+carolSeat); fmt.Sprint(got) != "[carols]" {
		t.Fatalf("carol owns: %v", got)
	}

	if got := names(alice, "q="); len(got) != 3 {
		t.Fatalf("no owner filter lists everything: %v", got)
	}

	// The grant list filters: an admin narrows to one namespace or one
	// member; an owner filtering by ANOTHER owner's namespace gets nothing,
	// because the wall runs first.
	grants := func(tok, query string) []string {
		resp := call(t, ts, http.MethodGet, "/api/v1/tenant/grants"+query, tok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("grants %s: %d", query, resp.StatusCode)
		}

		var out struct {
			Grants []postgres.Grant `json:"grants"`
		}
		decode(t, resp, &out)
		var rows []string
		for _, g := range out.Grants {
			rows = append(rows, g.Username+":"+g.Namespace+":"+g.Access)
		}

		sort.Strings(rows)
		return rows
	}
	if got := grants(alice, ""); fmt.Sprint(got) != "[bob:carols:read carol:bobs-1:read dave:bobs-2:write]" {
		t.Fatalf("admin sees all: %v", got)
	}

	if got := grants(alice, "?namespace=bobs-1"); fmt.Sprint(got) != "[carol:bobs-1:read]" {
		t.Fatalf("admin by namespace: %v", got)
	}

	if got := grants(alice, "?username=dave"); fmt.Sprint(got) != "[dave:bobs-2:write]" {
		t.Fatalf("admin by username: %v", got)
	}

	if got := grants(bob, ""); fmt.Sprint(got) != "[carol:bobs-1:read dave:bobs-2:write]" {
		t.Fatalf("owner sees grants on his namespaces: %v", got)
	}

	if got := grants(bob, "?namespace=carols"); len(got) != 0 {
		t.Fatalf("owner filtering by another owner's namespace saw: %v", got)
	}

	if got := grants(bob, "?username=bob"); len(got) != 0 {
		t.Fatalf("owner filtering by himself saw grants he received: %v", got)
	}

	if got := grants(carol, "?namespace=carols&username=bob"); fmt.Sprint(got) != "[bob:carols:read]" {
		t.Fatalf("owner by namespace+username: %v", got)
	}

	// The graph's granted_counts: per seat, by access. An admin sees every
	// seat (an ungranted one as {}); a non-admin only their own.
	graph := func(tok string) map[string]map[string]int {
		resp := call(t, ts, http.MethodGet, "/api/v1/tenant/graph", tok, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("graph: %d", resp.StatusCode)
		}

		var out struct {
			GrantedCounts map[string]map[string]int `json:"granted_counts"`
			OwnedCounts   map[string]int            `json:"owned_counts"`
		}
		decode(t, resp, &out)
		if out.OwnedCounts[bobSeat] != 2 {
			t.Fatalf("owned_counts for bob: %v", out.OwnedCounts)
		}

		return out.GrantedCounts
	}
	admin := graph(alice)
	if len(admin) != 4 || admin[bobSeat]["read"] != 1 || admin[carolSeat]["read"] != 1 || len(admin[carolSeat]) != 1 {
		t.Fatalf("admin granted_counts: %v", admin)
	}

	daveSeat := ""
	for seat, counts := range admin {
		if counts["write"] == 1 {
			daveSeat = seat
		}
	}

	if daveSeat == "" {
		t.Fatalf("dave's write grant missing from granted_counts: %v", admin)
	}

	own := graph(bob)
	if len(own) != 1 || own[bobSeat]["read"] != 1 {
		t.Fatalf("non-admin granted_counts: %v", own)
	}
}

// ── RFC-0023: moving namespaces between tenants (fake store) ───────────

// NamespacesOwnedByCount mirrors the store's seat-removal guard (item 8).
func (f *fakeIdentity) NamespacesOwnedByCount(_ context.Context, membershipID string) (int, error) {
	n := 0
	for _, rec := range f.owners {
		if rec[1] == membershipID {
			n++
		}
	}

	return n, nil
}

// liveMembershipOf answers a live (non-retired) seat's id for username in
// tenantID — the fake's mirror of the store's liveMembershipInTenant.
func (f *fakeIdentity) liveMembershipOf(username, tenantID string) (string, bool) {
	id, ok := f.identities[username]
	if !ok {
		return "", false
	}

	for mid, m := range f.memberships {
		if m.IdentityID == id.ID && m.TenantID == tenantID && m.RetiredAt == nil {
			return mid, true
		}
	}

	return "", false
}

// seatRefOf mirrors the store's seatRefOf: (username, tenant slug) for a
// membership id, or an empty ref if the seat no longer exists.
func (f *fakeIdentity) seatRefOf(membershipID string) postgres.SeatRef {
	m, ok := f.memberships[membershipID]
	if !ok {
		return postgres.SeatRef{}
	}

	slug := ""
	for s, t := range f.tenants {
		if t.ID == m.TenantID {
			slug = s
			break
		}
	}

	return postgres.SeatRef{Username: m.Username, Tenant: slug}
}

// grantsOnFake answers every grant on ns as (username, access) pairs, in
// a stable (sorted) order.
func (f *fakeIdentity) grantsOnFake(ns string) []postgres.GrantOutcome {
	var out []postgres.GrantOutcome
	for key, access := range f.grants {
		parts := strings.SplitN(key, "|", 2)
		if len(parts) != 2 || parts[1] != ns {
			continue
		}

		m, ok := f.memberships[parts[0]]
		if !ok {
			continue
		}

		out = append(out, postgres.GrantOutcome{Username: m.Username, Access: access, Kinds: f.kindsOfGrant(key)})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Username < out[j].Username })
	return out
}

func (f *fakeIdentity) grantRowsFake(ns string) []postgres.GrantRow {
	var out []postgres.GrantRow
	for key, access := range f.grants {
		parts := strings.SplitN(key, "|", 2)
		if len(parts) != 2 || parts[1] != ns {
			continue
		}

		out = append(out, postgres.GrantRow{MembershipID: parts[0], Access: access, Kinds: f.kindsOfGrant(key)})
	}

	sort.Slice(out, func(i, j int) bool { return out[i].MembershipID < out[j].MembershipID })
	return out
}

// MoveNamespaces is the fake's faithful mirror of postgres.Store's
// planner + executor (RFC-0023): ONE code path for the dry run and the
// real run, guarded by moveMu so two concurrent calls serialise the way
// a real transaction's row locks would.
func (f *fakeIdentity) MoveNamespaces(_ context.Context, req postgres.NamespaceMoveRequest) (postgres.NamespaceMovePlan, error) {
	f.moveMu.Lock()
	defer f.moveMu.Unlock()

	if req.All && len(req.Namespaces) > 0 {
		return postgres.NamespaceMovePlan{}, errors.New("namespace move: namespaces and all are mutually exclusive")
	}

	if req.GrantsMode == "" {
		req.GrantsMode = "map"
	}

	plan := postgres.NamespaceMovePlan{BatchID: f.id("mv"), FromTenant: req.FromTenant, ToTenant: req.ToTenant, DryRun: req.DryRun}

	fromTenant, ok := f.tenants[req.FromTenant]
	if !ok {
		return plan, fmt.Errorf("namespace move: from_tenant %q: %w", req.FromTenant, postgres.ErrUnknownTenant)
	}

	toTenant, ok := f.tenants[req.ToTenant]
	if !ok {
		return plan, fmt.Errorf("namespace move: to_tenant %q: %w", req.ToTenant, postgres.ErrUnknownTenant)
	}

	var nsList []string
	if req.All {
		for ns, rec := range f.owners {
			if rec[0] == fromTenant.ID {
				nsList = append(nsList, ns)
			}
		}

		sort.Strings(nsList)
	} else {
		nsList = append(nsList, req.Namespaces...)
	}

	if len(nsList) > postgres.MaxMoveBatch {
		return plan, postgres.ErrTooManyNamespaces
	}

	blanket := ""
	switch {
	case fromTenant.Slug == postgres.ClusterTenantSlug || toTenant.Slug == postgres.ClusterTenantSlug:
		blanket = postgres.MoveRefusalTargetIsCluster
	case fromTenant.ID == toTenant.ID:
		blanket = postgres.MoveRefusalSameTenant
	}

	inBatchNames := map[string]string{}
	for _, ns := range nsList {
		item := postgres.NamespaceMoveItem{Namespace: ns}
		rec, pinned := f.owners[ns]
		if !pinned {
			item.Refusal = postgres.MoveRefusalNotFound
			plan.Namespaces = append(plan.Namespaces, item)
			continue
		}

		item.DisplayName = f.names[ns]
		if f.scopes != nil {
			item.Cordoned = f.scopes.cordoned[ns]
		}

		if _, created := f.createdBy[ns]; created {
			item.ApplicationCreated = true
		}

		if blanket != "" {
			item.Refusal = blanket
			plan.Namespaces = append(plan.Namespaces, item)
			continue
		}

		if rec[0] != fromTenant.ID {
			item.Refusal = postgres.MoveRefusalNotInFromTenant
			plan.Namespaces = append(plan.Namespaces, item)
			continue
		}

		if f.trash.isDeleted(ns) {
			item.Refusal = postgres.MoveRefusalNamespaceDeleted
			plan.Namespaces = append(plan.Namespaces, item)
			continue
		}

		if rec[1] != "" {
			ref := f.seatRefOf(rec[1])
			item.OldOwner = &ref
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
				item.Refusal = postgres.MoveRefusalNoOwner
				plan.Namespaces = append(plan.Namespaces, item)
				continue
			}

			_, live := f.liveMembershipOf(newOwnerUsername, toTenant.ID)
			if !live {
				item.Refusal = postgres.MoveRefusalOwnerNotSeated
				plan.Namespaces = append(plan.Namespaces, item)
				continue
			}

			item.NewOwner = &postgres.SeatRef{Username: newOwnerUsername, Tenant: toTenant.Slug}
		}

		if item.DisplayName != "" {
			collides := false
			for other, n := range f.names {
				if n == item.DisplayName && other != ns && f.owners[other][0] == toTenant.ID {
					collides = true
					break
				}
			}

			if !collides {
				if first, dup := inBatchNames[item.DisplayName]; dup && first != ns {
					collides = true
				} else {
					inBatchNames[item.DisplayName] = ns
				}
			}

			if collides {
				item.Refusal = postgres.MoveRefusalNameCollision
				plan.Namespaces = append(plan.Namespaces, item)
				continue
			}
		}

		for _, g := range f.grantsOnFake(ns) {
			if req.GrantsMode == "drop" {
				g.Dropped = true
				item.Grants = append(item.Grants, g)
				continue
			}

			mapped := req.Owners[g.Username]
			if mapped == "" {
				mapped = g.Username
			}

			if _, live := f.liveMembershipOf(mapped, toTenant.ID); live {
				g.MappedTo = &postgres.SeatRef{Username: mapped, Tenant: toTenant.Slug}
			} else {
				g.Dropped = true
			}

			item.Grants = append(item.Grants, g)
		}

		item.TeamGrants = f.teamGrantOutcomes(ns)
		plan.Namespaces = append(plan.Namespaces, item)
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

	if req.DryRun {
		return plan, nil
	}

	if plan.Totals.Refused > 0 {
		return plan, postgres.ErrNamespaceMoveRefused
	}

	movedAt := time.Now().UTC()
	for _, item := range plan.Namespaces {
		rec := f.owners[item.Namespace]
		var fromScope map[string]any
		if f.scopes != nil {
			fromScope = map[string]any{}
			for k, v := range f.scopes.scopes[item.Namespace] {
				fromScope[k] = v
			}
		}

		grantsBefore := f.grantRowsFake(item.Namespace)

		var fromOwnerPtr *string
		if rec[1] != "" {
			o := rec[1]
			fromOwnerPtr = &o
		}

		var toOwnerPtr *string
		if item.NewOwner != nil {
			mid, _ := f.liveMembershipOf(item.NewOwner.Username, toTenant.ID)
			toOwnerPtr = &mid
		}

		newOwner := ""
		if toOwnerPtr != nil {
			newOwner = *toOwnerPtr
		}

		f.owners[item.Namespace] = [2]string{toTenant.ID, newOwner}
		if f.scopes != nil {
			if f.scopes.scopes[item.Namespace] == nil {
				f.scopes.scopes[item.Namespace] = map[string]any{}
			}

			f.scopes.scopes[item.Namespace]["tenant"] = toTenant.Slug
		}

		for key := range f.grants {
			if strings.HasSuffix(key, "|"+item.Namespace) {
				f.dropGrant(key)
			}
		}

		for _, g := range item.Grants {
			if g.Dropped || g.MappedTo == nil {
				continue
			}

			mid, live := f.liveMembershipOf(g.MappedTo.Username, toTenant.ID)
			if !live {
				continue
			}

			f.grants[mid+"|"+item.Namespace] = g.Access
			f.grantKinds[mid+"|"+item.Namespace] = g.Kinds
		}

		grantsAfter := f.grantRowsFake(item.Namespace)
		teamBefore := f.teamGrantRows(item.Namespace)
		f.clearTeamGrants(item.Namespace)

		f.moveAudit = append(f.moveAudit, postgres.NamespaceMoveAudit{
			ID: f.id("aud"), BatchID: plan.BatchID, Namespace: item.Namespace,
			FromTenantID: fromTenant.ID, ToTenantID: toTenant.ID,
			FromTenantSlug: fromTenant.Slug, ToTenantSlug: toTenant.Slug,
			FromOwnerMembershipID: fromOwnerPtr, ToOwnerMembershipID: toOwnerPtr,
			FromScope: fromScope, GrantsBefore: grantsBefore, GrantsAfter: grantsAfter,
			TeamGrantsBefore: teamBefore,
			MovedBy:          req.MovedBy, Note: req.Note, MovedAt: movedAt,
		})
	}

	return plan, nil
}

// ReverseNamespaceMove is the fake's mirror of the store's reversal.
func (f *fakeIdentity) ReverseNamespaceMove(_ context.Context, batchID, reversedBy, note string) (postgres.NamespaceMoveReversal, error) {
	f.moveMu.Lock()
	defer f.moveMu.Unlock()

	var idxs []int
	for i, a := range f.moveAudit {
		if a.BatchID == batchID {
			idxs = append(idxs, i)
		}
	}

	if len(idxs) == 0 {
		return postgres.NamespaceMoveReversal{}, postgres.ErrNamespaceMoveBatchNotFound
	}

	result := postgres.NamespaceMoveReversal{BatchID: batchID}
	refused := false
	for _, i := range idxs {
		a := f.moveAudit[i]
		item := postgres.NamespaceMoveReversalItem{Namespace: a.Namespace}
		switch {
		case a.ReversedAt != nil:
			item.Refusal = postgres.ReversalRefusalAlreadyReversed
		default:
			rec, pinned := f.owners[a.Namespace]
			if !pinned || rec[0] != a.ToTenantID {
				item.Refusal = postgres.ReversalRefusalMovedAgain
			} else if f.trash.isDeleted(a.Namespace) {
				item.Refusal = postgres.ReversalRefusalNamespaceDeleted
			} else if a.FromOwnerMembershipID != nil {
				if _, ok := f.memberships[*a.FromOwnerMembershipID]; !ok {
					item.Refusal = postgres.ReversalRefusalOldOwnerGone
				}
			}
		}

		if item.Refusal == "" {
			name := f.names[a.Namespace]
			if name != "" {
				for other, n := range f.names {
					if n == name && other != a.Namespace && f.owners[other][0] == a.FromTenantID {
						item.Refusal = postgres.ReversalRefusalNameCollision
						break
					}
				}
			}
		}

		if item.Refusal != "" {
			refused = true
		}

		result.Namespaces = append(result.Namespaces, item)
	}

	if refused {
		return result, postgres.ErrNamespaceMoveReversalRefused
	}

	now := time.Now().UTC()
	for n, i := range idxs {
		a := f.moveAudit[i]
		fromOwner := ""
		if a.FromOwnerMembershipID != nil {
			fromOwner = *a.FromOwnerMembershipID
		}

		f.owners[a.Namespace] = [2]string{a.FromTenantID, fromOwner}
		// Mirrors the store: only the tenant key goes back; every other
		// label keeps what it holds now (postgres/namespacemove.go).
		if f.scopes != nil {
			restored := map[string]any{}
			for k, v := range f.scopes.scopes[a.Namespace] {
				restored[k] = v
			}

			delete(restored, "tenant")
			if previous, had := a.FromScope["tenant"]; had {
				restored["tenant"] = previous
			}

			f.scopes.scopes[a.Namespace] = restored
		}

		for key := range f.grants {
			if strings.HasSuffix(key, "|"+a.Namespace) {
				f.dropGrant(key)
			}
		}

		for _, g := range a.GrantsBefore {
			if _, ok := f.memberships[g.MembershipID]; !ok {
				result.Namespaces[n].DroppedGrantees = append(result.Namespaces[n].DroppedGrantees, g.MembershipID)
				continue
			}

			f.grants[g.MembershipID+"|"+a.Namespace] = g.Access
			f.grantKinds[g.MembershipID+"|"+a.Namespace] = g.Kinds
		}

		f.clearTeamGrants(a.Namespace)
		for _, g := range a.TeamGrantsBefore {
			team, ok := f.teams[g.TeamID]
			if !ok {
				result.Namespaces[n].DroppedTeams = append(result.Namespaces[n].DroppedTeams, g.TeamID)
				continue
			}

			var inc int64
			if _, err := fmt.Sscan(g.Incarnation, &inc); err != nil {
				return postgres.NamespaceMoveReversal{}, fmt.Errorf("reverse namespace move: team grant %s: %w", g.TeamID, err)
			}

			team.grants[a.Namespace] = fakeTeamGrant{access: g.Access, kinds: append([]string{}, g.Kinds...), incarnation: inc}
		}

		a.ReversedAt = &now
		a.ReversedNote = note
		rb := reversedBy
		a.ReversedBy = &rb
		f.moveAudit[i] = a
	}

	result.ReversedAt = now
	return result, nil
}

// ListNamespaceMoves mirrors the store's history list, newest first.
func (f *fakeIdentity) ListNamespaceMoves(_ context.Context, limit int) ([]postgres.NamespaceMoveAudit, error) {
	if limit <= 0 || limit > 500 {
		limit = 500
	}

	out := make([]postgres.NamespaceMoveAudit, len(f.moveAudit))
	copy(out, f.moveAudit)
	sort.Slice(out, func(i, j int) bool { return out[i].MovedAt.After(out[j].MovedAt) })
	if len(out) > limit {
		out = out[:limit]
	}

	return out, nil
}
