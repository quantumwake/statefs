// Command replication-demo shows the REALITY of WAL-ship replication (P3):
// one real primary engine and N real replica engines in this process (topology
// set by -replicas; default two), connected by real gRPC over localhost TCP,
// with real WAL files appearing and disappearing on the primary's disk —
// rendered as a live ASCII dashboard.
//
// EVERY component owns its own diagnostics (pkg/stats): a gRPC Stats service
// (Get + Watch stream) and an HTTP endpoint (/stats and /metrics, ?watch=1 for
// ndjson) on its own ports. The dashboard is a pure CONSUMER of those
// endpoints — it renders what the components report about themselves, plus
// two things only an outsider can see (producer-side ack latency, and WAL
// files physically on disk). While the demo runs, curl any printed /stats URL.
//
// Measured control points (all real, none simulated):
//
//	append seam    producer -> Engine.Append: rate + latency (the fsync ack)
//	ship+apply     tail freshness: rows carry a wall-clock stamp; each replica
//	               self-reports the age of its newest row (append->ship->apply)
//	apply seam     per-replica row TPS from its own engine counters
//	marks seam     primary's BELIEVED mark vs the replica's ACTUAL head
//	floor seam     floor vs primary head (how much WAL retention must hold)
//	retention      WAL file count + bytes physically on the primary's disk
//	process        per-component pid, goroutines, heap, CPU%, GC
//
// Run: go run ./cmd/replication-demo               (ANSI, redraws in place)
//
//	go run ./cmd/replication-demo -plain        (append frames; log friendly)
//	go run ./cmd/replication-demo -stats=false  (diagnostics off: endpoints
//	                                             answer identity-only)
//	go run ./cmd/replication-demo -produce 30s -replicas "3s/2s/3,2s/20s/1,5s/8s/2"
//	                                            (3 replicas; one 20s outage)
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/quantumwake/statefs/coord"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
	"github.com/quantumwake/statefs/stats"
	"github.com/quantumwake/statefs/stats/statspb"
)

// nsNames are the produced namespaces ("demo" alone, or demo-1..demo-N with
// -namespaces N) — built at setup. Streams, boards, floors, and verification
// are all per-namespace; multi-ns production exercises that parallelism.
var nsNames = []string{"demo"}

// ---------- tunables ----------

var (
	plain       = flag.Bool("plain", false, "append frames instead of ANSI redraw")
	silent      = flag.Bool("silent", false, "measurement mode: no dashboard drawing at all (sampling + -csv still run; only the final verification and summary print)")
	rowsPerSec  = flag.Int("rate", 2000, "producer rows per second")
	produceFor  = flag.Duration("produce", 14*time.Second, "how long the producer feeds the primary")
	diagnostics = flag.Bool("stats", true, "enable diagnostic capture on every component")
	replicaSpec = flag.String("replicas", "3s/2s/2,2s/6s/1",
		"replica topology: comma-separated cadences, each up/down/cycles — e.g. 3s/2s/2,2s/6s/1,4s/20s/1 "+
			"(replica follows for `up`, drops for `down`, repeats `cycles` times, then stays up)")
	rowsPerFile = flag.Int("rows-per-file", 200, "WAL rotation threshold (rows per segment file)")
	presetName  = flag.String("preset", "", "precanned scenario: "+presetNames()+" (explicit flags still override)")
	syncMode    = flag.String("sync", "always",
		"WAL durability for every engine: always (fsync before each Append returns) | "+
			"interval (fsync on a timer; see -sync-interval) | "+
			"rotate (page-cache within a segment, fsync once at rotation) | "+
			"off (rely on the OS; fastest, weakest)")
	syncEvery = flag.Duration("sync-interval", 100*time.Millisecond, "fsync cadence when -sync=interval")
	shipBatch = flag.Int("ship-batch", 0,
		"feed server batch CAP (0 = 4096): batches carry only what's available, so they stay small at head and fill to the cap when a replica is catching up")
	maxLag = flag.Int("max-lag", 0,
		"write-gate STOP threshold: stall the producer unless at least -valve replicas are within this many rows of head "+
			"(0 = off, fully async; the gate trades producer latency for a bounded failover gap)")
	slowLag = flag.Int("slowdown-lag", 0,
		"write-gate SLOWDOWN threshold: above this the producer pays a scaled per-append delay (default max-lag/2)")
	valveQuorum = flag.Int("valve", 1, "how many replicas must be within the lag thresholds for the gate to stay open")
	csvPath     = flag.String("csv", "",
		"append one row per component per frame (250ms) to this CSV file - plot-ready samples of every seam")
	nsRamp = flag.Duration("ns-ramp", 0,
		"activate namespaces stepwise: start with 1, +1 every interval until -namespaces are live (0 = all active from start) - watch performance vs namespace count over time")
	nsCount = flag.Int("namespaces", 1, "produce across N namespaces (round-robin) - each gets its own WAL, feed stream, board, and floor")
)

// ---------- precanned scenarios ----------

// preset bundles a full scenario; explicit flags always win over its values.
type preset struct {
	rate        int // 0 = uncapped (produce as fast as the primary acks)
	produce     time.Duration
	replicas    string
	rowsPerFile int
	sync        string // "" keeps the -sync flag default ("always")
	namespaces  int    // 0 keeps the -namespaces flag default (1)
	story       string
}

var presets = map[string]preset{
	// The firehose: 20k rows/s into 4 replicas with mixed personalities,
	// including one long blackout — watch retention pile up and drain.
	"heavy": {
		rate: 20000, produce: 20 * time.Second, rowsPerFile: 2000,
		replicas: "4s/3s/2,3s/8s/1,5s/5s/2,2s/12s/1",
		story:    "20k rows/s, 4 replicas, mixed outages incl. a 12s blackout",
	},

	// The playground: YOU are the chaos. No automatic outages — kill and
	// revive replicas with the number keys, watch retention/marks/freshness
	// respond, and feel the -max-lag valve close when you kill too many.
	"play": {
		rate: 5000, produce: 10 * time.Minute, rowsPerFile: 1000,
		replicas: "0s/0s/0,0s/0s/0,0s/0s/0,0s/0s/0",
		story:    "5k rows/s, 4 replicas, NO auto outages - kill/revive with keys 1-4, q finishes",
	},

	// The full fleet: 8 replicas at firehose rate — replica-1 and replica-2
	// are pinned ALWAYS ACTIVE (cycles=0 → never drop), the other six churn
	// with mixed outages including two long blackouts.
	"heavy-heavy": {
		rate: 100000, produce: 20 * time.Second, rowsPerFile: 2000,
		replicas: "0s/0s/0,0s/0s/0,4s/3s/2,3s/8s/1,5s/5s/2,2s/12s/1,3s/6s/2,2s/15s/1",
		story:    "20k rows/s, 8 replicas - 2 always active, 6 churning incl. 12s and 15s blackouts",
	},

	// The ceiling hunt: UNCAPPED producer (rate 0 = append back-to-back as
	// fast as the primary acks) with interval fsync, two always-active
	// replicas riding along — how many rows/s can this host actually do?
	"max": {
		rate: 0, produce: 1 * time.Minute, rowsPerFile: 10000, sync: "interval", namespaces: 64,
		replicas: "0s/0s/0,0s/0s/0,0s/0s/0,0s/0s/0,0s/0s/0",
		story:    "UNCAPPED, interval fsync (100ms), 32 namespaces, 5 always-active replicas - find the ceiling",
	},

	// Constant churn: three replicas that just will not stay connected.
	"flappy": {
		rate: 3000, produce: 15 * time.Second, rowsPerFile: 500,
		replicas: "2s/1s/4,1s/2s/3,3s/1s/3",
		story:    "3k rows/s, 3 replicas flapping constantly",
	},

	// One replica takes a long blackout while the other follows cleanly —
	// the clearest view of the retention floor doing its job.
	"blackout": {
		rate: 5000, produce: 20 * time.Second, rowsPerFile: 1000,
		replicas: "3s/2s/2,2s/18s/1",
		story:    "5k rows/s, 2 replicas, one 18s blackout",
	},

	// No outages at all: pure steady-state ship+apply throughput.
	"calm": {
		rate: 2000, produce: 10 * time.Second, rowsPerFile: 200,
		replicas: "0s/0s/0,0s/0s/0,0s/0s/0",
		story:    "2k rows/s, 3 replicas, no outages (steady state)",
	},
}

// presetNames lists the precanned scenarios for the flag help.
func presetNames() string {
	return "play|heavy|heavy-heavy|max|flappy|blackout|calm"
}

// applyPreset overlays the chosen preset onto any flag the user did NOT set
// explicitly — so `-preset heavy -rate 5000` runs heavy's topology at 5k.
func applyPreset() {
	if *presetName == "" {
		return
	}

	p, ok := presets[*presetName]
	if !ok {
		fmt.Fprintf(os.Stderr, "unknown preset %q — available: %s\n", *presetName, presetNames())
		os.Exit(2)
	}

	// Which flags did the user set explicitly on the command line?
	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })

	if !set["rate"] {
		*rowsPerSec = p.rate
	}

	if !set["produce"] {
		*produceFor = p.produce
	}

	if !set["replicas"] {
		*replicaSpec = p.replicas
	}

	if !set["rows-per-file"] {
		*rowsPerFile = p.rowsPerFile
	}

	if !set["sync"] && p.sync != "" {
		*syncMode = p.sync
	}

	if !set["namespaces"] && p.namespaces > 0 {
		*nsCount = p.namespaces
	}

	fmt.Printf("preset %q: %s\n", *presetName, p.story)
}

// cadence is one replica's parsed outage personality.
type cadence struct {
	up, down time.Duration
	cycles   int
}

// parseReplicas turns "3s/2s/2,2s/6s/1" into cadences; the demo scales to
// however many replicas are specified.
func parseReplicas(spec string) ([]cadence, error) {
	var out []cadence

	for _, part := range strings.Split(spec, ",") {
		fields := strings.Split(strings.TrimSpace(part), "/")
		if len(fields) != 3 {
			return nil, fmt.Errorf("replica spec %q: want up/down/cycles", part)
		}

		up, err := time.ParseDuration(fields[0])
		if err != nil {
			return nil, fmt.Errorf("replica spec %q: up: %w", part, err)
		}

		down, err := time.ParseDuration(fields[1])
		if err != nil {
			return nil, fmt.Errorf("replica spec %q: down: %w", part, err)
		}

		var cycles int
		if _, err := fmt.Sscanf(fields[2], "%d", &cycles); err != nil || cycles < 0 {
			return nil, fmt.Errorf("replica spec %q: cycles must be a non-negative integer", part)
		}

		out = append(out, cadence{up: up, down: down, cycles: cycles})
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("at least one replica required")
	}

	return out, nil
}

// ---------- per-component diagnostics (gRPC + HTTP faces) ----------

// node is one component's observability face: its collector served over its
// OWN gRPC and HTTP listeners, plus the dashboard's last-received snapshot.
type node struct {
	name     string
	grpcAddr string
	httpAddr string

	latest atomic.Pointer[statspb.Snapshot] // last snapshot seen by the watcher

	stopGRPC func()
	stopHTTP func()
}

// serveStats gives one component its own diagnostics endpoints. extraSvc lets
// the primary register its data-plane service (ReplicaFeed) on the same gRPC
// server — exactly how a real node would compose them.
func serveStats(c *stats.Collector, name string, extraSvc func(*grpc.Server)) *node {
	n := &node{name: name}

	// gRPC face: statspb.Stats (+ the component's data plane, if any).
	glis, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)

	gsrv := grpc.NewServer()
	statspb.RegisterStatsServer(gsrv, stats.NewService(c))
	if extraSvc != nil {
		extraSvc(gsrv)
	}

	go func() { _ = gsrv.Serve(glis) }()
	n.grpcAddr = glis.Addr().String()
	n.stopGRPC = gsrv.Stop

	// HTTP face: /stats and /metrics (same payload, both spellings).
	hlis, err := net.Listen("tcp", "127.0.0.1:0")
	must(err)

	mux := http.NewServeMux()
	mux.Handle("/stats", stats.Handler(c))
	mux.Handle("/metrics", stats.Handler(c))
	hsrv := &http.Server{Handler: mux}

	go func() { _ = hsrv.Serve(hlis) }()
	n.httpAddr = hlis.Addr().String()
	n.stopHTTP = func() { _ = hsrv.Close() }

	return n
}

// watch subscribes to the node's own gRPC Watch stream and keeps the latest
// snapshot for the dashboard — the dashboard never touches engines directly.
func (n *node) watch(ctx context.Context) {
	conn, err := grpc.NewClient(n.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return
	}

	defer conn.Close()
	client := statspb.NewStatsClient(conn)

	for ctx.Err() == nil {
		// (Re)open the watch stream; retry briefly if the server is starting.
		stream, err := client.Watch(ctx, &statspb.WatchRequest{IntervalMs: 200})
		if err != nil {
			sleep(ctx, 200*time.Millisecond)
			continue
		}

		// Consume snapshots until the stream ends.
		for {
			snap, err := stream.Recv()
			if err != nil {
				break
			}

			n.latest.Store(snap)
		}
	}
}

// ---------- one replica rig ----------

// rig is one replica: its engine, its client, and its own outage cadence.
type rig struct {
	name   string
	engine *engine.Engine
	client *replication.FeedClient

	// upFor/downFor define the outage cadence; cycles limits how many
	// down/up rounds happen before the rig stays up for good.
	upFor, downFor time.Duration
	cycles         int

	state atomic.Value // "FOLLOW" | "OUTAGE" | "DONE"

	// toggle flips the rig between FOLLOW and OUTAGE on demand — the game
	// controls (number keys) feed this alongside the automatic cadence.
	toggle chan struct{}

	// Run accounting for the end-of-run summary.
	outages atomic.Int64
	downNs  atomic.Int64

	// fresh is the rig's own tail-freshness recorder (set after its collector
	// exists; the hook nil-checks, so early snapshots are safe).
	fresh *stats.Recorder
}

// run drives the rig until ctx ends: the automatic outage cadence (while
// cycles remain) PLUS manual toggles from the keyboard — a toggle during
// FOLLOW kills the node, a toggle during OUTAGE (auto or manual) revives it.
func (r *rig) run(ctx context.Context) {
	autoOutages := 0

	for ctx.Err() == nil {
		// Follow: start the client.
		r.state.Store("FOLLOW")
		runCtx, stop := context.WithCancel(ctx)

		// One feed stream per namespace, all part of this follow session.
		done := make(chan error, len(nsNames))
		for _, n := range nsNames {
			go func(n string) { done <- r.client.Run(runCtx, n) }(n)
		}

		// drain waits out every stream after stop.
		drain := func(already int) {
			for i := already; i < len(nsNames); i++ {
				<-done
			}
		}

		// The follow phase ends on the auto timer (while cadence cycles
		// remain), a manual kill, or the demo ending.
		var autoDown <-chan time.Time
		if autoOutages < r.cycles {
			autoDown = time.After(r.upFor)
		}

		manual := false
		select {
		case <-ctx.Done():
			stop()
			drain(0)
			return

		case <-done:
			stop()
			drain(1)
			return // a stream ended on its own (engine closing)

		case <-autoDown:
			autoOutages++

		case <-r.toggle:
			manual = true
		}

		// Outage: drop the stream; the primary keeps our mark and retains WAL.
		r.state.Store("OUTAGE")
		r.outages.Add(1)
		downAt := time.Now()
		stop()
		drain(0)

		// Manual outages last until revived by hand; auto outages end on
		// their timer but also accept an early manual revive.
		var autoUp <-chan time.Time
		if !manual {
			autoUp = time.After(r.downFor)
		}

		select {
		case <-ctx.Done():
			r.downNs.Add(int64(time.Since(downAt)))
			return
		case <-autoUp:
		case <-r.toggle:
		}

		r.downNs.Add(int64(time.Since(downAt)))
	}
}

// tailFreshness measures the age of an engine's newest row in ms. On a
// replica that is the full append -> ship -> apply propagation; on the
// primary it is simply "how long since the last append" — and the DIFFERENCE
// between the two is the replica's time-lag (how many ms of history it is
// missing), which stays honest even when the producer goes idle.
// freshProbe rotates the freshness probe window across namespaces so each
// call reads at most 8 rows (full coverage within ~2s at the 200ms sampling
// cadence) instead of one read per namespace per sample.
var freshProbe atomic.Int64

func tailFreshness(ctx context.Context, e *engine.Engine) float64 {
	// Across namespaces: the age of the engine's newest row anywhere (round-
	// robin production keeps every namespace hot). Probe a rotating window of
	// up to 8 namespaces per call — a freshness GAUGE tolerates ~2s of probe
	// staleness; 64 reads per sample per component does not.
	probe := min(len(nsNames), 8)
	offset := int(freshProbe.Add(int64(probe))) % len(nsNames)

	best := 0.0
	for i := 0; i < probe; i++ {
		age := nsFreshness(ctx, e, nsNames[(offset+i)%len(nsNames)])
		if age > 0 && (best == 0 || age < best) {
			best = age
		}
	}

	return best
}

// nsFreshness is one namespace's newest-row age in ms.
func nsFreshness(ctx context.Context, e *engine.Engine, ns string) float64 {
	head, err := e.Head(ctx, ns)
	if err != nil || head == 0 {
		return 0
	}

	rr, err := e.Read(ctx, ns, head-1, 1)
	if err != nil || len(rr.Records) == 0 {
		return 0
	}

	nanos, ok := rr.Records[0]["t"].(int64)
	if !ok {
		return 0
	}

	return float64(time.Since(time.Unix(0, nanos)).Microseconds()) / 1000
}

// ---------- the demo ----------

type demo struct {
	primary     *engine.Engine
	primaryPath string
	feed        *replication.FeedServer
	rigs        []*rig
	nodes       []*node // [0] = primary, [1..] = rigs in order

	// ackRec lives in the PRIMARY's collector: the producer records every
	// Append ack into it, so the full distribution (percentiles, stddev,
	// EWMA) is served by the primary's own /stats endpoint.
	ackRec *stats.Recorder

	produced   atomic.Int64
	producedNS []atomic.Int64 // per-namespace row counters (verify per ns)
	started    time.Time

	// Game state: quit ends production early ('q'); gate is the primary's
	// write-admission valve (nil = fully async); valveHold accumulates time
	// the producer spent delayed or stalled by it.
	quit        chan struct{}
	interactive bool
	gate        *replication.Gate
	valveHold   atomic.Int64

	// Run accounting for the end-of-run summary. ackAll is the LIFETIME ack
	// record (the collector's window drains per frame; this one drains once).
	ackAll     *stats.Recorder
	produceEnd time.Time
	converged  time.Time

	// activeNS is how many namespaces the producer currently spreads over
	// (stepped up by the -ns-ramp goroutine; all of them when no ramp).
	activeNS atomic.Int64

	// csvW, when -csv is set, receives one sample row per component per
	// frame — the plot-ready export of the same endpoint-fed numbers the
	// dashboard renders. frame() is the only writer.
	csvW *os.File

	// Peaks observed by the dashboard (frame() is the only writer).
	peakFiles   int
	peakBytes   int64
	peakHeld    int64 // rows of WAL held by retention
	peakLagRows []int64
	peakLagMs   []float64
}

func main() {
	flag.Parse()
	applyPreset()

	d, cleanup := setup()
	defer cleanup()

	// Game mode: single keystrokes when we own an ANSI terminal.
	var restoreTTY func()
	d.interactive, restoreTTY = gameOn()
	defer restoreTTY()

	ctx, stopAll := context.WithCancel(context.Background())
	defer stopAll()

	// Namespace ramp: activate one more namespace every interval.
	if *nsRamp > 0 {
		go func() {
			tick := time.NewTicker(*nsRamp)
			defer tick.Stop()
			for d.activeNS.Load() < int64(len(nsNames)) {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					d.activeNS.Add(1)
				}
			}
		}()
	}

	// Producer + replica rigs + per-node metric watchers + keys + dashboard.
	go d.produce(ctx)
	for _, r := range d.rigs {
		go r.run(ctx)
	}

	for _, n := range d.nodes {
		go n.watch(ctx)
	}

	go d.keys(ctx)

	renderDone := make(chan struct{})
	go d.render(ctx, renderDone)

	// Story: produce until the window ends (or 'q'), then let everyone
	// converge and prune.
	select {
	case <-time.After(*produceFor):
	case <-d.quit:
	case <-ctx.Done():
	}

	d.produceEnd = time.Now()
	d.waitConverged(ctx)
	d.converged = time.Now()
	sleep(ctx, time.Second) // one last calm frame

	stopAll()
	<-renderDone
	d.verify()
	d.summary()
}

// ---------- game controls ----------

// gameOn puts the terminal in cbreak mode (keystrokes arrive without Enter,
// no echo) and returns a restore func. Interactive only for ANSI TTY runs.
func gameOn() (bool, func()) {
	noop := func() {}
	if *plain || *silent {
		return false, noop
	}

	fi, err := os.Stdin.Stat()
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return false, noop
	}

	// Save the terminal state, then drop canonical mode + echo.
	saved, err := stty("-g")
	if err != nil {
		return false, noop
	}

	if _, err := stty("-icanon", "-echo", "min", "1", "time", "0"); err != nil {
		return false, noop
	}

	return true, func() { _, _ = stty(strings.TrimSpace(saved)) }
}

// stty runs one stty command against the demo's terminal.
func stty(args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()

	return string(out), err
}

// keys reads single keystrokes and makes the demo a game: a replica's number
// kills or revives it; q stops producing and finishes with verification.
func (d *demo) keys(ctx context.Context) {
	if !d.interactive {
		return
	}

	buf := make([]byte, 1)
	for ctx.Err() == nil {
		n, err := os.Stdin.Read(buf)
		if err != nil || n == 0 {
			return
		}

		b := buf[0]

		// q or ctrl-c: stop producing; toggles keep working while converging.
		if b == 'q' || b == 3 {
			select {
			case <-d.quit:
			default:
				close(d.quit)
			}

			continue
		}

		// 1..9: toggle that replica (non-blocking; repeats while one is
		// pending are dropped).
		if b < '1' || b > '9' {
			continue
		}

		idx := int(b - '1')
		if idx >= len(d.rigs) {
			continue
		}

		select {
		case d.rigs[idx].toggle <- struct{}{}:
		default:
		}
	}
}

// ---------- setup ----------

func setup() (*demo, func()) {
	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))

	// Real engines in temp dirs; rotation every 200 rows.
	newEngine := func(tag string) (*engine.Engine, string) {
		dir, err := os.MkdirTemp("", "statefs-demo-"+tag+"-*")
		must(err)

		cfg := engine.DefaultConfig()
		cfg.LocalPath = filepath.Join(dir, "blocks")
		cfg.ManifestPath = filepath.Join(dir, "statefs.db")
		cfg.WALEnabled = true
		cfg.MaxRowsPerFile = *rowsPerFile
		cfg.SegmentMaxAge = 0
		cfg.WALSync = *syncMode // same durability policy on primary AND replicas
		cfg.WALSyncInterval = *syncEvery

		e, err := engine.NewEngine(cfg, quiet)
		must(err)

		return e, cfg.LocalPath
	}

	// Replica topology from the -replicas flag (any count, any cadence).
	cadences, err := parseReplicas(*replicaSpec)
	must(err)

	// Namespace list from -namespaces: each gets its own WAL, stream, floor.
	if *nsCount > 1 {
		nsNames = make([]string, *nsCount)
		for i := range nsNames {
			nsNames[i] = fmt.Sprintf("demo-%d", i+1)
		}
	}

	members := make([]string, len(cadences))
	for i := range cadences {
		members[i] = fmt.Sprintf("replica-%d", i+1)
	}

	primary, primaryPath := newEngine("primary")
	// Normalize so the dashboard/summary show the effective cap.
	if *shipBatch <= 0 {
		*shipBatch = 4096
	}

	// Shipped-batch sizes flow into the PRIMARY's stats collector via the
	// feed server's OnShip hook — one overall sampler plus one per member.
	// (pCol is created just below; the hook only fires once streams run.)
	var pCol *stats.Collector
	feed := replication.NewFeedServer(primary, replication.ServerOptions{
		MaxBatch: int64(*shipBatch),
		OnShip: func(member string, rows int, bytes int64) {
			pCol.Sampler("ship_batch").Record(float64(rows))
			pCol.Sampler("ship_batch/" + member).Record(float64(rows))
			pCol.Sampler("ship_bytes").Record(float64(bytes))
			pCol.Sampler("ship_bytes/" + member).Record(float64(bytes))
		},
	}, quiet)

	d := &demo{
		primary:     primary,
		primaryPath: primaryPath,
		feed:        feed,
		started:     time.Now(),
		quit:        make(chan struct{}),
		ackAll:      stats.NewRecorder(),
		producedNS:  make([]atomic.Int64, len(nsNames)),
	}

	// The primary's diagnostics: its collector reports term + believed member
	// marks via the extra hook; its gRPC server ALSO carries the data plane.
	pCol = stats.NewCollector("primary", "primary", primary, func(s *statspb.Snapshot) {
		s.Replication.Term = feed.Term()
		s.Replication.MemberMarks = make(map[string]int64)
		for _, member := range members {
			total := int64(0)
			for _, n := range nsNames {
				if mark, ok := feed.Mark(n, coord.Member(member)); ok {
					total += mark
				}
			}

			s.Replication.MemberMarks[member] = total
		}

		// The primary's own tail age — the baseline replicas' tail ages are
		// compared against to get TIME lag.
		s.Replication.TailFreshnessMs = tailFreshness(context.Background(), primary)
	})
	pCol.SetEnabled(*diagnostics)
	d.ackRec = pCol.Recorder("append_ack")

	pNode := serveStats(pCol, "primary", func(g *grpc.Server) {
		replicafeedpb.RegisterReplicaFeedServer(g, feed)
	})
	d.nodes = append(d.nodes, pNode)

	// Arm the write gate (pkg/replication.Gate) when -max-lag is set: the
	// real admission mechanism, not demo machinery — the producer calls
	// Admit around every append exactly as a node's write door would.
	if *maxLag > 0 {
		if *slowLag <= 0 {
			*slowLag = *maxLag / 2
		}

		d.gate = replication.NewGate(feed, primary, replication.GateConfig{
			Quorum:       *valveQuorum,
			SlowdownRows: int64(*slowLag),
			StopRows:     int64(*maxLag),
		})
	}

	// Replica clients dial the primary's gRPC address (data plane + stats
	// share one server, like a real node).
	conn, err := grpc.NewClient(pNode.grpcAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	must(err)

	// One rig per spec, each with its own outage personality (default:
	// replica-1 flappy with short repeated outages, replica-2 one long outage).
	buildRig := func(name string, c cadence) {
		engine, _ := newEngine(name)
		r := &rig{
			name:   name,
			engine: engine,
			client: replication.NewFeedClient(conn, engine, name, replication.ClientOptions{}, quiet),
			upFor:  c.up, downFor: c.down, cycles: c.cycles,
			toggle: make(chan struct{}, 1),
		}
		r.state.Store("FOLLOW")

		// The replica's diagnostics: it self-reports its follow state and the
		// freshness of its own tail (gauge + recorded sample for the EWMA).
		col := stats.NewCollector(name, "replica", engine, func(s *statspb.Snapshot) {
			s.Replication.State, _ = r.state.Load().(string)

			ms := tailFreshness(context.Background(), r.engine)
			s.Replication.TailFreshnessMs = ms
			if r.fresh != nil && ms > 0 {
				r.fresh.Record(time.Duration(ms * float64(time.Millisecond)))
			}
		})
		col.SetEnabled(*diagnostics)
		r.fresh = col.Recorder("tail_freshness")

		d.nodes = append(d.nodes, serveStats(col, name, nil))
		d.rigs = append(d.rigs, r)
	}

	for i, c := range cadences {
		buildRig(members[i], c)
	}

	d.peakLagRows = make([]int64, len(d.rigs))
	d.peakLagMs = make([]float64, len(d.rigs))

	// Ramp mode starts on one namespace; otherwise all are active at once.
	if *nsRamp > 0 {
		d.activeNS.Store(1)
	} else {
		d.activeNS.Store(int64(len(nsNames)))
	}

	// Plot export: open the CSV and write its header once.
	if *csvPath != "" {
		f, err := os.Create(*csvPath)
		must(err)
		d.csvW = f
		fmt.Fprintln(f, "t_s,component,ns,state,head,floor,lag_rows,delay_ms,row_tps,row_tps_ewma,"+
			"ack_p50_ms,ack_p95_ms,ack_p99_ms,ack_ewma_ms,ship_mean,ship_ewma,fresh_ms,"+
			"retained_files,retained_bytes,goroutines,heap_bytes,cpu_pct,gc")
	}

	cleanup := func() {
		if d.csvW != nil {
			_ = d.csvW.Close()
		}

		for _, n := range d.nodes {
			n.stopGRPC()
			n.stopHTTP()
		}

		_ = conn.Close()
		_ = primary.Close()
		for _, r := range d.rigs {
			_ = r.engine.Close()
		}
	}

	return d, cleanup
}

// ---------- producer (the append seam) ----------

// produce feeds the primary in random batches, timing every Append call —
// that duration IS the ack boundary (WAL write + fsync per policy).
// rate 0 = UNCAPPED: fixed 2000-row batches back-to-back, no pacing — the
// only throttle left is the primary's own ack, so the dashboard's append
// rate IS this host's ceiling under the chosen -sync policy.
func (d *demo) produce(ctx context.Context) {
	rng := rand.New(rand.NewSource(42))
	interval := 25 * time.Millisecond
	perTick := max(1, int(float64(*rowsPerSec)*interval.Seconds()))
	deadline := time.Now().Add(*produceFor)

	// A gate stall must still notice 'q': derive a context that cancels on quit.
	gateCtx, cancelGate := context.WithCancel(ctx)
	defer cancelGate()
	go func() {
		select {
		case <-d.quit:
			cancelGate()
		case <-gateCtx.Done():
		}
	}()

	tick := 0
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}

		// 'q' pressed: stop producing now.
		select {
		case <-d.quit:
			return
		default:
		}

		// Round-robin over the ACTIVE namespaces only (ramp-aware).
		active := int(d.activeNS.Load())
		target := nsNames[tick%active]
		tick++

		// The write gate: OPEN admits, SLOWDOWN delays, STOP stalls — the
		// failover guarantee (-valve replicas within -max-lag) enforced at
		// the write door, per namespace.
		if d.gate != nil {
			t0 := time.Now()
			if err := d.gate.Admit(gateCtx, target); err != nil {
				return
			}

			d.valveHold.Add(int64(time.Since(t0)))
		}

		// Batch size: paced jitter around the target rate, or a flat 2000
		// when uncapped.
		n := 2000
		if *rowsPerSec > 0 {
			n = 1 + rng.Intn(perTick*2)
		}

		idx := (tick - 1) % active
		start := d.producedNS[idx].Load()

		// Rows carry their append wall-clock so replicas' tail freshness is
		// measurable end to end (append -> ship -> apply). "i" is contiguous
		// PER NAMESPACE for verification.
		recs := makeRecs(start, n, time.Now())

		t0 := time.Now()
		if _, err := d.primary.Append(ctx, target, recs); err != nil {
			return // engine closing
		}

		d.producedNS[idx].Add(int64(n))

		ack := time.Since(t0)
		d.ackRec.Record(ack) // the primary endpoint's per-window view
		d.ackAll.Record(ack) // the lifetime record for the run summary
		d.produced.Add(int64(n))

		// Uncapped mode never sleeps — straight back into the next Append.
		if *rowsPerSec > 0 {
			sleep(ctx, interval)
		}
	}
}

// ---------- convergence + verification ----------

// waitConverged polls until every replica is at the primary's head, the floor
// has followed them there, and all fully-sealed retained WAL files are pruned.
func (d *demo) waitConverged(ctx context.Context) {
	for ctx.Err() == nil {
		// Only namespaces that actually produced count (ramp may not reach all).
		produced := 0
		for i := range nsNames {
			if d.producedNS[i].Load() > 0 {
				produced++
			}
		}

		files, _ := d.walFiles()
		converged := files == produced // one live WAL file per produced namespace

		// Every produced namespace: all replicas at head, floor caught up.
		for i, ns := range nsNames {
			if d.producedNS[i].Load() == 0 {
				continue
			}

			pHead, _ := d.primary.Head(ctx, ns)
			floor, ok := d.primary.ReplicationFloor(ns)
			converged = converged && pHead > 0 && ok && floor == pHead

			for _, r := range d.rigs {
				h, _ := r.engine.Head(ctx, ns)
				converged = converged && h == pHead
			}
		}

		if converged {
			return
		}

		sleep(ctx, 50*time.Millisecond)
	}
}

// verify proves convergence from the data itself, per replica.
func (d *demo) verify() {
	ctx := context.Background()

	// Every replica must hold every namespace's exact row range, contiguous.
	for _, r := range d.rigs {
		for i, ns := range nsNames {
			want := d.producedNS[i].Load()
			rr, err := r.engine.Read(ctx, ns, 0, want+100)
			must(err)

			// Every row present, in order, no duplicates.
			for k, rec := range rr.Records {
				if got, ok := rec["i"].(int64); !ok || got != int64(k) {
					fmt.Println(red(fmt.Sprintf("VERIFY FAILED %s %s at row %d: got %v", r.name, ns, k, rec["i"])))
					os.Exit(1)
				}
			}

			if int64(len(rr.Records)) != want {
				fmt.Println(red(fmt.Sprintf("VERIFY FAILED %s %s: produced %d, replica has %d", r.name, ns, want, len(rr.Records))))
				os.Exit(1)
			}
		}
	}

	fmt.Println(green(fmt.Sprintf("VERIFIED: all %d replicas hold exactly %d contiguous rows across %d namespace(s) - no gaps, no duplicates.",
		len(d.rigs), d.produced.Load(), len(nsNames))))
}

// summary prints the end-of-run report: configuration, producer totals, the
// LIFETIME ack distribution, valve/retention behavior, convergence time, and
// per-replica outage + peak-lag accounting (rows AND time).
func (d *demo) summary() {
	produced := d.produced.Load()
	produceSecs := d.produceEnd.Sub(d.started).Seconds()

	name := *presetName
	if name == "" {
		name = "custom"
	}

	rate := fmt.Sprintf("%d rows/s target", *rowsPerSec)
	if *rowsPerSec == 0 {
		rate = "UNCAPPED"
	}

	fmt.Println()
	fmt.Println(cyan("================================ run summary ================================"))
	fmt.Printf("%s %s | sync %s | %s | ship-batch %d | %d replica(s) | %d namespace(s)\n",
		dim("scenario  "), name, *syncMode, rate, *shipBatch, len(d.rigs), len(nsNames))
	fmt.Printf("%s %d rows in %.1fs -> effective %s\n",
		dim("produced  "), produced, produceSecs, bold(fmt.Sprintf("%.0f rows/s", float64(produced)/produceSecs)))

	// The lifetime ack distribution (every Append the producer made).
	lat := d.ackAll.Drain(time.Now())
	fmt.Printf("%s p50 %s p90 %s p95 %s p99 %s max %s | mean %s ±%s (%d appends)\n",
		dim("ack       "),
		fmtUs(lat.P50Us), fmtUs(lat.P90Us), fmtUs(lat.P95Us), fmtUs(lat.P99Us), fmtUs(lat.MaxUs),
		fmtUs(lat.MeanUs), fmtUs(lat.StddevUs), lat.Count)

	// The gate's total cost, if it was armed.
	if *maxLag > 0 {
		fmt.Printf("%s slowdown %d / stop %d rows, quorum %d | producer paid %s total\n",
			dim("gate      "), *slowLag, *maxLag, *valveQuorum, fmtDur(time.Duration(d.valveHold.Load())))
	}

	fmt.Printf("%s peak %d file(s) / %s on disk (%d rows of WAL held)\n",
		dim("retention "), d.peakFiles, fmtBytes(d.peakBytes), d.peakHeld)
	fmt.Printf("%s %s from producer stop to floor=head + prune\n",
		dim("converge  "), fmtDur(d.converged.Sub(d.produceEnd)))

	// Per-replica accounting: outages, downtime, and PEAK replication delay —
	// how many seconds of the primary's history the replica was missing at
	// its worst — plus the same peak in rows.
	for i, r := range d.rigs {
		fmt.Printf("%-10s %d outage(s), down %s | peak delay %s behind primary (%d rows)\n",
			r.name, r.outages.Load(), fmtDur(time.Duration(r.downNs.Load())),
			bold(fmtMs(d.peakLagMs[i])), d.peakLagRows[i])
	}

	fmt.Println(cyan("============================================================================="))
}

// ---------- the dashboard (a pure consumer of the stats endpoints) ----------

func (d *demo) render(ctx context.Context, done chan<- struct{}) {
	defer close(done)

	// Hide the cursor while redrawing (its jumping reads as flicker too).
	if !*plain && !*silent {
		fmt.Print("\033[?25l")
		defer fmt.Print("\033[?25h")
	}

	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			d.frame() // final frame with the end state
			return
		case <-tick.C:
			d.frame()
		}
	}
}

// frame renders one dashboard from the components' own reported snapshots.
// The only number from outside the endpoints: WAL files on disk (a
// filesystem fact). Even the producer's ack distribution arrives via the
// primary's endpoint (the producer records into the primary's collector).
func (d *demo) frame() {
	pSnap := d.nodes[0].latest.Load()
	files, bytes := d.walFiles()

	// The whole frame is composed off-screen and written in ONE syscall:
	// home the cursor, overwrite each line (erase-to-EOL), clear below.
	// No full-screen clear -> no flicker.
	var b strings.Builder
	flush := func() {
		// Silent: sampling/CSV happened above; draw nothing.
		if *silent {
			return
		}

		if *plain {
			fmt.Print(b.String())
			return
		}

		os.Stdout.WriteString("\033[H" + strings.ReplaceAll(b.String(), "\n", "\033[K\n") + "\033[J")
	}

	// Header: identity + where each component's endpoints live.
	term := uint64(0)
	if pSnap != nil && pSnap.Replication != nil {
		term = pSnap.Replication.Term
	}

	fmt.Fprintf(&b, "%s | term %d | t+%4.1fs | sync %s | diagnostics %v\n",
		cyan("statefs replication - live"), term, time.Since(d.started).Seconds(), *syncMode, *diagnostics)
	for _, n := range d.nodes {
		fmt.Fprintln(&b, dim(fmt.Sprintf("  %-9s  http://%s/stats   grpc %s", n.name, n.httpAddr, n.grpcAddr)))
	}

	fmt.Fprintln(&b, dim(strings.Repeat("=", 78)))

	// Diagnostics off: nothing to draw — the endpoints say so themselves.
	if pSnap == nil || !pSnap.DiagnosticsEnabled {
		fmt.Fprintln(&b, "diagnostics disabled - endpoints answer identity only (-stats=true to capture)")
		flush()
		return
	}

	// -- primary, from ITS endpoint --
	// Aggregate positions across all namespaces (per-ns detail on nsLine).
	pHead, floor := int64(0), int64(0)
	for _, st := range pSnap.Engine.Namespaces {
		pHead += st.Head
		floor += st.Floor
	}

	fmt.Fprintf(&b, "%s  head %8d  append %s (ewma %7.0f)\n",
		cyan("PRIMARY"), pHead, bold(fmt.Sprintf("%7.0f rows/s", pSnap.Engine.RowTps)), pSnap.Engine.RowTpsEwma)
	fmt.Fprintf(&b, "         %s\n", ackLine(pSnap.Latencies["append_ack"]))
	fmt.Fprintf(&b, "         %s\n", shipLine(d, pSnap))
	fmt.Fprintf(&b, "         floor %7d  (holding %d rows of WAL)  retained %d file(s), %s\n",
		floor, pHead-floor, files, fmtBytes(bytes))

	// The backpressure valve, judged from the primary's own reported marks.
	if *maxLag > 0 {
		fmt.Fprintf(&b, "         %s\n", d.valveLine(pSnap, pHead))
	}

	// Namespace visibility: how many are live, and each one's ingestion rate
	// (8-wide grid of rows/s, namespace-number order).
	fmt.Fprintf(&b, "         %s\n", nsTable(d, pSnap))
	fmt.Fprintln(&b, dim(fmt.Sprintf("         %s", procLine(pSnap.Process))))
	fmt.Fprintln(&b)

	// CSV sample: the primary's row for this frame.
	d.csvRow("primary", "PRIMARY", pHead, floor, 0, 0, pSnap, files, bytes)

	// Track retention peaks for the run summary.
	if files > d.peakFiles {
		d.peakFiles, d.peakBytes = files, bytes
	}

	if held := pHead - floor; held > d.peakHeld {
		d.peakHeld = held
	}

	// -- each replica, from ITS endpoint --
	const width = 40
	for i, r := range d.rigs {
		snap := d.nodes[i+1].latest.Load()
		if snap == nil || !snap.DiagnosticsEnabled {
			fmt.Fprintf(&b, "%s [no data yet]\n", r.name)
			continue
		}

		head := int64(0)
		for _, st := range snap.Engine.Namespaces {
			head += st.Head
		}

		// The marks seam: primary's belief vs the replica's own report.
		mark := pSnap.Replication.MemberMarks[r.name]

		// Tail-freshness EWMA from the replica's own recorder (the gauge is
		// the instantaneous value; the EWMA is its damped baseline).
		freshEwma := 0.0
		if lat := snap.Latencies["tail_freshness"]; lat != nil {
			freshEwma = lat.EwmaUs
		}

		// TIME lag = replica tail age minus primary tail age: how many ms of
		// history the replica is missing. ~ship+apply latency while
		// following, grows through outages, ~0 when the producer is idle.
		lagMs := max(snap.Replication.TailFreshnessMs-pSnap.Replication.TailFreshnessMs, 0)
		lagRows := pHead - head

		// Peaks for the run summary.
		if lagRows > d.peakLagRows[i] {
			d.peakLagRows[i] = lagRows
		}

		if lagMs > d.peakLagMs[i] {
			d.peakLagMs[i] = lagMs
		}

		// One paint per replica: its health colors the state, the gauge, and
		// the replication delay together.
		hue := stateColor(snap.Replication.State, lagMs)

		// CSV sample: this replica's row for this frame.
		d.csvRow(r.name, snap.Replication.State, head, 0, lagRows, lagMs, snap, 0, 0)

		fmt.Fprintf(&b, "%s [%s] head %8d %s %s\n",
			r.name, hue(fmt.Sprintf("%-6s", snap.Replication.State)), head,
			hue(gauge(head, pHead, width)),
			hue(fmt.Sprintf("delay %s (%d rows)", fmtMs(lagMs), lagRows)))
		fmt.Fprintf(&b, "          apply %7.0f rows/s (ewma %7.0f)  fresh %s (ewma %s)  mark %d (ack gap %d)\n",
			snap.Engine.RowTps, snap.Engine.RowTpsEwma,
			fmtMs(snap.Replication.TailFreshnessMs), fmtUs(freshEwma), mark, head-mark)
		fmt.Fprintln(&b, dim(fmt.Sprintf("          %s", procLine(snap.Process))))
	}

	fmt.Fprintln(&b)

	// Game controls hint.
	if d.interactive {
		fmt.Fprintln(&b, dim(fmt.Sprintf("keys: 1-%d kill/revive replica | q finish and verify", len(d.rigs))))
	}

	flush()
}

// csvRow appends one plot-ready sample line (no-op unless -csv is set).
func (d *demo) csvRow(name, state string, head, floor, lagRows int64, lagMs float64, snap *statspb.Snapshot, files int, bytes int64) {
	if d.csvW == nil || snap == nil || !snap.DiagnosticsEnabled {
		return
	}

	// Optional sections: ack (primary only), ship (primary only).
	var ackP50, ackP95, ackP99, ackEwma float64
	if lat := snap.Latencies["append_ack"]; lat != nil {
		ackP50, ackP95, ackP99, ackEwma = lat.P50Us/1000, lat.P95Us/1000, lat.P99Us/1000, lat.EwmaUs/1000
	}

	var shipMean, shipEwma float64
	if dist := snap.Distributions["ship_batch"]; dist != nil {
		shipMean, shipEwma = dist.Mean, dist.Ewma
	}

	now := time.Since(d.started).Seconds()

	// Aggregate row (ns = "*").
	fmt.Fprintf(d.csvW, "%.2f,%s,*,%s,%d,%d,%d,%.1f,%.0f,%.0f,%.2f,%.2f,%.2f,%.2f,%.0f,%.0f,%.1f,%d,%d,%d,%d,%.1f,%d\n",
		now, name, state, head, floor, lagRows, lagMs,
		snap.Engine.RowTps, snap.Engine.RowTpsEwma,
		ackP50, ackP95, ackP99, ackEwma, shipMean, shipEwma,
		snap.Replication.TailFreshnessMs, files, bytes,
		snap.Process.Goroutines, snap.Process.HeapAllocBytes, snap.Process.CpuPercent, snap.Process.NumGc)

	// One row per namespace: position + ingestion only (the per-ns signals).
	for nsName, st := range snap.Engine.Namespaces {
		fmt.Fprintf(d.csvW, "%.2f,%s,%s,%s,%d,%d,0,0,%.0f,0,0,0,0,0,0,0,0,0,0,0,0,0,0\n",
			now, name, nsName, state, st.Head, st.Floor, st.RowTps)
	}
}

// valveLine reports the write gate from the primary snapshot's believed
// marks: OPEN / SLOWDOWN (scaled append delay) / STOP (producer stalled),
// plus the total time the producer has paid so far.
func (d *demo) valveLine(pSnap *statspb.Snapshot, pHead int64) string {
	marks := make([]int64, 0, len(d.rigs))
	for _, r := range d.rigs {
		marks = append(marks, pSnap.Replication.MemberMarks[r.name])
	}

	sort.Slice(marks, func(i, j int) bool { return marks[i] > marks[j] })

	m := *valveQuorum
	if m < 1 {
		m = 1
	}

	if m > len(marks) {
		m = len(marks)
	}

	// Marks can momentarily lead this frame's head (snapshots are not taken
	// at the same instant) — clamp for display.
	lag := max(pHead-marks[m-1], 0)

	state := green("OPEN")
	switch {
	case lag >= int64(*maxLag):
		state = red("STOP - producer stalled")
	case lag >= int64(*slowLag):
		state = yellow("SLOWDOWN - delaying appends")
	}

	return fmt.Sprintf("gate %s | quorum %d: slowdown at %d, stop at %d rows, %d-th best lag %d | paid %s",
		state, m, *slowLag, *maxLag, m, lag, fmtDur(time.Duration(d.valveHold.Load())))
}

// ackLine renders the producer's Append ack distribution — percentiles,
// spread, and damped baseline — as reported by the primary's endpoint.
func ackLine(lat *statspb.LatencyStats) string {
	if lat == nil || (lat.Count == 0 && lat.EwmaUs == 0) {
		return "ack: no samples yet"
	}

	// Idle window: only the damped baseline is meaningful.
	if lat.Count == 0 {
		return fmt.Sprintf("ack (idle) ewma %s", fmtUs(lat.EwmaUs))
	}

	return fmt.Sprintf("ack p50 %s p90 %s p95 %s p99 %s max %s | mean %s ±%s ewma %s (%d calls)",
		fmtUs(lat.P50Us), fmtUs(lat.P90Us), fmtUs(lat.P95Us), fmtUs(lat.P99Us), fmtUs(lat.MaxUs),
		fmtUs(lat.MeanUs), fmtUs(lat.StddevUs), fmtUs(lat.EwmaUs), lat.Count)
}

// shipLine reports shipped-batch sizes from the primary's own endpoint:
// overall mean/p50/max (rows per AppendBatch) plus each replica's mean —
// small near head, cap-filling during catch-up.
func shipLine(d *demo, pSnap *statspb.Snapshot) string {
	all := pSnap.Distributions["ship_batch"]
	if all == nil {
		return "ship: no batches yet"
	}

	parts := make([]string, 0, len(d.rigs))
	for _, r := range d.rigs {
		if dist := pSnap.Distributions["ship_batch/"+r.name]; dist != nil && dist.Count > 0 {
			parts = append(parts, fmt.Sprintf("%s ~%.0f", r.name, dist.Mean))
		}
	}

	per := ""
	if len(parts) > 0 {
		per = " | per replica: " + strings.Join(parts, " ")
	}

	return fmt.Sprintf("ship batch mean %.0f p50 %.0f max %.0f rows (ewma %.0f, %d batches)%s",
		all.Mean, all.P50, all.Max, all.Ewma, all.Count, per)
}

// nsTable renders per-namespace ingestion (rows/s) as an 8-wide grid of
// numbered values in namespace order, from the component's own endpoint.
func nsTable(d *demo, snap *statspb.Snapshot) string {
	names := make([]string, 0, len(snap.Engine.Namespaces))
	for name := range snap.Engine.Namespaces {
		names = append(names, name)
	}

	// demo-2 before demo-10: order by the numeric suffix, not lexically.
	sort.Slice(names, func(i, j int) bool {
		var a, b int
		fmt.Sscanf(names[i], "demo-%d", &a)
		fmt.Sscanf(names[j], "demo-%d", &b)
		return a < b
	})

	var out strings.Builder
	fmt.Fprintf(&out, "namespaces %d (%d active, rows/s):", len(names), d.activeNS.Load())
	for i, name := range names {
		if i%8 == 0 {
			out.WriteString("\n           ")
		}

		fmt.Fprintf(&out, "%8.0f", snap.Engine.Namespaces[name].RowTps)
	}

	return out.String()
}

// procLine renders one component's process stats (from its own snapshot).
func procLine(p *statspb.ProcessStats) string {
	return fmt.Sprintf("pid %d  goroutines %d  heap %s  cpu %.0f%%  gc %d",
		p.Pid, p.Goroutines, fmtBytes(int64(p.HeapAllocBytes)), p.CpuPercent, p.NumGc)
}

// ---------- colors (ANSI-mode only; -plain stays log-clean) ----------

// paint wraps s in an ANSI color unless -plain. Color AFTER padding — escape
// bytes inside %-6s style verbs would break column alignment.
func paint(code, s string) string {
	if *plain {
		return s
	}

	return "\033[" + code + "m" + s + "\033[0m"
}

func bold(s string) string   { return paint("1", s) }
func dim(s string) string    { return paint("2", s) }
func red(s string) string    { return paint("31;1", s) }
func green(s string) string  { return paint("32", s) }
func yellow(s string) string { return paint("33", s) }
func cyan(s string) string   { return paint("36;1", s) }

// stateColor paints a replica's health: green = following and fresh,
// yellow = following but behind, red = down.
func stateColor(state string, delayMs float64) func(string) string {
	if state == "OUTAGE" {
		return red
	}

	if delayMs > 500 {
		return yellow
	}

	return green
}

// ---------- rendering helpers ----------

// gauge renders x as a proportion of max in a fixed-width bar.
func gauge(x, max int64, width int) string {
	if max <= 0 {
		return "[" + strings.Repeat("-", width) + "]"
	}

	fill := min(int(x*int64(width)/max), width)

	return "[" + strings.Repeat("#", fill) + strings.Repeat("-", width-fill) + "]"
}

func fmtDur(d time.Duration) string {
	if d <= 0 {
		return "0"
	}

	if d < time.Millisecond {
		return fmt.Sprintf("%dus", d.Microseconds())
	}

	if d < time.Second {
		return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000)
	}

	return fmt.Sprintf("%.2fs", d.Seconds())
}

// fmtMs renders a millisecond quantity like fmtDur.
func fmtMs(ms float64) string {
	return fmtDur(time.Duration(ms * float64(time.Millisecond)))
}

// fmtUs renders a microsecond quantity like fmtDur.
func fmtUs(us float64) string {
	return fmtDur(time.Duration(us * float64(time.Microsecond)))
}

func fmtBytes(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	}

	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}

// walFiles counts + sizes the primary's on-disk WAL files (retained + active).
func (d *demo) walFiles() (int, int64) {
	matches, err := filepath.Glob(filepath.Join(d.primaryPath, "*", "wal", "*.wal"))
	if err != nil {
		return -1, 0
	}

	var total int64
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil {
			total += fi.Size()
		}
	}

	return len(matches), total
}

// ---------- small helpers ----------

// makeRecs builds n records carrying their global row index ("i") and their
// append wall-clock ("t") for freshness measurement.
func makeRecs(start int64, n int, at time.Time) []types.Record {
	out := make([]types.Record, n)
	for j := 0; j < n; j++ {
		out[j] = types.Record{
			"i": start + int64(j),
			"v": fmt.Sprintf("row-%d", start+int64(j)),
			"t": at.UnixNano(),
		}
	}

	return out
}

// sleep waits without outliving the context.
func sleep(ctx context.Context, dur time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(dur):
	}
}

func must(err error) {
	if err == nil {
		return
	}

	fmt.Fprintln(os.Stderr, "demo:", err)
	os.Exit(1)
}
