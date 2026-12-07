package replication

// active_streams_test.go pins FeedServer.ActiveStreams — the counter
// ServerOptions.IdleEvict is observed through, and the member's
// `feed_streams` status field. The property that matters is BALANCE: the
// increment sits after Subscribe's door checks and is paired with a
// deferred decrement, so every return path — the early argument and
// fencing refusals, a peer that goes away, and an idle eviction — must
// leave the count exactly where it started.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// startFeedWithOptions is startFeed with the caller's own ServerOptions —
// these tests need IdleEvict, which startFeed's fixed options do not set.
func startFeedWithOptions(t *testing.T, e *engine.Engine, opts ServerOptions) (*FeedServer, *grpc.ClientConn) {
	t.Helper()

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	fs := NewFeedServer(e, opts, testLogger())
	replicafeedpb.RegisterReplicaFeedServer(srv, fs)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}

	t.Cleanup(func() { _ = conn.Close() })
	return fs, conn
}

// feedTerm answers the server's current term, which every Subscribe must
// carry to get past the fencing check (a fresh FeedServer starts at 1, not
// 0, so no test may hard-code it).
func feedTerm(t *testing.T, raw replicafeedpb.ReplicaFeedClient, ns string) uint64 {
	t.Helper()

	hs, err := raw.Handshake(context.Background(), &replicafeedpb.HandshakeRequest{Namespace: ns, Member: "probe", Head: 0})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}

	return hs.Term
}

// stillZero fails unless the count is zero now and stays zero over a short
// settle — a leak that is merely LATE is still a leak.
func stillZero(t *testing.T, fs *FeedServer, what string) {
	t.Helper()

	deadline := time.Now().Add(100 * time.Millisecond)
	for time.Now().Before(deadline) {
		if n := fs.ActiveStreams(); n != 0 {
			t.Fatalf("ActiveStreams = %d after %s, want 0", n, what)
		}

		time.Sleep(5 * time.Millisecond)
	}
}

// TestActiveStreamsNotIncrementedByRefusedSubscribes: the two checks at
// Subscribe's door return BEFORE the counter is touched, so a refused
// subscribe must not register as an open stream. A follower retrying
// against a fenced primary would otherwise inflate the count without
// bound.
func TestActiveStreamsNotIncrementedByRefusedSubscribes(t *testing.T) {
	ctx := context.Background()
	primary, _ := newEngine(t, 100000)

	fs, conn := startFeedWithOptions(t, primary, ServerOptions{
		PollInterval: time.Millisecond, IdleMaxWait: 5 * time.Millisecond,
	})
	raw := replicafeedpb.NewReplicaFeedClient(conn)

	if n := fs.ActiveStreams(); n != 0 {
		t.Fatalf("ActiveStreams = %d at rest, want 0", n)
	}

	term := feedTerm(t, raw, "ns")

	// A missing member: InvalidArgument, before the counter.
	bad, err := raw.Subscribe(ctx, &replicafeedpb.SubscribeRequest{Namespace: "ns", Member: "", Term: term, From: 0})
	if err != nil {
		t.Fatalf("subscribe call: %v", err)
	}

	if _, err := bad.Recv(); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("empty member = %v, want InvalidArgument", err)
	}

	stillZero(t, fs, "a subscribe refused for a missing member")

	// A stale term: FailedPrecondition, also before the counter.
	fenced, err := raw.Subscribe(ctx, &replicafeedpb.SubscribeRequest{Namespace: "ns", Member: "r1", Term: term + 99, From: 0})
	if err != nil {
		t.Fatalf("subscribe call: %v", err)
	}

	if _, err := fenced.Recv(); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("stale term = %v, want FailedPrecondition", err)
	}

	stillZero(t, fs, "a subscribe refused for a stale term")
}

// TestActiveStreamsRisesThenFallsOnIdleEviction walks one stream through
// its whole life: counted while it ships and heartbeats, back to zero the
// instant the idle eviction ends it — which is exactly what an operator
// reads off `feed_streams`.
func TestActiveStreamsRisesThenFallsOnIdleEviction(t *testing.T) {
	ctx := context.Background()
	primary, _ := newEngine(t, 100000)

	if _, err := primary.Append(ctx, "ns", makeRecs(0, 10)); err != nil {
		t.Fatal(err)
	}

	fs, conn := startFeedWithOptions(t, primary, ServerOptions{
		PollInterval: time.Millisecond, IdleMaxWait: 5 * time.Millisecond,
		HeartbeatInterval: 500 * time.Millisecond, IdleEvict: 200 * time.Millisecond,
	})
	raw := replicafeedpb.NewReplicaFeedClient(conn)

	stream, err := raw.Subscribe(ctx, &replicafeedpb.SubscribeRequest{
		Namespace: "ns", Member: "r1", Term: feedTerm(t, raw, "ns"), From: 0,
	})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	if _, err := stream.Recv(); err != nil {
		t.Fatalf("first batch: %v", err)
	}

	waitFor(t, "the stream to be counted open", 2*time.Second, func() bool {
		return fs.ActiveStreams() == 1
	})

	// Nothing more is written, so the ship loop idles out and the server
	// closes the stream cleanly — the client sees an ordinary end, not an
	// error.
	if _, err := stream.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("stream end = %v, want io.EOF (a clean server-side close)", err)
	}

	waitFor(t, "the evicted stream to stop being counted", 2*time.Second, func() bool {
		return fs.ActiveStreams() == 0
	})

	stillZero(t, fs, "the idle eviction")
}

// TestActiveStreamsBalancedAcrossConcurrentStreams runs many streams at
// once over distinct namespaces and ends them all by cancelling the peer
// side — the "follower gone" return path. Under -race this also exercises
// the counter itself for concurrent increment/decrement.
func TestActiveStreamsBalancedAcrossConcurrentStreams(t *testing.T) {
	const streams = 8
	ctx := context.Background()
	primary, _ := newEngine(t, 100000)

	for i := range streams {
		if _, err := primary.Append(ctx, fmt.Sprintf("ns-%d", i), makeRecs(0, 5)); err != nil {
			t.Fatal(err)
		}
	}

	fs, conn := startFeedWithOptions(t, primary, ServerOptions{
		PollInterval: time.Millisecond, IdleMaxWait: 5 * time.Millisecond,
		HeartbeatInterval: time.Second,
	})
	raw := replicafeedpb.NewReplicaFeedClient(conn)

	term := feedTerm(t, raw, "ns-0")
	sctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup

	for i := range streams {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()

			s, err := raw.Subscribe(sctx, &replicafeedpb.SubscribeRequest{
				Namespace: fmt.Sprintf("ns-%d", i), Member: fmt.Sprintf("r%d", i), Term: term, From: 0,
			})
			if err != nil {
				return
			}

			for {
				if _, err := s.Recv(); err != nil {
					return
				}
			}
		}(i)
	}

	waitFor(t, "every stream to be counted open", 5*time.Second, func() bool {
		return fs.ActiveStreams() == streams
	})

	cancel()
	wg.Wait()

	waitFor(t, "every departed stream to stop being counted", 5*time.Second, func() bool {
		return fs.ActiveStreams() == 0
	})

	stillZero(t, fs, "every peer going away")
}
