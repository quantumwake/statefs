package vault

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
)

// memKeys is an in-memory KeyStore with first-writer-wins semantics.
type memKeys struct {
	mu   sync.Mutex
	keys map[string][]byte
}

func (m *memKeys) VaultKey(_ context.Context, name string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.keys[name]
	return b, ok, nil
}

func (m *memKeys) PutVaultKey(_ context.Context, name string, sealed []byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.keys[name]; ok {
		return existing, nil
	}

	if m.keys == nil {
		m.keys = map[string][]byte{}
	}

	m.keys[name] = sealed
	return sealed, nil
}

func TestSealerRoundTripAndTamper(t *testing.T) {
	s, err := NewSecretSealer("service-secret")
	if err != nil {
		t.Fatal(err)
	}

	ct, err := s.Seal(context.Background(), []byte("key material"))
	if err != nil {
		t.Fatal(err)
	}

	pt, err := s.Open(context.Background(), ct)
	if err != nil || string(pt) != "key material" {
		t.Fatalf("round trip failed: %v %q", err, pt)
	}

	ct[len(ct)-1] ^= 0xff
	if _, err := s.Open(context.Background(), ct); err == nil {
		t.Fatal("tampered ciphertext opened")
	}

	other, _ := NewSecretSealer("different-secret")
	ct2, _ := s.Seal(context.Background(), []byte("x"))
	if _, err := other.Open(context.Background(), ct2); err == nil {
		t.Fatal("wrong KEK opened ciphertext")
	}
}

func TestOpenOrCreateSignerConvergesAndSigns(t *testing.T) {
	ctx := context.Background()
	store := &memKeys{}
	sealer, _ := NewSecretSealer("svc")

	a, err := OpenOrCreateSigner(ctx, store, sealer, TicketKeyName)
	if err != nil {
		t.Fatal(err)
	}

	b, err := OpenOrCreateSigner(ctx, store, sealer, TicketKeyName)
	if err != nil {
		t.Fatal(err)
	}

	pa, _ := a.PublicKey(ctx)
	pb, _ := b.PublicKey(ctx)
	if !bytes.Equal(pa, pb) {
		t.Fatal("second boot derived a different key")
	}

	// The signer satisfies the ticket port end to end.
	raw, err := ticket.MintSigned(ctx, a, ticket.Payload{Namespace: "ns1", Verbs: []string{ticket.VerbWrite}, Exp: 1<<62 - 1})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := ticket.Verify(pa, raw, time.Now(), 0); err != nil {
		t.Fatalf("mint via vault signer did not verify: %v", err)
	}

	// A changed service secret must refuse, not silently mint a new key.
	wrong, _ := NewSecretSealer("rotated-wrong")
	if _, err := OpenOrCreateSigner(ctx, store, wrong, TicketKeyName); err == nil {
		t.Fatal("unseal with wrong service secret succeeded")
	}
}
