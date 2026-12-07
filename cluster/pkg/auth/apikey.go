// API-key material: keys are "sk_<base64url(32 bytes)>"; only
// SHA-256(key) is stored (high-entropy — a fast hash is safe, unlike
// passwords). Validation lives in the identity provider (identity.go).
package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"time"
)

// Prefix marks a statefs API key (lets the chain skip non-keys fast).
const Prefix = "sk_"

// GenerateKey mints a new key: the raw token (shown once), its storage
// hash, and a display prefix.
func GenerateKey() (raw, hash, prefix string, err error) {
	var b [32]byte
	if _, err = rand.Read(b[:]); err != nil {
		return "", "", "", err
	}

	raw = Prefix + base64.RawURLEncoding.EncodeToString(b[:])
	hash = HashKey(raw)
	prefix = raw[:10] // "sk_" + 7 chars — enough to disambiguate in listings
	return raw, hash, prefix, nil
}

// HashKey is the storage/lookup hash (SHA-256 hex).
func HashKey(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// keyExpiry is a tiny helper for the management API.
func KeyExpiry(days int) *time.Time {
	if days <= 0 {
		return nil
	}

	t := time.Now().Add(time.Duration(days) * 24 * time.Hour)
	return &t
}
