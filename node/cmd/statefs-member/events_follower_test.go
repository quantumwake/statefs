package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/node"
)

// A follower whose head is below the client's position is behind the feed,
// not a different log: it must not say `moved` (which would send the client
// to re-resolve and, with a head, resume BELOW where it was — re-reading
// rows). It waits, says where it is in the heartbeat, and ships the rows once
// its head passes the position.
func TestAFollowerBehindThePositionWaitsInsteadOfSayingMoved(t *testing.T) {
	eng := newEventsTestEngine(t)
	appendRows(t, eng, "ns", 0, 3)
	mux := http.NewServeMux()
	caps := defaultTestCaps()
	registerStateRoutes(mux, newCapsTestMember(t, eng), eng, newTicketGate(nil, nil, admission{}), caps, &node.ReadMeter{})
	registerEventsRoute(mux, eng, newTicketGate(nil, nil, admission{}), caps, fastEvents(), &node.ReadMeter{}, func() bool { return false })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	resp := openStream(t, ctx, srv, "/api/v1/state/ns/events?from=5", nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HTTP %d", resp.StatusCode)
	}

	// The follower catches up past the client's position a moment later.
	go func() {
		time.Sleep(600 * time.Millisecond)
		appendRows(t, eng, "ns", 3, 4) // head 3 → 7
	}()

	sawHeadBelow, rows := false, 0
	for _, e := range readEvents(t, resp.Body, 6, 8*time.Second) {
		switch e.Event {
		case "moved":
			t.Fatalf("a follower said moved (%s): the client would resume below its own position", e.Data)
		case "head":
			var h struct {
				Head int64 `json:"head"`
			}
			_ = json.Unmarshal([]byte(e.Data), &h)
			if h.Head < 5 {
				sawHeadBelow = true
			}
		case "rows":
			var r struct {
				Offset int64 `json:"offset"`
			}
			_ = json.Unmarshal([]byte(e.Data), &r)
			if r.Offset != 5 {
				t.Fatalf("rows from %d, want the client's own 5", r.Offset)
			}
			rows++
		}
		if rows > 0 {
			break
		}
	}
	if !sawHeadBelow {
		t.Error("the heartbeat never said the follower's head was below the client's position")
	}
	if rows == 0 {
		t.Fatal("no rows arrived once the follower's head passed the position")
	}
}
