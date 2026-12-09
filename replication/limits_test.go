package replication

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// ---------- fixtures shared by the byte-bound tests ----------

// sizedRecs builds n records of approximately valueSize bytes each once WAL
// TLV-encoded — big enough that many of them together overflow a single gRPC
// message unless the leader byte-bounds its batches.
func sizedRecs(start, n, valueSize int) []types.Record {
	out := make([]types.Record, n)
	for j := 0; j < n; j++ {
		out[j] = types.Record{"i": int64(start + j), "v": strings.Repeat("x", valueSize)}
	}

	return out
}

// startFeedLimited is startFeed plus the production message-size hardening
// this change adds (GRPCServerOptions / DialOptions) and caller-chosen server
// options: every test that ships a message bigger than gRPC's 4 MiB default
// (but within MaxMessageBytes) needs it, exercising the same helpers the real
// dial/serve sites now use.
func startFeedLimited(t *testing.T, e *engine.Engine, opts ServerOptions) (*FeedServer, *grpc.ClientConn) {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(GRPCServerOptions()...)
	feed := NewFeedServer(e, opts, testLogger())
	replicafeedpb.RegisterReplicaFeedServer(srv, feed)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	dialOpts := append([]grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}, DialOptions()...)

	conn, err := grpc.NewClient("passthrough:///bufnet", dialOpts...)
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	return feed, conn
}

// capturingStream is a Subscribe server stream with no wire under it: it
// records every FeedEntry shipRecords would send, so a test can assert the
// exact StartPosition and row count of every split message deterministically
// (no timing, no goroutines, no gRPC).
type capturingStream struct {
	grpc.ServerStream

	entries []*replicafeedpb.FeedEntry
	failAt  int // 1-indexed Send that reports a closed peer (0 = never)
}

func (c *capturingStream) Send(entry *replicafeedpb.FeedEntry) error {
	c.entries = append(c.entries, entry)
	if c.failAt > 0 && len(c.entries) >= c.failAt {
		return errors.New("peer closed the stream")
	}

	return nil
}

func (c *capturingStream) Context() context.Context { return context.Background() }

// batches returns just the AppendBatch entries recorded so far.
func (c *capturingStream) batches() []*replicafeedpb.AppendBatch {
	var out []*replicafeedpb.AppendBatch
	for _, e := range c.entries {
		if b := e.GetBatch(); b != nil {
			out = append(out, b)
		}
	}

	return out
}

// ---------- shipRecords: split-message position exactness ----------

// TestShipRecordsSplitPositionsExact is the deterministic pin for the claim
// that splitting one cursor pull into several AppendBatch messages keeps
// positions exact. It captures every message and asserts, with no timing
// involved:
//
//   - the first message starts at the pull's base position (posAfter - len),
//   - each subsequent message starts exactly where the previous one ended
//     (no gap, no overlap — the follower's AppendAt would reject the first
//     and silently dedup the second, hiding a corrupted chunk start),
//   - the row counts sum to the whole pull,
//   - every message, SERIALIZED, fits the MaxBatchBytes budget (proto framing
//     included — the budget the wire actually measures),
//   - shipResult totals what was really sent.
//
// Mutation check: replacing base+int64(messageStart) with base in
// shipRecords' flush fails the contiguity assertion at message 2; dropping
// the per-row framing allowance from the budget check fails the serialized
// size assertion.
func TestShipRecordsSplitPositionsExact(t *testing.T) {
	const ns = "ns"
	const base = 1000
	const rows = 37
	const valueSize = 40 * 1024

	feed := NewFeedServer(nil, ServerOptions{MaxBatchBytes: 128 * 1024}, testLogger())
	recs := sizedRecs(0, rows, valueSize)

	var wantBytes int64
	for _, r := range recs {
		wantBytes += int64(len(wal.EncodeRecord(r)))
	}

	stream := &capturingStream{}
	result, ok, err := feed.shipRecords(ns, base+int64(rows), recs, stream)
	if err != nil || !ok {
		t.Fatalf("shipRecords: ok=%v err=%v", ok, err)
	}

	batches := stream.batches()
	if len(batches) < 3 {
		t.Fatalf("%d messages for %d rows at a %d-byte budget: the pull was not split", len(batches), rows, feed.opts.MaxBatchBytes)
	}

	next := int64(base)
	var total int
	for i, b := range batches {
		if b.StartPosition != next {
			t.Fatalf("message %d starts at %d, want %d (gap or overlap in the split)", i, b.StartPosition, next)
		}

		if len(b.Records) == 0 {
			t.Fatalf("message %d is empty", i)
		}

		if size := proto.Size(stream.entries[i]); int64(size) > feed.opts.MaxBatchBytes {
			t.Fatalf("message %d serializes to %d bytes, over the %d-byte budget", i, size, feed.opts.MaxBatchBytes)
		}

		next += int64(len(b.Records))
		total += len(b.Records)
	}

	if total != rows {
		t.Fatalf("messages carry %d rows in total, want the whole pull (%d)", total, rows)
	}

	if next != base+rows {
		t.Fatalf("split ends at %d, want %d", next, base+rows)
	}

	if result.rows != rows || result.bytes != wantBytes {
		t.Fatalf("shipResult = {rows:%d bytes:%d}, want {rows:%d bytes:%d}", result.rows, result.bytes, rows, wantBytes)
	}
}

// TestShipRecordsSingleRowOverBatchBudgetShipsAlone: a row bigger than
// MaxBatchBytes is not silently dropped and does not stall the split — it
// rides in a message of its own, between the messages around it.
func TestShipRecordsSingleRowOverBatchBudgetShipsAlone(t *testing.T) {
	const ns = "ns"
	const budget = 64 * 1024

	feed := NewFeedServer(nil, ServerOptions{MaxBatchBytes: budget}, testLogger())

	recs := []types.Record{
		{"i": int64(0), "v": strings.Repeat("x", 1024)},
		{"i": int64(1), "v": strings.Repeat("x", 4*budget)}, // alone, by necessity
		{"i": int64(2), "v": strings.Repeat("x", 1024)},
	}

	stream := &capturingStream{}
	result, ok, err := feed.shipRecords(ns, int64(len(recs)), recs, stream)
	if err != nil || !ok {
		t.Fatalf("shipRecords: ok=%v err=%v", ok, err)
	}

	batches := stream.batches()
	if len(batches) != 3 {
		t.Fatalf("got %d messages, want 3 (small | big alone | small)", len(batches))
	}

	for i, b := range batches {
		if len(b.Records) != 1 || b.StartPosition != int64(i) {
			t.Fatalf("message %d: start=%d rows=%d, want start=%d rows=1", i, b.StartPosition, len(b.Records), i)
		}
	}

	if result.rows != 3 {
		t.Fatalf("shipResult.rows = %d, want 3", result.rows)
	}
}

// TestShipRecordsRefusesRowPastMessageLimit: a row no feed message can carry
// ends the pull with ResourceExhausted naming its exact position — AFTER the
// rows before it have shipped, so the follower's head (and with it the
// leader's retention floor) comes to rest on exactly the offending row rather
// than a whole pull short of it.
//
// Mutation check: moving the oversized check after the message budget check,
// or dropping the flush before the error, loses the prefix and fails the
// row-count assertion.
func TestShipRecordsRefusesRowPastMessageLimit(t *testing.T) {
	const ns = "ns"
	const base = 500

	feed := NewFeedServer(nil, ServerOptions{}, testLogger())

	recs := []types.Record{
		{"i": int64(0), "v": strings.Repeat("x", 1024)},
		{"i": int64(1), "v": strings.Repeat("x", 1024)},
		{"i": int64(2), "v": strings.Repeat("x", MaxMessageBytes+1)}, // can never ship
		{"i": int64(3), "v": strings.Repeat("x", 1024)},
	}

	stream := &capturingStream{}
	result, ok, err := feed.shipRecords(ns, base+int64(len(recs)), recs, stream)
	if !ok {
		t.Fatalf("ok = false, want true (the peer did not close the stream)")
	}

	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("err = %v, want ResourceExhausted", err)
	}

	if !strings.Contains(err.Error(), "position 502") {
		t.Fatalf("error %q does not name the offending row's position (502)", err)
	}

	if result.rows != 2 {
		t.Fatalf("shipped %d rows before refusing, want the 2-row prefix (so the follower stops ON the bad row)", result.rows)
	}

	batches := stream.batches()
	if len(batches) != 1 || batches[0].StartPosition != base || len(batches[0].Records) != 2 {
		t.Fatalf("prefix message = %+v, want one message at %d with 2 rows", batches, base)
	}
}

// TestShipRecordsRowAtTheMessageLimitIsRefused pins the framing boundary: a
// row whose PAYLOAD is just under MaxMessageBytes still cannot ship, because
// the message carrying it is payload + proto framing. Accepting it would
// rebuild SR-7 at the boundary — the leader would send a message gRPC rejects
// on every retry, with no refusal and no log.
func TestShipRecordsRowAtTheMessageLimitIsRefused(t *testing.T) {
	feed := NewFeedServer(nil, ServerOptions{}, testLogger())

	// A payload a hair under the limit; framing pushes the message over.
	rec := types.Record{"v": strings.Repeat("x", MaxMessageBytes-32)}
	if got := len(wal.EncodeRecord(rec)); int64(got) > MaxMessageBytes {
		t.Fatalf("fixture encodes to %d bytes, already over MaxMessageBytes — test is not exercising the framing boundary", got)
	}

	stream := &capturingStream{}
	_, ok, err := feed.shipRecords("ns", 1, []types.Record{rec}, stream)
	if !ok {
		t.Fatalf("ok = false, want true")
	}

	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("err = %v, want ResourceExhausted (payload fits MaxMessageBytes but the framed message does not)", err)
	}

	if len(stream.entries) != 0 {
		t.Fatalf("%d messages sent, want none", len(stream.entries))
	}
}

// TestShipRecordsStopsOnClosedPeer: a Send that fails mid-split stops the
// pull immediately and reports only what actually went out.
func TestShipRecordsStopsOnClosedPeer(t *testing.T) {
	feed := NewFeedServer(nil, ServerOptions{MaxBatchBytes: 64 * 1024}, testLogger())
	recs := sizedRecs(0, 20, 32*1024) // ~1 row per message

	stream := &capturingStream{failAt: 2}
	result, ok, err := feed.shipRecords("ns", int64(len(recs)), recs, stream)
	if err != nil {
		t.Fatalf("err = %v, want nil (a closed peer is not an error)", err)
	}

	if ok {
		t.Fatalf("ok = true, want false (the peer closed)")
	}

	if len(stream.entries) != 2 {
		t.Fatalf("%d messages attempted, want 2 (stop on the failing Send)", len(stream.entries))
	}

	if result.rows != 1 {
		t.Fatalf("shipResult.rows = %d, want 1 (only the message that succeeded)", result.rows)
	}
}

// ---------- pull sizing ----------

// TestNextPullRows pins the adaptive pull sizer directly: it is the whole
// defence against a leader pulling MaxBatch rows of arbitrary size into
// memory (item 1 of the SR-7 follow-through).
//
// Mutation checks: dropping the maxPullBytes division makes "large rows
// shrink the pull" fail; dropping the pullGrowthFactor ceiling makes "growth
// is damped" fail; dropping the maxBatch clamp makes "never above MaxBatch"
// fail; dropping the max(...,1) makes "never below one row" fail.
func TestNextPullRows(t *testing.T) {
	const maxBatch = 4096
	const budget = 2 << 20 // 2 MiB

	cases := []struct {
		name                                 string
		current, rows, bytes, budget, ceilng int64
		want                                 int64
	}{
		{"no measurement yet keeps the current size", 16, 0, 0, budget, maxBatch, 16},
		{"small rows grow, damped by the growth factor", 16, 16, 16 * 100, budget, maxBatch, 64},
		{"growth keeps compounding toward MaxBatch", 1024, 2000, 2000 * 100, budget, maxBatch, 4096},
		{"never above MaxBatch", 4096, 5000, 5000 * 10, budget, maxBatch, 4096},
		{"large rows shrink the pull immediately, undamped", 4096, 4096, 4096 * (256 << 10), budget, maxBatch, 8},
		{"a row bigger than the whole budget still pulls one", 4096, 1, 8 << 20, budget, maxBatch, 1},
		{"an absurd MaxBatch does not overflow the ceiling", 16, 16, 16, budget, 1 << 62, 64},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := nextPullRows(c.current, c.rows, c.bytes, c.budget, c.ceilng)
			if got != c.want {
				t.Fatalf("nextPullRows(%d, %d, %d, %d, %d) = %d, want %d",
					c.current, c.rows, c.bytes, c.budget, c.ceilng, got, c.want)
			}

			if got < 1 {
				t.Fatalf("nextPullRows returned %d: the cursor rejects a non-positive pull", got)
			}
		})
	}
}

// TestFeedPullSizingBoundsRowsPerCursorPull is the end-to-end pin for the
// leader's per-stream memory: with MaxBatchBytes set far ABOVE MaxPullBytes,
// one cursor pull ships as exactly one message, so the message row counts on
// the wire ARE the rows pulled per cursor.Next call. With 64 KiB rows and a
// 256 KiB pull budget the leader must settle at a handful of rows per pull,
// never the 4096-row MaxBatch that SR-7's leader was OOM-killed pulling.
//
// Mutation check: reverting the ship loop to cur.Next(s.opts.MaxBatch) makes
// the first message carry all 100 rows and fails the first assertion.
func TestFeedPullSizingBoundsRowsPerCursorPull(t *testing.T) {
	const ns = "ns"
	const total = 100
	const valueSize = 64 * 1024
	ctx := context.Background()

	primary, _ := newEngine(t, total*100) // one segment: no rotation boundary in play
	if _, err := primary.Append(ctx, ns, sizedRecs(0, total, valueSize)); err != nil {
		t.Fatalf("append: %v", err)
	}

	_, conn := startFeedLimited(t, primary, ServerOptions{
		PollInterval:  2 * time.Millisecond,
		MaxBatchBytes: 8 << 20,   // far above the pull budget: 1 pull == 1 message
		MaxPullBytes:  256 << 10, // ~4 rows of 64 KiB
	})

	raw := replicafeedpb.NewReplicaFeedClient(conn)
	hs, err := raw.Handshake(ctx, &replicafeedpb.HandshakeRequest{Namespace: ns, Member: "f1", Head: 0})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}

	stream, err := raw.Subscribe(ctx, &replicafeedpb.SubscribeRequest{Namespace: ns, Member: "f1", Term: hs.Term, From: 0})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	var pulls []int
	var got int64
	for got < total {
		entry, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv after %d rows: %v", got, err)
		}

		batch := entry.GetBatch()
		if batch == nil {
			continue // heartbeat
		}

		pulls = append(pulls, len(batch.Records))
		got += int64(len(batch.Records))
	}

	if pulls[0] > initialPullRows {
		t.Fatalf("first pull was %d rows, want at most initialPullRows (%d): the ship loop is not sizing pulls", pulls[0], initialPullRows)
	}

	// 256 KiB / ~64 KiB per row = 4; allow one row of slack for TLV overhead
	// rounding. The point is a handful, not 4096.
	const settledMax = 5
	for i, n := range pulls[1:] {
		if n > settledMax {
			t.Fatalf("pull %d carried %d rows, want <= %d once the row size is known (pulls: %v)", i+1, n, settledMax, pulls)
		}
	}

	if got != total {
		t.Fatalf("received %d rows, want %d", got, total)
	}
}

// ---------- TestFeedByteBoundedBatchesUnderDefaultMessageLimit ----------

// TestFeedByteBoundedBatchesUnderDefaultMessageLimit is the SR-7 regression:
// a leader with 5,000 rows of ~4.5 KB each (4096 of them is ~18.7 MB, well
// past gRPC's 4 MiB default receive limit) — a follower subscribing from 0
// must receive every row, in order, exactly once, with every message under
// the batch budget plus one row.
//
// It deliberately uses the UNMODIFIED startFeed helper (plain grpc.NewServer
// and grpc.NewClient, no raised message-size options) so it reproduces SR-7
// exactly: this is a follower with gRPC's stock 4 MiB receive limit, which is
// what every follower had.
func TestFeedByteBoundedBatchesUnderDefaultMessageLimit(t *testing.T) {
	const ns = "ns"
	const total = 5000
	const valueSize = 4450 // ~4.5 KB/row once WAL-encoded (small TLV overhead)
	ctx := context.Background()

	// One big segment: this test is about byte-bounding shipped messages,
	// not segment-boundary batching.
	primary, _ := newEngine(t, total*2)
	for start := 0; start < total; {
		n := min(500, total-start)
		if _, err := primary.Append(ctx, ns, sizedRecs(start, n, valueSize)); err != nil {
			t.Fatalf("append @%d: %v", start, err)
		}

		start += n
	}

	_, conn := startFeed(t, primary) // default ServerOptions: MaxBatchBytes 2 MiB
	raw := replicafeedpb.NewReplicaFeedClient(conn)

	hs, err := raw.Handshake(ctx, &replicafeedpb.HandshakeRequest{Namespace: ns, Member: "f1", Head: 0})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}

	stream, err := raw.Subscribe(ctx, &replicafeedpb.SubscribeRequest{Namespace: ns, Member: "f1", Term: hs.Term, From: 0})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	const maxBatchBytes = 2 << 20 // ServerOptions default

	var got, nextPos int64
	for got < total {
		entry, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv after %d rows: %v", got, err)
		}

		batch := entry.GetBatch()
		if batch == nil {
			continue // heartbeat
		}

		if batch.StartPosition != nextPos {
			t.Fatalf("position gap/overlap: want start %d, got %d", nextPos, batch.StartPosition)
		}

		if size := proto.Size(entry); int64(size) > maxBatchBytes {
			t.Fatalf("message at position %d serializes to %d bytes, want <= %d", batch.StartPosition, size, maxBatchBytes)
		}

		for k, payload := range batch.Records {
			rec, derr := wal.DecodeRecord(payload)
			if derr != nil {
				t.Fatalf("decode record at %d: %v", nextPos+int64(k), derr)
			}

			idx, ok := rec["i"].(int64)
			if !ok || idx != nextPos+int64(k) {
				t.Fatalf("record %d: want i=%d, got %v (gap/dup/reorder)", nextPos+int64(k), nextPos+int64(k), rec["i"])
			}
		}

		nextPos += int64(len(batch.Records))
		got += int64(len(batch.Records))
	}

	if got != total {
		t.Fatalf("received %d rows, want exactly %d", got, total)
	}
}

// TestFeedFirstPullSplitsUnderDefaultMessageLimit isolates the message split
// from the pull sizing. Adaptive pull sizing cannot help the FIRST pull of a
// stream — nothing is known about the row size yet, so it asks for
// initialPullRows rows blind. At 512 KiB a row that first pull is ~8 MB, past
// gRPC's stock 4 MiB receive limit, and only the MaxBatchBytes split makes it
// shippable. A follower on the stock limit (plain startFeed) must still get
// every row.
//
// Mutation check: disabling the MaxBatchBytes flush in shipRecords fails this
// with "received message larger than max"; the 4.5 KB regression test above
// does NOT catch it, because there the pull sizer alone keeps the pull under
// 4 MiB.
func TestFeedFirstPullSplitsUnderDefaultMessageLimit(t *testing.T) {
	const ns = "ns"
	const total = 40
	const valueSize = 512 * 1024
	ctx := context.Background()

	primary, _ := newEngine(t, total*10)
	if _, err := primary.Append(ctx, ns, sizedRecs(0, total, valueSize)); err != nil {
		t.Fatalf("append: %v", err)
	}

	_, conn := startFeed(t, primary) // stock grpc client: 4 MiB receive limit
	raw := replicafeedpb.NewReplicaFeedClient(conn)

	hs, err := raw.Handshake(ctx, &replicafeedpb.HandshakeRequest{Namespace: ns, Member: "f1", Head: 0})
	if err != nil {
		t.Fatalf("handshake: %v", err)
	}

	stream, err := raw.Subscribe(ctx, &replicafeedpb.SubscribeRequest{Namespace: ns, Member: "f1", Term: hs.Term, From: 0})
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	var got, nextPos int64
	messages := 0
	for got < total {
		entry, err := stream.Recv()
		if err != nil {
			t.Fatalf("recv after %d of %d rows: %v", got, total, err)
		}

		batch := entry.GetBatch()
		if batch == nil {
			continue
		}

		if batch.StartPosition != nextPos {
			t.Fatalf("position gap/overlap: want start %d, got %d", nextPos, batch.StartPosition)
		}

		messages++
		nextPos += int64(len(batch.Records))
		got += int64(len(batch.Records))
	}

	// 16 rows of 512 KiB in the first pull alone cannot be one message.
	if messages < total/initialPullRows+1 {
		t.Fatalf("%d messages for %d rows of %d bytes: the pull was not split", messages, total, valueSize)
	}
}

// ---------- TestFeedSingleOversizedRowShipsAlone ----------

// TestFeedSingleOversizedRowShipsAlone: a single row bigger than
// MaxBatchBytes but within MaxMessageBytes ships in its own message and is
// applied by a real follower through the ordinary FeedClient apply path, and
// the stream carries on normally afterward.
func TestFeedSingleOversizedRowShipsAlone(t *testing.T) {
	const ns = "ns"
	const rowBytes = 6 << 20 // 6 MiB: > MaxBatchBytes (2 MiB), < MaxMessageBytes (16 MiB)
	ctx := context.Background()

	primary, _ := newEngine(t, 100)
	replica, _ := newEngine(t, 100)

	big := types.Record{"i": int64(0), "v": strings.Repeat("x", rowBytes)}
	if _, err := primary.Append(ctx, ns, []types.Record{big}); err != nil {
		t.Fatalf("append big row: %v", err)
	}

	// A trailing small row proves the stream continues normally afterward.
	if _, err := primary.Append(ctx, ns, sizedRecs(1, 5, 100)); err != nil {
		t.Fatalf("append trailing rows: %v", err)
	}

	var shippedRows int
	var shippedBytes int64
	var mu sync.Mutex

	onShip := func(_ string, rows int, bytes int64) {
		mu.Lock()
		defer mu.Unlock()
		shippedRows += rows
		shippedBytes += bytes
	}

	_, conn := startFeedLimited(t, primary, ServerOptions{PollInterval: 2 * time.Millisecond, OnShip: onShip})
	client := NewFeedClient(conn, replica, "r1", ClientOptions{ReconnectBackoff: 10 * time.Millisecond}, testLogger())

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- client.Run(runCtx, ns) }()

	waitFor(t, "replica caught up past the big row + trailing rows", 30*time.Second, func() bool {
		h, _ := replica.Head(ctx, ns)
		return h == 6
	})

	rr, err := replica.Read(ctx, ns, 0, 10)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	if len(rr.Records) != 6 {
		t.Fatalf("replica rows: want 6, got %d", len(rr.Records))
	}

	if v, _ := rr.Records[0]["v"].(string); len(v) != rowBytes {
		t.Fatalf("big row: want %d bytes, got %d", rowBytes, len(v))
	}

	stopAndCheck(t, stop, done)

	mu.Lock()
	defer mu.Unlock()
	if shippedRows != 6 {
		t.Fatalf("OnShip observed %d rows total, want 6", shippedRows)
	}

	if shippedBytes < rowBytes {
		t.Fatalf("OnShip observed %d bytes total, want >= the big row's %d", shippedBytes, rowBytes)
	}
}

// ---------- TestFeedOversizedRowRefusedAndFollowerBacksOff ----------

// capturingHandler is a slog.Handler that records every log entry — used to
// assert the leader's oversized-row Error is throttled, not repeated on every
// one of the follower's retries (server.go's logOversizedRow).
type capturingHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *capturingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *capturingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, r.Clone())

	return nil
}

func (h *capturingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingHandler) WithGroup(string) slog.Handler      { return h }

// errorsWith returns the Error-level records whose message contains want,
// each rendered as "msg key=value ..." for assertion.
func (h *capturingHandler) errorsWith(want string) []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	var out []string
	for i := range h.records {
		if h.records[i].Level != slog.LevelError || !strings.Contains(h.records[i].Message, want) {
			continue
		}

		line := h.records[i].Message
		h.records[i].Attrs(func(a slog.Attr) bool {
			line += " " + a.Key + "=" + a.Value.String()
			return true
		})

		out = append(out, line)
	}

	return out
}

// TestFeedOversizedRowRefusedAndFollowerBacksOff: a row bigger than what one
// feed message can carry can never ship. The leader must refuse it
// (ResourceExhausted naming the position) rather than loop attempting to send
// it, and the follower's reconnect backoff must GROW across repeated failures
// on this permanently-stuck row instead of hot-looping — the "hundreds of
// times a second" shape of SR-7, on both ends.
//
// Deterministic by construction: the sleep seam RECORDS the requested wait
// and returns immediately, and cancels the run once enough waits are in, so
// the assertions are on the backoff SCHEDULE, never on wall-clock timing.
//
// The oversized row is built by calling Engine.Append directly: the engine
// itself has no per-row size limit (only the member's HTTP append handler
// caps the request body, at 8 MiB — node/cmd/statefs-member/main.go:368), so
// this is how such a row can exist to be replicated at all.
func TestFeedOversizedRowRefusedAndFollowerBacksOff(t *testing.T) {
	const ns = "ns"
	const rowBytes = 17 << 20 // > MaxMessageBytes (16 MiB)
	const wantWaits = 6
	ctx := context.Background()

	primary, _ := newEngine(t, 100)
	replica, _ := newEngine(t, 100)

	huge := types.Record{"i": int64(0), "v": strings.Repeat("x", rowBytes)}
	if _, err := primary.Append(ctx, ns, []types.Record{huge}); err != nil {
		t.Fatalf("append huge row: %v", err)
	}

	handler := &capturingHandler{}

	lis := bufconn.Listen(1 << 20)
	var subscribes atomic.Int64
	count := func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, h grpc.StreamHandler) error {
		if info.FullMethod == replicafeedpb.ReplicaFeed_Subscribe_FullMethodName {
			subscribes.Add(1)
		}

		return h(srv, ss)
	}

	srv := grpc.NewServer(append(GRPCServerOptions(), grpc.StreamInterceptor(count))...)
	replicafeedpb.RegisterReplicaFeedServer(srv, NewFeedServer(primary, ServerOptions{PollInterval: time.Millisecond}, slog.New(handler)))
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	dialOpts := append([]grpc.DialOption{
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}, DialOptions()...)

	conn, err := grpc.NewClient("passthrough:///bufnet", dialOpts...)
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	const floor = 20 * time.Millisecond
	const ceiling = 160 * time.Millisecond
	client := NewFeedClient(conn, replica, "r1", ClientOptions{
		ReconnectBackoff:    floor,
		ReconnectBackoffMax: ceiling,
	}, testLogger())

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var waitsMu sync.Mutex
	var waits []time.Duration
	client.sleep = func(_ context.Context, d time.Duration) {
		waitsMu.Lock()
		waits = append(waits, d)
		enough := len(waits) >= wantWaits
		waitsMu.Unlock()

		// No real sleeping: the schedule is the assertion, and cancelling
		// here is what ends the run deterministically.
		if enough {
			cancel()
		}
	}

	if err := client.Run(runCtx, ns); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: want context.Canceled, got %v", err)
	}

	// The row could never ship: the follower is still empty.
	if h, _ := replica.Head(ctx, ns); h != 0 {
		t.Fatalf("replica head: want 0 (row could never ship), got %d", h)
	}

	if n := subscribes.Load(); n < 2 {
		t.Fatalf("only %d Subscribe attempts: the test did not exercise repeated retries", n)
	}

	// Each wait must sit in equal-jitter's [d/2, d] for the backoff step it
	// belongs to, with d doubling from the floor and capped at the ceiling.
	waitsMu.Lock()
	defer waitsMu.Unlock()
	if len(waits) < wantWaits {
		t.Fatalf("%d reconnect waits recorded, want %d", len(waits), wantWaits)
	}

	step := floor
	for i, w := range waits {
		if w < step/2 || w > step {
			t.Fatalf("wait[%d] = %v, want within equal-jitter [%v, %v] of backoff step %v", i, w, step/2, step, step)
		}

		step = min(step*2, ceiling)
	}

	// The last step must have reached the ceiling: 20 -> 40 -> 80 -> 160.
	if step != ceiling {
		t.Fatalf("backoff step ended at %v, want it to have reached the ceiling %v", step, ceiling)
	}

	// The leader's Error is throttled, not repeated per retry — one line for
	// the whole run, naming the row's position.
	lines := handler.errorsWith("cannot ship")
	if len(lines) != 1 {
		t.Fatalf("leader logged %d oversized-row Errors over %d Subscribe attempts, want 1 (throttled): %v", len(lines), subscribes.Load(), lines)
	}

	if !strings.Contains(lines[0], "position=0") {
		t.Fatalf("log line %q does not name the row's position", lines[0])
	}
}

// TestLogOversizedRowThrottle pins the throttle itself: silent within the
// interval, audible again after it — a stuck namespace is an ONGOING
// condition, so log-once-per-process would leave an operator with nothing to
// see hours later.
func TestLogOversizedRowThrottle(t *testing.T) {
	handler := &capturingHandler{}
	feed := NewFeedServer(nil, ServerOptions{}, slog.New(handler))

	feed.logOversizedRow("ns", 7, 99)
	feed.logOversizedRow("ns", 7, 99)
	feed.logOversizedRow("ns", 7, 99)

	if lines := handler.errorsWith("cannot ship"); len(lines) != 1 {
		t.Fatalf("%d log lines for three consecutive detections, want 1", len(lines))
	}

	// A different row is a different alert, not a repeat.
	feed.logOversizedRow("ns", 8, 99)
	if lines := handler.errorsWith("cannot ship"); len(lines) != 2 {
		t.Fatalf("%d log lines after a second distinct row, want 2", len(lines))
	}

	// Past the interval the same row speaks again.
	feed.mu.Lock()
	feed.loggedOversized[oversizedRow{namespace: "ns", position: 7}] = time.Now().Add(-oversizedLogInterval - time.Second)
	feed.mu.Unlock()

	feed.logOversizedRow("ns", 7, 99)
	if lines := handler.errorsWith("cannot ship"); len(lines) != 3 {
		t.Fatalf("%d log lines after the throttle interval elapsed, want 3", len(lines))
	}
}

// ---------- TestFeedBackoffResetsAfterProgress ----------

// scriptedBackoffFeed is a scripted ReplicaFeed server for the backoff-reset
// test: Subscribe fails immediately on its first few attempts (no data ever
// sent), then on one attempt ships a single real batch before failing again —
// proving Run resets its reconnect backoff to the floor after that progress,
// rather than continuing to grow.
type scriptedBackoffFeed struct {
	replicafeedpb.UnimplementedReplicaFeedServer

	attempts         atomic.Int64
	succeedOnAttempt int64 // 1-indexed
}

func (f *scriptedBackoffFeed) Handshake(context.Context, *replicafeedpb.HandshakeRequest) (*replicafeedpb.HandshakeResponse, error) {
	return &replicafeedpb.HandshakeResponse{Term: 1, Head: 1}, nil
}

func (f *scriptedBackoffFeed) Subscribe(req *replicafeedpb.SubscribeRequest, stream replicafeedpb.ReplicaFeed_SubscribeServer) error {
	n := f.attempts.Add(1)
	if n != f.succeedOnAttempt {
		return status.Error(codes.Unavailable, "scripted transient failure")
	}

	// Ship exactly one row at position 0, then fail again so Run reconnects.
	payload := wal.EncodeRecord(types.Record{"i": int64(0)})
	if err := stream.Send(&replicafeedpb.FeedEntry{
		Term: 1,
		Kind: &replicafeedpb.FeedEntry_Batch{Batch: &replicafeedpb.AppendBatch{
			Namespace: req.Namespace, StartPosition: 0, Records: [][]byte{payload},
		}},
	}); err != nil {
		return err
	}

	return status.Error(codes.Unavailable, "scripted transient failure after progress")
}

func (f *scriptedBackoffFeed) ReportMarks(stream replicafeedpb.ReplicaFeed_ReportMarksServer) error {
	for {
		if _, err := stream.Recv(); err != nil {
			return stream.SendAndClose(&replicafeedpb.MarkAck{Term: 1})
		}
	}
}

// TestFeedBackoffResetsAfterProgress: growth is for a stream that never gets
// anywhere. The moment a stream applies a real batch, the next failure starts
// again at the floor — so a healthy follower that hits one blip reconnects
// promptly instead of inheriting a stuck stream's patience.
//
// Deterministic: the sleep seam records and returns; the schedule is the
// assertion. Mutation check: removing the `if progressed { backoff = floor }`
// reset in Run makes wait[3] land in the 80ms step instead of the floor.
func TestFeedBackoffResetsAfterProgress(t *testing.T) {
	const ns = "ns"
	const floor = 20 * time.Millisecond
	const wantWaits = 4
	ctx := context.Background()

	replica, _ := newEngine(t, 100)

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	scripted := &scriptedBackoffFeed{succeedOnAttempt: 4}
	replicafeedpb.RegisterReplicaFeedServer(srv, scripted)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("grpc client: %v", err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	client := NewFeedClient(conn, replica, "r1", ClientOptions{
		ReconnectBackoff:    floor,
		ReconnectBackoffMax: 10 * time.Second,
	}, testLogger())

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var waitsMu sync.Mutex
	var waits []time.Duration
	client.sleep = func(_ context.Context, d time.Duration) {
		waitsMu.Lock()
		waits = append(waits, d)
		enough := len(waits) >= wantWaits
		waitsMu.Unlock()

		if enough {
			cancel()
		}
	}

	if err := client.Run(runCtx, ns); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run: want context.Canceled, got %v", err)
	}

	waitsMu.Lock()
	defer waitsMu.Unlock()
	if len(waits) < wantWaits {
		t.Fatalf("%d backoff waits recorded, want %d", len(waits), wantWaits)
	}

	// waits[0..2] precede attempts 2, 3, 4 — no progress yet, so the steps
	// are 20ms, 40ms, 80ms and equal jitter puts each wait in [d/2, d].
	for i, step := range []time.Duration{floor, 2 * floor, 4 * floor} {
		if waits[i] < step/2 || waits[i] > step {
			t.Fatalf("wait[%d] = %v, want within [%v, %v] (backoff must grow while nothing is applied)", i, waits[i], step/2, step)
		}
	}

	// Attempt 4 SHIPPED a row before failing, so wait[3] must be back at the
	// floor's [10, 20]ms — not the 160ms step growth would have reached.
	if waits[3] < floor/2 || waits[3] > floor {
		t.Fatalf("wait[3] (after progress) = %v, want back within [%v, %v] — the backoff did not reset", waits[3], floor/2, floor)
	}

	if replica == nil || scripted.attempts.Load() < 4 {
		t.Fatalf("only %d subscribe attempts: the scripted progress attempt never ran", scripted.attempts.Load())
	}
}

// ---------- TestFeedSplitBatchResume ----------

// TestFeedSplitBatchResume: with a small MaxBatchBytes, a lagging follower's
// catch-up pull ships as SEVERAL AppendBatch messages. A follower that
// applies only some of them and then drops the stream must resume, on
// reconnect, at EXACTLY the next unseen row — no gap, no duplicate. This is
// the live-wire companion to TestShipRecordsSplitPositionsExact, which pins
// the same property deterministically at the message level.
func TestFeedSplitBatchResume(t *testing.T) {
	const ns = "ns"
	const total = 40
	const valueSize = 100 * 1024 // 100 KiB/row
	ctx := context.Background()

	primary, _ := newEngine(t, total*2)
	if _, err := primary.Append(ctx, ns, sizedRecs(0, total, valueSize)); err != nil {
		t.Fatal(err)
	}

	replica, _ := newEngine(t, total*2)

	// 250 KiB budget -> ~2 rows/message -> many messages for 40 rows.
	feed, conn := startFeed(t, primary)
	feed.opts.MaxBatchBytes = 250 * 1024

	client := NewFeedClient(conn, replica, "r1", ClientOptions{ReconnectBackoff: 5 * time.Millisecond}, testLogger())

	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- client.Run(runCtx, ns) }()

	// Wait for PARTIAL progress (definitely more than one message applied,
	// definitely not the full set) so the drop lands mid-split.
	waitFor(t, "replica made partial progress", 10*time.Second, func() bool {
		h, _ := replica.Head(ctx, ns)
		return h > 0 && h < total
	})

	stopAndCheck(t, stop, done)
	partial, _ := replica.Head(ctx, ns)

	// Resume: a fresh client run, same replica engine (its own durable head
	// is the resume position — never remote state).
	runCtx2, stop2 := context.WithCancel(ctx)
	go func() { done <- client.Run(runCtx2, ns) }()

	waitFor(t, "replica reached the full set", 10*time.Second, func() bool {
		h, _ := replica.Head(ctx, ns)
		return h == total
	})

	stopAndCheck(t, stop2, done)

	rr, err := replica.Read(ctx, ns, 0, total+10)
	if err != nil {
		t.Fatal(err)
	}

	if len(rr.Records) != total {
		t.Fatalf("replica rows: want %d, got %d (gap or duplicate across the resume at %d)", total, len(rr.Records), partial)
	}

	assertContiguous(t, rr.Records, 0)
}
