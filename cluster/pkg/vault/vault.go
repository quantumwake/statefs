// Package vault is the directory's key-custody seam (user direction,
// 2026-09-05): everything that SIGNS or holds secret material sits
// behind ports so the whole thing can be stripped out for a real KMS /
// Vault transit engine / cloud secrets manager later. Two ports, layered:
//
//   - KeySigner — KMS-shaped on purpose: operations (Sign), never key
//     material out. What the ticket mint depends on.
//   - Sealer — the SERVICE'S OWN key: wraps (encrypts) stored key
//     material at rest. v1 derives it from one deployment-delivered
//     service secret; a PKI-issued service identity or cloud KMS
//     wrap/unwrap replaces the implementation, not the port.
//
// The v1 KeySigner happens to keep its keys IN THE DATABASE — sealed by
// the Sealer, self-provisioned on first boot (multi-replica safe). The
// deployment carries exactly ONE secret (the service KEK); rotation and
// remote backends change implementations, never callers.
package vault

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
)

// KeySigner is the signing port (pkg/ticket.Signer, plus the public half
// members need for offline verification).
type KeySigner interface {
	Sign(ctx context.Context, message []byte) ([]byte, error)
	PublicKey(ctx context.Context) (ed25519.PublicKey, error)
}

// StaticEd25519 is the env/Secret-backed v1: the seed lives in process
// memory, delivered by the deployment.
type StaticEd25519 struct {
	priv ed25519.PrivateKey
}

// NewStaticEd25519 builds the signer from a base64url/std-encoded 32-byte
// seed (the k8s Secret payload).
func NewStaticEd25519(seedB64 string) (*StaticEd25519, error) {
	seed, err := decodeB64(seedB64)
	if err != nil {
		return nil, fmt.Errorf("vault: seed decode: %w", err)
	}

	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("vault: seed must be 32 bytes")
	}

	return &StaticEd25519{priv: ed25519.NewKeyFromSeed(seed)}, nil
}

// GenerateStaticEd25519 mints a fresh keypair (dev mode, keygen tool).
func GenerateStaticEd25519() (*StaticEd25519, error) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		return nil, err
	}

	return &StaticEd25519{priv: priv}, nil
}

// Sign implements the port.
func (s *StaticEd25519) Sign(_ context.Context, message []byte) ([]byte, error) {
	return ed25519.Sign(s.priv, message), nil
}

// PublicKey implements the port.
func (s *StaticEd25519) PublicKey(_ context.Context) (ed25519.PublicKey, error) {
	return s.priv.Public().(ed25519.PublicKey), nil
}

// Seed answers the base64 seed (keygen tool output — never logged).
func (s *StaticEd25519) Seed() string {
	return base64.StdEncoding.EncodeToString(s.priv.Seed())
}

// DecodePublicKey parses a deployment-delivered public key (the member's
// half of the v1 distribution).
func DecodePublicKey(b64 string) (ed25519.PublicKey, error) {
	b, err := decodeB64(b64)
	if err != nil {
		return nil, fmt.Errorf("vault: public key decode: %w", err)
	}

	if len(b) != ed25519.PublicKeySize {
		return nil, errors.New("vault: public key must be 32 bytes")
	}

	return ed25519.PublicKey(b), nil
}

// ── the service key: Sealer port ────────────────────────────────────────

// Sealer wraps key material at rest. Implementations must be
// authenticated encryption; Open refuses tampered ciphertext.
type Sealer interface {
	Seal(ctx context.Context, plaintext []byte) ([]byte, error)
	Open(ctx context.Context, ciphertext []byte) ([]byte, error)
}

// SecretSealer is the v1 Sealer: AES-256-GCM under a key derived
// (HKDF-SHA256) from one deployment-delivered service secret. The PKI /
// KMS-issued service identity is the recorded replacement.
type SecretSealer struct {
	key []byte
}

// NewSecretSealer derives the sealing key from the service secret.
func NewSecretSealer(serviceSecret string) (*SecretSealer, error) {
	if serviceSecret == "" {
		return nil, errors.New("vault: empty service secret")
	}

	// HKDF extract+expand (single block): the secret may be low-structure
	// operator input; derivation gives a uniform 32-byte key.
	ext := hmac.New(sha256.New, []byte("statefs-vault-kek-v1"))
	ext.Write([]byte(serviceSecret))
	prk := ext.Sum(nil)
	exp := hmac.New(sha256.New, prk)
	exp.Write([]byte("seal"))
	exp.Write([]byte{1})
	return &SecretSealer{key: exp.Sum(nil)}, nil
}

// Seal implements Sealer: nonce || AES-256-GCM ciphertext.
func (s *SecretSealer) Seal(_ context.Context, plaintext []byte) ([]byte, error) {
	gcm, err := s.aead()
	if err != nil {
		return nil, err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}

	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

// Open implements Sealer.
func (s *SecretSealer) Open(_ context.Context, ciphertext []byte) ([]byte, error) {
	gcm, err := s.aead()
	if err != nil {
		return nil, err
	}

	if len(ciphertext) < gcm.NonceSize() {
		return nil, errors.New("vault: ciphertext too short")
	}

	return gcm.Open(nil, ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():], nil)
}

func (s *SecretSealer) aead() (cipher.AEAD, error) {
	block, err := aes.NewCipher(s.key)
	if err != nil {
		return nil, err
	}

	return cipher.NewGCM(block)
}

// ── the key store: sealed keys in the directory's database ──────────────

// KeyStore is the persistence half (postgres.Store satisfies it): named,
// SEALED key material. The store never sees plaintext.
type KeyStore interface {
	VaultKey(ctx context.Context, name string) (sealed []byte, ok bool, err error)
	// PutVaultKey inserts ONLY IF ABSENT (first-writer-wins across
	// directory replicas) and answers the stored row either way.
	PutVaultKey(ctx context.Context, name string, sealed []byte) (stored []byte, err error)
}

// TicketKeyName is the well-known name of the data-plane signing key.
const TicketKeyName = "ticket-signing-ed25519"

// OpenOrCreateSigner loads the named Ed25519 key from the store (via the
// sealer), provisioning a fresh one on first boot. Multi-replica safe:
// concurrent first boots converge on one key (insert-if-absent, then
// trust whatever the store answers).
func OpenOrCreateSigner(ctx context.Context, store KeyStore, sealer Sealer, name string) (*StaticEd25519, error) {
	sealed, ok, err := store.VaultKey(ctx, name)
	if err != nil {
		return nil, err
	}

	if !ok {
		fresh, err := GenerateStaticEd25519()
		if err != nil {
			return nil, err
		}

		wrapped, err := sealer.Seal(ctx, fresh.priv.Seed())
		if err != nil {
			return nil, err
		}

		if sealed, err = store.PutVaultKey(ctx, name, wrapped); err != nil {
			return nil, err
		}
	}

	seed, err := sealer.Open(ctx, sealed)
	if err != nil {
		return nil, fmt.Errorf("vault: unseal %s (service secret changed?): %w", name, err)
	}

	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("vault: stored seed has wrong size")
	}

	return &StaticEd25519{priv: ed25519.NewKeyFromSeed(seed)}, nil
}

// decodeB64 accepts std or url encodings, padded or raw.
func decodeB64(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}

	return nil, errors.New("not base64")
}
