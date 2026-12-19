package member

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// silentMember accepts TCP connections and never answers a status line.
// It holds each connection until the test ends.
func silentMember(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { <-done; c.Close() }()
		}
	}()
	return "http://" + ln.Addr().String()
}

// A member that accepts the connection and never answers ends the tail at
// the response-header timeout. Before, the proxy waited for as long as the
// viewer did (the ingress allows 360 s), and the viewer held a downstream
// slot all that time.
func TestAMemberThatNeverAnswersEndsTheTailAtTheHeaderTimeout(t *testing.T) {
	_, _, priv := rig(t)
	s := &Source{Replica: "r1", HeaderTimeout: 200 * time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	started := time.Now()
	opened := false
	_, err := s.Tail(ctx, silentMember(t), "ns", 0, credFor(t, priv, "alice", "ns"), func() { opened = true }, func(int64, []types.Record) error { return nil })
	if err == nil || ctx.Err() != nil {
		t.Fatalf("tail: err=%v ctx=%v, want the header timeout before the caller gave up", err, ctx.Err())
	}
	if d := time.Since(started); d > 2*time.Second {
		t.Fatalf("the tail waited %v on a silent member, want about 200ms", d)
	}
	if opened {
		t.Fatal("opened fired with no status line")
	}
}

// The default transport carries the documented 30 s response-header
// timeout, and one transport is shared by every tail and page, so the
// connection pool is reused.
func TestTheDefaultTransportHasTheDocumentedHeaderTimeout(t *testing.T) {
	s := &Source{}
	tr, ok := s.transport().(*http.Transport)
	if !ok {
		t.Fatalf("transport is %T, want *http.Transport", s.transport())
	}
	if tr.ResponseHeaderTimeout != DefaultHeaderTimeout || DefaultHeaderTimeout != 30*time.Second {
		t.Fatalf("response-header timeout = %v, want %v (30s)", tr.ResponseHeaderTimeout, DefaultHeaderTimeout)
	}
	if s.transport() != s.transport() {
		t.Fatal("each call built a new transport; the connection pool would not be reused")
	}
	custom := &http.Client{Transport: &http.Transport{}}
	if (&Source{HTTP: custom}).transport() != custom.Transport {
		t.Fatal("a caller's own client transport must be used as given")
	}
	if (&Source{HTTP: &http.Client{}}).transport() != http.DefaultTransport {
		t.Fatal("a caller's client without a transport uses the default one")
	}
}
