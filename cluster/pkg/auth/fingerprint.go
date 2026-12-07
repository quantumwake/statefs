// fingerprint.go — a short, non-secret handle for a public key, so an
// operator (or console) can tell two authenticators apart without ever
// displaying the key material itself (RFC-0019 §6.2).
package auth

import (
	"crypto/sha256"
	"encoding/hex"
)

// Fingerprint answers the first 8 hex characters of SHA-256 over raw key
// material — the same display rule invitations use for usernames
// (docs/cluster/ENROLLMENT.md §7.1: <prefix>-<fingerprint>).
func Fingerprint(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:4])
}
