package main

// events_life_test.go — the two things the live tail needs that its own
// oracles did not cover: a stream on an OPEN data plane still ends, and
// the real client reads the real route.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/types"
)

// A member with no directory has no verifier, so a stream there carries no
// ticket and no expiry. It must still end: a held connection, a goroutine
// and a slot kept for ever on authority nobody checked is the one shape
// this route must not have.
func TestAStreamOnAnOpenDataPlaneStillEnds(t *testing.T) {
	eng := newEventsTestEngine(t)
	ns := "openplane-ns"
	appendRows(t, eng, ns, 0, 1)

	ev := fastEvents()
	ev.Heartbeat = 20 * time.Millisecond
	ev.MaxLife = 300 * time.Millisecond
	// A nil verifier IS the open data plane.
	srv, slots := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp := openStream(t, ctx, srv, "/api/v1/state/"+ns+"/events?from=0", nil)
	defer resp.Body.Close()

	var expired bool
	for _, e := range readEvents(t, resp.Body, 200, 5*time.Second) {
		if e.Event == "expired" {
			expired = true
			break
		}
	}

	if !expired {
		t.Fatal("an open data plane held the stream past its max life")
	}

	deadline := time.Now().Add(3 * time.Second)
	for slots.open() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if n := slots.open(); n != 0 {
		t.Fatalf("%d slots still held after the stream ended", n)
	}
}

// The two halves against each other. Every other oracle drives one half
// with a hand-written other half: these tests read SSE with a reader
// written here, and client/events_test.go is fed by a member written
// there. A protocol each end reads its own way passes both and fails in
// production.
func TestTheClientTailsTheRealMemberRoute(t *testing.T) {
	eng := newEventsTestEngine(t)
	ns := "e2e-ns"
	appendRows(t, eng, ns, 0, 2)

	ev := fastEvents()
	ev.Heartbeat = 50 * time.Millisecond
	srv, slots := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var mu sync.Mutex
	var seen []types.Record
	rows := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(seen)
	}

	done := make(chan struct{})
	var at int64
	var tailErr error
	go func() {
		defer close(done)
		c := &client.Client{HTTP: srv.Client()}
		at, tailErr = c.Events(ctx, srv.URL, ns, client.EventsOptions{}, func(_ int64, records []types.Record) error {
			mu.Lock()
			seen = append(seen, records...)
			mu.Unlock()
			return nil
		})
	}()

	waitFor := func(want int, why string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for rows() < want && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}

		if got := rows(); got < want {
			t.Fatalf("%s: %d rows arrived, want %d", why, got, want)
		}
	}

	waitFor(2, "the rows already in the namespace")

	// The point of a tail: nobody asked for this row.
	appendRows(t, eng, ns, 2, 1)
	waitFor(3, "a row appended while the tail was open")

	appendRows(t, eng, ns, 3, 20)
	waitFor(23, "a burst appended while the tail was open")

	mu.Lock()
	for i, r := range seen {
		if got, ok := r["i"].(int64); !ok || got != int64(i) {
			t.Fatalf("row %d = %v: the tail lost or reordered rows", i, r)
		}
	}
	mu.Unlock()

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the tail did not end when its context was cancelled")
	}

	if tailErr != nil && !errors.Is(tailErr, context.Canceled) {
		t.Fatalf("tail ended with %v", tailErr)
	}

	if at < 23 {
		t.Fatalf("the tail reported position %d, want at least 23", at)
	}

	deadline := time.Now().Add(3 * time.Second)
	for slots.open() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}

	if n := slots.open(); n != 0 {
		t.Fatalf("%d slots still held after the client went away", n)
	}
}

// The fallback, end to end: a member with the route off tells the real
// client so, and the client says ErrEventsUnsupported rather than making
// it look like an outage.
func TestTheClientLearnsAMemberDoesNotTail(t *testing.T) {
	eng := newEventsTestEngine(t)
	ns := "off-ns"
	appendRows(t, eng, ns, 0, 1)

	ev := fastEvents()
	ev.MaxStreams = 0
	mux := http.NewServeMux()
	caps := defaultTestCaps()
	registerStateRoutes(mux, newCapsTestMember(t, eng), eng, newTicketGate(nil, nil, admission{}), caps, &node.ReadMeter{})
	registerEventsRoute(mux, eng, newTicketGate(nil, nil, admission{}), caps, ev, &node.ReadMeter{}, func() bool { return true })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	c := &client.Client{HTTP: srv.Client()}
	_, err := c.Events(context.Background(), srv.URL, ns, client.EventsOptions{}, func(int64, []types.Record) error { return nil })
	if !errors.Is(err, client.ErrEventsUnsupported) {
		t.Fatalf("err = %v, want ErrEventsUnsupported", err)
	}
}
