package main

// events_fairshare_test.go — one identity may not take the member.
//
// The gate's fair-share ceiling bounds a caller's request RATE. A stream is
// ONE request that then lives for minutes, so a caller can sit inside its
// rate share and still hold every slot the member has — starving readers of
// other tenants' namespaces with nothing but a valid grant of its own.

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
)

func TestOneIdentityCannotHoldEveryStream(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns-a", 0, 1)
	appendRows(t, eng, "ns-b", 0, 1)

	ev := fastEvents()
	ev.MaxStreams = 8      // the member has room
	ev.MaxPerNamespace = 8 // the namespace has room
	ev.MaxPerIdentity = 1  // one identity does not
	srv, slots := eventsServer(t, eng, newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{}), ev)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	open := func(who, ns string) *http.Response {
		t.Helper()
		now := time.Now()
		raw, err := ticket.Mint(priv, ticket.Payload{
			User: who, Sub: who, Namespace: ns, Tenant: "t",
			Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
		if err != nil {
			t.Fatal(err)
		}

		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/state/"+ns+"/events?from=0", nil)
		if err := ticket.SignRequest(req, raw, nil, now); err != nil {
			t.Fatal(err)
		}

		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		return resp
	}

	first := open("greedy", "ns-a")
	defer first.Body.Close()
	if first.StatusCode != http.StatusOK {
		t.Fatalf("the first stream = %d, want 200", first.StatusCode)
	}

	// The same identity, a DIFFERENT namespace: the member and the
	// namespace both have room, so only the per-identity bound can refuse
	// this — and it must, or one grant reaches every slot.
	second := open("greedy", "ns-b")
	defer second.Body.Close()
	if second.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("a second stream for the same identity = %d, want 503", second.StatusCode)
	}

	if second.Header.Get("Retry-After") == "" {
		t.Fatal("a refusal at a cap must say when to retry")
	}

	// Another tenant's identity is unaffected: that is the whole point.
	other := open("polite", "ns-b")
	defer other.Body.Close()
	if other.StatusCode != http.StatusOK {
		t.Fatalf("another identity was refused too (%d): the bound is starving the innocent", other.StatusCode)
	}

	if n := slots.open(); n != 2 {
		t.Fatalf("streams open = %d, want 2 (one each)", n)
	}
}

// The bound must release: an identity that closes a stream can open
// another, or a long-lived seat would lock itself out for the process's
// life.
func TestAnIdentitysSlotComesBackWhenItsStreamEnds(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns-a", 0, 1)

	ev := fastEvents()
	ev.MaxPerIdentity = 1
	srv, slots := eventsServer(t, eng, newTicketGate(ticket.NewVerifier(pub, 30*time.Second), nil, admission{}), ev)

	open := func(ctx context.Context) *http.Response {
		t.Helper()
		now := time.Now()
		raw, _ := ticket.Mint(priv, ticket.Payload{
			User: "seat", Sub: "seat", Namespace: "ns-a", Tenant: "t",
			Verbs: []string{ticket.VerbRead}, Exp: now.Add(time.Minute).Unix()})
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/state/ns-a/events?from=0", nil)
		_ = ticket.SignRequest(req, raw, nil, now)
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}

		return resp
	}

	ctx, cancel := context.WithCancel(context.Background())
	first := open(ctx)
	if first.StatusCode != http.StatusOK {
		t.Fatalf("first = %d, want 200", first.StatusCode)
	}

	cancel()
	first.Body.Close()

	deadline := time.Now().Add(3 * time.Second)
	for slots.open() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	again := open(context.Background())
	defer again.Body.Close()
	if again.StatusCode != http.StatusOK {
		t.Fatalf("after its stream ended, the same identity = %d, want 200", again.StatusCode)
	}
}

// An open data plane has no verifier and therefore no subject, so every
// stream would share one empty bucket: bounding that would turn a
// per-identity cap into a second, much smaller member cap on a dev rig.
func TestAnOpenDataPlaneIsNotBoundedPerIdentity(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 1)

	ev := fastEvents()
	ev.MaxPerIdentity = 1
	srv, slots := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for i := range 2 {
		resp := openStream(t, ctx, srv, "/api/v1/state/ns/events?from=0", nil)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream %d on an open plane = %d, want 200", i+1, resp.StatusCode)
		}
	}

	if n := slots.open(); n != 2 {
		t.Fatalf("streams open = %d, want 2", n)
	}
}
