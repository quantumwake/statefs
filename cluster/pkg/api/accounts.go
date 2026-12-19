// accounts.go is RFC-0031 phase 1: accounts, self-service tenants and
// person invitations, for an identity provider that keys accounts in the
// trust file (auth/oidcconfig.go).
//
// Who gets a NEW account depends on the issuer's sign-up policy; an
// account that already exists works the same under all three:
//
//   - open: created on first use (POST /api/v1/account, the console's
//     sign-in call), or by any account route that writes.
//   - invite: created only by redeeming a valid person invitation
//     (POST /api/v1/account/invitations/redeem). The invitation is
//     checked first; the account and its seat are one transaction, so a
//     refused invitation creates nothing. Every other route, the
//     exchange included, answers a new person 403 signup_closed with
//     "signup": "invite", so a console or CLI can ask for the link.
//   - closed: never. Every route answers a new person 403 signup_closed
//     ("signup": "closed"); the exchange answers the uniform 401.
//
// An existing account signs in to its seats, redeems invitations, leaves
// tenants, and creates tenants up to the issuer's tenant_quota, under
// every policy.
//
// An ACCOUNT is a person the provider signed in, with or without a seat
// anywhere: an ordinary person identity plus one jwt_claims binding whose
// material is {"iss","account"} (auth.OIDCIdentity.AccountMaterial), so
// one identity carries every seat the person holds through that issuer.
//
// Two route groups, and who may call them:
//
//   - /api/v1/account… take the PROVIDER'S id_token as the bearer,
//     verified on every call exactly as /auth/token verifies it. They act
//     only on the caller's own account: its own seats, its own tenants,
//     the invitation it holds. None mints an acting token, a ticket or a
//     durable credential, so an account with no seat reaches no data, and
//     access ends when the provider stops issuing (idtoken.go).
//   - /api/v1/tenant/person-invitations take an ACTING token for an admin
//     seat holding manage (tenantActor), and act on that token's own
//     tenant only. Applications are refused (absent from the closed
//     clusterSeatRoutes table), and a tenant an application created takes
//     no person invitation.
//
// Every refusal a stranger could learn from is uniform: any refused
// id_token is the same 401; an unknown, expired, revoked, used-up or
// other-tenant invitation is the same 404; leaving a tenant that does not
// exist or that the caller is not in is the same 404.
//
// The exchange (POST /auth/token) gains the account path in idtoken.go:
// for an issuer that keys accounts the candidates are the mapped tenants
// plus the account's own live seats. None is 403 no_seat under open,
// 403 signup_closed for a person with no account under invite, and the
// uniform 401 otherwise.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// AccountStore is the store half of the account routes
// (postgres/accounts.go). WithIdentity wires it when the identity store
// implements it.
type AccountStore interface {
	AccountByMaterial(ctx context.Context, material string) (postgres.Identity, bool, error)
	EnsureAccount(ctx context.Context, material string, usernames []string, label string) (postgres.Identity, bool, error)
	AccountTenants(ctx context.Context, identityID string) ([]postgres.AccountTenant, error)
	TenantsCreatedByAccount(ctx context.Context, identityID string) (int, error)
	CreateAccountTenant(ctx context.Context, identityID, slug, displayName string, quota int) (postgres.Tenant, error)
	LeaveAccountTenant(ctx context.Context, identityID, slug string) error
	CreatePersonInvitation(ctx context.Context, tenantID, tokenHash, email string, isAdmin bool, uses int, expiresAt time.Time, createdBy *string) (postgres.PersonInvitation, error)
	ListPersonInvitations(ctx context.Context, tenantID string) ([]postgres.PersonInvitation, error)
	RevokePersonInvitation(ctx context.Context, tenantID, id string) (bool, error)
	RedeemPersonInvitation(ctx context.Context, tokenHash, identityID, email string, emailVerified bool) (postgres.AccountTenant, error)
	RedeemPersonInvitationAsNewAccount(ctx context.Context, tokenHash string, a postgres.NewAccount, email string, emailVerified bool) (postgres.Identity, postgres.AccountTenant, error)
	RevokePersonInvitationsBy(ctx context.Context, tenantID, identityID string) (int64, error)
	SetAccountProfile(ctx context.Context, identityID string, p postgres.AccountProfile) (bool, error)
}

// WithAccounts sets the account store explicitly (tests; WithIdentity
// wires it on its own when the identity store is one).
func (s *Server) WithAccounts(a AccountStore) *Server {
	s.accounts = a
	return s
}

// Bounds on what an account or an admin may ask for.
const (
	personInvitationPrefix     = "pi_"
	personInvitationDefaultTTL = 7 * 24 * time.Hour
	personInvitationMinTTL     = 5 * time.Minute
	personInvitationMaxTTL     = 30 * 24 * time.Hour
	personInvitationMaxUses    = 1000
	accountBodyCap             = 1 << 12
	displayNameMaxLen          = 128
	emailMaxLen                = 254
	accountSlugTries           = 4
	accountUsernameHashLen     = 12
)

// tenantSlugShape is the slug an account may choose: lower-case letters,
// digits and '-', 3 to 63 characters, starting and ending alphanumeric.
// Narrower than slugRe on purpose ('_', '.', '@' stay out), so a chosen
// slug can never spell _cluster or look like a username.
var (
	tenantSlugShape = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	uuidShape       = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// ── the account caller ──────────────────────────────────────────────────

// accountCaller verifies the request's bearer as an id_token from a
// trusted issuer. Every refusal is the same 401 (the reason is logged by
// the validator). ok=false: the answer is written.
func (s *Server) accountCaller(w http.ResponseWriter, r *http.Request) (auth.OIDCIdentity, bool) {
	// Authenticate first: with no trusted issuer no bearer is an id_token,
	// so the answer is the same 401 a bad token gets, never a 503 that
	// would tell an anonymous caller how the directory is configured.
	raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || raw == "" || s.oidc == nil {
		writeErrorCode(w, http.StatusUnauthorized, "invalid_credentials", "invalid credentials")
		return auth.OIDCIdentity{}, false
	}

	claims, err := s.oidc.VerifyAccount(r.Context(), strings.TrimSpace(raw))
	if err != nil {
		writeErrorCode(w, http.StatusUnauthorized, "invalid_credentials", "invalid credentials")
		return auth.OIDCIdentity{}, false
	}

	// Past exp but inside the leeway: nothing left to act with.
	if _, live := idTokenTTL(claims.Expiry); !live {
		writeErrorCode(w, http.StatusUnauthorized, "invalid_credentials", "invalid credentials")
		return auth.OIDCIdentity{}, false
	}

	if s.accounts == nil {
		writeErrorCode(w, http.StatusServiceUnavailable, "accounts_disabled", "accounts are not enabled on this directory")
		return auth.OIDCIdentity{}, false
	}

	// An account call is a sign-in: it keeps the agents this account
	// sponsors working (sponsors.go).
	s.recordAccountSignIn(r.Context(), claims)
	return claims, true
}

// accountToWrite answers the caller's account for a write: under open
// sign-up it is created on first use; under closed and invite only an
// EXISTING account answers (re-enabled if disabled), and a caller with
// none gets 403 signup_closed (closing sign-up
// stops new accounts, never existing ones). Invite-only sign-up creates
// an account in handleAccountRedeem alone.
func (s *Server) accountToWrite(w http.ResponseWriter, r *http.Request, claims auth.OIDCIdentity) (postgres.Identity, bool) {
	material := claims.AccountMaterial()
	if material == "" {
		writeSignupClosed(w, claims)
		return postgres.Identity{}, false
	}

	if claims.Signup != auth.SignupOpen {
		_, exists, err := s.accounts.AccountByMaterial(r.Context(), material)
		if err != nil {
			s.writeInternal(w, r, err)
			return postgres.Identity{}, false
		}

		if !exists {
			writeSignupClosed(w, claims)
			return postgres.Identity{}, false
		}
	}

	// Open: create or re-read. Closed or invite: the account exists, so
	// this only re-reads it (and re-enables a disabled binding).
	id, created, err := s.ensureAccount(r.Context(), claims)
	if err != nil {
		s.writeInternal(w, r, err)
		return postgres.Identity{}, false
	}

	if created {
		s.log.Info("account created", "iss", claims.Issuer, "account", claims.Account)
	}

	return id, true
}

// Sign-up refusal words, by policy.
const (
	signupClosedMsg = "this identity provider's sign-up is closed: ask an operator for a seat"
	signupInviteMsg = "sign-up is by invitation: redeem your invitation link or code (POST /api/v1/account/invitations/redeem)"
)

// signupOf is the policy a refusal names: closed when the issuer keys no
// accounts at all.
func signupOf(claims auth.OIDCIdentity) string {
	if claims.AccountMaterial() == "" || claims.Signup == "" {
		return auth.SignupClosed
	}

	return claims.Signup
}

// writeSignupClosed is the 403 a NEW account gets where it may not be
// created: code signup_closed, and "signup" naming the policy, so a
// client can offer the invitation field under invite.
func writeSignupClosed(w http.ResponseWriter, claims auth.OIDCIdentity) {
	signup := signupOf(claims)
	msg := signupClosedMsg
	if signup == auth.SignupInvite {
		msg = signupInviteMsg
	}

	writeJSON(w, http.StatusForbidden, map[string]string{"error": msg, "code": "signup_closed", "signup": signup})
}

// ensureAccount answers the caller's account identity, creating it on
// first use, and records the token's display facts on it.
func (s *Server) ensureAccount(ctx context.Context, claims auth.OIDCIdentity) (postgres.Identity, bool, error) {
	material := claims.AccountMaterial()
	id, created, err := s.accounts.EnsureAccount(ctx, material, accountUsernames(claims, material), "account "+claims.Issuer)
	if err != nil {
		return id, created, err
	}

	s.recordAccountProfile(ctx, id.ID, claims)
	return id, created, nil
}

// recordAccountProfile stores what the VERIFIED id_token says about the
// account's person, so members can tell each other apart: the email only
// when the provider vouches for it (email_verified), the given, family
// and full name, and preferred_username (the provider's handle). Each
// sign-in refreshes them to what the latest token proves. Display only,
// never an authorization input, never the identity's name (the username
// stays acct-…), and best effort: a failed write never fails the sign-in.
func (s *Server) recordAccountProfile(ctx context.Context, identityID string, claims auth.OIDCIdentity) {
	if s.accounts == nil || identityID == "" {
		return
	}

	changed, err := s.accounts.SetAccountProfile(ctx, identityID, postgres.AccountProfile{Email: claims.VerifiedEmail(),
		GivenName: claims.GivenName, FamilyName: claims.FamilyName, Name: claims.Name, Username: claims.PreferredUsername})
	if err != nil {
		s.log.Warn("recording an account's display facts failed (the sign-in goes on)", "error", err)
		return
	}

	if changed {
		s.log.Info("account display facts recorded", "iss", claims.Issuer, "account", claims.Account)
	}
}

// accountUsernames answers the names an account identity may take:
// acct-<email local part or account key>-<hash of the binding>, then a
// few random suffixes (nobody can squat them all ahead of a first
// sign-in). Every name fits usernameRe.
func accountUsernames(claims auth.OIDCIdentity, material string) []string {
	who := claims.Account
	if local, _, found := strings.Cut(claims.Email, "@"); found && local != "" {
		who = local
	}

	base := "acct-" + sanitiseUsername(who)
	if limit := derivedUsernameLen - accountUsernameHashLen - 1; len(base) > limit {
		base = base[:limit]
	}

	sum := sha256.Sum256([]byte(material))
	names := []string{base + "-" + hex.EncodeToString(sum[:])[:accountUsernameHashLen]}
	for range 3 {
		b := make([]byte, accountUsernameHashLen/2)
		if _, err := rand.Read(b); err != nil {
			break
		}

		names = append(names, base+"-"+hex.EncodeToString(b))
	}

	out := names[:0]
	for _, n := range names {
		if usernameRe.MatchString(n) {
			out = append(out, n)
		}
	}

	return out
}

// ── GET / POST /api/v1/account ──────────────────────────────────────────

type accountView struct {
	Issuer        string                   `json:"issuer"`
	Subject       string                   `json:"subject"`
	Email         string                   `json:"email"`
	EmailVerified bool                     `json:"email_verified"`
	Signup        string                   `json:"signup"`
	Exists        bool                     `json:"exists"`
	Username      string                   `json:"username"`
	Tenants       []postgres.AccountTenant `json:"tenants"`
	MappedTenants []string                 `json:"mapped_tenants"`
	CanCreate     bool                     `json:"can_create"`
	Quota         accountQuota             `json:"quota"`
}

type accountQuota struct {
	Used  int `json:"used"`
	Limit int `json:"limit"`
}

// handleAccount: GET reads the caller's account (never creates it); POST
// ensures it (idempotent: the console calls it right after sign-in).
func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.accountCaller(w, r)
	if !ok {
		return
	}

	if r.Method == http.MethodGet {
		s.writeAccountView(w, r, claims)
		return
	}

	if _, ok := s.accountToWrite(w, r, claims); !ok {
		return
	}

	s.writeAccountView(w, r, claims)
}

func (s *Server) writeAccountView(w http.ResponseWriter, r *http.Request, claims auth.OIDCIdentity) {
	view, err := s.accountView(r.Context(), claims)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	writeJSON(w, http.StatusOK, view)
}

func (s *Server) accountView(ctx context.Context, claims auth.OIDCIdentity) (accountView, error) {
	view := accountView{Issuer: claims.Issuer, Subject: claims.Account, Email: claims.Email, EmailVerified: claims.EmailVerified,
		Signup: auth.SignupClosed, Tenants: []postgres.AccountTenant{}, MappedTenants: claims.Tenants()}
	if view.MappedTenants == nil {
		view.MappedTenants = []string{}
	}

	material := claims.AccountMaterial()
	if material == "" {
		return view, nil
	}

	view.Signup, view.Quota.Limit = signupOf(claims), claims.TenantQuota
	id, exists, err := s.accounts.AccountByMaterial(ctx, material)
	if err != nil || !exists {
		// Only open sign-up creates an account by creating a tenant.
		view.CanCreate = err == nil && claims.Signup == auth.SignupOpen && view.Quota.Limit > 0
		return view, err
	}

	view.Exists, view.Username = true, id.Username
	if view.Tenants, err = s.accounts.AccountTenants(ctx, id.ID); err != nil {
		return view, err
	}

	if view.Quota.Used, err = s.accounts.TenantsCreatedByAccount(ctx, id.ID); err != nil {
		return view, err
	}

	// An existing account creates up to the quota under every policy.
	view.CanCreate = view.Quota.Used < view.Quota.Limit
	return view, nil
}

// ── POST /api/v1/account/tenants ────────────────────────────────────────

// handleAccountTenantCreate creates a self-service tenant with the caller
// as its admin, under the issuer's quota (enforced in the store, under a
// lock on the account). Under open sign-up a new caller's account is
// created with it; under closed and invite only an existing account
// creates (accountToWrite).
func (s *Server) handleAccountTenantCreate(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.accountCaller(w, r)
	if !ok {
		return
	}

	if claims.AccountMaterial() == "" {
		writeSignupClosed(w, claims)
		return
	}

	var req struct {
		DisplayName string `json:"display_name"`
		Slug        string `json:"slug"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, accountBodyCap)).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "body must be {display_name, slug?}")
		return
	}

	req.DisplayName = strings.TrimSpace(req.DisplayName)
	if req.DisplayName == "" || len(req.DisplayName) > displayNameMaxLen {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "display_name is required, at most 128 characters")
		return
	}

	if req.Slug != "" && !tenantSlugShape.MatchString(req.Slug) {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "slug must be 3 to 63 of a-z, 0-9 and '-', starting and ending with a letter or digit")
		return
	}

	id, ok := s.accountToWrite(w, r, claims)
	if !ok {
		return
	}

	t, err := s.createAccountTenant(r.Context(), id.ID, req.Slug, req.DisplayName, claims.TenantQuota)
	if errors.Is(err, postgres.ErrTenantQuota) {
		writeErrorCode(w, http.StatusForbidden, "tenant_quota_exceeded", "this account has created as many tenants as its quota allows")
		return
	}

	if errors.Is(err, postgres.ErrConflict) {
		writeErrorCode(w, http.StatusConflict, "slug_taken", "that slug is taken")
		return
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	used, err := s.accounts.TenantsCreatedByAccount(r.Context(), id.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.log.Info("account created a tenant", "tenant", t.Slug, "username", id.Username)
	writeJSON(w, http.StatusCreated, map[string]any{
		"tenant": postgres.AccountTenant{Slug: t.Slug, DisplayName: t.DisplayName, IsAdmin: true, CreatedByMe: true},
		"quota":  accountQuota{Used: used, Limit: claims.TenantQuota},
	})
}

// createAccountTenant creates under the chosen slug, or under a slug
// generated from the display name (retrying a taken one with a fresh
// suffix).
func (s *Server) createAccountTenant(ctx context.Context, identityID, slug, displayName string, quota int) (postgres.Tenant, error) {
	// A slug any trusted issuer may map people into is the operator's to
	// create, never an account's: answered as
	// taken, like a slug that exists.
	if slug != "" && s.slugAllowlisted(slug) {
		return postgres.Tenant{}, postgres.ErrConflict
	}

	if slug != "" {
		return s.accounts.CreateAccountTenant(ctx, identityID, slug, displayName, quota)
	}

	err := postgres.ErrConflict
	for range accountSlugTries {
		candidate := generatedSlug(displayName)
		if s.slugAllowlisted(candidate) {
			continue
		}

		var t postgres.Tenant
		t, err = s.accounts.CreateAccountTenant(ctx, identityID, candidate, displayName, quota)
		if !errors.Is(err, postgres.ErrConflict) {
			return t, err
		}
	}

	return postgres.Tenant{}, err
}

// slugAllowlisted answers whether any trusted issuer's tenants allowlist
// names slug.
func (s *Server) slugAllowlisted(slug string) bool {
	if s.oidc == nil {
		return false
	}

	for _, iss := range s.oidc.Issuers() {
		for _, t := range iss.Tenants {
			if t == slug {
				return true
			}
		}
	}

	return false
}

// revokeInvitationsOf revokes the person invitations identityID minted in
// tenantID, when that seat stops being a live admin there (removed,
// demoted). Best effort: redemption re-checks the creator in any case.
func (s *Server) revokeInvitationsOf(ctx context.Context, tenantID, identityID string) {
	if s.accounts == nil || identityID == "" {
		return
	}

	n, err := s.accounts.RevokePersonInvitationsBy(ctx, tenantID, identityID)
	if err != nil {
		s.log.Warn("revoking a former admin's person invitations failed (redemption re-checks the creator)", "error", err)
		return
	}

	if n > 0 {
		s.log.Info("revoked a former admin's person invitations", "tenant_id", tenantID, "count", n)
	}
}

// generatedSlug is the display name lowered to a-z0-9 and '-', cut, plus
// a random 6-character suffix.
func generatedSlug(displayName string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(displayName) {
		alnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if alnum {
			b.WriteRune(r)
			dash = false
			continue
		}

		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}

	base := strings.Trim(b.String(), "-")
	if len(base) > 40 {
		base = strings.Trim(base[:40], "-")
	}

	if base == "" {
		base = "tenant"
	}

	suffix := make([]byte, 3)
	_, _ = rand.Read(suffix)
	return base + "-" + hex.EncodeToString(suffix)
}

// ── DELETE /api/v1/account/tenants/{slug} ──────────────────────────────

// handleAccountTenantLeave retires the caller's OWN seat in {slug}.
func (s *Server) handleAccountTenantLeave(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.accountCaller(w, r)
	if !ok {
		return
	}

	// No account (or a closed issuer's token) is a member of nothing: the
	// same 404 as a tenant the account is not in.
	material := claims.AccountMaterial()
	if material == "" {
		writeErrorCode(w, http.StatusNotFound, "not_a_member", "not a member of that tenant")
		return
	}

	id, exists, err := s.accounts.AccountByMaterial(r.Context(), material)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !exists {
		writeErrorCode(w, http.StatusNotFound, "not_a_member", "not a member of that tenant")
		return
	}

	err = s.accounts.LeaveAccountTenant(r.Context(), id.ID, r.PathValue("slug"))
	switch {
	case errors.Is(err, postgres.ErrNotMember):
		writeErrorCode(w, http.StatusNotFound, "not_a_member", "not a member of that tenant")
	case errors.Is(err, postgres.ErrLastAdmin):
		writeErrorCode(w, http.StatusConflict, "last_admin", "the tenant's last admin cannot leave it")
	case err != nil:
		s.writeInternal(w, r, err)
	default:
		s.log.Info("account left a tenant", "tenant", r.PathValue("slug"), "username", id.Username)
		w.WriteHeader(http.StatusNoContent)
	}
}

// ── POST /api/v1/account/invitations/redeem ─────────────────────────────

// handleAccountRedeem seats the caller's account in the invitation's own
// tenant, admin only when the invitation says so. Under invite-only
// sign-up a caller with no account yet is created here, with the seat
// (redeemAsNewAccount); under closed a new caller is refused.
func (s *Server) handleAccountRedeem(w http.ResponseWriter, r *http.Request) {
	claims, ok := s.accountCaller(w, r)
	if !ok {
		return
	}

	var req struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, accountBodyCap)).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "body must be {token}")
		return
	}

	// A token of the wrong shape is no invitation: the same 404.
	if !strings.HasPrefix(req.Token, personInvitationPrefix) || len(req.Token) > 128 {
		writeErrorCode(w, http.StatusNotFound, "invitation_not_found", "no such invitation")
		return
	}

	hash := auth.HashKey(req.Token)
	fresh, err := s.newInvitee(r.Context(), claims)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if fresh {
		s.redeemAsNewAccount(w, r, claims, hash)
		return
	}

	// Closed sign-up: an existing account still redeems; nobody new does.
	id, ok := s.accountToWrite(w, r, claims)
	if !ok {
		return
	}

	seat, err := s.accounts.RedeemPersonInvitation(r.Context(), hash, id.ID, claims.Email, claims.EmailVerified)
	s.writeRedeemed(w, r, id, seat, err)
}

// newInvitee: invite-only sign-up, and the caller has no account yet, so
// this redemption is the one way their account may be created.
func (s *Server) newInvitee(ctx context.Context, claims auth.OIDCIdentity) (bool, error) {
	material := claims.AccountMaterial()
	if claims.Signup != auth.SignupInvite || material == "" {
		return false, nil
	}

	_, exists, err := s.accounts.AccountByMaterial(ctx, material)
	return !exists, err
}

// redeemAsNewAccount creates the caller's account and seats it, in one
// transaction, only if the invitation redeems (the store checks it
// first): a refused invitation leaves no account behind. A concurrent
// call that created the same account first is redeemed as that account.
func (s *Server) redeemAsNewAccount(w http.ResponseWriter, r *http.Request, claims auth.OIDCIdentity, hash string) {
	material := claims.AccountMaterial()
	acct := postgres.NewAccount{Material: material, Usernames: accountUsernames(claims, material), Label: "account " + claims.Issuer}
	id, seat, err := s.accounts.RedeemPersonInvitationAsNewAccount(r.Context(), hash, acct, claims.Email, claims.EmailVerified)
	if errors.Is(err, postgres.ErrConflict) {
		existing, ok := s.accountToWrite(w, r, claims)
		if !ok {
			return
		}

		seat, err = s.accounts.RedeemPersonInvitation(r.Context(), hash, existing.ID, claims.Email, claims.EmailVerified)
		s.writeRedeemed(w, r, existing, seat, err)
		return
	}

	if err == nil {
		s.log.Info("account created by a person invitation", "iss", claims.Issuer, "account", claims.Account, "tenant", seat.Slug)
		s.recordAccountProfile(r.Context(), id.ID, claims)
	}

	s.writeRedeemed(w, r, id, seat, err)
}

// writeRedeemed answers a redemption's outcome.
func (s *Server) writeRedeemed(w http.ResponseWriter, r *http.Request, id postgres.Identity, seat postgres.AccountTenant, err error) {
	switch {
	case errors.Is(err, postgres.ErrInvitationNotFound):
		writeErrorCode(w, http.StatusNotFound, "invitation_not_found", "no such invitation")
	case errors.Is(err, postgres.ErrInvitationEmail):
		writeErrorCode(w, http.StatusForbidden, "invitation_email_mismatch", "this invitation is for another verified email address")
	case errors.Is(err, postgres.ErrAlreadyMember):
		writeErrorCode(w, http.StatusConflict, "already_member", "this account already has a seat in that tenant")
	case err != nil:
		s.writeInternal(w, r, err)
	default:
		s.log.Info("account redeemed a person invitation", "tenant", seat.Slug, "username", id.Username, "admin", seat.IsAdmin)
		writeJSON(w, http.StatusOK, map[string]any{"tenant": seat})
	}
}

// ── /api/v1/tenant/person-invitations (tenant admin) ────────────────────

// personInvitationAdmin is the tenant-plane gate: an admin seat holding
// manage, acting in its OWN tenant (the token's), or the operator naming
// one. Applications are refused by tenantActor (these routes are not in
// clusterSeatRoutes). _cluster and an application's tenant take no
// person invitations.
func (s *Server) personInvitationAdmin(w http.ResponseWriter, r *http.Request) (actor, bool) {
	if !s.identityEnabled(w) {
		return actor{}, false
	}

	if s.accounts == nil {
		writeErrorCode(w, http.StatusServiceUnavailable, "accounts_disabled", "accounts are not enabled on this directory")
		return actor{}, false
	}

	a, ok := s.tenantActor(w, r, true)
	if !ok {
		return actor{}, false
	}

	// The token's is_admin is what was true when it was minted. Re-read
	// the seat: a removed, retired or demoted admin's still-valid token
	// mints nothing.
	if !a.operator && !s.liveAdmin(w, r, a) {
		return actor{}, false
	}

	t, found, err := s.identity.TenantBySlug(r.Context(), a.tenant.Slug)
	if err != nil {
		s.writeInternal(w, r, err)
		return actor{}, false
	}

	if !found || t.Slug == postgres.ClusterTenantSlug || applicationTenant(t.CreatedByMembershipID) {
		writeErrorCode(w, http.StatusForbidden, "application_tenant", "this tenant takes no person invitations")
		return actor{}, false
	}

	a.tenant = t
	return a, true
}

// liveAdmin answers whether the actor's seat is, right now, a live admin
// seat of its tenant; the refusal is the tenant plane's ordinary one.
func (s *Server) liveAdmin(w http.ResponseWriter, r *http.Request, a actor) bool {
	m, seated, err := s.identity.MembershipOf(r.Context(), a.IdentityID, a.tenant.ID)
	if err != nil {
		s.writeInternal(w, r, err)
		return false
	}

	if !seated || m.RetiredAt != nil || !m.IsAdmin {
		writeError(w, http.StatusForbidden, "tenant admin required")
		return false
	}

	return true
}

func (s *Server) handlePersonInvitations(w http.ResponseWriter, r *http.Request) {
	a, ok := s.personInvitationAdmin(w, r)
	if !ok {
		return
	}

	if r.Method == http.MethodGet {
		list, err := s.accounts.ListPersonInvitations(r.Context(), a.tenant.ID)
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"invitations": list})
		return
	}

	s.mintPersonInvitation(w, r, a)
}

// mintPersonInvitation answers the raw token ONCE. A session from an
// id_token may mint one (unlike an agent invitation): it seats a person
// who signs in through the provider, so it carries no access that
// outlives the provider.
func (s *Server) mintPersonInvitation(w http.ResponseWriter, r *http.Request, a actor) {
	var req struct {
		Email     string `json:"email"`
		Admin     bool   `json:"admin"`
		Uses      *int   `json:"uses"`
		ExpiresIn *int   `json:"expires_in"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, accountBodyCap)).Decode(&req); err != nil {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "body must be {email?, admin?, uses?, expires_in?}")
		return
	}

	email := strings.ToLower(strings.TrimSpace(req.Email))
	if email != "" && (len(email) > emailMaxLen || strings.Count(email, "@") != 1 || strings.HasPrefix(email, "@") || strings.HasSuffix(email, "@")) {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "email must be one address, or omitted for anyone with the link")
		return
	}

	uses := 1
	if req.Uses != nil {
		uses = *req.Uses
	}

	if uses < 1 || uses > personInvitationMaxUses {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "uses must be 1 to 1000")
		return
	}

	ttl := personInvitationDefaultTTL
	if req.ExpiresIn != nil {
		ttl = time.Duration(*req.ExpiresIn) * time.Second
	}

	if ttl < personInvitationMinTTL || ttl > personInvitationMaxTTL {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "expires_in must be 300 to 2592000 seconds")
		return
	}

	// An admin invitation speaks for the admin who minted it, and is dead
	// once that admin is not one (redemption checks): the operator, who
	// is nobody's seat, mints member invitations only.
	if req.Admin && a.operator {
		writeErrorCode(w, http.StatusBadRequest, "invalid_request", "an admin invitation is minted by a tenant admin, not the operator")
		return
	}

	raw, hash, err := randomToken(personInvitationPrefix)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	var createdBy *string
	if a.IdentityID != "" {
		createdBy = &a.IdentityID
	}

	inv, err := s.accounts.CreatePersonInvitation(r.Context(), a.tenant.ID, hash, email, req.Admin, uses, time.Now().Add(ttl), createdBy)
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	s.log.Info("person invitation minted", "tenant", a.tenant.Slug, "by", a.Username, "admin", req.Admin, "uses", uses, "email_bound", email != "")
	writeJSON(w, http.StatusCreated, map[string]any{"invitation": inv, "token": raw})
}

func (s *Server) handlePersonInvitationRevoke(w http.ResponseWriter, r *http.Request) {
	a, ok := s.personInvitationAdmin(w, r)
	if !ok {
		return
	}

	id := r.PathValue("id")
	revoked := false
	var err error
	if uuidShape.MatchString(id) {
		revoked, err = s.accounts.RevokePersonInvitation(r.Context(), a.tenant.ID, id)
	}

	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !revoked {
		writeErrorCode(w, http.StatusNotFound, "invitation_not_found", "no such invitation")
		return
	}

	s.log.Info("person invitation revoked", "tenant", a.tenant.Slug, "by", a.Username, "id", id)
	w.WriteHeader(http.StatusNoContent)
}

// ── the exchange's account path (POST /auth/token) ──────────────────────

// errNoSeat: an open issuer's token whose account holds no seat and whose
// mapping produced none (the caller answers 403 no_seat).
var errNoSeat = errors.New("no seat")

// errSignupByInvitation: an invite-only issuer's token with no account
// and no mapped seat (the caller answers 403 signup_closed, "signup":
// "invite": the person redeems an invitation first).
var errSignupByInvitation = errors.New("sign-up is by invitation")

// accountSeats answers the account's binding and its live seats the
// account path may act in: never _cluster, never a tenant an application
// created. ok=false: no account binding.
func (s *Server) accountSeats(ctx context.Context, claims auth.OIDCIdentity) (postgres.JWTBinding, []postgres.Membership, bool, error) {
	material := claims.AccountMaterial()
	if material == "" {
		return postgres.JWTBinding{}, nil, false, nil
	}

	found, err := s.identity.JWTBindingsByMaterial(ctx, []string{material})
	if err != nil || len(found) != 1 {
		return postgres.JWTBinding{}, nil, false, err
	}

	b := found[0]
	ms, err := s.identity.MembershipsOf(ctx, b.Identity.ID)
	if err != nil {
		return postgres.JWTBinding{}, nil, false, err
	}

	var out []postgres.Membership
	for _, m := range ms {
		if m.TenantSlug == postgres.ClusterTenantSlug || applicationTenant(m.TenantCreatedByMembershipID) {
			continue
		}

		out = append(out, m)
	}

	return b, out, true, nil
}

// accountSeatCaps: an account's seat acts with read, write and own, and
// manage only when the SEAT is an admin. The tenant decides an account's
// role; the provider's caps rule decides mapped seats only.
func accountSeatCaps(m postgres.Membership) []string {
	if m.IsAdmin {
		return []string{auth.CapRead, auth.CapWrite, auth.CapOwn, auth.CapManage}
	}

	return []string{auth.CapRead, auth.CapWrite, auth.CapOwn}
}

// tenantFamily is the credential family a tenant belongs to (D-A7, R2):
// the creating application's seat, nil for the operator's tenants, and
// for a self-service tenant (RFC-0031) the tenant ALONE, so a credential
// minted in one never enters any other tenant's seat and none minted
// elsewhere enters it.
func tenantFamily(createdByMembershipID *string, selfService bool, tenantID string) *string {
	if !selfService {
		return createdByMembershipID
	}

	family := "self-service:" + tenantID
	return &family
}

// mintFamily is tenantFamily for the tenant a credential was minted in
// (nil when it was minted in none).
func mintFamily(createdByMembershipID *string, selfService bool, tenantID *string) *string {
	if tenantID == nil {
		return createdByMembershipID
	}

	return tenantFamily(createdByMembershipID, selfService, *tenantID)
}
