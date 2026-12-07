package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// The member bounds its OWN socket send buffer for a tail (MEMBER_EVENTS_SNDBUF),
// so a reader that has stopped reading can make the kernel hold at most that
// much on the member's behalf, and the write deadline fires once it is full
// — on Linux too, where the kernel would otherwise autotune the buffer to
// megabytes and the deadline would never trip. Nothing is pinned on the
// listener here: the knob does that. The client stops draining (a small
// receive buffer, the peer's side of the story), and the slot must be freed
// within the deadline.
func TestTheMemberBoundsItsOwnSendBufferSoADeadReaderIsClosed(t *testing.T) {
	eng := newEventsTestEngine(t)
	big := strings.Repeat("x", 4096)
	recs := make([]types.Record, 500)
	for i := range recs {
		recs[i] = types.Record{"i": int64(i), "pad": big}
	}
	if _, err := eng.Append(context.Background(), "ns", recs); err != nil {
		t.Fatal(err)
	}
	ev := fastEvents()
	ev.WriteTimeout = 300 * time.Millisecond
	ev.MaxStreams = 1
	ev.SendBuffer = 8 << 10 // the knob under test; the listener is NOT pinned
	srv, slots := eventsServer(t, eng, newTicketGate(nil, nil, admission{}), ev)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/api/v1/state/ns/events", nil)
	resp, err := smallBufferClient().Do(req) // the peer stops draining after a few KiB
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for slots.open() != 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	held := slots.open()
	resp.Body.Close()
	if held != 0 {
		t.Fatalf("with an %d-byte send buffer, a reader that never reads still holds a stream slot after 10s", ev.SendBuffer)
	}
}
