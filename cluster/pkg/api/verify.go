// verify.go — the signature-verify route (proposed extension to RFC-0019
// §15; see docs/cluster/PERMISSIONS.md §5.3.5).
//
// An application needs to check that a
// message was signed by one of an identity's LIVE registered keys,
// without holding its own copy of the directory's key-liveness rules.
// Key liveness has exactly one place each rule is decided: a revoked
// key's row is gone (DeleteAuthenticator), an expired key fails
// PublicKeysOf's expires_at test, a retired seat is refused before either
// of those ever runs (memberOf's liveSeatOnly), and a key minted in
// another tenant family never counts here because it would never be
// exchanged here (credentialEntersSeat, D-A7). An application that
// verified signatures itself would have to copy all four rules and would
// lag behind whichever one changed last — this route exists so it never
// has to, and so its answer and /auth/token's can never disagree.
//
// It verifies bytes only: no audience, timestamp or nonce semantics (that
// is what pkg/assertion + auth.VerifyAssertion give the credential
// EXCHANGE, /auth/token). Replay protection, if the caller needs any, is
// the caller's own job.
package api

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// verifyBodyLimit and verifyMessageLimit bound this route's request: the
// body is tiny by construction (three short base64 strings), and the
// decoded message is capped well below what any real signed payload
// (a JWT, a short command) needs — a caller sending more is almost
// certainly a mistake, not a message worth verifying.
const (
	verifyBodyLimit    = 8 << 10 // 8 KiB
	verifyMessageLimit = 4096    // decoded bytes
)

// decodeBase64Either accepts a value encoded either way the directory's
// own callers use: base64.RawURLEncoding, because an application holding
// a statefs assertion (pkg/assertion.Sign) already has its message and
// signature in that unpadded, URL-safe form and must not have to
// re-encode either half just to call this route, and base64.StdEncoding,
// because that is what POST /api/v1/tenant/authenticators (public_key)
// already expects from every other caller. A value that decodes under
// neither is a caller mistake, not this route's to guess further at.
func decodeBase64Either(text string) ([]byte, error) {
	if raw, err := base64.RawURLEncoding.DecodeString(text); err == nil {
		return raw, nil
	}

	return base64.StdEncoding.DecodeString(text)
}

// handleVerify: POST /api/v1/tenant/authenticators/verify?tenant=<slug>
// {username, message, signature} — message and signature are each
// base64, accepted in EITHER base64.RawURLEncoding (an assertion's own
// halves, unchanged) or base64.StdEncoding (the directory's other
// convention); see decodeBase64Either.
//
// Who may call (docs/cluster/PERMISSIONS.md §5.3.5): the operator, a
// tenant admin holding manage, or a confined application holding
// tenant.read in a tenant it created — tenantActor(true) is exactly
// tenantAdminPower's rule for the two non-cluster-seat branches, and the
// cluster-seat branch is gated by clusterSeatRoutes' own scope
// regardless. An ordinary member, even one holding own, is refused
// before anything about the named identity is revealed. memberOf then
// runs D-A6 (applicationMayNameIdentity) and the live-seat check in the
// one place every other route naming another member already runs them,
// so a confined application naming an identity it did not create — or
// naming one under the WRONG tenant it created — is refused there,
// unchanged.
//
// The answer never distinguishes a wrong signature, an expired key, a
// revoked key, a key bound to another tenant family, or an identity with
// no public keys at all: every one of them is the same 200 and the same
// {"valid": false} bytes. 404 is reserved for "no live seat named that in
// this tenant" — memberOf's own refusal.
func (s *Server) handleVerify(w http.ResponseWriter, r *http.Request) {
	if !s.identityEnabled(w) {
		return
	}

	a, ok := s.tenantActor(w, r, true)
	if !ok {
		return
	}

	var req struct {
		Username  string `json:"username"`
		Message   string `json:"message"`
		Signature string `json:"signature"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, verifyBodyLimit)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "body must be {username, message, signature}")
		return
	}

	if req.Username == "" || req.Message == "" || req.Signature == "" {
		writeError(w, http.StatusBadRequest, "username, message and signature are required")
		return
	}

	message, err := decodeBase64Either(req.Message)
	if err != nil {
		writeError(w, http.StatusBadRequest, "message must be base64 (raw-url or standard)")
		return
	}

	if len(message) > verifyMessageLimit {
		writeError(w, http.StatusBadRequest, "message exceeds 4096 bytes")
		return
	}

	signature, err := decodeBase64Either(req.Signature)
	if err != nil {
		writeError(w, http.StatusBadRequest, "signature must be base64 (raw-url or standard)")
		return
	}

	// A signature of any other length is not a WRONG signature — it is a
	// malformed one, a property of the caller's input alone, decided here
	// beside the base64 and the message bound and before anything about
	// the named identity is looked at, so it can be answered 400 (bad
	// input) without ever becoming an oracle. ed25519 is the only alg the
	// loop below verifies (supportedAlgs), and this keeps ed25519.Verify
	// from being handed a length it can never accept.
	if len(signature) != ed25519.SignatureSize {
		writeError(w, http.StatusBadRequest, "signature must be 64 bytes (ed25519)")
		return
	}

	// memberOf runs D-A6 and the live-seat check (liveSeatOnly) exactly as
	// handleAuthenticators does for naming another member: 403 before 404,
	// and a retired seat answers "no live seat" rather than being read at
	// all.
	m, ok := s.memberOf(w, r, a, req.Username, liveSeatOnly)
	if !ok {
		return
	}

	key, valid, err := s.verifyLiveSignature(r.Context(), m, message, signature)
	if err != nil {
		s.log.Error("verify signature", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Never the message or the signature — only who asked, about whom,
	// and whether it held up.
	s.log.Info("signature verified", "actor", a.Username, "tenant", a.tenant.Slug, "username", m.Username, "valid", valid)

	if !valid {
		writeJSON(w, http.StatusOK, map[string]any{"valid": false})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"valid": true, "authenticator_id": key.ID, "alg": key.Alg})
}

// verifyLiveSignature answers whether message verifies under any key of
// seat's identity that is live FOR THIS SEAT, reusing PublicKeysOf — the
// same store call verifyAssertion reads for the credential exchange — so
// key liveness (revoked rows already gone, k.Expired from expires_at) is
// decided in that one place and never re-implemented here. Unlike
// verifyAssertion, this checks the raw bytes directly: no audience, iat
// or nonce, and no RememberAssertionNonce call — this is not an exchange,
// and it must not consume the replay guard those calls share.
//
// "Live for this seat" is the whole point of taking the membership rather
// than a bare username: a key is live HERE only if /auth/token would
// accept it HERE. Every other liveness rule already agrees between the
// two doors — a revoked key's row is gone for both, an expired key fails
// k.Expired for both, and a retired seat is refused by memberOf before
// either runs — and credentialEntersSeat is the last one, D-A7's mint
// binding (F2 + R2): a key minted in another tenant family never
// exchanges into this seat, so it must not verify as a live key of this
// seat either. Without it an application whose tenant merely SHARES an
// identity with another family could hear "yes, signed by a live key"
// about a key statefs itself would refuse at the exchange — two doors
// disagreeing about what "live" means, which is exactly the drift this
// route exists to spare its callers.
func (s *Server) verifyLiveSignature(ctx context.Context, seat postgres.Membership, message, signature []byte) (postgres.PublicKey, bool, error) {
	_, keys, err := s.identity.PublicKeysOf(ctx, seat.Username)
	if err != nil {
		return postgres.PublicKey{}, false, err
	}

	for _, k := range keys {
		if k.Expired || k.Alg != "ed25519" {
			continue
		}

		seatFamily := tenantFamily(seat.TenantCreatedByMembershipID, seat.TenantSelfService, seat.TenantID)
		keyFamily := mintFamily(k.MintedInTenantCreatedByMembershipID, k.MintedInTenantSelfService, k.MintedInTenantID)
		if !credentialEntersSeat(KindPublicKey, seat.TenantSlug, seatFamily, k.MintedInTenantSlug, keyFamily) {
			continue
		}

		// A stored key of another length can only be a row no route of this
		// build could write (validPublicKey bounds every registration) —
		// skipped rather than trusted, because ed25519.Verify PANICS on a
		// public key that is not exactly PublicKeySize.
		pub, err := base64.StdEncoding.DecodeString(k.Material)
		if err != nil || len(pub) != ed25519.PublicKeySize {
			continue
		}

		if ed25519.Verify(ed25519.PublicKey(pub), message, signature) {
			return k, true, nil
		}
	}

	return postgres.PublicKey{}, false, nil
}
