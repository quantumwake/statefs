package replication

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// logLines keeps a log with all levels and answers its lines.
type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logLines) logger() *slog.Logger {
	return slog.New(slog.NewTextHandler(l, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// with answers the lines that have each part.
func (l *logLines) with(parts ...string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var found []string
	for line := range strings.Lines(l.buf.String()) {
		missing := 0
		for _, part := range parts {
			if !strings.Contains(line, part) {
				missing++
			}
		}
		if missing == 0 {
			found = append(found, line)
		}
	}
	return found
}

// TestFollowLogCounts: many follows after a wait make one INFO line in each
// interval, and the counts together are all of them but the newest.
func TestFollowLogCounts(t *testing.T) {
	var lines logLines
	clock := time.Unix(1000, 0)
	l := newFollowLog(lines.logger(), "again")
	l.now = func() time.Time { return clock }

	l.add("follow", false, "namespace", "a")
	l.add("follow", false, "namespace", "b")
	if n := len(lines.with("level=INFO msg=follow")); n != 2 || len(lines.with("msg=again")) != 0 {
		t.Fatalf("%d INFO lines for two new follows, want 2 and no count", n)
	}

	for range 100 {
		l.add("follow", true, "namespace", "a")
	}
	clock = clock.Add(followLogInterval - time.Nanosecond)
	l.add("follow", true, "namespace", "a")
	if got := lines.with("msg=again"); len(got) != 1 || !strings.Contains(got[0], "level=INFO") || !strings.Contains(got[0], "count=1\n") {
		t.Fatalf("the lines with a count: %q, want one at once with count=1", got)
	}
	clock = clock.Add(time.Nanosecond)
	l.add("follow", true, "namespace", "a")
	if got := lines.with("msg=again"); len(got) != 2 || !strings.Contains(got[1], "count=101\n") {
		t.Fatalf("the lines with a count: %q, want a second one with count=101", got)
	}
	if info, debug := len(lines.with("level=INFO msg=follow")), len(lines.with("level=DEBUG msg=follow")); info != 2 || debug != 102 {
		t.Fatalf("%d INFO and %d DEBUG lines of follows, want 2 and 102", info, debug)
	}
}

// TestFollowersThatWaitLogLittle: a follower with a full budget follows again
// and again. Each side writes one INFO line for each namespace, and one with a
// count. A wait is no failure, so there is no WARN line.
func TestFollowersThatWaitLogLittle(t *testing.T) {
	ctx := context.Background()
	const namespaces, rows = 20, 600
	leader, _ := budgetEngine(t, 0)
	follower, _ := budgetEngine(t, 64<<10)
	for i := range namespaces {
		if _, err := leader.Append(ctx, budgetNS(i), makeRecs(0, rows)); err != nil {
			t.Fatal(err)
		}
	}

	var onLeader, onFollower logLines
	feed, conn := startFeed(t, leader)
	feed.subscribes.log = onLeader.logger()
	stop := follow(t, NewFeedClient(conn, follower, "r1", ClientOptions{}, onFollower.logger()))
	defer stop()
	waitFor(t, "the follower to catch up", budgetTestPatience, func() bool {
		for i := range namespaces {
			if head, _ := follower.Head(ctx, budgetNS(i)); head != rows {
				return false
			}
		}
		return true
	})
	stop()

	for side, check := range map[string]struct {
		lines *logLines
		msg   string
	}{"leader": {&onLeader, "feed: subscribe"}, "follower": {&onFollower, "feed: following"}} {
		again := len(check.lines.with("level=DEBUG", check.msg+`"`))
		if again == 0 {
			t.Errorf("%s: no DEBUG line of a follow after a wait", side)
		}
		if n := len(check.lines.with("level=INFO", check.msg+`"`)); n != namespaces {
			t.Errorf("%s: %d INFO lines of follows, want one for each of %d namespaces", side, n, namespaces)
		}
		if n := len(check.lines.with("level=INFO", "count=")); n == 0 || n > 5 {
			t.Errorf("%s: %d lines with a count for %d follows, want one at once and few after it", side, n, again)
		}
		if warn := check.lines.with("level=WARN"); len(warn) > 0 {
			t.Errorf("%s: a wait for room is logged as a failure: %s", side, warn[0])
		}
	}
}

// waitMarks is a feed on which the second Subscribe fails. It keeps, for each
// Subscribe, whether it says that it comes from a wait for room.
type waitMarks struct {
	replicafeedpb.ReplicaFeedClient
	marks chan bool
	calls int
}

func (w *waitMarks) Subscribe(ctx context.Context, req *replicafeedpb.SubscribeRequest, opts ...grpc.CallOption) (grpc.ServerStreamingClient[replicafeedpb.FeedEntry], error) {
	sent, _ := metadata.FromOutgoingContext(ctx)
	w.marks <- len(sent.Get(waitedKey)) > 0
	w.calls++
	if w.calls == 2 {
		return nil, status.Error(codes.Unavailable, "injected: the leader is away")
	}
	return w.ReplicaFeedClient.Subscribe(ctx, req, opts...)
}

// TestOnlyTheFollowAfterAWaitHasTheMark: a follow after a failure is news
// again, also when a wait came some time before it.
func TestOnlyTheFollowAfterAWaitHasTheMark(t *testing.T) {
	const limit = 64 << 10
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leader, _ := budgetEngine(t, 0)
	follower, _ := budgetEngine(t, limit)
	if _, err := leader.Append(ctx, "ns", makeRecs(0, 5)); err != nil {
		t.Fatal(err)
	}
	_, conn := startFeed(t, leader)
	hold := follower.ApplyRoom()
	if !hold.Take(limit) {
		t.Fatal("no room in an empty budget")
	}
	client := NewFeedClient(conn, follower, "r1", ClientOptions{ReconnectBackoff: time.Millisecond}, testLogger())
	feed := &waitMarks{ReplicaFeedClient: client.rpc, marks: make(chan bool, 10)}
	client.rpc = feed
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx, "ns") }()
	waitFor(t, "the namespace to wait", budgetTestPatience, func() bool {
		return follower.WriteBudgetStats().AppliesWaiting == 1
	})
	hold.Release()
	waitFor(t, "the rows", budgetTestPatience, func() bool {
		head, _ := follower.Head(ctx, "ns")
		return head == 5
	})
	cancel()
	<-done
	close(feed.marks)
	var got []bool
	for mark := range feed.marks {
		got = append(got, mark)
	}
	if want := []bool{false, true, false}; !slices.Equal(got, want) {
		t.Fatalf("the marks are %v, want %v: new, after the wait, after the failure", got, want)
	}
}

// TestRoomGoesBackWithAHeartbeat: a stream has room in hand and its rows came
// by another way, a copy of blocks for example. So no row comes. The first
// heartbeat says that it is at the head, and the room goes back.
func TestRoomGoesBackWithAHeartbeat(t *testing.T) {
	const limit = 64 << 10
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leader, _ := budgetEngine(t, 0)
	follower, _ := budgetEngine(t, limit)
	for _, e := range []*engine.Engine{leader, follower} {
		if _, err := e.Append(ctx, "ns", makeRecs(0, 5)); err != nil {
			t.Fatal(err)
		}
	}

	_, conn := startFeed(t, leader)
	room := follower.ApplyRoom()
	if !room.Take(limit / 2) {
		t.Fatal("no room in an empty budget")
	}
	done := make(chan error, 1)
	go func() {
		_, err := NewFeedClient(conn, follower, "r1", ClientOptions{}, testLogger()).followOnce(ctx, "ns", room, true)
		done <- err
	}()
	waitFor(t, "the room to come back", 20*time.Second, func() bool {
		other := follower.ApplyRoom()
		defer other.Release()
		return other.Take(limit - follower.WriteBudgetStats().HeldBytes)
	})
	cancel()
	<-done
}

// TestRoomGoesBackAtTheHead: a stream that has the rows it waited for gives
// the rest of its room back at once. This leader sends no heartbeat in the
// test, which is the other moment for that.
func TestRoomGoesBackAtTheHead(t *testing.T) {
	ctx := context.Background()
	const limit = 64 << 10
	leader, _ := budgetEngine(t, 0)
	follower, _ := budgetEngine(t, limit)
	if _, err := leader.Append(ctx, "ns", makeRecs(0, 5)); err != nil {
		t.Fatal(err)
	}

	_, conn := startFeedWithOptions(t, leader, ServerOptions{PollInterval: 2 * time.Millisecond, HeartbeatInterval: time.Hour})
	hold := follower.ApplyRoom()
	if !hold.Take(limit) {
		t.Fatal("no room in an empty budget")
	}
	stop := follow(t, NewFeedClient(conn, follower, "r1", ClientOptions{}, testLogger()))
	defer stop()
	waitFor(t, "the namespace to wait", budgetTestPatience, func() bool {
		return follower.WriteBudgetStats().AppliesWaiting == 1
	})
	hold.Release()
	waitFor(t, "the rows", budgetTestPatience, func() bool {
		head, _ := follower.Head(ctx, "ns")
		return head == 5
	})
	waitFor(t, "the room of the stream to come back", 20*time.Second, func() bool {
		room := follower.ApplyRoom()
		defer room.Release()
		return room.Take(limit - follower.WriteBudgetStats().HeldBytes)
	})
}
