package listener

import (
	"bufio"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// Drain (installed with http.Server.RegisterOnShutdown) ends each open
// stream with `expired`, the clean end, so its client reconnects from its
// last id; a viewer that arrives after it is refused 503 with Retry-After,
// before the ticket is even looked at.
func TestDrainEndsEveryStreamWithExpiredAndRefusesNewViewers(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{}, src)
	src.append(2, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp := r.get(ctx, "ns", r.mint("ns", "alice", time.Minute), 0, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	rd := bufio.NewReader(resp.Body)
	readEvent := func() string {
		var event string
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				return event + " <" + err.Error() + ">"
			}
			line = strings.TrimRight(line, "\n")
			if line == "" {
				return event
			}
			if v, ok := strings.CutPrefix(line, "event: "); ok {
				event = v
			}
		}
	}
	if e := readEvent(); e != "rows" {
		t.Fatalf("first event %q, want rows", e)
	}

	r.h.Drain()
	r.h.Drain() // twice is harmless
	if e := readEvent(); e != "expired" {
		t.Fatalf("on drain the viewer got %q, want expired", e)
	}
	if _, err := rd.ReadString('\n'); err == nil {
		t.Fatal("the stream stayed open after expired")
	}

	late := r.get(ctx, "ns", "", 0, nil) // not even signed: the drain refuses first
	if status, code := refusal(t, late); status != http.StatusServiceUnavailable || code != "events_proxy_at_capacity" || late.Header.Get("Retry-After") == "" {
		t.Fatalf("after drain: %d %q Retry-After=%q, want 503 events_proxy_at_capacity with Retry-After", status, code, late.Header.Get("Retry-After"))
	}
	waitFor(t, func() bool { return r.h.Stats().Open == 0 }, "the drained slot to be released")
	if st := r.h.Stats(); st.DrainedTotal != 1 || st.ExpiredTotal != 0 {
		t.Fatalf("drained=%d expired=%d, want 1 and 0: a drain is not a ticket expiry", st.DrainedTotal, st.ExpiredTotal)
	}
}

// A viewer still waiting for its upstream to open when the replica drains
// is let go at once with 503, not held until the member answers.
func TestDrainLetsGoOfAViewerWaitingForItsUpstream(t *testing.T) {
	src := &fakeSource{}
	r := newRig(t, Config{}, upstream.Config{}, src)
	r.h.resolve = ResolverFunc(func(ctx context.Context, _ string, _ upstream.Credential) (string, error) {
		<-ctx.Done() // a directory that never answers
		return "", ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.server.URL+"/api/v1/state/ns/events", nil)
	if err := ticket.SignRequest(req, r.mint("ns", "alice", time.Minute), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	got := make(chan int, 1)
	go func() {
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			got <- 0
			return
		}
		resp.Body.Close()
		got <- resp.StatusCode
	}()
	waitFor(t, func() bool { return r.h.Stats().Open == 1 }, "the viewer to take a slot")
	r.h.Drain()
	select {
	case status := <-got:
		if status != http.StatusServiceUnavailable {
			t.Fatalf("status %d, want 503", status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the drain did not let go of a viewer waiting for its upstream")
	}
}
