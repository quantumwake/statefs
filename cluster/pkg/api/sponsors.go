// sponsors.go is RFC-0031 phase 2: an organization admin who signed in
// through an identity provider may enroll AGENTS, through PKI only, in a
// self-service tenant.
//
// The second security review refused every durable-credential mint from
// an id_token session (refuseIdentityProviderSession): if the provider
// stops vouching for the person, keys they minted would keep working.
// This file opens one narrow door in that wall and puts two mitigations
// on it:
//
//   - The door (agentMintSponsor). The caller's acting token came from an
//     id_token through the ACCOUNT path, its tenant is self-service (an
//     account created it), and it holds an admin seat with manage
//     (tenantActor). It may mint an enrollment token (for a live, non-admin
//     agent or service seat that is new or already its own) or an agent
//     invitation, binding read, write and own at most (never manage, so an
//     agent never mints anything itself). API keys, passwords, direct
//     public-key registration and members with passwords stay refused.
//     A mapped tenant, an operator tenant, a non-admin, and any other
//     session shape answer exactly what they answered before.
//   - (a) Sponsor binding. Every seat such a token or invitation creates or
//     enrolls is sponsored by the minting seat (sponsor_id) and marked
//     sponsor_signin, and so is the invitation. When the sponsor's seat is
//     removed, retired or left, the agents go with it and its unredeemed
//     tokens and invitations are revoked (postgres/sponsors.go).
//   - (b) Sponsor activity (inactiveSponsor). A sponsor_signin seat's
//     exchanges and tickets answer 403 sponsor_inactive while its sponsor
//     has not signed in (an id_token exchange or an account call) within
//     the sponsor's issuer's sponsor_max_idle (default 7 days). Nothing
//     is revoked: the next sign-in of the sponsor brings the agent back.
//
// A password session has no via, so a seat it sponsors has no
// sponsor_signin. A session that names how it signed in sets the rule.
// The operator, an application and a cluster seat cannot sponsor.
//
// RFC-0034 opens a second door of the same shape, for credentials:
//
//   - The door (credentialMintSponsor). The same session shape as above
//     (id_token, ACCOUNT path, self-service tenant), admin or not, may
//     mint an api key or register a public key at
//     POST /api/v1/tenant/authenticators for its OWN seat; an admin with
//     manage also for an agent or service seat it may sponsor
//     (refuseSponsoredTarget). Never manage (refuseSponsoredCaps).
//   - The binding. Every such credential names its minting seat
//     (statefs_authenticator.sponsor_id); a credential for an agent also
//     makes that seat sponsored with the sign-in rule, in the same
//     transaction (postgres AddSponsoredAuthenticator).
//   - The gate (stoppedCredential), at the exchange and at the
//     ticket route: the credential acts only in its sponsor seat's
//     tenant, and only while that seat is live, its identity holds an
//     enabled binding of an issuer this directory trusts, and its last
//     sign-in is inside that issuer's sponsor_max_idle. An acting token
//     from such a credential carries via=sponsored, so it mints no
//     credential at all (refuseIdentityProviderSession).
//   - The hard expiry (sponsoredExpiry). Every sponsored credential
//     expires: an api key within the issuer's sponsored_api_key_max_age
//     (default 90 days), a public key within sponsored_public_key_max_age
//     (default 365 days). No expires_days asks for the longest; a longer
//     one is refused. The expiry bounds what a rollback to a build that
//     ignores sponsor_id can expose. The exchange refuses an expired key
//     (its store lookup) and mints no acting token that outlives the key;
//     the ticket route refuses a token whose credential has expired or
//     was revoked (endedCredential). Credentials minted any other
//     way keep their own rules.
//
// A token that these gates refuse a ticket gets no route answer either:
// sessionDenial runs them for both (identity.go handleTicket, server.go
// tenantMayRoute). The ticket route says why; the route answer says only
// that the name is not pinned.
package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// SponsorStore is the store half of sponsored agents
// (postgres/sponsors.go). WithIdentity wires it when the identity store
// implements it; without it an id_token session mints no agent at all.
type SponsorStore interface {
	SponsorStateOf(ctx context.Context, membershipID string) (postgres.SponsorState, bool, error)
	RecordSignIn(ctx context.Context, identityID string)
	RecordAccountSignIn(ctx context.Context, material string)
	CreateSponsoredEnrollmentToken(ctx context.Context, tokenHash, identityID, mintedInTenantID, createdBy, sponsorID string, caps []string, expiresAt time.Time, passphraseHash string) error
	SponsorSeatStateOf(ctx context.Context, membershipID string) (postgres.SponsorSeat, bool, error)
	AddSponsoredAuthenticator(ctx context.Context, c postgres.SponsoredCredential) (postgres.Authenticator, error)
	SponsoredCredentialLive(ctx context.Context, id string) (bool, error)
}

// codeSponsorInactive is the 403 a sponsored agent gets while its sponsor
// is idle or gone. Clients branch on it, so it must stay stable.
const codeSponsorInactive = "sponsor_inactive"

// agentMintSponsor decides whether the caller may mint agent enrollment
// (an enrollment token or an agent invitation). sponsored=false, ok=true:
// not an id_token session, so nothing about the mint changes. sponsored=
// true, ok=true: an id_token session allowed through the door above, so
// the mint must sponsor what it makes. ok=false: refused, the answer
// written (the same identity_provider_session 403 as before).
func (s *Server) agentMintSponsor(w http.ResponseWriter, r *http.Request, a actor) (sponsored, ok bool) {
	if a.Via == "" {
		return false, true
	}

	// A session from a sponsored credential (RFC-0034) mints nothing.
	if a.Via != auth.ViaIDToken {
		refuseIdentityProviderSession(w, a)
		return false, false
	}

	allowed, err := s.selfServiceAccountAdmin(r.Context(), a)
	if err != nil {
		s.writeInternal(w, r, err)
		return false, false
	}

	if !allowed {
		refuseIdentityProviderSession(w, a)
		return false, false
	}

	return true, true
}

// selfServiceAccountAdmin: the actor is an account's own admin seat (the
// exchange's account path, never a provider mapping) in a self-service
// tenant, and the directory can record sponsorship at all.
func (s *Server) selfServiceAccountAdmin(ctx context.Context, a actor) (bool, error) {
	if s.sponsors == nil || s.oidc == nil || a.operator || !a.Account || !a.IsAdmin || a.MembershipID == "" {
		return false, nil
	}

	t, found, err := s.identity.TenantBySlug(ctx, a.tenant.Slug)
	if err != nil || !found {
		return false, err
	}

	return t.SelfService, nil
}

// refuseSponsoredCaps refuses (403) manage on anything a sponsored mint
// binds: an agent enrolled from an identity-provider session never mints
// anything itself, so it never outlives its sponsor through a credential
// of its own making. answers true when it refused.
func refuseSponsoredCaps(w http.ResponseWriter, caps []string) bool {
	for _, c := range caps {
		if c != auth.CapManage {
			continue
		}

		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"an agent enrolled from an identity provider session holds read, write and own at most, never manage")
		return true
	}

	return false
}

// refuseSponsoredTarget refuses (403) an enrollment token an
// identity-provider session mints for a seat it may not sponsor: only a
// live agent or service seat, never an admin one, that is either already
// sponsored by the caller or new (no sponsor, no credential yet), so an
// operator- or password-made agent is never pulled under the rule.
// answers true when it refused.
func (s *Server) refuseSponsoredTarget(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership) bool {
	if m.Kind != "agent" && m.Kind != "service" {
		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"an identity provider session enrolls agent or service seats only")
		return true
	}

	if m.IsAdmin {
		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"an identity provider session never enrolls an admin seat")
		return true
	}

	if m.SponsorID != nil && *m.SponsorID == a.MembershipID {
		return false
	}

	if m.SponsorID != nil {
		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"this seat is sponsored by another member")
		return true
	}

	creds, err := s.identity.ListAuthenticators(r.Context(), m.IdentityID)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if len(creds) > 0 {
		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"this seat already holds credentials an identity provider session did not mint; enroll a new agent")
		return true
	}

	return false
}

// denial is a decision to refuse a caller, and the answer of a route that
// tells the caller why. Each gate below decides first and answers a denial
// (nil: not refused); writeDenial writes it. So a route that must not say
// why (tenantMayRoute) runs the same rule and writes its own answer.
type denial struct {
	status int
	code   string // "" for an answer with no code
	msg    string
	err    error // a store read that failed: refused, and answered as 500
}

// writeDenial writes d's answer. answers true when d refuses.
func (s *Server) writeDenial(w http.ResponseWriter, r *http.Request, d *denial) bool {
	if d == nil {
		return false
	}

	if d.err != nil {
		s.writeInternal(w, r, d.err)
		return true
	}

	if d.code == "" {
		writeError(w, d.status, d.msg)
		return true
	}

	writeErrorCode(w, d.status, d.code, d.msg)
	return true
}

// sessionDenial decides whether an acting token still acts, re-checked at
// every ticket and every route answer: a sponsored seat against its sponsor
// and itself (RFC-0031 phase 2), and a token from a sponsored credential
// against the seat that minted the credential and against the credential
// (RFC-0034). A token with none of these claims is never refused here.
func (s *Server) sessionDenial(ctx context.Context, id auth.Identity) *denial {
	if id.SponsorSignIn {
		if d := s.inactiveSponsor(ctx, id.MembershipID); d != nil {
			return d
		}
	}

	if id.SponsorSeat != "" {
		if d := s.stoppedCredential(ctx, id.SponsorSeat, id.TenantID); d != nil {
			return d
		}
	}

	if id.SponsoredCredential == "" {
		return nil
	}

	return s.endedCredential(ctx, id.SponsoredCredential)
}

// seatMemo keeps one seat answer for one request. Several walls may ask.
// The check runs once.
type seatMemo struct {
	mu   sync.Mutex
	have bool
	key  string
	d    *denial
}

type seatMemoKey struct{}

// withSeatMemo attaches a fresh memo to r. Handler does this once per request.
func withSeatMemo(r *http.Request) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), seatMemoKey{}, &seatMemo{}))
}

func seatMemoKeyOf(id auth.Identity) string {
	key := id.MembershipID + "\x00" + id.ActorMembership + "\x00" + id.JTI + "\x00" + id.TenantID + "\x00" + id.TenantSlug + "\x00" + id.IdentityID
	if id.IsAdmin {
		key += "\x00admin"
	}

	for _, c := range id.Caps {
		key += "\x00" + c
	}

	return key
}

// seatNow reads the membership behind a token.
// A missing seat, a retired seat, or a seat in another tenant holds nothing
// (403 seat_retired). A token that says administrator, while the seat is
// live and is not an administrator now, is out of date (401 token_out_of_date).
// A cluster seat is read the same way. An act_as token also reads the
// application's seat, its act_as right, and the key that minted it.
// A cluster token that names its issue is out of date when that key is
// gone, disabled, or no longer covers the token. An act_as token carries
// the target seat's caps, so the key's scopes are not compared to them.
// A deleted or disabled key still ends that token.
// With no identity store the caller is not refused. A failed lookup is a
// denial that carries the error, so the caller answers 500.
// A seat of a tenant is one read. An act_as token is four reads when its
// issue row is present: the two seats, the issue and the key. A cluster
// seat is three: the seat, the issue and the key. No jti means the key
// is not read. A missing issue row stops before the key list.
func (s *Server) seatNow(ctx context.Context, id auth.Identity) *denial {
	if s.identity == nil {
		return nil
	}

	key := seatMemoKeyOf(id)
	if memo, ok := ctx.Value(seatMemoKey{}).(*seatMemo); ok {
		memo.mu.Lock()
		defer memo.mu.Unlock()
		if memo.have && memo.key == key {
			return memo.d
		}

		d := s.seatNowOnce(ctx, id)
		memo.have = true
		memo.key = key
		memo.d = d
		return d
	}

	return s.seatNowOnce(ctx, id)
}

func (s *Server) seatNowOnce(ctx context.Context, id auth.Identity) *denial {
	m, err := s.identity.MembershipByID(ctx, id.MembershipID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return retiredSeat()
		}

		return &denial{err: err}
	}

	if m.RetiredAt != nil || m.TenantID != id.TenantID {
		return retiredSeat()
	}

	if id.IsAdmin && !m.IsAdmin {
		return tokenOutOfDate()
	}

	if id.ActorMembership != "" {
		app, d := s.applicationSeatNow(ctx, id.ActorMembership)
		if d != nil {
			return d
		}

		// The key belongs to the application, not to the target person.
		return s.clusterKeyNow(ctx, id, app.IdentityID)
	}

	if id.TenantSlug == postgres.ClusterTenantSlug {
		return s.clusterKeyNow(ctx, id, id.IdentityID)
	}

	return nil
}

// applicationSeatNow reads the application named by an act_as token.
// A missing or retired application seat holds nothing. A live seat that
// no longer holds act_as is out of date, so the client exchanges again.
// The membership is the application's, so the key check can list that
// identity's authenticators.
func (s *Server) applicationSeatNow(ctx context.Context, membershipID string) (postgres.Membership, *denial) {
	m, err := s.identity.MembershipByID(ctx, membershipID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return postgres.Membership{}, retiredSeat()
		}

		return postgres.Membership{}, &denial{err: err}
	}

	if m.RetiredAt != nil || m.TenantSlug != postgres.ClusterTenantSlug {
		return postgres.Membership{}, retiredSeat()
	}

	if !m.ActAs {
		return postgres.Membership{}, tokenOutOfDate()
	}

	return m, nil
}

// clusterKeyNow reads the key behind a token that names its issue.
// ownerID is the identity that holds the key: the cluster seat itself,
// or the application that minted an act_as token.
// A missing issue row does not refuse: the exchange still returns the token
// when the session log fails. An empty authenticator id means the key was
// removed. A disabled key is out of date.
// A cluster token carries the key's caps, so caps that no longer cover
// the token make it out of date. An act_as token carries the target
// seat's caps, which are not the key's scopes, so that comparison does
// not apply to it.
// A token with no jti does not name a key, so this check does not see it.
func (s *Server) clusterKeyNow(ctx context.Context, id auth.Identity, ownerID string) *denial {
	if id.JTI == "" {
		return nil
	}

	_, authenticatorID, found, err := s.identity.TokenCredential(ctx, id.JTI)
	if err != nil {
		return &denial{err: err}
	}

	if !found {
		return nil
	}

	if authenticatorID == "" {
		return tokenOutOfDate()
	}

	list, err := s.identity.ListAuthenticators(ctx, ownerID)
	if err != nil {
		return &denial{err: err}
	}

	for _, a := range list {
		if a.ID != authenticatorID {
			continue
		}

		if a.DisabledAt != nil {
			return tokenOutOfDate()
		}

		if id.ActorMembership == "" && !capsCover(a.Caps, id.Caps) {
			return tokenOutOfDate()
		}

		return nil
	}

	return tokenOutOfDate()
}

// capsCover answers whether have still grants every capability in need.
// On a cluster seat, manage covers the scope vocabulary (auth.Identity.Can).
func capsCover(have, need []string) bool {
	id := auth.Identity{Caps: have, TenantSlug: postgres.ClusterTenantSlug}
	for _, c := range need {
		if !id.Can(c) {
			return false
		}
	}

	return true
}

// answerSeat writes the seat denial. It answers true when the seat refuses.
func (s *Server) answerSeat(w http.ResponseWriter, r *http.Request) bool {
	id, ok := s.seatedCaller(r)
	if !ok {
		return false
	}

	return s.writeDenial(w, r, s.seatNow(r.Context(), id))
}

// holdSeat is the seat check for a door whose removal stays unnamed.
// wrote means 401 or 500 is already on w. closed means the seat is removed
// and w is untouched, so the caller writes its own 404.
func (s *Server) holdSeat(w http.ResponseWriter, r *http.Request) (wrote, closed bool) {
	id, ok := s.seatedCaller(r)
	if !ok {
		return false, false
	}

	d := s.seatNow(r.Context(), id)
	if d == nil {
		return false, false
	}

	if d.err != nil || d.status == http.StatusUnauthorized {
		s.writeDenial(w, r, d)
		return true, false
	}

	return false, true
}

func (s *Server) seatedCaller(r *http.Request) (auth.Identity, bool) {
	if s.identity == nil {
		return auth.Identity{}, false
	}

	return auth.IdentityFromClaims(s.bearerClaims(r))
}

// seatClosed reports that seatNow refuses. The caller writes its own
// status. A failed lookup is logged and closed.
func (s *Server) seatClosed(ctx context.Context, id auth.Identity) bool {
	d := s.seatNow(ctx, id)
	if d == nil {
		return false
	}

	if d.err != nil {
		s.log.Error("seat lookup failed", "membership", id.MembershipID, "error", d.err)
	}

	return true
}

func retiredSeat() *denial {
	return &denial{status: http.StatusForbidden, code: "seat_retired", msg: "this seat has been retired"}
}

func tokenOutOfDate() *denial {
	return &denial{status: http.StatusUnauthorized, code: "token_out_of_date", msg: "this token is out of date"}
}

// refuseInactiveSponsor writes inactiveSponsor's answer, for the exchange.
// answers true when it refused.
func (s *Server) refuseInactiveSponsor(w http.ResponseWriter, r *http.Request, membershipID string) bool {
	return s.writeDenial(w, r, s.inactiveSponsor(r.Context(), membershipID))
}

// inactiveSponsor is the sponsor-activity gate for one seat, run by the
// exchange (for a seat carrying sponsor_signin) and by sessionDenial (for a
// token carrying the claim). It refuses (403) when the seat is retired,
// when its sponsor seat is gone or retired, or when the sponsor has not
// signed in within its issuer's sponsor_max_idle (an issuer no longer
// trusted has no window: refused).
func (s *Server) inactiveSponsor(ctx context.Context, membershipID string) *denial {
	if s.sponsors == nil {
		return &denial{status: http.StatusForbidden, code: codeSponsorInactive, msg: "this directory cannot check this seat's sponsor"}
	}

	st, found, err := s.sponsors.SponsorStateOf(ctx, membershipID)
	if err != nil {
		return &denial{err: err}
	}

	if !found || !st.SeatLive {
		return retiredSeat()
	}

	if !st.Required {
		return nil
	}

	reason := s.sponsorInactiveReason(st)
	if reason == "" {
		return nil
	}

	s.log.Info("sponsored agent refused", "membership", membershipID, "reason", reason)
	return &denial{status: http.StatusForbidden, code: codeSponsorInactive, msg: reason}
}

// sponsorInactiveReason answers why a sponsored seat may not act now, or
// "" when its sponsor is live and signed in recently enough.
func (s *Server) sponsorInactiveReason(st postgres.SponsorState) string {
	if !st.SponsorLive {
		return "this agent's sponsor no longer holds a seat in the organization"
	}

	return s.signInReason("this agent", st.Issuer, st.LastSignIn)
}

// signInReason is the sign-in half of both sponsor gates: what (named in
// the answer) may act only while its sponsor signs in through a trusted
// issuer within that issuer's sponsor_max_idle. "" when it may.
func (s *Server) signInReason(what, issuer string, last *time.Time) string {
	window, ok := time.Duration(0), false
	if s.oidc != nil && issuer != "" {
		window, ok = s.oidc.SponsorMaxIdle(issuer)
	}

	if !ok {
		return what + "'s sponsor signs in through an identity provider this directory no longer trusts"
	}

	if last == nil || time.Since(*last) > window {
		return what + "'s sponsor has not signed in within " + window.String() + "; it works again once they sign in"
	}

	return ""
}

// recordSignIn stamps a sponsor's sign-in after an id_token exchange
// (best effort; nil store: nothing to record).
func (s *Server) recordSignIn(ctx context.Context, identityID string) {
	if s.sponsors == nil || identityID == "" {
		return
	}

	s.sponsors.RecordSignIn(ctx, identityID)
}

// recordAccountSignIn stamps the sign-in of the account behind a verified
// id_token on the account routes (best effort).
func (s *Server) recordAccountSignIn(ctx context.Context, claims auth.OIDCIdentity) {
	material := claims.AccountMaterial()
	if s.sponsors == nil || material == "" {
		return
	}

	s.sponsors.RecordAccountSignIn(ctx, material)
}

// credentialMintSponsor decides whether the caller may mint an api key or
// a public key (RFC-0034). sponsored=false, ok=true: an ordinary session,
// nothing about the mint changes. sponsored=true, ok=true: an id_token
// session through the door, so the mint must be sponsored by the caller's
// seat. ok=false: refused, the answer written (identity_provider_session).
func (s *Server) credentialMintSponsor(w http.ResponseWriter, r *http.Request, a actor) (sponsored, ok bool) {
	if a.Via == "" {
		return false, true
	}

	if a.Via != auth.ViaIDToken {
		refuseIdentityProviderSession(w, a)
		return false, false
	}

	allowed, err := s.selfServiceAccountSeat(r.Context(), a)
	if err != nil {
		s.writeInternal(w, r, err)
		return false, false
	}

	if !allowed {
		refuseIdentityProviderSession(w, a)
		return false, false
	}

	return true, true
}

// selfServiceAccountSeat is selfServiceAccountAdmin without the admin
// requirement: an account's own seat in a self-service tenant. Whether it
// may mint for ANOTHER seat is decided by selfOrAdmin (admin + manage)
// and refuseSponsoredCredentialTarget.
func (s *Server) selfServiceAccountSeat(ctx context.Context, a actor) (bool, error) {
	if s.sponsors == nil || s.oidc == nil || a.operator || !a.Account || a.MembershipID == "" {
		return false, nil
	}

	t, found, err := s.identity.TenantBySlug(ctx, a.tenant.Slug)
	if err != nil || !found {
		return false, err
	}

	return t.SelfService, nil
}

// refuseSponsoredCredentialTarget refuses (403) a sponsored credential for
// a seat the caller may not sponsor. The caller's own seat is always
// allowed; any other seat must pass refuseSponsoredTarget (a live,
// non-admin agent or service seat, new or already the caller's). answers
// true when it refused.
func (s *Server) refuseSponsoredCredentialTarget(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership) bool {
	if m.ID == a.MembershipID {
		return false
	}

	return s.refuseSponsoredTarget(w, r, a, m)
}

// mintSponsoredCredential writes a sponsored credential for m, sponsored
// by the caller's seat, expiring after expiresDays (0: the longest the
// issuer allows; sponsoredExpiry). Refusals are written to w; ok=false
// then.
func (s *Server) mintSponsoredCredential(w http.ResponseWriter, r *http.Request, a actor, m postgres.Membership, c postgres.SponsoredCredential, expiresDays int) (postgres.Authenticator, bool) {
	expires, ok := s.sponsoredExpiry(w, r, a, c.Kind, expiresDays)
	if !ok {
		return postgres.Authenticator{}, false
	}

	c.ExpiresAt = &expires
	c.IdentityID = m.IdentityID
	c.TenantID = a.tenant.ID
	c.SponsorID = a.MembershipID
	c.CreatedBy = a.createdBy()
	c.SponsorSeat = m.ID != a.MembershipID
	rec, err := s.sponsors.AddSponsoredAuthenticator(r.Context(), c)
	if errors.Is(err, postgres.ErrSponsorRefused) {
		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"this seat is retired or sponsored by another member")
		return postgres.Authenticator{}, false
	}

	if err != nil {
		s.writeStoreRefusal(w, r, err)
		return postgres.Authenticator{}, false
	}

	return rec, true
}

// refuseSponsoredCredential writes stoppedCredential's answer, for the
// exchange. answers true when it refused.
func (s *Server) refuseSponsoredCredential(w http.ResponseWriter, r *http.Request, sponsorSeat, tenantID string) bool {
	return s.writeDenial(w, r, s.stoppedCredential(r.Context(), sponsorSeat, tenantID))
}

// stoppedCredential is the sponsored-credential gate (RFC-0034), run by
// the exchange for a credential that names a sponsor seat and by
// sessionDenial for a token that carries one. It refuses when the sponsor
// seat is in another tenant than tenantID (401, as for any credential that
// does not prove this seat), and 403 sponsor_inactive when the seat is gone
// or retired, its identity holds no enabled provider binding, or its last
// sign-in is outside the issuer's sponsor_max_idle.
func (s *Server) stoppedCredential(ctx context.Context, sponsorSeat, tenantID string) *denial {
	if s.sponsors == nil {
		return &denial{status: http.StatusForbidden, code: codeSponsorInactive, msg: "this directory cannot check this credential's sponsor"}
	}

	st, found, err := s.sponsors.SponsorSeatStateOf(ctx, sponsorSeat)
	if err != nil {
		return &denial{err: err}
	}

	if found && st.TenantID != tenantID {
		return &denial{status: http.StatusUnauthorized, msg: "invalid credentials"}
	}

	reason := s.sponsoredCredentialReason(st, found)
	if reason == "" {
		return nil
	}

	s.log.Info("sponsored credential refused", "sponsor", sponsorSeat, "reason", reason)
	return &denial{status: http.StatusForbidden, code: codeSponsorInactive, msg: reason}
}

// sponsoredCredentialReason answers why a sponsored credential may not act
// now, or "" when its sponsor seat is live and signing in.
func (s *Server) sponsoredCredentialReason(st postgres.SponsorSeat, found bool) string {
	if !found || !st.Live {
		return "this credential's sponsor no longer holds a seat in the organization"
	}

	if st.Issuer == "" {
		return "this credential's sponsor no longer signs in through an identity provider"
	}

	return s.signInReason("this credential", st.Issuer, st.LastSignIn)
}

// orEmpty reads an optional id ("" for nil).
func orEmpty(p *string) string {
	if p == nil {
		return ""
	}

	return *p
}

// codeSponsoredExpiry is the 400 a sponsored mint gets for an expiry past
// its cap. Clients branch on it, so it must stay stable.
const codeSponsoredExpiry = "sponsored_expiry_too_long"

// sponsoredExpiry answers when a sponsored credential of kind, asked for
// with expiresDays, expires: now plus expiresDays, or plus the caller's
// issuer's cap when expiresDays is 0. A negative value or one past the
// cap is refused (400) with the cap named; a caller with no enabled
// binding of a trusted issuer is refused (403). Refusals are written to
// w; ok=false then.
func (s *Server) sponsoredExpiry(w http.ResponseWriter, r *http.Request, a actor, kind string, expiresDays int) (time.Time, bool) {
	limit, ok := s.sponsoredMaxAge(w, r, a, kind)
	if !ok {
		return time.Time{}, false
	}

	if expiresDays < 0 {
		writeErrorCode(w, http.StatusBadRequest, codeSponsoredExpiry, "expires_days must be 0 (the longest allowed) or more")
		return time.Time{}, false
	}

	if expiresDays == 0 {
		return time.Now().Add(limit), true
	}

	asked := time.Duration(expiresDays) * 24 * time.Hour
	if asked > limit {
		writeErrorCode(w, http.StatusBadRequest, codeSponsoredExpiry,
			"a "+kindWord(kind)+" minted from an identity provider sign-in expires within "+ageWords(limit)+
				" at most; ask for that or less, or leave expires_days out to get it")
		return time.Time{}, false
	}

	return time.Now().Add(asked), true
}

// sponsoredMaxAge answers the caller's issuer's cap for kind. Refusals
// are written to w; ok=false then.
func (s *Server) sponsoredMaxAge(w http.ResponseWriter, r *http.Request, a actor, kind string) (time.Duration, bool) {
	st, found, err := s.sponsors.SponsorSeatStateOf(r.Context(), a.MembershipID)
	if err != nil {
		s.writeInternal(w, r, err)
		return 0, false
	}

	ages, trusted := auth.SponsoredKeyMaxAge{}, false
	if found && st.Issuer != "" && s.oidc != nil {
		ages, trusted = s.oidc.SponsoredKeyMaxAges(st.Issuer)
	}

	if !trusted {
		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"this session's identity provider binding is disabled or no longer trusted, so it mints no credential")
		return 0, false
	}

	if kind == KindAPIKey {
		return ages.APIKey, true
	}

	return ages.PublicKey, true
}

// kindWord names a credential kind in a sentence.
func kindWord(kind string) string {
	if kind == KindAPIKey {
		return "API key"
	}

	return "public key"
}

// ageWords says a cap in days when it is whole days ("90 days"), as a
// duration otherwise.
func ageWords(d time.Duration) string {
	day := 24 * time.Hour
	if d%day != 0 {
		return d.String()
	}

	n := int(d / day)
	if n == 1 {
		return "1 day"
	}

	return strconv.Itoa(n) + " days"
}

// sponsoredTTL narrows an acting token's lifetime so it never outlives
// the sponsored credential it came from. ok=false: the credential has
// already expired.
func sponsoredTTL(ttl time.Duration, expires *time.Time) (time.Duration, bool) {
	if expires == nil {
		return ttl, true
	}

	left := time.Until(*expires).Truncate(time.Second)
	if left < time.Second {
		return 0, false
	}

	return min(ttl, left), true
}

// endedCredential refuses (403 credential_ended) a token minted from a
// sponsored credential that has since been revoked or passed its hard
// expiry (RFC-0034). Only sessionDenial runs it: the exchange finds an
// ended credential in its own lookup.
func (s *Server) endedCredential(ctx context.Context, credentialID string) *denial {
	if s.sponsors == nil {
		return &denial{status: http.StatusForbidden, code: "credential_ended", msg: "this directory cannot check this session's credential"}
	}

	live, err := s.sponsors.SponsoredCredentialLive(ctx, credentialID)
	if err != nil {
		return &denial{err: err}
	}

	if live {
		return nil
	}

	return &denial{status: http.StatusForbidden, code: "credential_ended",
		msg: "the credential this session came from has expired or was revoked; sign in again"}
}
