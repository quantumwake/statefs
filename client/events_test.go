package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// fakeTail is a member serving a live tail: it writes the frames a test
// hands it, flushing each, and then holds or closes as asked.
func fakeTail(t *testing.T, frames []string, hold time.Duration) *httptest.Server {
	t.Helper()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/events") {
			w.WriteHeader(http.StatusNotFound)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		for _, f := range frames {
			_, _ = w.Write([]byte(f))
			_ = rc.Flush()
		}

		if hold > 0 {
			select {
			case <-r.Context().Done():
			case <-time.After(hold):
			}
		}
	}))

	t.Cleanup(server.Close)
	return server
}

func rowsFrame(id, offset int, body string) string {
	return fmt.Sprintf("id: %d\nevent: rows\ndata: {\"offset\":%d,\"records\":%s}\n\n", id, offset, body)
}

// The point of the call: rows arrive without asking, in order, and the
// position it answers is where a reconnect resumes.
func TestEventsDeliversRowsAndAnswersWhereToResume(t *testing.T) {
	server := fakeTail(t, []string{
		rowsFrame(2, 0, `[{"a":1},{"a":2}]`),
		"event: head\ndata: {\"head\":2}\n\n",
		rowsFrame(3, 2, `[{"a":3}]`),
		"event: expired\ndata: {\"exp\":1}\n\n",
	}, 0)

	c := &Client{HTTP: server.Client()}
	var got []types.Record
	var offsets []int64
	at, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{}, func(offset int64, records []types.Record) error {
		offsets = append(offsets, offset)
		got = append(got, records...)
		return nil
	})
	if err != nil {
		t.Fatalf("events: %v", err)
	}

	if len(got) != 3 {
		t.Fatalf("delivered %d rows, want 3", len(got))
	}

	if offsets[0] != 0 || offsets[1] != 2 {
		t.Fatalf("batch offsets = %v, want [0 2]", offsets)
	}

	if at != 3 {
		t.Fatalf("resume position = %d, want 3", at)
	}
}

// The id is where a reconnect resumes, and it is the member's word, not a
// sum the client works out for itself: a frame whose id disagrees with
// offset+len is the member telling the client where it actually got to.
func TestTheIdIsTheResumePointNotTheClientsArithmetic(t *testing.T) {
	server := fakeTail(t, []string{
		"id: 40\nevent: rows\ndata: {\"offset\":10,\"records\":[{\"a\":1}]}\n\n",
		"event: expired\ndata: {}\n\n",
	}, 0)

	c := &Client{HTTP: server.Client()}
	at, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{From: 10}, func(int64, []types.Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	if at != 40 {
		t.Fatalf("resume position = %d, want the id 40, not offset+len (11)", at)
	}
}

// An int64 past 2^53 must survive the stream, or a sequence number or a
// nanosecond timestamp is silently corrupted — the same trap Scan's
// normalizeNumbers exists for.
func TestEventsKeepsLargeIntegersExact(t *testing.T) {
	server := fakeTail(t, []string{rowsFrame(1, 0, `[{"seq":1785086675490691000}]`), "event: expired\ndata: {}\n\n"}, 0)

	c := &Client{HTTP: server.Client()}
	var seq any
	if _, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{}, func(_ int64, records []types.Record) error {
		seq = records[0]["seq"]
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	if got, ok := seq.(int64); !ok || got != 1785086675490691000 {
		t.Fatalf("seq = %#v, want the exact int64", seq)
	}
}

// A member that does not serve the route says so plainly, so a caller can
// fall back to paging instead of treating it as an outage.
func TestEventsSaysWhenAMemberDoesNotServeIt(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)

	c := &Client{HTTP: server.Client()}
	_, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{}, func(int64, []types.Record) error { return nil })
	if !errors.Is(err, ErrEventsUnsupported) {
		t.Fatalf("err = %v, want ErrEventsUnsupported", err)
	}
}

// An error event carries the member's own classification, so a caller
// branches on the same code the paged read would have given it.
func TestEventsSurfacesTheMembersRefusalCode(t *testing.T) {
	server := fakeTail(t, []string{
		"event: error\ndata: {\"code\":\"over_memory_budget\",\"message\":\"the member's block-load memory budget is in use; retry shortly\"}\n\n",
	}, 0)

	c := &Client{HTTP: server.Client()}
	_, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{}, func(int64, []types.Record) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "over_memory_budget") {
		t.Fatalf("err = %v, want the member's code", err)
	}
}

// Expiry is not a failure: the stream ran out of authority and the caller
// re-opens from where it got to.
func TestAnExpiredStreamIsNotAnErrorAndStopsThere(t *testing.T) {
	// Rows AFTER the expiry, on a connection the member keeps open: a
	// client that treats `expired` as just another unknown event would
	// deliver them, and would be reading on authority that has lapsed.
	server := fakeTail(t, []string{
		rowsFrame(5, 4, `[{"a":1}]`),
		"event: expired\ndata: {\"exp\":1}\n\n",
		rowsFrame(9, 5, `[{"a":2},{"a":3},{"a":4},{"a":5}]`),
	}, 2*time.Second)

	c := &Client{HTTP: server.Client()}
	var rows int
	at, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{From: 4}, func(_ int64, records []types.Record) error {
		rows += len(records)
		return nil
	})
	if err != nil {
		t.Fatalf("an expired stream must not be an error: %v", err)
	}

	if at != 5 {
		t.Fatalf("resume position = %d, want 5", at)
	}

	if rows != 1 {
		t.Fatalf("delivered %d rows, want the 1 that came before the expiry", rows)
	}
}

// The caller's own cancellation ends the tail without an error, so a
// listener that is asked to stop does not look like a fault.
func TestACancelledTailEndsQuietly(t *testing.T) {
	server := fakeTail(t, []string{rowsFrame(1, 0, `[{"a":1}]`)}, 5*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{HTTP: server.Client()}
	var once sync.Once
	at, err := c.Events(ctx, server.URL, "ns", EventsOptions{}, func(int64, []types.Record) error {
		once.Do(cancel)
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want nil or context.Canceled", err)
	}

	if at != 1 {
		t.Fatalf("resume position = %d, want 1", at)
	}
}

// fn's own error stops the stream and reaches the caller unchanged.
func TestTheConsumersErrorStopsTheTail(t *testing.T) {
	server := fakeTail(t, []string{rowsFrame(1, 0, `[{"a":1}]`), rowsFrame(2, 1, `[{"a":2}]`)}, time.Second)

	boom := errors.New("the consumer said stop")
	c := &Client{HTTP: server.Client()}
	var seen int
	_, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{}, func(int64, []types.Record) error {
		seen++
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the consumer's own error", err)
	}

	if seen != 1 {
		t.Fatalf("the consumer saw %d batches after saying stop, want 1", seen)
	}
}

// An event this client does not know is skipped, not fatal: the member may
// add one without breaking a client that has not been rebuilt.
func TestAnUnknownEventIsSkipped(t *testing.T) {
	server := fakeTail(t, []string{
		"event: weather\ndata: {\"sky\":\"clear\"}\n\n",
		rowsFrame(1, 0, `[{"a":1}]`),
		"event: expired\ndata: {}\n\n",
	}, 0)

	c := &Client{HTTP: server.Client()}
	var rows int
	at, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{}, func(_ int64, records []types.Record) error {
		rows += len(records)
		return nil
	})
	if err != nil {
		t.Fatalf("an unknown event ended the stream: %v", err)
	}

	if rows != 1 || at != 1 {
		t.Fatalf("rows=%d at=%d, want 1 and 1", rows, at)
	}
}
