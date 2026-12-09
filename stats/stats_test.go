package stats

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/stats/statspb"
)

// ---------- test fixtures ----------

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
}

// newEngine builds a small WAL-mode engine in a temp dir and appends a few
// sealed rows so namespace stats have something real to report.
func newEngine(t *testing.T) *engine.Engine {
	t.Helper()

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10 // rotate often so the namespace reaches the manifest
	cfg.SegmentMaxAge = 0
	cfg.SegmentMaxBytes = 0
	cfg.MemtableMaxBytes = 0

	e, err := engine.NewEngine(cfg, testLogger())
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}

	t.Cleanup(func() { _ = e.Close() })

	// 25 rows → two sealed segments + a live tail; namespace visible via manifest.
	ctx := context.Background()
	for i := 0; i < 25; i++ {
		rec := types.Record{"i": int64(i), "v": fmt.Sprintf("row-%d", i)}
		if _, err := e.Append(ctx, "ns", []types.Record{rec}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	return e
}

// waitFor polls until cond is true or the deadline passes.
func waitFor(t *testing.T, d time.Duration, cond func() bool, msg string) {
	t.Helper()

	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(10 * time.Millisecond)
	}

	t.Fatalf("timeout waiting for %s", msg)
}

// ---------- tests ----------

// TestCollectorSnapshot checks the collector reports real process + engine
// numbers and that the host hook fills replication fields.
func TestCollectorSnapshot(t *testing.T) {
	e := newEngine(t)

	// Host hook: fill role-specific replication state.
	extra := func(s *statspb.Snapshot) {
		s.Replication.Term = 7
		s.Replication.State = "FOLLOW"
	}

	c := NewCollector("primary", "primary", e, extra)
	ctx := context.Background()

	// First snapshot: absolutes present, windowed rates still zero.
	snap := c.Snapshot(ctx)
	if snap.Component != "primary" || snap.Role != "primary" {
		t.Fatalf("identity wrong: %q/%q", snap.Component, snap.Role)
	}

	if snap.Process.Pid != int32(os.Getpid()) {
		t.Fatalf("pid = %d, want %d", snap.Process.Pid, os.Getpid())
	}

	if snap.Process.Goroutines <= 0 || snap.Process.HeapAllocBytes == 0 {
		t.Fatalf("runtime stats empty: %+v", snap.Process)
	}

	if snap.Engine.RowsTotal != 25 {
		t.Fatalf("rows_total = %d, want 25", snap.Engine.RowsTotal)
	}

	if snap.Replication.Term != 7 || snap.Replication.State != "FOLLOW" {
		t.Fatalf("extra hook not applied: %+v", snap.Replication)
	}

	// The namespace may take a moment to reach the manifest (seal is async).
	waitFor(t, 5*time.Second, func() bool {
		ns := c.Snapshot(ctx).Engine.Namespaces["ns"]
		return ns != nil && ns.Head == 25
	}, "namespace head=25 in snapshot")

	// Second snapshot after more appends: windowed row TPS must be positive.
	for i := 25; i < 35; i++ {
		if _, err := e.Append(ctx, "ns", []types.Record{{"i": int64(i)}}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	snap = c.Snapshot(ctx)
	if snap.Engine.RowTps <= 0 {
		t.Fatalf("row_tps = %v, want > 0", snap.Engine.RowTps)
	}
}

// TestRecorderSummary checks the seam recorder's distribution math:
// percentiles, mean, stddev, max, and the cross-window EWMA.
func TestRecorderSummary(t *testing.T) {
	e := newEngine(t)
	c := NewCollector("primary", "primary", e, nil)
	rec := c.Recorder("append_ack")
	ctx := context.Background()

	// 100 samples: 1ms..100ms — known order statistics.
	for i := 1; i <= 100; i++ {
		rec.Record(time.Duration(i) * time.Millisecond)
	}

	lat := c.Snapshot(ctx).Latencies["append_ack"]
	if lat == nil || lat.Count != 100 {
		t.Fatalf("latency window missing or wrong count: %+v", lat)
	}

	// p50 = 50ms, p95 = 95ms, p99 = 99ms, max = 100ms, mean = 50.5ms.
	checks := map[string][2]float64{
		"p50":  {lat.P50Us, 50_000},
		"p95":  {lat.P95Us, 95_000},
		"p99":  {lat.P99Us, 99_000},
		"max":  {lat.MaxUs, 100_000},
		"mean": {lat.MeanUs, 50_500},
	}
	for name, v := range checks {
		if v[0] != v[1] {
			t.Fatalf("%s = %v, want %v", name, v[0], v[1])
		}
	}

	// stddev of 1..100 (population) ≈ 28.866ms.
	if lat.StddevUs < 28_000 || lat.StddevUs > 29_500 {
		t.Fatalf("stddev = %v, want ~28866", lat.StddevUs)
	}

	// First window seeds the EWMA with its own mean.
	if lat.EwmaUs != lat.MeanUs {
		t.Fatalf("first-window ewma = %v, want mean %v", lat.EwmaUs, lat.MeanUs)
	}

	// An EMPTY next window keeps the baseline instead of zeroing it.
	lat = c.Snapshot(ctx).Latencies["append_ack"]
	if lat.Count != 0 || lat.EwmaUs == 0 {
		t.Fatalf("empty window should carry ewma forward: %+v", lat)
	}

	// Disabled: Record is a no-op, window stays empty.
	c.SetEnabled(false)
	rec.Record(time.Second)
	c.SetEnabled(true)

	if lat := c.Snapshot(ctx).Latencies["append_ack"]; lat.Count != 0 {
		t.Fatalf("disabled Record leaked a sample: %+v", lat)
	}
}

// TestRateEwma checks the damped TPS baseline follows the windowed rate.
func TestRateEwma(t *testing.T) {
	e := newEngine(t)
	c := NewCollector("primary", "primary", e, nil)
	ctx := context.Background()

	c.Snapshot(ctx) // establish the window start

	for i := 0; i < 50; i++ {
		if _, err := e.Append(ctx, "ns", []types.Record{{"i": int64(100 + i)}}); err != nil {
			t.Fatalf("append: %v", err)
		}
	}

	snap := c.Snapshot(ctx)
	if snap.Engine.RowTps <= 0 || snap.Engine.RowTpsEwma <= 0 {
		t.Fatalf("rates not positive: tps=%v ewma=%v", snap.Engine.RowTps, snap.Engine.RowTpsEwma)
	}
}

// TestDisabledCapture checks the zero-overhead mode: endpoints still answer,
// but snapshots carry identity only and nothing is sampled.
func TestDisabledCapture(t *testing.T) {
	e := newEngine(t)
	c := NewCollector("primary", "primary", e, nil)
	ctx := context.Background()

	// Off: identity only.
	c.SetEnabled(false)
	snap := c.Snapshot(ctx)

	if snap.DiagnosticsEnabled {
		t.Fatal("diagnostics_enabled should be false")
	}

	if snap.Process != nil || snap.Engine != nil || snap.Replication != nil {
		t.Fatalf("disabled snapshot sampled something: %+v", snap)
	}

	if snap.Component != "primary" || snap.AtUnixNanos == 0 {
		t.Fatalf("disabled snapshot lost identity: %+v", snap)
	}

	// Back on: full capture resumes.
	c.SetEnabled(true)
	snap = c.Snapshot(ctx)

	if !snap.DiagnosticsEnabled || snap.Process == nil || snap.Engine == nil {
		t.Fatalf("re-enabled snapshot incomplete: %+v", snap)
	}
}

// TestGRPCFace serves the collector over bufconn gRPC and exercises both Get
// and the Watch stream.
func TestGRPCFace(t *testing.T) {
	e := newEngine(t)
	c := NewCollector("replica-1", "replica", e, nil)

	// Serve statspb.Stats over an in-memory wire.
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	statspb.RegisterStatsServer(srv, NewService(c))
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
	client := statspb.NewStatsClient(conn)

	// One-shot Get.
	snap, err := client.Get(context.Background(), &statspb.GetRequest{})
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	if snap.Component != "replica-1" || snap.Process.Pid == 0 {
		t.Fatalf("bad snapshot over grpc: %+v", snap)
	}

	// Watch stream: expect at least 2 snapshots at a 60ms cadence.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := client.Watch(ctx, &statspb.WatchRequest{IntervalMs: 60})
	if err != nil {
		t.Fatalf("watch: %v", err)
	}

	for i := 0; i < 2; i++ {
		s, err := stream.Recv()
		if err != nil {
			t.Fatalf("watch recv %d: %v", i, err)
		}

		if s.Component != "replica-1" {
			t.Fatalf("watch snapshot %d wrong component: %q", i, s.Component)
		}
	}
}

// TestHTTPFace exercises GET /stats (one-shot JSON) and ?watch=1 (ndjson).
func TestHTTPFace(t *testing.T) {
	e := newEngine(t)
	c := NewCollector("primary", "primary", e, nil)

	srv := httptest.NewServer(Handler(c))
	t.Cleanup(srv.Close)

	// One-shot: valid JSON with the right identity.
	resp, err := srv.Client().Get(srv.URL + "/stats")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	var body struct {
		Component string `json:"component"`
		Process   struct {
			Pid int `json:"pid"`
		} `json:"process"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}

	resp.Body.Close()
	if body.Component != "primary" || body.Process.Pid != os.Getpid() {
		t.Fatalf("bad http snapshot: %+v", body)
	}

	// Watch: two ndjson lines then hang up.
	resp, err = srv.Client().Get(srv.URL + "/stats?watch=1&interval_ms=60")
	if err != nil {
		t.Fatalf("watch get: %v", err)
	}

	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)

	for i := 0; i < 2; i++ {
		if !sc.Scan() {
			t.Fatalf("watch line %d missing: %v", i, sc.Err())
		}

		var line map[string]any
		if err := json.Unmarshal(sc.Bytes(), &line); err != nil {
			t.Fatalf("watch line %d not json: %v", i, err)
		}
	}
}
