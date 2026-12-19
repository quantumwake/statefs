package listener

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/proxy/pkg/upstream"
)

// RFC-0027 §10 step 1: PROXY_UPSTREAM_MAX=0 is the off switch. With the
// upstream side off, the route is not served even when PROXY_DOWNSTREAM_MAX
// is set, so a client's 404 sends it to a member (ErrEventsUnsupported).
// Before, the route was served and every viewer got 503
// events_upstream_unavailable, which a client retries against this proxy.
func TestTheUpstreamOffSwitchAlsoLeavesTheRouteUnserved(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	off := upstream.New(upstream.Config{MaxUpstreams: 0}, &fakeSource{})
	h, err := New(Config{MaxDownstream: 64}, ticket.NewVerifier(pub, time.Second), off, nil)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	if h.Register(mux) {
		t.Fatal("PROXY_UPSTREAM_MAX 0 must leave the route unserved")
	}
	server := httptest.NewServer(mux)
	defer server.Close()
	_, err = (&client.Client{HTTP: server.Client()}).Events(context.Background(), server.URL, "ns", client.EventsOptions{}, func(int64, []types.Record) error { return nil })
	if !errors.Is(err, client.ErrEventsUnsupported) {
		t.Fatalf("upstream off: %v, want ErrEventsUnsupported (404)", err)
	}
}
