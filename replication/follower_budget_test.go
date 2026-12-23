package replication

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// follower_budget_test.go pins what a follower does when its write budget is
// full: the feed waits, holds nothing in that time, and goes on at the same
// row. Each test has a real leader and a real follower with the wire between
// them.

const budgetTestPatience = 3 * time.Minute

// budgetEngine is a member's engine in small. Nothing but the write-budget
// relief makes room in it: no other limit rotates a segment.
func budgetEngine(t *testing.T, budgetBytes int64, more ...func(*engine.Config)) (*engine.Engine, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.WALSync = "off"
	cfg.WALRetainUnacked = true
	cfg.SegmentMaxAge = time.Hour
	cfg.WriteBudgetBytes = budgetBytes
	for _, set := range more {
		set(&cfg)
	}
	e, err := engine.NewEngine(cfg, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	return e, cfg.LocalPath
}

func budgetNS(i int) string { return fmt.Sprintf("ns-%03d", i) }

// follow runs FollowAll until the returned function stops it.
func follow(t *testing.T, c *FeedClient) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		err := c.FollowAll(ctx, 20*time.Millisecond)
		if ctx.Err() == nil {
			t.Errorf("the follower ended by itself: %v", err)
		}
		done <- err
	}()
	var once sync.Once
	return func() { once.Do(func() { stopAndCheck(t, cancel, done) }) }
}

// watchBudget fails the test if e holds more than its limit at any look, and
// answers the most it saw when stopped.
func watchBudget(t *testing.T, e *engine.Engine) (stop func() int64) {
	t.Helper()
	quit, done := make(chan struct{}), make(chan int64)
	go func() {
		var most int64
		for {
			stats := e.WriteBudgetStats()
			if stats.HeldBytes > max(stats.LimitBytes, most) {
				t.Errorf("the follower holds %d bytes of a limit of %d", stats.HeldBytes, stats.LimitBytes)
			}
			most = max(most, stats.HeldBytes)
			select {
			case <-quit:
				done <- most
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	return func() int64 { close(quit); return <-done }
}

// sameRows fails the test unless e holds rows 0..n-1 of ns, each one time.
func sameRows(t *testing.T, e *engine.Engine, ns string, n int) {
	t.Helper()
	got, err := e.Read(context.Background(), ns, 0, int64(n)+10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Records) != n {
		t.Fatalf("%s has %d rows, want %d", ns, len(got.Records), n)
	}
	assertContiguous(t, got.Records, 0)
}

// TestFollowerFarBehindStaysInsideItsBudget: the leader holds many times the
// follower's budget before the follower comes. Rows go on to arrive while it
// catches up.
func TestFollowerFarBehindStaysInsideItsBudget(t *testing.T) {
	ctx := context.Background()
	const namespaces, first, later = 40, 600, 300
	leader, _ := budgetEngine(t, 0)
	for i := range namespaces {
		if _, err := leader.Append(ctx, budgetNS(i), makeRecs(0, first)); err != nil {
			t.Fatal(err)
		}
	}

	follower, _ := budgetEngine(t, 128<<10)
	_, conn := startFeed(t, leader)
	stopWatch := watchBudget(t, follower)
	stop := follow(t, NewFeedClient(conn, follower, "r1", ClientOptions{}, testLogger()))
	defer stop()
	var waited atomic.Bool
	waitFor(t, "a namespace that waits for room", budgetTestPatience, func() bool {
		waited.Store(follower.WriteBudgetStats().AppliesWaiting > 0)
		return waited.Load()
	})
	for i := range namespaces {
		for at := first; at < first+later; at += 50 {
			if _, err := leader.Append(ctx, budgetNS(i), makeRecs(at, 50)); err != nil {
				t.Fatal(err)
			}
		}
	}

	waitFor(t, "the follower to catch up", budgetTestPatience, func() bool {
		for i := range namespaces {
			if head, _ := follower.Head(ctx, budgetNS(i)); head != first+later {
				return false
			}
		}
		return true
	})
	stop()
	t.Logf("the most held: %d of %d", stopWatch(), 128<<10)
	for i := range namespaces {
		sameRows(t, follower, budgetNS(i), first+later)
	}
	stats := follower.WriteBudgetStats()
	if stats.RefusedTotal != 0 || stats.AppliesWaiting != 0 || stats.PressureSeals == 0 {
		t.Fatalf("stats at the end: %+v, want no refusal, nobody in line, some early seals", stats)
	}
}

// TestFollowerThatCannotSeal: the follower's disk takes no block, so nothing
// frees its budget. It must wait and not grow. The leader must go on to take
// appends, hold no stream for the ones that wait, and keep their WAL files.
// When the disk is well again the follower catches up from the leader's WAL,
// with no copy of blocks.
func TestFollowerThatCannotSeal(t *testing.T) {
	ctx := context.Background()
	const namespaces, rows, limit = 12, 1000, 24 << 10 // no namespace fits in it alone
	leader, leaderPath := budgetEngine(t, 0)
	follower, followerPath := budgetEngine(t, limit)
	for i := range namespaces {
		if _, err := leader.Append(ctx, budgetNS(i), makeRecs(0, rows)); err != nil {
			t.Fatal(err)
		}
		// A file where the block directory belongs: each seal fails.
		if err := os.MkdirAll(filepath.Join(followerPath, budgetNS(i)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(followerPath, budgetNS(i), "blocks"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	feed, conn := startFeed(t, leader)
	stopWatch := watchBudget(t, follower)
	client := NewFeedClient(conn, follower, "r1", ClientOptions{}, testLogger())
	stop := follow(t, client)
	allWait := func() bool {
		return follower.WriteBudgetStats().AppliesWaiting == namespaces && feed.ActiveStreams() == 0
	}
	waitFor(t, "each namespace to wait with no stream on the leader", budgetTestPatience, allWait)

	// The leader takes writes, and it seals: its WAL files must stay for the
	// follower.
	for i := range namespaces {
		if _, err := leader.Append(ctx, budgetNS(i), makeRecs(rows, 10)); err != nil {
			t.Fatalf("the leader refuses an append while its follower waits: %v", err)
		}
		if _, err := leader.SealTail(ctx, budgetNS(i), false); err != nil {
			t.Fatal(err)
		}
		// An open segment behind the sealed one, as after a rotation.
		if _, err := leader.Append(ctx, budgetNS(i), makeRecs(rows+10, 10)); err != nil {
			t.Fatal(err)
		}
		if walFileCount(t, leaderPath, budgetNS(i)) == 0 {
			t.Fatalf("%s: the leader dropped rows that its follower does not have", budgetNS(i))
		}
	}

	// A promotion stops the follower and waits for it.
	begin := time.Now()
	stop()
	if took := time.Since(begin); took > 10*time.Second {
		t.Fatalf("a follower that waits took %s to stop", took)
	}
	if waiting := follower.WriteBudgetStats().AppliesWaiting; waiting != 0 {
		t.Fatalf("%d applies wait after the stop", waiting)
	}

	stop = follow(t, client)
	defer stop()
	waitFor(t, "each namespace to wait again", budgetTestPatience, allWait)
	for i := range namespaces {
		if err := os.Remove(filepath.Join(followerPath, budgetNS(i), "blocks")); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the follower to catch up", budgetTestPatience, func() bool {
		for i := range namespaces {
			if head, _ := follower.Head(ctx, budgetNS(i)); head != rows+20 {
				return false
			}
		}
		return true
	})
	stop()
	stopWatch()
	for i := range namespaces {
		sameRows(t, follower, budgetNS(i), rows+20)
	}
}

// TestCloseEndsAFeedThatWaits: the engine closes under a feed that waits. The
// feed must not hold the close, and it must end with its context.
func TestCloseEndsAFeedThatWaits(t *testing.T) {
	ctx := context.Background()
	leader, _ := budgetEngine(t, 0)
	follower, _ := budgetEngine(t, 4<<10)
	for i := range 8 {
		if _, err := leader.Append(ctx, budgetNS(i), makeRecs(0, 1000)); err != nil {
			t.Fatal(err)
		}
	}
	_, conn := startFeed(t, leader)
	stop := follow(t, NewFeedClient(conn, follower, "r1", ClientOptions{}, testLogger()))
	waitFor(t, "a namespace that waits", budgetTestPatience, func() bool {
		return follower.WriteBudgetStats().AppliesWaiting > 0
	})
	if err := follower.Close(); err != nil {
		t.Fatal(err)
	}
	stop()
}

// TestFollowerLoad measures. It runs for FOLLOWER_LOAD seconds with
// FOLLOWER_LOAD_NS namespaces and a budget of FOLLOWER_LOAD_MIB on each side,
// and reports what the follower held and how long it took to catch up.
func TestFollowerLoad(t *testing.T) {
	number := func(name string, fallback int) int {
		if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
			return n
		}
		return fallback
	}
	seconds := number("FOLLOWER_LOAD", 0)
	if seconds == 0 {
		t.Skip("set FOLLOWER_LOAD to a number of seconds")
	}
	namespaces, budget := number("FOLLOWER_LOAD_NS", 3000), int64(number("FOLLOWER_LOAD_MIB", 32))<<20
	leaderBudget := budget
	if os.Getenv("FOLLOWER_LOAD_LEADER") == "off" {
		leaderBudget = 0
	}

	ctx := context.Background()
	asAMember := func(cfg *engine.Config) {
		cfg.WALSync, cfg.WALSyncInterval, cfg.SegmentMaxAge = "interval", 100*time.Millisecond, 30*time.Second
	}
	leader, _ := budgetEngine(t, leaderBudget, asAMember)
	follower, _ := budgetEngine(t, budget, asAMember)
	feed, conn := startFeed(t, leader)
	stopWatch := watchBudget(t, follower)
	stop := follow(t, NewFeedClient(conn, follower, "r1", ClientOptions{}, testLogger()))
	defer stop()

	counts := make([]int, namespaces)
	pad := strings.Repeat("x", 500)
	var refused, appends atomic.Int64
	end := time.Now().Add(time.Duration(seconds) * time.Second)
	var writers sync.WaitGroup
	const workers = 16
	for w := range workers {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := w; time.Now().Before(end); i = (i + workers) % (namespaces - namespaces%workers) {
				records := make([]types.Record, 20)
				for j := range records {
					records[j] = types.Record{"i": int64(counts[i] + j), "v": pad}
				}
				_, err := leader.Append(ctx, budgetNS(i), records)
				if errors.Is(err, engine.ErrOverWriteBudget) {
					refused.Add(1)
					time.Sleep(20 * time.Millisecond)
					continue
				}
				if err != nil {
					t.Error(err)
					return
				}
				counts[i] += len(records)
				appends.Add(1)
			}
		}()
	}

	var heap uint64
	var waiting int
	var streams int64
	look := func() {
		var mem runtime.MemStats
		runtime.ReadMemStats(&mem)
		stats := follower.WriteBudgetStats()
		heap, waiting, streams = max(heap, mem.HeapInuse), max(waiting, stats.AppliesWaiting), max(streams, feed.ActiveStreams())
	}
	lag := func() (rows int) {
		for i, want := range counts {
			head, _ := follower.Head(ctx, budgetNS(i))
			rows += want - int(head)
		}
		return rows
	}
	for next := time.Now(); time.Now().Before(end); time.Sleep(250 * time.Millisecond) {
		look()
		if time.Now().After(next) {
			next = next.Add(15 * time.Second)
			t.Logf("follower %+v, leader held %d, appends %d refused %d, streams %d", follower.WriteBudgetStats(), leader.WriteBudgetStats().HeldBytes, appends.Load(), refused.Load(), feed.ActiveStreams())
		}
	}
	writers.Wait()

	behind, begin := lag(), time.Now()
	waitFor(t, "the follower to catch up", 30*time.Minute, func() bool { look(); return lag() == 0 })
	t.Logf("%d namespaces, budget %d MiB, %d s: %d appends, %d refused by the leader. The follower held at most %d of %d bytes; "+
		"%d namespaces waited at once, %d streams at once; the heap of both together was at most %d MiB; "+
		"%d rows behind at the end of the writes, level after %s; %+v",
		namespaces, budget>>20, seconds, appends.Load(), refused.Load(), stopWatch(), budget, waiting, streams, heap>>20,
		behind, time.Since(begin).Round(time.Millisecond), follower.WriteBudgetStats())
	stop()
	for i, n := range counts {
		sameRows(t, follower, budgetNS(i), n)
	}
}
