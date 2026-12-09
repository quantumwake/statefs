package ticket

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func keypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}

	return pub, priv
}

func TestMintVerifyRoundTrip(t *testing.T) {
	pub, priv := keypair(t)
	now := time.Now()
	p := Payload{Sub: "alice", User: "u1", Tenant: "acme", Namespace: "ns1",
		Verbs: []string{VerbRead, VerbWrite}, Exp: now.Add(5 * time.Minute).Unix()}

	raw, err := Mint(priv, p)
	if err != nil {
		t.Fatal(err)
	}

	got, err := Verify(pub, raw, now, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	if got.Namespace != "ns1" || got.Tenant != "acme" || !got.HasVerb(VerbWrite) {
		t.Fatalf("payload mismatch: %+v", got)
	}
}

// TestMintVerifyRoundTripCarriesActor is RFC-0019 amendment §17's own
// ticket oracle (D-A12): a ticket minted from an act_as token carries
// Act/ActMembership through Mint/Verify AND through the member-side
// Verifier (VerifyRequest, the offline gate a member actually runs) —
// the audit story ("who acted, and on whose behalf") depends on the
// namespace's own append/scan log being able to read these back off the
// verified payload, not just the raw JSON. A ticket minted WITHOUT them
// (the ordinary, non-act_as case) must round-trip to the empty string,
// never crash or substitute a placeholder.
func TestMintVerifyRoundTripCarriesActor(t *testing.T) {
	pub, priv := keypair(t)
	now := time.Now()
	p := Payload{Sub: "alice", User: "u1", Tenant: "acme", Namespace: "ns1",
		Verbs: []string{VerbRead, VerbWrite}, Exp: now.Add(5 * time.Minute).Unix(),
		Act: "app-1", ActMembership: "cm-1"}

	raw, err := Mint(priv, p)
	if err != nil {
		t.Fatal(err)
	}

	got, err := Verify(pub, raw, now, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	if got.Act != "app-1" || got.ActMembership != "cm-1" {
		t.Fatalf("payload lost the actor: %+v", got)
	}

	v := NewVerifier(pub, 30*time.Second)
	req := httptest.NewRequest("GET", "/x", nil)
	req.Header.Set(HeaderTicket, raw)
	body := []byte{}
	sum := sha256.Sum256(body)
	ts := now.Unix()
	key, err := MACKey(raw)
	if err != nil {
		t.Fatal(err)
	}

	nonce := "n1"
	mac := ComputeMAC(key, req.Method, req.URL.Path, sum[:], ts, nonce)
	req.Header.Set(HeaderTS, strconv.FormatInt(ts, 10))
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderMAC, mac)

	verified, err := v.VerifyRequest(req, "ns1", VerbRead, body, now)
	if err != nil {
		t.Fatalf("VerifyRequest: %v", err)
	}

	if verified.Act != "app-1" || verified.ActMembership != "cm-1" {
		t.Fatalf("VerifyRequest lost the actor: %+v", verified)
	}

	// The ordinary (non-act_as) case: no actor at all, and it must not be
	// synthesized from nothing.
	plain, _ := Mint(priv, Payload{Namespace: "ns1", Verbs: []string{VerbRead}, Exp: now.Add(time.Minute).Unix()})
	gotPlain, err := Verify(pub, plain, now, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}

	if gotPlain.Act != "" || gotPlain.ActMembership != "" {
		t.Fatalf("an ordinary ticket must carry no actor, got %+v", gotPlain)
	}
}

func TestVerifyRefusals(t *testing.T) {
	pub, priv := keypair(t)
	otherPub, _ := keypair(t)
	now := time.Now()
	raw, _ := Mint(priv, Payload{Namespace: "ns1", Verbs: []string{VerbRead}, Exp: now.Add(time.Minute).Unix()})

	if _, err := Verify(otherPub, raw, now, 0); err == nil {
		t.Fatal("wrong key accepted")
	}

	expired, _ := Mint(priv, Payload{Namespace: "ns1", Exp: now.Add(-2 * time.Minute).Unix()})
	if _, err := Verify(pub, expired, now, 30*time.Second); err == nil {
		t.Fatal("expired ticket accepted")
	}

	// Inside skew: just-expired still passes.
	edge, _ := Mint(priv, Payload{Namespace: "ns1", Exp: now.Add(-10 * time.Second).Unix()})
	if _, err := Verify(pub, edge, now, 30*time.Second); err != nil {
		t.Fatal("skew window not honored")
	}

	for _, bad := range []string{"", "x", "a.b", raw + "tampered"} {
		if _, err := Verify(pub, bad, now, 0); err == nil {
			t.Fatalf("malformed %q accepted", bad)
		}
	}
}

func TestMACKeyDeterministicPerTicket(t *testing.T) {
	_, priv := keypair(t)
	now := time.Now()
	a, _ := Mint(priv, Payload{Namespace: "ns1", Exp: now.Add(time.Minute).Unix()})
	b, _ := Mint(priv, Payload{Namespace: "ns2", Exp: now.Add(time.Minute).Unix()})

	ka1, _ := MACKey(a)
	ka2, _ := MACKey(a)
	kb, _ := MACKey(b)
	if !bytes.Equal(ka1, ka2) {
		t.Fatal("MACKey not deterministic")
	}

	if bytes.Equal(ka1, kb) {
		t.Fatal("distinct tickets derived the same MAC key")
	}
}

func TestComputeMACBindsEveryField(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	body := sha256.Sum256([]byte("[]"))
	base := ComputeMAC(key, "POST", "/api/v1/state/ns1", body[:], 100, "n1")

	other := sha256.Sum256([]byte("[1]"))
	for name, mac := range map[string]string{
		"method": ComputeMAC(key, "GET", "/api/v1/state/ns1", body[:], 100, "n1"),
		"path":   ComputeMAC(key, "POST", "/api/v1/state/ns2", body[:], 100, "n1"),
		"body":   ComputeMAC(key, "POST", "/api/v1/state/ns1", other[:], 100, "n1"),
		"ts":     ComputeMAC(key, "POST", "/api/v1/state/ns1", body[:], 101, "n1"),
		"nonce":  ComputeMAC(key, "POST", "/api/v1/state/ns1", body[:], 100, "n2"),
	} {
		if mac == base {
			t.Fatalf("MAC did not bind %s", name)
		}
	}

	if !CheckMAC(key, "POST", "/api/v1/state/ns1", body[:], 100, "n1", base) {
		t.Fatal("CheckMAC rejected its own MAC")
	}
}

func TestVerifierAuthorize(t *testing.T) {
	pub, priv := keypair(t)
	now := time.Now()
	v := NewVerifier(pub, 30*time.Second)

	raw, _ := Mint(priv, Payload{Sub: "alice", Tenant: "acme", Namespace: "ns1",
		Verbs: []string{VerbWrite}, Exp: now.Add(5 * time.Minute).Unix()})
	body := []byte(`[{"a":1}]`)
	key, _ := MACKey(raw)
	sum := sha256.Sum256(body)

	req := httptest.NewRequest("POST", "/api/v1/state/ns1", bytes.NewReader(body))
	if err := SignRequest(req, raw, body, now); err != nil {
		t.Fatal(err)
	}

	if err := v.Authorize(req, "ns1", VerbWrite, body, now); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}

	// Replay of the identical MAC is refused.
	if err := v.Authorize(req, "ns1", VerbWrite, body, now); err == nil {
		t.Fatal("replay accepted")
	}

	// Wrong namespace / missing verb / stale ts / tampered body all refuse.
	req2 := httptest.NewRequest("POST", "/api/v1/state/ns2", bytes.NewReader(body))
	req2.Header = req.Header.Clone()
	if err := v.Authorize(req2, "ns2", VerbWrite, body, now); err == nil {
		t.Fatal("namespace mismatch accepted")
	}

	if err := v.Authorize(req, "ns1", VerbRead, body, now); err == nil {
		t.Fatal("missing verb accepted")
	}

	stale := httptest.NewRequest("POST", "/api/v1/state/ns1", bytes.NewReader(body))
	staleTS := now.Add(-2 * time.Minute).Unix()
	stale.Header.Set(HeaderTicket, raw)
	stale.Header.Set(HeaderTS, strconv.FormatInt(staleTS, 10))
	stale.Header.Set(HeaderNonce, "n-stale")
	stale.Header.Set(HeaderMAC, ComputeMAC(key, "POST", "/api/v1/state/ns1", sum[:], staleTS, "n-stale"))
	if err := v.Authorize(stale, "ns1", VerbWrite, body, now); err == nil {
		t.Fatal("stale timestamp accepted")
	}

	if err := v.Authorize(req, "ns1", VerbWrite, []byte(`[{"a":2}]`), now); err == nil {
		t.Fatal("tampered body accepted")
	}
}
