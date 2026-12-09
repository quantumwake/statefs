package ticket

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
	"time"
)

func TestPendingDeleteSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	otherPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	const expires = int64(1_800_000_000)
	sig, err := SignPendingDelete(context.Background(), localSigner{priv}, "g1", "acme-orders", "id-1", expires)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name                 string
		key                  ed25519.PublicKey
		group, namespace, id string
		expires              int64
		s                    string
		want                 bool
	}{
		{"round trip", pub, "g1", "acme-orders", "id-1", expires, sig, true},
		{"group changed", pub, "g2", "acme-orders", "id-1", expires, sig, false},
		{"namespace changed", pub, "g1", "acme-other", "id-1", expires, sig, false},
		{"id changed", pub, "g1", "acme-orders", "id-2", expires, sig, false},
		{"expiry changed", pub, "g1", "acme-orders", "id-1", expires + 1, sig, false},
		{"fields shifted across the separator", pub, "g1", "acme-orders\x00id-1", "", expires, sig, false},
		{"a byte moved between group and namespace", pub, "g1a", "cme-orders", "id-1", expires, sig, false},
		{"a byte moved between namespace and id", pub, "g1", "acme-order", "sid-1", expires, sig, false},
		{"expiry shifted into the id", pub, "g1", "acme-orders", "id-1\x001800000000", 0, sig, false},
		{"wrong key", otherPub, "g1", "acme-orders", "id-1", expires, sig, false},
		{"nil key", nil, "g1", "acme-orders", "id-1", expires, sig, false},
		{"empty key", ed25519.PublicKey{}, "g1", "acme-orders", "id-1", expires, sig, false},
		{"garbage signature", pub, "g1", "acme-orders", "id-1", expires, "!!not base64!!", false},
		{"empty signature", pub, "g1", "acme-orders", "id-1", expires, "", false},
		{"short signature", pub, "g1", "acme-orders", "id-1", expires, "AAAA", false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := VerifyPendingDelete(c.key, c.group, c.namespace, c.id, c.expires, c.s); got != c.want {
				t.Fatalf("VerifyPendingDelete = %v, want %v", got, c.want)
			}
		})
	}
}

// The signed bytes are a wire contract the directory (PR 2) must build
// byte for byte: the purpose tag, three length-prefixed fields, and the
// expiry as an 8-byte big-endian int64.
func TestPendingDeleteMessageBytes(t *testing.T) {
	want := "statefs/pending-delete/v1\n" +
		"\x00\x00\x00\x02g1" +
		"\x00\x00\x00\x0bacme-orders" +
		"\x00\x00\x00\x04id-1" +
		"\x00\x00\x00\x00\x6b\x49\xd2\x00" // 1_800_000_000

	if got := string(pendingDeleteMessage("g1", "acme-orders", "id-1", 1_800_000_000)); got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

// A ticket minted with the same key never verifies as a pending delete,
// however its body is split across the four fields.
func TestATicketIsNeverAPendingDelete(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	p := Payload{Exp: 1_800_000_000}
	raw, err := Mint(priv, p)
	if err != nil {
		t.Fatal(err)
	}

	body, sigPart, err := split(raw)
	if err != nil {
		t.Fatal(err)
	}

	sig := base64.RawURLEncoding.EncodeToString(sigPart)
	text := string(body)
	for i := 0; i <= len(text); i++ {
		for j := i; j <= len(text); j++ {
			for _, expires := range []int64{0, p.Exp} {
				if VerifyPendingDelete(pub, text[:i], text[i:j], text[j:], expires, sig) {
					t.Fatalf("a ticket signature verified as a pending delete (split %d/%d)", i, j)
				}
			}
		}
	}
}

// The reverse: a pending delete's signature, presented as a ticket over
// exactly the bytes it signed, is refused by Verify.
func TestAPendingDeleteIsNeverATicket(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	sig, err := SignPendingDelete(context.Background(), localSigner{priv}, "g1", "acme-orders", "id-1", 1_800_000_000)
	if err != nil {
		t.Fatal(err)
	}

	message := pendingDeleteMessage("g1", "acme-orders", "id-1", 1_800_000_000)
	raw := base64.RawURLEncoding.EncodeToString(message) + "." + sig
	if _, err := Verify(pub, raw, time.Unix(1_700_000_000, 0), DefaultSkew); err == nil {
		t.Fatal("a pending-delete signature verified as a ticket")
	}
}
