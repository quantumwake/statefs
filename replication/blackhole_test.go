// blackhole_test.go pins STAB-REP-5: a leader host
// that vanishes WITHOUT a RST must not wedge the follower's stop. The feed
// client's marks stream is on a detached context and its graceful close
// (CloseAndRecv) ran before the cancel, so on a blackholed transport the
// close blocked until the kernel TCP timeout — and stopFollower, and with
// it the newly promoted member's enactPromotion, blocked behind it.
package replication

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// blackholeConn is a net.Conn that, once frozen, swallows every write and
// never delivers another byte — a peer whose host is gone, with no RST to
// say so. Close still works (the local side can always give up).
type blackholeConn struct {
	net.Conn
	frozen *atomic.Bool
	dead   chan struct{}
}

func (c *blackholeConn) Read(b []byte) (int, error) {
	if c.frozen.Load() {
		<-c.dead
		return 0, net.ErrClosed
	}

	return c.Conn.Read(b)
}

func (c *blackholeConn) Write(b []byte) (int, error) {
	if c.frozen.Load() {
		return len(b), nil // swallowed: the bytes go nowhere, no error
	}

	return c.Conn.Write(b)
}

func (c *blackholeConn) Close() error {
	select {
	case <-c.dead:
	default:
		close(c.dead)
	}

	return c.Conn.Close()
}

// startBlackholeFeed is startFeed with a dialer whose connections can be
// frozen. Keepalive is left OFF here on purpose: the test pins the bounded
// close on its own, not the transport probe (which is a second, slower
// line of defence with a 10s+5s cadence).
func startBlackholeFeed(t *testing.T, e *engine.Engine) (*grpc.ClientConn, *atomic.Bool) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	fs := NewFeedServer(e, ServerOptions{PollInterval: 2 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond}, testLogger())
	replicafeedpb.RegisterReplicaFeedServer(srv, fs)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	var frozen atomic.Bool
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			raw, err := lis.DialContext(ctx)
			if err != nil {
				return nil, err
			}

			return &blackholeConn{Conn: raw, frozen: &frozen, dead: make(chan struct{})}, nil
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return conn, &frozen
}

// TestRunStopsPromptlyWhenTheLeaderIsBlackholed: a follower is caught up,
// then its leader's host vanishes silently. Cancelling Run must return
// within the marks-close bound plus a little — not after a TCP timeout.
func TestRunStopsPromptlyWhenTheLeaderIsBlackholed(t *testing.T) {
	ctx := context.Background()
	primary, _ := newEngine(t, 50)
	replica, _ := newEngine(t, 50)
	conn, frozen := startBlackholeFeed(t, primary)

	const ns = "bh"
	if _, err := primary.Append(ctx, ns, makeRecs(0, 20)); err != nil {
		t.Fatal(err)
	}

	client := NewFeedClient(conn, replica, "r1", ClientOptions{
		ReconnectBackoff:  10 * time.Millisecond,
		MarksCloseTimeout: 500 * time.Millisecond,
	}, testLogger())

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- client.Run(runCtx, ns) }()
	waitFor(t, "replica caught up", 30*time.Second, func() bool {
		h, _ := replica.Head(ctx, ns)
		return h == 20
	})

	// The leader's host is gone. No RST, no EOF: reads hang, writes vanish.
	frozen.Store(true)

	stop()
	select {
	case err := <-done:
		if err != nil && err != context.Canceled {
			t.Fatalf("Run returned an unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return within 5s of cancellation against a blackholed leader: the marks-stream close is unbounded (this is what wedged enactPromotion)")
	}
}
