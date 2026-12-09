package client

import (
	"context"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// The reconnect loop this closes: a namespace was truncated, so its head
// is BELOW where this caller got to. Without the head in the event the
// caller resumes at the same impossible position, re-resolves to the same
// member, and is told `moved` again — for ever, against a member that is
// answering correctly every time.
func TestAMovedWithAHeadResumesWhereTheRowsActuallyAre(t *testing.T) {
	server := fakeTail(t, []string{
		"event: moved\ndata: {\"reason\":\"not_here\",\"head\":12}\n\n",
	}, 0)

	c := &Client{HTTP: server.Client()}
	at, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{From: 900}, func(int64, []types.Record) error { return nil })
	if err != nil {
		t.Fatalf("moved is not an error: %v", err)
	}

	if at != 12 {
		t.Fatalf("resume position = %d, want the member's head 12 — 900 would be told `moved` again", at)
	}
}

// A head AT or ABOVE the caller's position says nothing about where to
// resume: the namespace simply is not here, and the caller keeps its own
// place for whichever member does have it.
func TestAMovedDoesNotDragACallerBackwards(t *testing.T) {
	server := fakeTail(t, []string{
		"event: moved\ndata: {\"reason\":\"not_here\",\"head\":4000}\n\n",
	}, 0)

	c := &Client{HTTP: server.Client()}
	at, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{From: 900}, func(int64, []types.Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	if at != 900 {
		t.Fatalf("resume position = %d, want the caller's own 900", at)
	}
}

// An older member that sends no head still works: the caller keeps its
// position, which is exactly today's behaviour.
func TestAMovedWithoutAHeadKeepsThePosition(t *testing.T) {
	server := fakeTail(t, []string{"event: moved\ndata: {\"reason\":\"not_here\"}\n\n"}, 0)

	c := &Client{HTTP: server.Client()}
	at, err := c.Events(context.Background(), server.URL, "ns", EventsOptions{From: 900}, func(int64, []types.Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	if at != 900 {
		t.Fatalf("resume position = %d, want 900", at)
	}
}
