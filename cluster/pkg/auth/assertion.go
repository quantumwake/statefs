// Assertion VERIFICATION — the public_key authenticator's proof
// (RFC-0011 §12.2, 7b). The wire format and client-side signing live in
// the root pkg/assertion (shared with SDKs); this file is the directory's
// half: freshness, audience, and the signature against a REGISTERED key.
// Algorithm-agile by construction — the key row carries alg, and Verify
// dispatches on it (§12.6): unknown algorithms refuse, never assume.
package auth

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"time"

	"github.com/quantumwake/statefs/pkg/assertion"
)

// ErrAssertion is the uniform refusal.
var ErrAssertion = errors.New("auth: invalid assertion")

// VerifyAssertion checks one parsed assertion against one registered key.
//
// An EMPTY nonce is refused (RFC-0019 D-A4). The replay guard remembers
// (sub, nonce) for the skew window, so an assertion that carries no nonce
// would let a subject exchange exactly once per window and then refuse
// its own honest retries — a signer that omits it is broken, not
// privileged, and every signer this repo ships (pkg/assertion.Sign, the
// Python SDK's credentials.py) always sets one.
func VerifyAssertion(a assertion.Assertion, body, sig []byte, alg, pubB64 string, now time.Time, skew time.Duration) error {
	if a.Aud != assertion.Audience || a.Nonce == "" {
		return ErrAssertion
	}

	d := now.Unix() - a.IAT
	if d < 0 {
		d = -d
	}

	if d > int64(skew/time.Second) {
		return ErrAssertion
	}

	pub, err := base64.StdEncoding.DecodeString(pubB64)
	if err != nil {
		return ErrAssertion
	}

	switch alg {
	case "ed25519":
		if len(pub) != ed25519.PublicKeySize || !ed25519.Verify(ed25519.PublicKey(pub), body, sig) {
			return ErrAssertion
		}

		return nil
	default:
		return ErrAssertion
	}
}
