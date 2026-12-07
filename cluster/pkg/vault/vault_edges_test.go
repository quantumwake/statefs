package vault

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

// failingKeys is a KeyStore whose reads or writes fail, or whose insert
// answers a row another replica stored first.
type failingKeys struct {
	readErr  error
	writeErr error
	winner   []byte // non-nil: PutVaultKey answers this row (another replica won)
	stored   []byte // non-nil: VaultKey answers this row
}

func (f *failingKeys) VaultKey(context.Context, string) ([]byte, bool, error) {
	if f.readErr != nil {
		return nil, false, f.readErr
	}

	return f.stored, f.stored != nil, nil
}

func (f *failingKeys) PutVaultKey(_ context.Context, _ string, sealed []byte) ([]byte, error) {
	if f.writeErr != nil {
		return nil, f.writeErr
	}

	if f.winner != nil {
		return f.winner, nil
	}

	return sealed, nil
}

// failingSealer refuses to seal: OpenOrCreateSigner must store nothing.
type failingSealer struct{ Sealer }

func (failingSealer) Seal(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("kms unavailable")
}

// TestStaticEd25519_EveryEncodingNamesTheSameKey: the deployment's Secret
// may carry the seed std or url encoded, padded or raw. Each form must
// load the same key, and Seed must give back a form that loads it again.
func TestStaticEd25519_EveryEncodingNamesTheSameKey(t *testing.T) {
	seed := bytes.Repeat([]byte{0xfb}, ed25519.SeedSize) // 0xfb encodes '+' and '/' in std, '-' and '_' in url
	want := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	ctx := context.Background()

	for name, enc := range map[string]*base64.Encoding{
		"std": base64.StdEncoding, "raw std": base64.RawStdEncoding,
		"url": base64.URLEncoding, "raw url": base64.RawURLEncoding,
	} {
		s, err := NewStaticEd25519(enc.EncodeToString(seed))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		got, _ := s.PublicKey(ctx)
		if !got.Equal(want) {
			t.Fatalf("%s: loaded a different key", name)
		}

		again, err := NewStaticEd25519(s.Seed())
		if err != nil {
			t.Fatalf("%s: Seed() does not load again: %v", name, err)
		}

		if pub, _ := again.PublicKey(ctx); !pub.Equal(want) {
			t.Fatalf("%s: Seed() round trip changed the key", name)
		}
	}
}

// TestStaticEd25519_RefusesBadSeeds: a seed that is not base64, or not 32
// bytes, is refused at load. A signer is never built from a truncated or
// padded seed.
func TestStaticEd25519_RefusesBadSeeds(t *testing.T) {
	for name, in := range map[string]string{
		"not base64": "!!not-base64!!",
		"short":      base64.StdEncoding.EncodeToString(make([]byte, 31)),
		"long":       base64.StdEncoding.EncodeToString(make([]byte, 64)), // a full private key, not a seed
		"empty":      "",
	} {
		if s, err := NewStaticEd25519(in); err == nil {
			t.Fatalf("%s: accepted (%v)", name, s)
		}
	}
}

// TestDecodePublicKey_VerifiesWhatTheSignerSigns: the member's half of the
// distribution. The decoded key verifies the signer's signature; a key of
// the wrong size or encoding is refused.
func TestDecodePublicKey_VerifiesWhatTheSignerSigns(t *testing.T) {
	ctx := context.Background()
	s, err := GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	pub, _ := s.PublicKey(ctx)
	got, err := DecodePublicKey(base64.RawURLEncoding.EncodeToString(pub))
	if err != nil {
		t.Fatal(err)
	}

	msg := []byte("ticket payload")
	sig, _ := s.Sign(ctx, msg)
	if !ed25519.Verify(got, msg, sig) {
		t.Fatal("decoded public key does not verify the signer's signature")
	}

	if ed25519.Verify(got, []byte("another payload"), sig) {
		t.Fatal("signature verified over a different message")
	}

	for name, in := range map[string]string{
		"not base64": "%%%",
		"short":      base64.StdEncoding.EncodeToString(pub[:31]),
		"seed size+": base64.StdEncoding.EncodeToString(append(append([]byte(nil), pub...), 0)),
	} {
		if _, err := DecodePublicKey(in); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

// TestSecretSealer_RefusesEmptySecretAndShortCiphertext: no sealer from an
// empty service secret (it would derive a key anyone can derive), and a
// ciphertext shorter than its nonce is refused rather than sliced.
func TestSecretSealer_RefusesEmptySecretAndShortCiphertext(t *testing.T) {
	if _, err := NewSecretSealer(""); err == nil {
		t.Fatal("empty service secret accepted")
	}

	s, _ := NewSecretSealer("svc")
	for _, n := range []int{0, 1, 11} {
		if _, err := s.Open(context.Background(), make([]byte, n)); err == nil {
			t.Fatalf("%d-byte ciphertext opened", n)
		}
	}

	// Two seals of one plaintext differ (fresh nonce each time).
	a, _ := s.Seal(context.Background(), []byte("same"))
	b, _ := s.Seal(context.Background(), []byte("same"))
	if bytes.Equal(a, b) {
		t.Fatal("two seals of one plaintext are identical: nonce reused")
	}
}

// TestOpenOrCreateSigner_HonoursTheReplicaThatWonFirstBoot: two directory
// replicas boot at once. This one generates a key, but the store already
// holds the other replica's: the signer must use the STORED key, or the
// replicas would mint tickets no member can verify with one public key.
func TestOpenOrCreateSigner_HonoursTheReplicaThatWonFirstBoot(t *testing.T) {
	ctx := context.Background()
	sealer, _ := NewSecretSealer("svc")
	other, _ := GenerateStaticEd25519()
	wonRow, _ := sealer.Seal(ctx, other.priv.Seed())

	got, err := OpenOrCreateSigner(ctx, &failingKeys{winner: wonRow}, sealer, TicketKeyName)
	if err != nil {
		t.Fatal(err)
	}

	gotPub, _ := got.PublicKey(ctx)
	wantPub, _ := other.PublicKey(ctx)
	if !gotPub.Equal(wantPub) {
		t.Fatal("signer kept its own fresh key instead of the stored winner")
	}
}

// TestOpenOrCreateSigner_ErrorsStopTheBoot: every failure answers an error
// and no signer. A store read error is not "no key yet" (that would mint a
// second key); a seal or store write error stores nothing usable; a stored
// row of the wrong size is refused.
func TestOpenOrCreateSigner_ErrorsStopTheBoot(t *testing.T) {
	ctx := context.Background()
	sealer, _ := NewSecretSealer("svc")
	shortSeed, _ := sealer.Seal(ctx, make([]byte, 16))

	cases := []struct {
		name   string
		store  KeyStore
		sealer Sealer
		want   string
	}{
		{"read error", &failingKeys{readErr: errors.New("db down")}, sealer, "db down"},
		{"seal error", &failingKeys{}, failingSealer{sealer}, "kms unavailable"},
		{"write error", &failingKeys{writeErr: errors.New("insert refused")}, sealer, "insert refused"},
		{"stored seed wrong size", &failingKeys{stored: shortSeed}, sealer, "wrong size"},
		{"stored row not sealed", &failingKeys{stored: []byte("plaintext seed, never sealed")}, sealer, "unseal"},
	}
	for _, c := range cases {
		s, err := OpenOrCreateSigner(ctx, c.store, c.sealer, TicketKeyName)
		if err == nil {
			t.Fatalf("%s: answered a signer", c.name)
		}

		if s != nil {
			t.Fatalf("%s: answered a signer alongside the error", c.name)
		}

		if !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: error %q does not say %q", c.name, err, c.want)
		}
	}
}
