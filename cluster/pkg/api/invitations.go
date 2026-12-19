// invitations.go — enrollment bound to a POLICY instead of a member
// (RFC-0011 amendment §12.5, 2026-09-07).
//
// The member-bound `en_` token in identity.go answers "this named member
// wants to register a key". An `in_` INVITATION answers a different
// question: an agent session that does not exist yet needs to become a
// principal of its own, with no admin present to name it. So the admin
// binds a policy once — kind, a capability ceiling, a name prefix, how
// many redemptions, how long, whether the identities lapse, who sponsors
// them — and every redemption creates the IDENTITY, the MEMBERSHIP and
// the AUTHENTICATOR in one transaction.
//
// Three rules keep this from being an escalation:
//
//  1. Minting is admin ∧ manage, and the caps bound to the invitation are
//     ⊆ the minter's own (withinCaps) — exactly the enrollment-token bound.
//  2. Redemption may only NARROW those caps (narrowCaps), never widen.
//     The seat it creates is a plain member seat in the minting tenant.
//  3. A reusable token that anyone who saw it could redeem needs the key
//     to speak for itself: `proof` is a signature over
//     SHA-256(token) ‖ public key, verified BEFORE anything is created.
package api

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/identityfile"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// invitationPrefix tells the two token kinds apart at /auth/enroll: the
// server never guesses, it reads the prefix.
const invitationPrefix = "in_"

// Invitation bounds (handoff §1). A single-use invitation is a one-shot
// hand-off and expires like an enrollment token; a reusable one is what a
// host keeps in its config, so it may live a month — never longer.
const (
	invitationTTL         = 15 * time.Minute
	reusableInvitationTTL = 30 * 24 * time.Hour
	maxInvitationTTL      = 30 * 24 * time.Hour
	defaultIdleWindow     = 24 * time.Hour
	maxLabels             = 16
	maxLabelLen           = 64
)

// namePrefixRe bounds the prefix so that <prefix>-<fingerprint> is always
// a legal username (usernameRe).
var namePrefixRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)

// codePassphraseRequired is the machine-readable 401 a host gets when it
// presents a protected token with no passphrase. It is how the CLI learns
// to prompt, so it must stay stable.
const codePassphraseRequired = "passphrase_required"

// unprotectedAdvice is the one-line nudge on a token minted without a
// passphrase (optional, but recommended). It rides in
// the mint response beside the URL — a note, never an error.
const unprotectedAdvice = "no passphrase: this URL is the whole credential, so anyone who sees it can redeem it. " +
	"Mint with generate_passphrase to add a second secret sent by another channel."

// writeErrorCode answers a refusal a client can branch on without reading
// prose.
func writeErrorCode(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]string{"error": msg, "code": code})
}

// resolvePassphrase answers the phrase to SHOW the admin (empty unless the
// server generated one — a typed phrase is never echoed back) and the
// verifier to store. Both mint routes call it the same way. Refusals are
// written to w.
//
// A passphrase is optional everywhere and always has been: minting without
// one keeps working exactly as before, and gets a nudge, not an error.
func resolvePassphrase(w http.ResponseWriter, typed string, generate bool) (shown, hash string, ok bool) {
	if typed != "" && generate {
		writeError(w, http.StatusBadRequest, "give a passphrase or ask for a generated one, not both")
		return "", "", false
	}

	phrase := typed
	if generate {
		var err error
		if phrase, err = auth.GeneratePassphrase(); err != nil {
			writeError(w, http.StatusInternalServerError, "passphrase generation failed")
			return "", "", false
		}

		shown = phrase
	}

	if len(phrase) > auth.MaxPassphraseLen {
		writeError(w, http.StatusBadRequest, "passphrase is too long")
		return "", "", false
	}

	hash, err := auth.HashPassphrase(phrase)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "passphrase hashing failed")
		return "", "", false
	}

	return shown, hash, true
}

// protectedURL appends the non-secret `?p=1` hint so a host knows to ask
// for a passphrase before its first round trip. The hint says only THAT a
// passphrase exists, never anything about it, and the token itself stays
// in the fragment where no proxy or access log sees it.
func protectedURL(base string, protected bool) string {
	if !protected {
		return base + "/enroll#"
	}

	return base + "/enroll?p=1#"
}

// mintAdvice is the nudge (or its absence) carried beside a minted URL.
func mintAdvice(protected bool) string {
	if protected {
		return ""
	}

	return unprotectedAdvice
}

// handleInvitations: GET (list) / POST (mint) — /api/v1/tenant/invitations.
// Admin seat with `manage`, like every other minting route.
func (s *Server) handleInvitations(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActor(w, r, true)
	if !ok {
		return
	}

	if r.Method == http.MethodGet {
		list, err := s.identity.ListInvitations(r.Context(), a.tenant.ID)
		if err != nil {
			s.writeInternal(w, r, err)
			return
		}

		if list == nil {
			list = []postgres.Invitation{}
		}

		writeJSON(w, http.StatusOK, map[string]any{"invitations": list})
		return
	}

	s.mintInvitation(w, r, a)
}

// mintInvitation validates the policy and answers the token ONCE.
func (s *Server) mintInvitation(w http.ResponseWriter, r *http.Request, a actor) {
	// An invitation redeems into a principal with its own durable key, so
	// an id_token session mints one only through the sponsored-agent door
	// (sponsors.go).
	sponsored, allowed := s.agentMintSponsor(w, r, a)
	if !allowed {
		return
	}

	// An invitation never seats a _cluster seat (RFC-0019 §6.3): only the
	// operator path, or a manage-holding cluster seat, may ever create
	// one — and an invitation's redemption always seats a plain, never
	// admin, member of the minting tenant, which _cluster must never be.
	if a.tenant.Slug == postgres.ClusterTenantSlug {
		writeError(w, http.StatusBadRequest, "invitations cannot target _cluster")
		return
	}

	var req struct {
		Kind             string            `json:"kind"`
		Caps             []string          `json:"caps"`
		NamePrefix       string            `json:"name_prefix"`
		Uses             *int              `json:"uses"`
		TTLSeconds       int               `json:"ttl_seconds"`
		Ephemeral        bool              `json:"ephemeral"`
		EphemeralSeconds int               `json:"ephemeral_seconds"`
		Sponsor          string            `json:"sponsor"`
		SponsorAccess    string            `json:"sponsor_access"`
		Labels           map[string]string `json:"labels"`
		// §1a: an optional second secret that never travels in the URL.
		Passphrase         string `json:"passphrase"`
		GeneratePassphrase bool   `json:"generate_passphrase"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {kind, caps?, name_prefix?, uses?, ttl_seconds?, ephemeral?, sponsor?, labels?}")
		return
	}

	// Never `person`: a person signs in, and an invitation nobody watches
	// must not be able to manufacture one.
	if req.Kind == "" {
		req.Kind = "agent"
	}

	if req.Kind != "service" && req.Kind != "agent" {
		writeError(w, http.StatusBadRequest, "kind must be service or agent (people sign in; invitations never mint a person)")
		return
	}

	caps, ok := normalizeCaps(req.Caps, false)
	if !ok {
		writeError(w, http.StatusBadRequest, capsRefusal(false))
		return
	}

	if !s.withinCaps(w, a, caps) {
		return
	}

	if sponsored && refuseSponsoredCaps(w, caps) {
		return
	}

	prefix := req.NamePrefix
	if prefix == "" {
		prefix = a.Username
	}

	// The operator mints without a username of its own; an account's
	// username (acct-<who>-<hash>) is often longer than a prefix may be.
	// Either way, an unasked prefix falls back to the kind.
	if prefix == "" || (req.NamePrefix == "" && !namePrefixRe.MatchString(prefix)) {
		prefix = req.Kind
	}

	if !namePrefixRe.MatchString(prefix) {
		writeError(w, http.StatusBadRequest, "name_prefix must be a lowercase slug of at most 32 characters")
		return
	}

	uses := 1
	if req.Uses != nil {
		uses = *req.Uses
	}

	if uses < 0 {
		writeError(w, http.StatusBadRequest, "uses must be 0 (unlimited until expiry) or a positive count")
		return
	}

	ttl, ok := invitationLifetime(req.TTLSeconds, uses)
	if !ok {
		writeError(w, http.StatusBadRequest, "ttl_seconds must be positive and at most 30 days")
		return
	}

	idle := 0
	if req.Ephemeral || req.EphemeralSeconds > 0 {
		idle = req.EphemeralSeconds
		if idle <= 0 {
			idle = int(defaultIdleWindow.Seconds())
		}
	}

	access := req.SponsorAccess
	if access == "" {
		access = "own"
	}

	if access != "read" && access != "own" {
		writeError(w, http.StatusBadRequest, "sponsor_access must be read or own")
		return
	}

	sponsor, ok := s.sponsorMembership(w, r, a, req.Sponsor)
	if !ok {
		return
	}

	// The sponsor binding (sponsors.go, mitigation a): what an id_token
	// session mints is sponsored by that session's own seat, nobody else.
	if sponsored && (sponsor == nil || *sponsor != a.MembershipID) {
		writeErrorCode(w, http.StatusForbidden, "identity_provider_session",
			"an invitation minted from an identity provider session is sponsored by its minter; leave sponsor unset")
		return
	}

	if !validLabels(req.Labels) {
		writeError(w, http.StatusBadRequest, "labels: at most 16 entries of at most 64 characters each")
		return
	}

	shownPhrase, passHash, ok := resolvePassphrase(w, req.Passphrase, req.GeneratePassphrase)
	if !ok {
		return
	}

	raw, hash, err := randomToken(invitationPrefix)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "token generation failed")
		return
	}

	usesLeft := uses
	if uses == 0 {
		usesLeft = -1 // unlimited until expiry
	}

	inv, err := s.identity.CreateInvitation(r.Context(), hash, postgres.Invitation{
		TenantID: a.tenant.ID, Kind: req.Kind, Caps: caps, NamePrefix: prefix,
		UsesLeft: usesLeft, EphemeralSecs: idle, SponsorID: sponsor, SponsorAccess: access,
		Labels: req.Labels, CreatedBy: a.createdBy(), ExpiresAt: time.Now().Add(ttl),
		PassphraseHash: passHash, SponsorSignIn: sponsored,
	})
	if err != nil {
		s.writeStoreRefusal(w, r, err)
		return
	}

	// Neither the token nor the passphrase ever reaches a log — only the
	// policy, and the non-secret fact that a passphrase exists.
	s.log.Info("invitation minted", "tenant", a.tenant.Slug, "invitation", inv.ID, "kind", inv.Kind,
		"caps", inv.Caps, "prefix", inv.NamePrefix, "uses", inv.UsesLeft, "ephemeral_seconds", inv.EphemeralSecs,
		"passphrase_required", inv.PassphraseRequired)
	out := map[string]any{
		"invitation": inv, "token": raw,
		"enroll_url":          protectedURL(s.publicBase(r), inv.PassphraseRequired) + raw,
		"expires_at":          inv.ExpiresAt.Unix(),
		"passphrase_required": inv.PassphraseRequired,
	}
	// A generated phrase is shown ONCE, here, and stored only as a verifier.
	// A phrase the admin typed is never echoed back — they already have it.
	if shownPhrase != "" {
		out["passphrase"] = shownPhrase
	}

	if advice := mintAdvice(inv.PassphraseRequired); advice != "" {
		out["advice"] = advice
	}

	writeJSON(w, http.StatusOK, out)
}

// invitationLifetime answers the token's ttl: what was asked, else 15m for
// a one-shot hand-off and 30d for the reusable token a host keeps in its
// config. Never more than 30 days.
func invitationLifetime(seconds, uses int) (time.Duration, bool) {
	if seconds == 0 {
		if uses == 1 {
			return invitationTTL, true
		}

		return reusableInvitationTTL, true
	}

	ttl := time.Duration(seconds) * time.Second
	if ttl <= 0 || ttl > maxInvitationTTL {
		return 0, false
	}

	return ttl, true
}

// sponsorMembership resolves the seat that will stand behind every
// identity the invitation creates: the named member, else the minter.
// An operator minting without a named sponsor leaves it unsponsored.
//
// R6 (RFC-0019 §14 review): a cluster-seated application may only name a
// sponsor it created — memberOf runs D-A6's naming check itself now, so
// this is defensive rather than a separate call: mintInvitation already
// refuses any target tenant of _cluster and memberOf bounds username to a
// member of a.tenant, a tenant this application created. F5: the named
// sponsor must be a LIVE seat — memberOf's live=true is that
// check now; no separate liveMember call needed.
func (s *Server) sponsorMembership(w http.ResponseWriter, r *http.Request, a actor, username string) (*string, bool) {
	if username == "" {
		if a.operator || a.MembershipID == "" {
			return nil, true
		}

		id := a.MembershipID
		return &id, true
	}

	m, ok := s.memberOf(w, r, a, username, liveSeatOnly)
	if !ok {
		return nil, false
	}

	return &m.ID, true
}

// validLabels bounds the free-form key/values copied onto each identity.
// They are display metadata, never authorization.
func validLabels(labels map[string]string) bool {
	if len(labels) > maxLabels {
		return false
	}

	for k, v := range labels {
		if k == "" || len(k) > maxLabelLen || len(v) > maxLabelLen {
			return false
		}
	}

	return true
}

// handleInvitationDelete: DELETE /api/v1/tenant/invitations/{id} — ends
// further redemptions. Identities already created are untouched.
func (s *Server) handleInvitationDelete(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActor(w, r, true)
	if !ok {
		return
	}

	// Tenant-bounded in the statement: another tenant's id is "unknown".
	revoked, err := s.identity.RevokeInvitation(r.Context(), a.tenant.ID, r.PathValue("id"))
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	if !revoked {
		writeError(w, http.StatusNotFound, "unknown invitation")
		return
	}

	s.log.Info("invitation revoked", "tenant", a.tenant.Slug, "invitation", r.PathValue("id"))
	writeJSON(w, http.StatusOK, map[string]any{"revoked": r.PathValue("id")})
}

// redeemInvitation is the `in_` branch of POST /auth/enroll. It validates
// everything it can BEFORE taking a use — proof, caps, username — so a
// refused redemption leaves a reusable invitation intact; the use itself
// is taken atomically inside the store.
func (s *Server) redeemInvitation(w http.ResponseWriter, r *http.Request, req enrollRequest) {
	inv, ok, err := s.identity.InvitationByTokenHash(r.Context(), auth.HashKey(req.Token))
	if err != nil {
		s.writeInternal(w, r, err)
		return
	}

	// Unknown, expired, revoked and spent are one answer: a prober learns
	// nothing about which.
	if !ok {
		writeError(w, http.StatusUnauthorized, "invalid, expired, revoked, or spent invitation")
		return
	}

	pub, err := base64.StdEncoding.DecodeString(req.PublicKey)
	if err != nil {
		writeError(w, http.StatusBadRequest, "public_key must be base64 raw key material of a supported alg (ed25519)")
		return
	}

	if !verifyInvitationProof(req.Token, pub, req.Proof) {
		writeError(w, http.StatusUnauthorized, "proof must be base64url ed25519(sha256(token) || public_key) signed by the presented key")
		return
	}

	// The passphrase (§1a) is checked before any use is spent, and a wrong
	// one revokes the invitation on the fifth try.
	tokenHash := auth.HashKey(req.Token)
	if !s.checkTokenPassphrase(w, r, inv.PassphraseHash, req.Passphrase, passphraseAttempts{
		reserve: func(ctx context.Context) (bool, error) {
			return s.identity.ReserveInvitationAttempt(ctx, tokenHash, auth.MaxPassphraseAttempts)
		},
		settle: func(ctx context.Context, hit bool) (bool, error) {
			return s.identity.SettleInvitationAttempt(ctx, tokenHash, auth.MaxPassphraseAttempts, hit)
		},
	}) {
		return
	}

	// The policy's caps are the ceiling; the host takes them or asks for
	// fewer. Refused here, before a use is spent.
	caps, ok := narrowCaps(inv.Caps, req.Caps)
	if !ok {
		writeError(w, http.StatusForbidden, "caps may only narrow what the invitation grants: "+strings.Join(inv.Caps, ","))
		return
	}

	// A sponsored invitation names its identities itself: anyone may sign
	// up and mint one, so a host may not choose a name that another
	// identity could later need (<prefix>-<fingerprint> never collides
	// with an account's or a provider seat's derived name).
	if inv.SponsorSignIn && req.Username != "" && req.Username != inv.NamePrefix+"-"+auth.Fingerprint(pub) {
		writeError(w, http.StatusBadRequest, "this invitation names its identities itself: leave username unset")
		return
	}

	username, ok := invitedUsername(inv, pub, req.Username)
	if !ok {
		writeError(w, http.StatusBadRequest, "username must be a lowercase slug beginning with "+inv.NamePrefix+"-")
		return
	}

	out, err := s.identity.RedeemInvitation(r.Context(), postgres.Redemption{
		TokenHash: auth.HashKey(req.Token), Username: username,
		Alg: req.Alg, Material: req.PublicKey, Label: req.Label, Caps: caps,
	})
	if errors.Is(err, postgres.ErrInvitationSpent) {
		writeError(w, http.StatusUnauthorized, "invalid, expired, revoked, or spent invitation")
		return
	}

	if err != nil {
		s.writeStoreRefusal(w, r, err)
		return
	}

	s.log.Info("invitation redeemed", "tenant", out.Membership.TenantSlug, "invitation", inv.ID,
		"username", out.Identity.Username, "kind", out.Identity.Kind, "caps", caps, "label", req.Label)
	writeJSON(w, http.StatusOK, map[string]any{
		"identity": out.Identity, "membership": out.Membership, "authenticator": out.Authenticator,
	})
}

// passphraseAttempts is one token's five-try budget as the gate sees it:
// reserve takes a try (false = none left, or the token is gone), settle
// closes it — a hit hands it back, a miss keeps it and may destroy the
// token. Both token kinds supply the pair.
type passphraseAttempts struct {
	reserve func(ctx context.Context) (bool, error)
	settle  func(ctx context.Context, hit bool) (bool, error)
}

// checkTokenPassphrase is the §1a gate at redemption, shared by both token
// kinds. It draws one distinction the handoff's wording leaves implicit:
//
//   - NO passphrase presented is a QUESTION. It is the documented way a
//     host discovers it needs one, so it answers 401 `passphrase_required`
//     and is NOT counted — otherwise five honest probes would destroy a
//     token nobody attacked.
//   - A WRONG passphrase is a GUESS. It is counted, and the fifth one
//     destroys the token (burn for single-use, revoke for a reusable
//     invitation), so an online guesser never reaches a sixth.
//
// The order is the defence (SR-34): a KDF slot first, so the directory
// never holds more than the gate's worth of 64 MiB evaluations; then the
// try is RESERVED atomically in the store; only then does the KDF run.
// Concurrent guesses past the budget are refused before the KDF, so forty
// at once cost five evaluations, not forty. A slot that does not come free
// in time is a 503 the host retries; the token is untouched by it.
//
// Either way the token is NOT spent — unlike a caps widening, a passphrase
// miss is retryable, because the host that owns the URL may simply not
// have been handed the phrase yet. Refusals are written to w.
func (s *Server) checkTokenPassphrase(w http.ResponseWriter, r *http.Request, stored, presented string, attempts passphraseAttempts) bool {
	if stored == "" {
		return true // unprotected: nothing to check, nothing changes
	}

	if presented == "" {
		writeErrorCode(w, http.StatusUnauthorized, codePassphraseRequired,
			"this token was minted with a passphrase; present it as `passphrase`")
		return false
	}

	release, err := auth.KDF.Acquire(r.Context())
	if err != nil {
		w.Header().Set("Retry-After", "1")
		writeErrorCode(w, http.StatusServiceUnavailable, "kdf_busy",
			"the directory is checking other passphrases; try again in a moment")
		return false
	}
	defer release()

	ok, err := attempts.reserve(r.Context())
	if err != nil {
		s.writeInternal(w, r, err)
		return false
	}

	// The refusal reads the same whether the budget is spent, the token
	// is gone, or the phrase is wrong: a guesser learns nothing from the
	// wording about how close it came.
	if !ok {
		writeErrorCode(w, http.StatusUnauthorized, "passphrase_invalid", "wrong passphrase")
		return false
	}

	hit := s.passphraseMatches(stored, presented)
	destroyed, err := attempts.settle(r.Context(), hit)
	if err != nil {
		// A hit whose refund failed still passes — the phrase was right;
		// a miss whose destroy failed is still refused, and the reserved
		// try stays counted.
		s.log.Warn("passphrase attempt settle failed", "error", err)
	}

	if hit {
		return true
	}

	if destroyed {
		s.log.Warn("token destroyed after repeated wrong passphrases", "attempts", auth.MaxPassphraseAttempts)
	}

	writeErrorCode(w, http.StatusUnauthorized, "passphrase_invalid", "wrong passphrase")
	return false
}

// passphraseMatches is auth.CheckPassphrase behind a seam, so a test can
// count evaluations without running argon2id forty times.
func (s *Server) passphraseMatches(stored, presented string) bool {
	if s.checkPassphrase != nil {
		return s.checkPassphrase(stored, presented)
	}

	return auth.CheckPassphrase(stored, presented)
}

// verifyInvitationProof checks that the presented key signed
// SHA-256(token) ‖ public key. Required for every `in_` redemption.
func verifyInvitationProof(token string, pub []byte, proof string) bool {
	if len(pub) != ed25519.PublicKeySize || proof == "" {
		return false
	}

	sig, err := base64.RawURLEncoding.DecodeString(proof)
	if err != nil {
		if sig, err = base64.StdEncoding.DecodeString(proof); err != nil {
			return false
		}
	}

	return ed25519.Verify(pub, identityfile.InvitationProofMessage(token, pub), sig)
}

// invitedUsername answers the name the new identity takes:
// <prefix>-<key fingerprint> — unique by construction and meaningless by
// design. The fingerprint is auth.Fingerprint, the SAME rule an
// application key's is (RFC-0019 §6.2), computed in one place so the two
// can never drift apart. A host may propose its own name, but only under
// the invitation's prefix: a token handed to one team must not be able to
// squat a name outside it.
func invitedUsername(inv postgres.Invitation, pub []byte, proposed string) (string, bool) {
	if proposed == "" {
		return inv.NamePrefix + "-" + auth.Fingerprint(pub), true
	}

	if !usernameRe.MatchString(proposed) || !strings.HasPrefix(proposed, inv.NamePrefix+"-") {
		return "", false
	}

	return proposed, true
}

// ── sponsorship (handoff §2) ────────────────────────────────────────────

// sponsorAccess answers what the acting seat may do to a namespace owned
// by somebody else BECAUSE it sponsors that owner: "" (nothing), "read",
// or "own" (owner-equivalent). One lookup, only on the miss path where
// the caller is neither the owner nor an admin.
//
// Sponsorship exists so that a person who runs agents can still read what
// their own sessions wrote: every session is its own principal, so without
// this the human's own logs would be unreadable to them.
func (s *Server) sponsorAccess(r *http.Request, a actor, owner *string) string {
	if owner == nil || a.MembershipID == "" || *owner == a.MembershipID {
		return ""
	}

	sponsor, access, err := s.identity.SponsorOf(r.Context(), *owner)
	if err != nil || sponsor == "" || sponsor != a.MembershipID {
		return ""
	}

	if access != "read" && access != "own" {
		return ""
	}

	return access
}

// sponsorOwns answers whether the actor may act as the OWNER of a
// namespace owned by a seat it sponsors (lifecycle and sharing).
func (s *Server) sponsorOwns(r *http.Request, a actor, owner *string) bool {
	return s.sponsorAccess(r, a, owner) == "own"
}

// sponsorGrant maps a sponsorship to the grant it stands in for at ticket
// time: `own` reads and writes like the owner, `read` only reads.
func sponsorGrant(access string) string {
	if access == "own" {
		return ticket.VerbWrite // write implies read, exactly as a grant does
	}

	if access == "read" {
		return ticket.VerbRead
	}

	return ""
}
