// idtoken.go is the id_token branch of POST /auth/token. The directory
// issues no id_tokens: an external OpenID Connect provider already did,
// and the directory only validates one (auth.OIDC, configured from the
// AUTH_OIDC_CONFIG file) and maps its claims to tenants, one seat per
// tenant, and caps (auth/oidcconfig.go). There is no enrollment step: a
// caller the provider vouches for, in a tenant the issuer may name, has a
// seat.
//
// The exchange, in order:
//
//  1. Verify the token and map its claims. Every refusal is the same 401;
//     the reason is in the log.
//  2. Choose the tenant: the request's "tenant", which must be one the
//     token's mapping produced, or the only one. Several and no choice is
//     the ordinary 400 "choose a tenant", listing the token's tenants.
//  3. Look up the jwt_claims bindings for that seat whose material (a
//     sorted-key JSON object of {"iss","tenant","seat", extra claims})
//     the token's claims include. The binding that pins the most claims
//     wins; two winners with as many claims each is a tie and refuses,
//     because the directory cannot tell which identity was meant.
//  4. No binding: seat on first sight, only in a tenant that already
//     exists (tenants are never created here; _cluster is never produced).
//     One transaction creates a person identity, a binding with the
//     default {iss, tenant, seat} material, and a non-admin membership.
//     The username is <tenant>.<seat> when that is unambiguous, otherwise
//     (and when another identity holds that name) the same with a hash of
//     the binding appended, then a few random suffixes (so squatting the
//     two predictable names cannot deny a first login); a name never names
//     two bindings, and no "-2" is ever invented. A concurrent exchange for the same caller
//     loses on the unique (kind, material) index and re-reads the
//     winner's binding.
//  5. A disabled binding or a retired membership (a removal, below) is
//     re-activated: the same identity, the same membership.
//  6. Caps are the token's caps for that tenant, narrowed by the binding's
//     own (a seat on first sight binds every cap, so the token decides;
//     an operator's binding may narrow). manage comes only from the
//     issuer's caps rule.
//
// From there the exchange continues as for every other authenticator kind
// (handleToken): membership pick, the HARD BOUND (the picked seat's
// tenant must be one the token's mapping produced), the
// F2/R2 seat gate, mint, session log.
//
// Who decides:
//
//   - The identity provider decides who has a seat. Removing such a
//     member, or its binding, is a DISABLE that the next valid token undoes
//     (postgres/jwtclaims.go), so a returning user gets the same identity.
//     Activation is the provider's: with an issuer's "scopes" rule
//     ("statefs:{tenant}:{seat}:active") a tenant has a seat only while the
//     provider issues that scope, so the provider turns a seat off by no
//     longer issuing it.
//   - "If the IdP doesn't issue a token, a seat and its namespaces cannot
//     continue to be accessed." So: an acting token minted from an id_token
//     expires no later than the id_token's exp (ActingTokenTTL or less); a
//     data-plane ticket never outlives the acting token it was minted with
//     (handleTicket); there is no renewal from an acting token and no
//     act_as from an id_token; and an identity whose only authenticators
//     are jwt_claims bindings may hold no durable credential (api key,
//     public key, enrollment token, password: refuseDurableCredential).
//     Such a session mints none for anybody else either
//     (refuseIdentityProviderSession), except sponsored agents in a
//     self-service tenant, which stop when their sponsor stops signing in
//     (sponsors.go, RFC-0031 phase 2), and sponsored credentials: an api
//     key or a public key for the session's own seat or for an agent it
//     sponsors, which stops when its minting seat stops signing in
//     (sponsors.go, RFC-0034).
//     Worst case, access after the provider stops issuing is the remaining
//     lifetime of the last id_token plus at most one ticket TTL — and in
//     practice less, since the ticket is capped by the acting token, which
//     is capped by the id_token.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// jwtSeatCaps is what a seat on first sight's binding is bound with:
// every cap, because the binding is no ceiling of its own — the token's
// caps decide (and manage reaches a token only from the issuer's caps
// rule, never a default).
var jwtSeatCaps = auth.AllCaps

// jwtSeatHashLen is how many hex characters of the binding's hash (or of
// randomness) a disambiguated username carries; jwtSeatRandomNames is how
// many random names follow the two derived ones.
const (
	jwtSeatHashLen     = 12
	jwtSeatRandomNames = 3
)

// WithOIDC trusts id_tokens from the issuers v was built for. nil (the
// default) leaves /auth/token refusing every id_token.
func (s *Server) WithOIDC(v *auth.OIDC) *Server {
	s.oidc = v
	return s
}

// idTokenMatch is what a presented id_token resolved to: the binding (and
// through it the identity, caps and mint tenant), the seat it acts in,
// every tenant the token proves (the hard bound), and the token's exp.
type idTokenMatch struct {
	postgres.JWTBinding
	seat    auth.OIDCSeat
	tenants []string
	ttl     time.Duration // the acting token's lifetime: never past the id_token's exp
	account bool          // the seat came through the ACCOUNT path (RFC-0031), not a mapping
}

// bindingOutcome is how a token's candidate materials matched.
type bindingOutcome int

const (
	bindingNone bindingOutcome = iota
	bindingOne
	bindingTie
)

// errChooseTenant: the token proves several tenants and the request named
// none (the caller answers the ordinary "choose a tenant").
type errChooseTenant struct{ tenants []string }

func (e errChooseTenant) Error() string { return "choose a tenant" }

// resolveIDToken validates an id_token and answers the binding it proves
// in the requested tenant, seating the caller on first sight. ok=false is
// a refusal (the caller writes the uniform 401) unless err is an
// errChooseTenant; any other err is a store failure.
func (s *Server) resolveIDToken(ctx context.Context, raw, requested string) (idTokenMatch, bool, error) {
	if s.oidc == nil {
		s.log.Warn("id_token refused: no trusted issuer configured (AUTH_OIDC_CONFIG)")
		return idTokenMatch{}, false, nil
	}

	// VerifyAccount, not Verify: an issuer that keys accounts lets an
	// account's token through even when the mapping seats it nowhere, so
	// an existing account keeps working after sign-up closes. For every other issuer it is Verify.
	claims, err := s.oidc.VerifyAccount(ctx, raw)
	if err != nil {
		return idTokenMatch{}, false, nil // the reason is already logged
	}

	// A token past its exp but inside the validator's leeway has nothing
	// left to mint from, so it is refused before any store call: it seats
	// nobody and re-activates nothing.
	ttl, ok := idTokenTTL(claims.Expiry)
	if !ok {
		s.log.Warn("id_token refused: no lifetime left to mint from (past exp, inside the leeway)", "iss", claims.Issuer)
		return idTokenMatch{}, false, nil
	}

	// An issuer that keys accounts (RFC-0031): the account's own seats
	// join the mapped ones as candidates. An issuer that keys none:
	// exactly as before.
	if claims.AccountMaterial() != "" {
		return s.resolveOpenIDToken(ctx, claims, requested, ttl)
	}

	seat, err := s.chooseSeat(claims, requested)
	if err != nil || seat.Tenant == "" {
		return idTokenMatch{}, false, err
	}

	return s.resolveMappedSeat(ctx, claims, seat, ttl)
}

// resolveMappedSeat is the exchange for a seat the token's mapping
// produced: its binding (seating on first sight), activation, caps.
func (s *Server) resolveMappedSeat(ctx context.Context, claims auth.OIDCIdentity, seat auth.OIDCSeat, ttl time.Duration) (idTokenMatch, bool, error) {
	b, ok, err := s.bindingForSeat(ctx, claims, seat)
	if err != nil || !ok {
		return idTokenMatch{}, false, err
	}

	ok, err = s.activateSeat(ctx, b, seat)
	if err != nil || !ok {
		return idTokenMatch{}, false, err
	}

	caps := narrowJWTCaps(seat.Caps, b.Caps)
	if len(caps) == 0 {
		s.log.Warn("id_token refused: the token's caps and the binding's share none", "iss", claims.Issuer, "tenant", seat.Tenant, "seat", seat.Seat)
		return idTokenMatch{}, false, nil
	}

	b.Caps = caps
	s.identity.TouchAuthenticator(ctx, b.AuthenticatorID)
	return idTokenMatch{JWTBinding: b, seat: seat, tenants: claims.Tenants(), ttl: ttl}, true, nil
}

// resolveOpenIDToken is the exchange for an issuer that keys accounts. The candidates
// are the tenants the mapping produced plus the account's own live seats
// (accountSeats: never _cluster, never an application's tenant). One and
// none asked: that one; several and none asked: errChooseTenant listing
// them all; none at all: errNoSeat. A mapped tenant goes through the
// mapped path unchanged; an account seat acts as the account identity,
// with the seat's caps (accountSeatCaps), the hard bound being that one
// tenant.
func (s *Server) resolveOpenIDToken(ctx context.Context, claims auth.OIDCIdentity, requested string, ttl time.Duration) (idTokenMatch, bool, error) {
	b, seats, hasAccount, err := s.accountSeats(ctx, claims)
	if err != nil {
		return idTokenMatch{}, false, err
	}

	// Every exchange is a sign-in: refresh the account's display facts.
	if hasAccount {
		s.recordAccountProfile(ctx, b.Identity.ID, claims)
	}

	candidates := claims.Tenants()
	accountSeat := map[string]postgres.Membership{}
	for _, m := range seats {
		if _, mapped := claims.SeatIn(m.TenantSlug); mapped {
			continue
		}

		accountSeat[m.TenantSlug] = m
		candidates = append(candidates, m.TenantSlug)
	}

	// No seat at all. Open sign-up says so (the caller has an account
	// route to go to); invite-only sign-up tells a person with no account
	// to redeem an invitation; otherwise (closed, or an existing account
	// under invite, as under closed) the uniform refusal, so a stranger
	// and a seatless account read the same.
	if len(candidates) == 0 && claims.Signup == auth.SignupOpen {
		return idTokenMatch{}, false, errNoSeat
	}

	if len(candidates) == 0 && claims.Signup == auth.SignupInvite && !hasAccount {
		return idTokenMatch{}, false, errSignupByInvitation
	}

	if len(candidates) == 0 {
		s.log.Warn("id_token refused: sign-up is closed and the token holds no seat", "iss", claims.Issuer)
		return idTokenMatch{}, false, nil
	}

	if requested == "" && len(candidates) > 1 {
		sort.Strings(candidates)
		return idTokenMatch{}, false, errChooseTenant{tenants: candidates}
	}

	if requested == "" {
		requested = candidates[0]
	}

	if seat, mapped := claims.SeatIn(requested); mapped {
		return s.resolveMappedSeat(ctx, claims, seat, ttl)
	}

	m, ok := accountSeat[requested]
	if !ok || !hasAccount {
		s.log.Warn("id_token refused: neither the mapping nor the account holds a seat in the requested tenant",
			"iss", claims.Issuer, "requested", requested)
		return idTokenMatch{}, false, nil
	}

	b.Caps = accountSeatCaps(m)
	s.identity.TouchAuthenticator(ctx, b.AuthenticatorID)
	seat := auth.OIDCSeat{Tenant: requested, Seat: claims.Account, Caps: b.Caps}
	return idTokenMatch{JWTBinding: b, seat: seat, tenants: []string{requested}, ttl: ttl, account: true}, true, nil
}

// chooseSeat picks the seat the exchange acts in. A tenant the token's
// mapping did not produce is refused (the hard bound, before anything is
// looked up); several and none asked is errChooseTenant.
func (s *Server) chooseSeat(claims auth.OIDCIdentity, requested string) (auth.OIDCSeat, error) {
	if requested != "" {
		seat, ok := claims.SeatIn(requested)
		if !ok {
			s.log.Warn("id_token refused: the token's mapping produced no seat in the requested tenant",
				"iss", claims.Issuer, "requested", requested, "tenants", strings.Join(claims.Tenants(), ","))
		}

		return seat, nil
	}

	if len(claims.Seats) == 1 {
		return claims.Seats[0], nil
	}

	return auth.OIDCSeat{}, errChooseTenant{tenants: claims.Tenants()}
}

// bindingForSeat finds the seat's binding, seating the caller on first
// sight when there is none.
func (s *Server) bindingForSeat(ctx context.Context, claims auth.OIDCIdentity, seat auth.OIDCSeat) (postgres.JWTBinding, bool, error) {
	b, outcome, err := s.jwtBindingFor(ctx, claims, seat)
	if err != nil {
		return postgres.JWTBinding{}, false, err
	}

	if outcome == bindingNone {
		seated, err := s.seatOnFirstSight(ctx, claims, seat)
		if err != nil || !seated {
			return postgres.JWTBinding{}, false, err
		}

		if b, outcome, err = s.jwtBindingFor(ctx, claims, seat); err != nil {
			return postgres.JWTBinding{}, false, err
		}
	}

	if outcome == bindingTie {
		s.log.Warn("id_token refused: two bindings match with as many claims each",
			"iss", claims.Issuer, "tenant", seat.Tenant, "seat", seat.Seat)
		return postgres.JWTBinding{}, false, nil
	}

	if outcome != bindingOne {
		s.log.Warn("id_token refused: no binding after seating", "iss", claims.Issuer, "tenant", seat.Tenant, "seat", seat.Seat)
		return postgres.JWTBinding{}, false, nil
	}

	return b, true, nil
}

// activateSeat makes sure the binding's identity holds a live seat in the
// tenant, undoing a disable (a removed member or binding) in place. A
// binding whose identity has no membership there at all is refused: the
// directory never seats an operator-made binding's identity by itself.
func (s *Server) activateSeat(ctx context.Context, b postgres.JWTBinding, seat auth.OIDCSeat) (bool, error) {
	tenant, found, err := s.identity.TenantBySlug(ctx, seat.Tenant)
	if err != nil {
		return false, err
	}

	if !found {
		s.log.Warn("id_token refused: no tenant matches the token's tenant", "tenant", seat.Tenant, "seat", seat.Seat)
		return false, nil
	}

	// A self-service tenant (RFC-0031) is its creating account's: no
	// provider mapping re-activates a seat there.
	if tenant.SelfService {
		s.log.Warn("id_token refused: a provider mapping never seats into a self-service tenant", "tenant", seat.Tenant, "seat", seat.Seat)
		return false, nil
	}

	m, seated, err := s.identity.MembershipOf(ctx, b.Identity.ID, tenant.ID)
	if err != nil {
		return false, err
	}

	if !seated {
		s.log.Warn("id_token refused: the binding's identity has no seat in the tenant",
			"tenant", seat.Tenant, "seat", seat.Seat, "username", b.Identity.Username)
		return false, nil
	}

	if !b.Disabled && m.RetiredAt == nil {
		return true, nil
	}

	if _, err := s.identity.ActivateJWTSeat(ctx, b.AuthenticatorID, b.Identity.ID, tenant.ID); err != nil {
		return false, err
	}

	s.log.Info("id_token re-activated a disabled seat", "tenant", seat.Tenant, "seat", seat.Seat, "username", b.Identity.Username)
	return true, nil
}

// jwtBindingFor reads every binding among the seat's candidate materials
// and picks the most specific.
func (s *Server) jwtBindingFor(ctx context.Context, claims auth.OIDCIdentity, seat auth.OIDCSeat) (postgres.JWTBinding, bindingOutcome, error) {
	candidates := claims.Bindings(seat)
	sizes := make(map[string]int, len(candidates))
	materials := make([]string, 0, len(candidates))
	for _, c := range candidates {
		sizes[c.Material] = c.Size
		materials = append(materials, c.Material)
	}

	found, err := s.identity.JWTBindingsByMaterial(ctx, materials)
	if err != nil {
		return postgres.JWTBinding{}, bindingNone, err
	}

	b, outcome := pickJWTBinding(found, sizes)
	return b, outcome, nil
}

// pickJWTBinding answers the binding whose material pins the most claims.
// Two at that size is a tie; a material not among sizes (which the store
// never answers) counts as no match.
func pickJWTBinding(found []postgres.JWTBinding, sizes map[string]int) (postgres.JWTBinding, bindingOutcome) {
	best := 0
	tie := false
	var winner postgres.JWTBinding
	for _, b := range found {
		n := sizes[b.Material]
		if n == 0 || n < best {
			continue
		}

		if n == best {
			tie = true
			continue
		}

		best, winner, tie = n, b, false
	}

	if best == 0 {
		return postgres.JWTBinding{}, bindingNone
	}

	if tie {
		return postgres.JWTBinding{}, bindingTie
	}

	return winner, bindingOne
}

// seatOnFirstSight creates the caller's seat when its tenant exists.
// seated=true means a binding for the default material now exists (this
// exchange made it, or a concurrent one did). Every failure a valid token
// can reach here (the cluster tenant, an unknown tenant, no free
// username, a store refusal of the values) is a refusal, logged — never a
// 500 the caller could tell apart from a bad token.
func (s *Server) seatOnFirstSight(ctx context.Context, claims auth.OIDCIdentity, seat auth.OIDCSeat) (bool, error) {
	if seat.Tenant == postgres.ClusterTenantSlug {
		s.log.Warn("id_token refused: the cluster tenant is never seated from an id_token", "iss", claims.Issuer, "seat", seat.Seat)
		return false, nil
	}

	tenant, found, err := s.identity.TenantBySlug(ctx, seat.Tenant)
	if err != nil {
		return false, err
	}

	if !found {
		s.log.Warn("id_token refused: no tenant matches the token's tenant", "iss", claims.Issuer, "seat", seat.Seat, "tenant", seat.Tenant)
		return false, nil
	}

	// A self-service tenant (RFC-0031) is its creating account's: an
	// issuer whose allowlist names its slug never seats anyone there, so
	// a stranger who created a tenant under an allowlisted slug before
	// the operator did gains nobody.
	if tenant.SelfService {
		s.log.Warn("id_token refused: a provider mapping never seats into a self-service tenant", "iss", claims.Issuer, "seat", seat.Seat, "tenant", seat.Tenant)
		return false, nil
	}

	material := claims.DefaultBinding(seat)
	usernames := jwtSeatUsernames(seat.Tenant, seat.Seat, material)
	if len(usernames) == 0 {
		s.log.Warn("id_token refused: no usable username", "iss", claims.Issuer, "seat", seat.Seat, "tenant", seat.Tenant)
		return false, nil
	}

	// Both derived names can be squatted by anyone who can create an
	// identity, so a few random names follow them before the exchange
	// gives up (second security review, item 5).
	usernames = append(usernames, randomSeatUsernames(seat.Tenant, seat.Seat, jwtSeatRandomNames)...)

	err = s.identity.CreateJWTSeat(ctx, tenant.ID, usernames, material, "oidc "+claims.Issuer, jwtSeatCaps)
	if errors.Is(err, postgres.ErrConflict) {
		s.log.Info("id_token seat already created by a concurrent exchange", "iss", claims.Issuer, "seat", seat.Seat, "tenant", seat.Tenant)
		return true, nil
	}

	if err != nil {
		s.log.Error("id_token refused: seat on first sight failed", "iss", claims.Issuer, "seat", seat.Seat, "tenant", seat.Tenant, "error", err)
		return false, nil
	}

	s.log.Info("seated on first sight from an id_token", "iss", claims.Issuer, "seat", seat.Seat, "tenant", seat.Tenant)
	return true, nil
}

// jwtSeatUsernames answers the usernames a seat on first sight may take,
// in order (finding 6 of the security review: a derived name must never
// be ambiguous):
//
//   - <tenant>.<seat>, only when it can name nothing else: the tenant
//     holds no '.' (so the first '.' splits it), the seat needed no
//     sanitising (lower case [a-z0-9_.@-] already), the whole fits the
//     derivedUsernameLen, and the seat does not itself end like a hash
//     suffix;
//   - <tenant>.<sanitised seat, truncated>-<12 hex of SHA-256(material)>,
//     which is distinct per binding. It is the only candidate when the
//     plain name is ambiguous, and the fallback when another identity
//     already holds the plain one.
//
// Both taken is a refusal (postgres.ErrNoFreeUsername), never a "-2".
func jwtSeatUsernames(tenant, seat, material string) []string {
	sanitised := sanitiseUsername(seat)
	plain := tenant + "." + sanitised
	sum := sha256.Sum256([]byte(material))
	suffix := "-" + hex.EncodeToString(sum[:])[:jwtSeatHashLen]
	base := suffixedBase(tenant, seat)

	var out []string
	clean := !strings.Contains(tenant, ".") && sanitised == seat && len(plain) <= derivedUsernameLen && !looksHashed(seat)
	if clean && usernameRe.MatchString(plain) {
		out = append(out, plain)
	}

	if hashed := base + suffix; usernameRe.MatchString(hashed) {
		out = append(out, hashed)
	}

	return out
}

// randomSeatUsernames answers n names that keep hashed's base and replace
// its suffix with random hex (crypto/rand): names nobody can predict, so
// nobody can squat them ahead of a first login.
func randomSeatUsernames(tenant, seat string, n int) []string {
	base := suffixedBase(tenant, seat)
	out := make([]string, 0, n)
	for range n {
		b := make([]byte, jwtSeatHashLen/2)
		if _, err := rand.Read(b); err != nil {
			return out
		}

		if name := base + "-" + hex.EncodeToString(b); usernameRe.MatchString(name) {
			out = append(out, name)
		}
	}

	return out
}

// suffixedBase is <tenant>.<sanitised seat>, cut so that a "-" and
// jwtSeatHashLen hex characters still fit derivedUsernameLen.
func suffixedBase(tenant, seat string) string {
	base := tenant + "." + sanitiseUsername(seat)
	if limit := derivedUsernameLen - jwtSeatHashLen - 1; len(base) > limit {
		base = base[:limit]
	}

	return base
}

// sanitiseUsername lowers s and replaces every character outside the
// username alphabet with '-'.
func sanitiseUsername(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if allowedUsernameRune(r) {
			b.WriteRune(r)
			continue
		}

		b.WriteByte('-')
	}

	return b.String()
}

// looksHashed: the seat ends the way a disambiguated username does
// ("-" and jwtSeatHashLen lower-case hex), so its plain name could be
// mistaken for another binding's.
func looksHashed(seat string) bool {
	if len(seat) <= jwtSeatHashLen || seat[len(seat)-jwtSeatHashLen-1] != '-' {
		return false
	}

	for _, r := range seat[len(seat)-jwtSeatHashLen:] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}

	return true
}

func allowedUsernameRune(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '@' || r == '-'
}

// narrowJWTCaps is the token's caps for the seat that the binding also
// holds, in the token's order.
func narrowJWTCaps(token, binding []string) []string {
	held := map[string]bool{}
	for _, c := range binding {
		held[c] = true
	}

	var out []string
	for _, c := range token {
		if held[c] {
			out = append(out, c)
		}
	}

	return out
}

// idTokenTTL is the acting token's lifetime: ActingTokenTTL, or less when
// the id_token expires sooner (no leeway added). ok=false: nothing left.
func idTokenTTL(expiry time.Time) (time.Duration, bool) {
	left := time.Until(expiry).Truncate(time.Second)
	if left < time.Second {
		return 0, false
	}

	return min(ActingTokenTTL, left), true
}

// withinTokenTenants is the hard bound: the picked seat's tenant must be
// one the id_token's mapping produced.
func withinTokenTenants(tenants []string, slug string) bool {
	for _, t := range tenants {
		if t == slug {
			return true
		}
	}

	return false
}

// refuseIdentityProviderSession refuses (403) every durable-credential
// mint — an api key, a public key, an enrollment token, an invitation, a
// password, a member created with a password — when the CALLER's acting
// token came from an id_token, whoever the target is. Otherwise a seat
// the provider vouches for (an admin, say) could hand a service or a new
// member a credential that keeps its tenant's namespaces reachable after
// the provider stops issuing tokens (second security review, item 1).
// One exception (RFC-0031 phase 2, sponsors.go): an account's admin in a
// self-service tenant may mint agent enrollment (an enrollment token or an
// agent invitation, PKI only), sponsored and bound to the sponsor's own
// sign-ins, through agentMintSponsor, which calls this for every other
// session. A second (RFC-0034): sponsored credentials, through
// credentialMintSponsor. A session minted FROM a sponsored credential
// (auth.ViaSponsored) is refused here too, so a sponsored key never mints
// a credential that would outlive its sponsor. answers true when it
// refused.
func refuseIdentityProviderSession(w http.ResponseWriter, a actor) bool {
	if a.Via == "" {
		return false
	}

	if a.Via == auth.ViaSponsored {
		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"this session comes from a credential an identity provider session minted, so it mints no credential "+
				"(api key, public key, enrollment token, invitation or password) for anybody")
		return true
	}

	writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
		"this session comes from an identity provider token, so it mints no durable credential "+
			"(api key, public key, enrollment token, invitation or password) for anybody; "+
			"mint service credentials from a password or operator session")
	return true
}

// refuseDurableCredential refuses (403) a durable credential — an api
// key, a public key, an enrollment token or a password — for an identity
// whose only authenticators are jwt_claims bindings: it must stop
// working when its identity provider stops issuing tokens, and a durable
// credential would outlive that. answers true when it refused.
func (s *Server) refuseDurableCredential(w http.ResponseWriter, r *http.Request, identityID string) bool {
	creds, err := s.identity.ListAuthenticators(r.Context(), identityID)
	if err != nil {
		s.writeInternal(w, r, err)
		return true
	}

	if !onlyJWTClaims(creds) {
		return false
	}

	writeErrorCode(w, http.StatusForbidden, "identity_provider_only",
		"this identity signs in only through its identity provider, so it may hold no durable credential "+
			"(api key, public key, enrollment token or password): its access ends when the provider stops issuing its tokens")
	return true
}

// onlyJWTClaims: at least one authenticator, and every one a jwt_claims
// binding (disabled ones included) or a sponsored credential (RFC-0034).
// A sponsored credential stops with its sponsor's provider sign-ins, so
// holding one leaves the identity provider-bound: it never opens the door
// to a durable credential from another session.
func onlyJWTClaims(creds []postgres.Authenticator) bool {
	if len(creds) == 0 {
		return false
	}

	for _, c := range creds {
		if c.Kind != KindJWTClaims && c.SponsorID == nil {
			return false
		}
	}

	return true
}

// heldThroughIdentityProvider answers whether the member's identity holds
// a jwt_claims binding minted through this tenant — a seat the identity
// provider decides, whose removal is a disable (removeOrdinaryMember).
func (s *Server) heldThroughIdentityProvider(ctx context.Context, m postgres.Membership) (bool, error) {
	creds, err := s.identity.ListAuthenticators(ctx, m.IdentityID)
	if err != nil {
		return false, err
	}

	for _, c := range creds {
		if c.Kind == KindJWTClaims && c.MintedInTenantID != nil && *c.MintedInTenantID == m.TenantID {
			return true, nil
		}
	}

	return false, nil
}
