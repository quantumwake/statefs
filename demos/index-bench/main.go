// Command index-bench measures what indexes cost and what they answer, on
// random data of a chosen size, and checks every answer against what the
// data generator knows to be true. It is repeatable: the same seed gives
// the same rows, the same queries, and the same expected answers.
//
// Phases, in order (select with -mode):
//
//	plain       append every row to an engine with no indexes
//	indexed     append the same rows to an engine declaring a hash index on
//	            id, a hash index on user, a btree index on seq, and a vector
//	            index on embedding; then run and verify the queries
//	replicated  the indexed engine as a primary feeding a replica over gRPC;
//	            the replica declares the same indexes and builds its own;
//	            measure the primary's append rate under replication and the
//	            replica's lag, then run the same queries on both sides and
//	            compare the answers row for row
//
// Every query is checked, not sampled: a lookup by id must answer exactly
// the row's position; a lookup by user must answer exactly the rows the
// generator assigned to it; a range by seq must answer exactly that range;
// a vector search for a row's own vector must answer that row first with
// similarity one, and for a few queries the whole top-k is compared to a
// brute-force scan over regenerated vectors. Any discrepancy fails the run
// with a non-zero exit, which is what makes it a smoke test.
//
// Run from the repository root:
//
//	make bench-index                  two million rows, results in bench-results/
//	make smoke-index                  two hundred thousand rows, fails on any discrepancy
//	cd demos && go run ./index-bench -rows 500000 -dims 64 -mode replicated
package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"
	"strconv"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

// options is everything the command line decides.
type options struct {
	rows          int
	batch         int
	dimensions    int
	users         int
	seed          uint64
	pointQueries  int
	vectorQueries int
	bruteForce    int
	mode          string
	out           string
	keep          bool
	rowsPerBlock  int
	cpuProfile    string
	memTableBytes int
	walSync       string
	walInterval   time.Duration
	pebbleMetrics bool
	indexSet      string
}

func main() {
	var opts options
	flag.IntVar(&opts.rows, "rows", 2_000_000, "rows to generate and append")
	flag.IntVar(&opts.batch, "batch", 1000, "rows per Append call")
	flag.IntVar(&opts.dimensions, "dims", 64, "vector dimensions")
	flag.IntVar(&opts.users, "users", 1000, "distinct values of the user column")
	flag.Uint64Var(&opts.seed, "seed", 42, "seed; the same seed gives the same rows, queries and answers")
	flag.IntVar(&opts.pointQueries, "point-queries", 1000, "lookups and ranges to run per index")
	flag.IntVar(&opts.vectorQueries, "vector-queries", 20, "nearest-neighbour queries to run")
	flag.IntVar(&opts.bruteForce, "brute-force", 3, "vector queries whose whole top-k is checked against a brute-force scan")
	flag.StringVar(&opts.mode, "mode", "all", "plain | indexed | replicated | all")
	flag.StringVar(&opts.out, "out", "", "CSV file to append measurements to (phase,metric,value,unit)")
	flag.BoolVar(&opts.keep, "keep", false, "keep the engine directories after the run")
	flag.IntVar(&opts.rowsPerBlock, "rows-per-block", 10_000, "rows per sealed block")
	flag.StringVar(&opts.cpuProfile, "cpuprofile", "", "write a CPU profile of the whole run to this file")
	flag.IntVar(&opts.memTableBytes, "index-memtable", 0, "index store memtable bytes per namespace (0 = the engine default)")
	flag.StringVar(&opts.walSync, "wal-sync", "always", "WAL sync mode: always (fsync per Append), interval, or off (page cache only)")
	flag.DurationVar(&opts.walInterval, "wal-sync-interval", 200*time.Millisecond, "fsync cadence when -wal-sync interval")
	flag.BoolVar(&opts.pebbleMetrics, "pebble-metrics", false, "print the index store's flush, compaction and write-stall counters after the appends")
	flag.StringVar(&opts.indexSet, "index-set", "all", "which indexes the indexed phase declares: all | point (the three store-backed ones) | vector")
	flag.Parse()

	if opts.cpuProfile != "" {
		file, err := os.Create(opts.cpuProfile)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}

		pprof.StartCPUProfile(file)
		defer pprof.StopCPUProfile()
	}

	run := &run{options: opts, started: time.Now()}
	err := run.execute()
	pprof.StopCPUProfile()
	if err != nil {
		fmt.Fprintf(os.Stderr, "\nFAIL: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("\nOK in %s\n", time.Since(run.started).Round(time.Millisecond))
}

// run holds one execution: its measurements and its verdicts.
type run struct {
	options       options
	started       time.Time
	measurements  [][]string
	discrepancies int
}

func (run *run) execute() error {
	defer run.flush()

	fmt.Printf("index-bench: %d rows, %d per batch, %d dims, %d users, seed %d, mode %s, wal-sync %s\n",
		run.options.rows, run.options.batch, run.options.dimensions, run.options.users, run.options.seed, run.options.mode, run.options.walSync)

	if run.options.mode == "plain" || run.options.mode == "all" {
		if err := run.plain(); err != nil {
			return err
		}
	}

	if run.options.mode == "indexed" || run.options.mode == "all" {
		if err := run.indexed(); err != nil {
			return err
		}
	}

	if run.options.mode == "replicated" || run.options.mode == "all" {
		if err := run.replicated(); err != nil {
			return err
		}
	}

	if run.discrepancies > 0 {
		return fmt.Errorf("%d discrepancies", run.discrepancies)
	}

	return nil
}

// ---- the data -------------------------------------------------------------

const namespace = "bench"

// generator makes row number position deterministically from the seed, so
// two phases see identical rows and a check can regenerate any row on
// demand without holding the data set in memory.
type generator struct {
	seed       uint64
	dimensions int
	users      int
}

func (gen generator) record(position int) types.Record {
	return types.Record{
		"id":        idOf(position),
		"user":      userOf(position, gen.users),
		"seq":       int64(position),
		"score":     rand.New(rand.NewPCG(gen.seed, uint64(position))).Float64(),
		"embedding": gen.vector(position),
	}
}

// vector is the row's vector, regenerated from the seed and the position.
func (gen generator) vector(position int) []float32 {
	source := rand.New(rand.NewPCG(gen.seed^0x5eed, uint64(position)))
	vector := make([]float32, gen.dimensions)
	for at := range vector {
		vector[at] = float32(source.NormFloat64())
	}

	return vector
}

func idOf(position int) string          { return "id-" + strconv.Itoa(position) }
func userOf(position, users int) string { return "user-" + strconv.Itoa(position%users) }

// batches feeds rows to append in batches, reporting the time each Append
// took so the phase can report latency, not only throughput.
func (run *run) appendAll(ctx context.Context, target *engine.Engine, gen generator, phase string) error {
	latencies := make([]time.Duration, 0, run.options.rows/run.options.batch+1)
	started := time.Now()
	var vectorBytes int64

	for first := 0; first < run.options.rows; first += run.options.batch {
		count := min(run.options.batch, run.options.rows-first)
		records := make([]types.Record, count)
		for offset := range records {
			records[offset] = gen.record(first + offset)
		}

		vectorBytes += int64(count * gen.dimensions * 4)
		appendStarted := time.Now()
		result, err := target.Append(ctx, namespace, records)
		if err != nil {
			return fmt.Errorf("%s: append at %d: %w", phase, first, err)
		}

		latencies = append(latencies, time.Since(appendStarted))
		if result.RowStart != int64(first) {
			return fmt.Errorf("%s: append at %d was assigned position %d", phase, first, result.RowStart)
		}

		if (first/run.options.batch)%200 == 0 {
			fmt.Printf("  %s: %d rows, %.0f rows/s\r", phase, first+count, float64(first+count)/time.Since(started).Seconds())
		}
	}

	elapsed := time.Since(started)
	fmt.Printf("  %s: %d rows in %s, %.0f rows/s, %.1f MB/s of vectors, append p50 %s p99 %s\n",
		phase, run.options.rows, elapsed.Round(time.Millisecond), float64(run.options.rows)/elapsed.Seconds(),
		float64(vectorBytes)/1e6/elapsed.Seconds(), percentile(latencies, 0.50), percentile(latencies, 0.99))

	run.record(phase, "append_rows_per_second", float64(run.options.rows)/elapsed.Seconds(), "rows/s")
	run.record(phase, "append_seconds", elapsed.Seconds(), "s")
	run.record(phase, "append_p50", percentile(latencies, 0.50).Seconds()*1000, "ms")
	run.record(phase, "append_p99", percentile(latencies, 0.99).Seconds()*1000, "ms")
	return nil
}

// ---- engines --------------------------------------------------------------

func (run *run) newEngine(tag string, retainForReplica bool) (*engine.Engine, func(), error) {
	directory, err := os.MkdirTemp("", "index-bench-"+tag+"-*")
	if err != nil {
		return nil, nil, err
	}

	config := engine.DefaultConfig()
	config.LocalPath = filepath.Join(directory, "blocks")
	config.ManifestPath = filepath.Join(directory, "statefs.db")
	config.WALEnabled = true
	config.WALSync = run.options.walSync
	config.WALSyncInterval = run.options.walInterval
	config.MaxRowsPerFile = run.options.rowsPerBlock
	config.SegmentMaxAge = 0
	config.WALRetainUnacked = retainForReplica
	config.IndexMemTableBytes = run.options.memTableBytes

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	built, err := engine.NewEngine(config, quiet)
	if err != nil {
		return nil, nil, err
	}

	cleanup := func() {
		built.Close()
		if !run.options.keep {
			os.RemoveAll(directory)
		} else {
			fmt.Printf("  kept %s\n", directory)
		}
	}

	return built, cleanup, nil
}

// definitions is what the indexed phase declares. -index-set narrows it so
// the cost of the store-backed indexes and of the vector index can be
// measured apart; the query checks need all four, so anything but "all"
// only makes sense with the query counts at zero.
func (run *run) definitions() []index.Definition {
	point := []index.Definition{
		{Name: "by_id", Type: "hash", Column: "id"},
		{Name: "by_user", Type: "hash", Column: "user"},
		{Name: "by_seq", Type: "btree", Column: "seq"},
	}

	vector := []index.Definition{
		{Name: "by_embedding", Type: "vector", Column: "embedding", Dimensions: run.options.dimensions, Metric: index.MetricCosine, Model: "bench-model"},
	}

	switch run.options.indexSet {
	case "point":
		return point
	case "vector":
		return vector
	}

	return append(point, vector...)
}

// reportStoreMetrics prints what the namespace's index store did during the
// appends: the stalls that held the appender back, and the flush and
// compaction work its background threads did on the same cores.
func (run *run) reportStoreMetrics(phase string, target *engine.Engine) {
	if !run.options.pebbleMetrics {
		return
	}

	metrics, open := target.IndexStoreMetrics(namespace)
	if !open {
		return
	}

	fmt.Printf("  %s: store stalls %d (%s, %s), memtables %d holding %.1f MB, L0 %d files in %d sublevels\n",
		phase, metrics.WriteStalls, metrics.WriteStallDuration.Round(time.Millisecond), metrics.WriteStallReason,
		metrics.MemTableCount, float64(metrics.MemTableBytes)/1e6, metrics.Level0Files, metrics.Level0Sublevels)
	fmt.Printf("  %s: flushes %d writing %.1f MB, compactions %d writing %.1f MB in %s, %.1f MB on disk\n",
		phase, metrics.Flushes, float64(metrics.FlushedBytes)/1e6,
		metrics.Compactions, float64(metrics.CompactedBytes)/1e6, metrics.CompactionDuration.Round(time.Millisecond),
		float64(metrics.DiskBytes)/1e6)

	run.record(phase, "store_write_stalls", float64(metrics.WriteStalls), "stalls")
	run.record(phase, "store_write_stall_ms", metrics.WriteStallDuration.Seconds()*1000, "ms")
	run.record(phase, "store_flushed_mb", float64(metrics.FlushedBytes)/1e6, "MB")
	run.record(phase, "store_compacted_mb", float64(metrics.CompactedBytes)/1e6, "MB")
	run.record(phase, "store_compaction_seconds", metrics.CompactionDuration.Seconds(), "s")
}

// ---- phases ---------------------------------------------------------------

func (run *run) plain() error {
	fmt.Println("\n== plain: no indexes")
	target, cleanup, err := run.newEngine("plain", false)
	if err != nil {
		return err
	}

	defer cleanup()
	gen := generator{seed: run.options.seed, dimensions: run.options.dimensions, users: run.options.users}
	if err := run.appendAll(context.Background(), target, gen, "plain"); err != nil {
		return err
	}

	return run.timedClose("plain", target)
}

func (run *run) indexed() error {
	fmt.Println("\n== indexed: hash by_id, hash by_user, btree by_seq, vector by_embedding")
	target, cleanup, err := run.newEngine("indexed", false)
	if err != nil {
		return err
	}

	defer cleanup()
	ctx := context.Background()
	if err := target.SetIndexes(ctx, namespace, run.definitions()); err != nil {
		return err
	}

	gen := generator{seed: run.options.seed, dimensions: run.options.dimensions, users: run.options.users}
	if err := run.appendAll(ctx, target, gen, "indexed"); err != nil {
		return err
	}

	run.reportStoreMetrics("indexed", target)
	if run.options.pointQueries == 0 && run.options.vectorQueries == 0 {
		return run.timedClose("indexed", target)
	}

	if err := run.queries(ctx, target, gen, "indexed"); err != nil {
		return err
	}

	return run.timedClose("indexed", target)
}

func (run *run) replicated() error {
	fmt.Println("\n== replicated: indexed primary feeding an indexed replica over gRPC")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	primary, cleanupPrimary, err := run.newEngine("primary", true)
	if err != nil {
		return err
	}

	defer cleanupPrimary()
	replica, cleanupReplica, err := run.newEngine("replica", false)
	if err != nil {
		return err
	}

	defer cleanupReplica()

	// Definitions do not travel over the feed: the directory fans them out
	// to every member. Here that is two calls.
	for _, target := range []*engine.Engine{primary, replica} {
		if err := target.SetIndexes(ctx, namespace, run.definitions()); err != nil {
			return err
		}
	}

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	feed := replication.NewFeedServer(primary, replication.ServerOptions{}, quiet)
	feed.SetTerm(1)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}

	server := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(server, feed)
	go server.Serve(listener)
	defer server.Stop()

	connection, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}

	defer connection.Close()
	client := replication.NewFeedClient(connection, replica, "replica-1", replication.ClientOptions{}, quiet)
	followErr := make(chan error, 1)
	go func() { followErr <- client.FollowAll(ctx, 50*time.Millisecond) }()

	gen := generator{seed: run.options.seed, dimensions: run.options.dimensions, users: run.options.users}
	if err := run.appendAll(ctx, primary, gen, "replicated"); err != nil {
		return err
	}

	// Lag: how long after the last append the replica holds every row.
	caughtUp := time.Now()
	for {
		count, err := replica.GetNamespaceRowCount(ctx, namespace)
		if err == nil && count >= int64(run.options.rows) {
			break
		}

		total, _ := replica.Read(ctx, namespace, 0, 1)
		if total != nil && total.TotalRows >= int64(run.options.rows) {
			break
		}

		select {
		case err := <-followErr:
			return fmt.Errorf("replica stopped following: %w", err)
		case <-time.After(50 * time.Millisecond):
		}

		if time.Since(caughtUp) > 10*time.Minute {
			return errors.New("replica did not catch up within ten minutes")
		}
	}

	lag := time.Since(caughtUp)
	fmt.Printf("  replica caught up %s after the last append\n", lag.Round(time.Millisecond))
	run.record("replicated", "replica_lag_after_last_append", lag.Seconds()*1000, "ms")

	if err := run.compareRows(ctx, primary, replica); err != nil {
		return err
	}

	if err := run.queries(ctx, primary, gen, "primary"); err != nil {
		return err
	}

	if err := run.queries(ctx, replica, gen, "replica"); err != nil {
		return err
	}

	if err := run.compareAnswers(ctx, primary, replica, gen); err != nil {
		return err
	}

	cancel()
	<-followErr
	return nil
}

func (run *run) timedClose(phase string, target *engine.Engine) error {
	started := time.Now()
	if err := target.Close(); err != nil {
		return err
	}

	fmt.Printf("  %s: close (seals the tail) took %s\n", phase, time.Since(started).Round(time.Millisecond))
	run.record(phase, "close_seconds", time.Since(started).Seconds(), "s")
	return nil
}

// ---- queries and their checks --------------------------------------------

func (run *run) queries(ctx context.Context, target *engine.Engine, gen generator, phase string) error {
	source := rand.New(rand.NewPCG(run.options.seed, 7))

	byID, release, err := pointIndexOf(ctx, target, "by_id")
	if err != nil {
		return err
	}
	defer release()

	byUser, release, err := pointIndexOf(ctx, target, "by_user")
	if err != nil {
		return err
	}
	defer release()

	bySeq, release, err := rangeIndexOf(ctx, target, "by_seq")
	if err != nil {
		return err
	}
	defer release()

	byEmbedding, release, err := vectorIndexOf(ctx, target, "by_embedding")
	if err != nil {
		return err
	}
	defer release()

	// Lookup by id: exactly the row's own position.
	latencies := make([]time.Duration, 0, run.options.pointQueries)
	for query := 0; query < run.options.pointQueries; query++ {
		position := source.IntN(run.options.rows)
		started := time.Now()
		positions, err := byID.Lookup(ctx, idOf(position))
		latencies = append(latencies, time.Since(started))
		if err != nil {
			return err
		}

		if len(positions) != 1 || positions[0] != int64(position) {
			run.discrepancy("%s: lookup id %s answered %v, want [%d]", phase, idOf(position), positions, position)
		}
	}

	run.report(phase, "lookup_by_id", latencies)

	// Lookup by user: exactly the rows the generator gave that user.
	latencies = latencies[:0]
	for query := 0; query < run.options.pointQueries; query++ {
		user := source.IntN(run.options.users)
		started := time.Now()
		positions, err := byUser.Lookup(ctx, "user-"+strconv.Itoa(user))
		latencies = append(latencies, time.Since(started))
		if err != nil {
			return err
		}

		expected := (run.options.rows - user + run.options.users - 1) / run.options.users
		if len(positions) != expected {
			run.discrepancy("%s: lookup user-%d answered %d rows, want %d", phase, user, len(positions), expected)
			continue
		}

		for at, position := range positions {
			if position != int64(user+at*run.options.users) {
				run.discrepancy("%s: lookup user-%d answer %d is %d, want %d", phase, user, at, position, user+at*run.options.users)
				break
			}
		}
	}

	run.report(phase, "lookup_by_user", latencies)

	// Range by seq: exactly the closed range.
	latencies = latencies[:0]
	const width = 1000
	for query := 0; query < run.options.pointQueries; query++ {
		low := source.IntN(max(run.options.rows-width, 1))
		high := min(low+width-1, run.options.rows-1)
		started := time.Now()
		positions, err := bySeq.Range(ctx, int64(low), int64(high))
		latencies = append(latencies, time.Since(started))
		if err != nil {
			return err
		}

		if len(positions) != high-low+1 || positions[0] != int64(low) || positions[len(positions)-1] != int64(high) {
			run.discrepancy("%s: range seq [%d,%d] answered %d rows from %v, want %d", phase, low, high, len(positions), firstFew(positions), high-low+1)
		}
	}

	run.report(phase, "range_by_seq", latencies)

	// Nearest: a row's own vector answers that row first, at similarity one.
	latencies = latencies[:0]
	const k = 10
	for query := 0; query < run.options.vectorQueries; query++ {
		position := source.IntN(run.options.rows)
		vector := gen.vector(position)
		started := time.Now()
		hits, err := byEmbedding.Nearest(ctx, "bench-model", vector, k, nil)
		latencies = append(latencies, time.Since(started))
		if err != nil {
			return err
		}

		if len(hits) != k || hits[0].Position != int64(position) || math.Abs(float64(hits[0].Score)-1) > 1e-4 {
			run.discrepancy("%s: nearest to row %d's own vector answered %v", phase, position, hits)
			continue
		}

		if query < run.options.bruteForce {
			if want := gen.bruteForce(run.options.rows, vector, k); !samePositions(hits, want) {
				run.discrepancy("%s: nearest top-%d for row %d is %v, brute force says %v", phase, k, position, positionsOf(hits), positionsOf(want))
			}
		}
	}

	run.report(phase, "nearest_k10", latencies)

	// Filtered nearest: the filter is a user's postings, and the answer must
	// come only from them.
	latencies = latencies[:0]
	for query := 0; query < min(run.options.vectorQueries, 5); query++ {
		user := source.IntN(run.options.users)
		filter, err := byUser.Lookup(ctx, "user-"+strconv.Itoa(user))
		if err != nil {
			return err
		}

		started := time.Now()
		hits, err := byEmbedding.Nearest(ctx, "bench-model", gen.vector(user), k, filter)
		latencies = append(latencies, time.Since(started))
		if err != nil {
			return err
		}

		for _, hit := range hits {
			if int(hit.Position)%run.options.users != user {
				run.discrepancy("%s: filtered nearest for user-%d answered position %d outside the filter", phase, user, hit.Position)
				break
			}
		}
	}

	run.report(phase, "nearest_k10_filtered", latencies)
	return nil
}

// bruteForce is the reference: every vector regenerated and scored.
func (gen generator) bruteForce(rows int, query []float32, k int) []index.Hit {
	queryNorm := norm(query)
	best := make([]index.Hit, 0, k+1)
	for position := 0; position < rows; position++ {
		vector := gen.vector(position)
		var dot float32
		for at, element := range query {
			dot += element * vector[at]
		}

		score := dot / (queryNorm * norm(vector))
		if len(best) == k && score <= best[k-1].Score {
			continue
		}

		best = append(best, index.Hit{Position: int64(position), Score: score})
		sort.Slice(best, func(i, j int) bool {
			if best[i].Score != best[j].Score {
				return best[i].Score > best[j].Score
			}

			return best[i].Position < best[j].Position
		})
		if len(best) > k {
			best = best[:k]
		}
	}

	return best
}

func norm(vector []float32) float32 {
	var squares float64
	for _, element := range vector {
		squares += float64(element) * float64(element)
	}

	return float32(math.Sqrt(squares))
}

// ---- primary versus replica ----------------------------------------------

// compareRows checks counts and a spread of rows between the two engines.
func (run *run) compareRows(ctx context.Context, primary, replica *engine.Engine) error {
	primaryCount, err := primary.Read(ctx, namespace, 0, 1)
	if err != nil {
		return err
	}

	replicaCount, err := replica.Read(ctx, namespace, 0, 1)
	if err != nil {
		return err
	}

	if primaryCount.TotalRows != replicaCount.TotalRows {
		run.discrepancy("row count: primary %d, replica %d", primaryCount.TotalRows, replicaCount.TotalRows)
	}

	source := rand.New(rand.NewPCG(run.options.seed, 11))
	compared := 0
	for sample := 0; sample < 200; sample++ {
		offset := int64(source.IntN(run.options.rows))
		left, err := primary.Read(ctx, namespace, offset, 50)
		if err != nil {
			return err
		}

		right, err := replica.Read(ctx, namespace, offset, 50)
		if err != nil {
			return err
		}

		if len(left.Records) != len(right.Records) {
			run.discrepancy("rows at %d: primary has %d, replica %d", offset, len(left.Records), len(right.Records))
			continue
		}

		for at := range left.Records {
			if !sameRecord(left.Records[at], right.Records[at]) {
				run.discrepancy("row %d differs: primary %v, replica %v", offset+int64(at), left.Records[at], right.Records[at])
			}

			compared++
		}
	}

	fmt.Printf("  primary and replica agree on %d rows and the count %d\n", compared, primaryCount.TotalRows)
	run.record("replicated", "rows_compared", float64(compared), "rows")
	return nil
}

// compareAnswers runs identical queries on both sides and requires
// identical answers: the parity that comes from the WAL order.
func (run *run) compareAnswers(ctx context.Context, primary, replica *engine.Engine, gen generator) error {
	source := rand.New(rand.NewPCG(run.options.seed, 13))
	compared := 0
	for query := 0; query < 200; query++ {
		user := "user-" + strconv.Itoa(source.IntN(run.options.users))
		left, err := lookup(ctx, primary, "by_user", user)
		if err != nil {
			return err
		}

		right, err := lookup(ctx, replica, "by_user", user)
		if err != nil {
			return err
		}

		if !equalPositions(left, right) {
			run.discrepancy("lookup %s: primary %d rows, replica %d rows", user, len(left), len(right))
		}

		compared++
	}

	for query := 0; query < min(run.options.vectorQueries, 10); query++ {
		vector := gen.vector(source.IntN(run.options.rows))
		left, err := nearest(ctx, primary, vector)
		if err != nil {
			return err
		}

		right, err := nearest(ctx, replica, vector)
		if err != nil {
			return err
		}

		if !samePositions(left, right) {
			run.discrepancy("nearest: primary %v, replica %v", positionsOf(left), positionsOf(right))
		}

		compared++
	}

	fmt.Printf("  primary and replica answered %d queries identically\n", compared)
	run.record("replicated", "queries_compared", float64(compared), "queries")
	return nil
}

// ---- small helpers --------------------------------------------------------

// The three IndexOf wrappers below also answer the release engine.Engine.
// IndexOf now hands back: the caller (queries, below) holds every index it
// resolves for the length of a whole query phase, well past IndexOf's own
// return, so it must defer the release itself rather than let it happen
// implicitly here.

func pointIndexOf(ctx context.Context, target *engine.Engine, name string) (index.PointIndex, func(), error) {
	found, release, err := target.IndexOf(ctx, namespace, name)
	if err != nil {
		return nil, release, err
	}

	return found.(index.PointIndex), release, nil
}

func rangeIndexOf(ctx context.Context, target *engine.Engine, name string) (index.RangeIndex, func(), error) {
	found, release, err := target.IndexOf(ctx, namespace, name)
	if err != nil {
		return nil, release, err
	}

	return found.(index.RangeIndex), release, nil
}

func vectorIndexOf(ctx context.Context, target *engine.Engine, name string) (index.VectorIndex, func(), error) {
	found, release, err := target.IndexOf(ctx, namespace, name)
	if err != nil {
		return nil, release, err
	}

	return found.(index.VectorIndex), release, nil
}

func lookup(ctx context.Context, target *engine.Engine, name string, key any) ([]int64, error) {
	found, release, err := pointIndexOf(ctx, target, name)
	if err != nil {
		return nil, err
	}

	defer release()
	return found.Lookup(ctx, key)
}

func nearest(ctx context.Context, target *engine.Engine, vector []float32) ([]index.Hit, error) {
	found, release, err := vectorIndexOf(ctx, target, "by_embedding")
	if err != nil {
		return nil, err
	}

	defer release()
	return found.Nearest(ctx, "bench-model", vector, 10, nil)
}

func sameRecord(left, right types.Record) bool {
	if len(left) != len(right) {
		return false
	}

	for key, leftValue := range left {
		rightValue, present := right[key]
		if !present {
			return false
		}

		switch typed := leftValue.(type) {
		case []float32:
			other, ok := rightValue.([]float32)
			if !ok || len(other) != len(typed) {
				return false
			}

			for at := range typed {
				if typed[at] != other[at] {
					return false
				}
			}
		default:
			if fmt.Sprint(leftValue) != fmt.Sprint(rightValue) {
				return false
			}
		}
	}

	return true
}

func equalPositions(left, right []int64) bool {
	if len(left) != len(right) {
		return false
	}

	for at := range left {
		if left[at] != right[at] {
			return false
		}
	}

	return true
}

func positionsOf(hits []index.Hit) []int64 {
	positions := make([]int64, len(hits))
	for at, hit := range hits {
		positions[at] = hit.Position
	}

	return positions
}

func samePositions(left, right []index.Hit) bool {
	return equalPositions(positionsOf(left), positionsOf(right))
}

func firstFew(positions []int64) []int64 {
	if len(positions) > 5 {
		return positions[:5]
	}

	return positions
}

func percentile(latencies []time.Duration, fraction float64) time.Duration {
	if len(latencies) == 0 {
		return 0
	}

	sorted := append([]time.Duration(nil), latencies...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	at := int(float64(len(sorted)-1) * fraction)
	return sorted[at]
}

func (run *run) report(phase, metric string, latencies []time.Duration) {
	if len(latencies) == 0 {
		return
	}

	fmt.Printf("  %s: %s × %d, p50 %s, p99 %s\n", phase, metric, len(latencies), percentile(latencies, 0.50), percentile(latencies, 0.99))
	run.record(phase, metric+"_p50", percentile(latencies, 0.50).Seconds()*1000, "ms")
	run.record(phase, metric+"_p99", percentile(latencies, 0.99).Seconds()*1000, "ms")
}

func (run *run) record(phase, metric string, value float64, unit string) {
	run.measurements = append(run.measurements, []string{phase, metric, strconv.FormatFloat(value, 'f', 3, 64), unit})
}

func (run *run) discrepancy(format string, arguments ...any) {
	run.discrepancies++
	fmt.Printf("  DISCREPANCY: "+format+"\n", arguments...)
}

func (run *run) flush() {
	if run.options.out == "" {
		return
	}

	file, err := os.OpenFile(run.options.out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cannot write %s: %v\n", run.options.out, err)
		return
	}

	defer file.Close()
	writer := csv.NewWriter(file)
	stamp := run.started.UTC().Format(time.RFC3339)
	for _, measurement := range run.measurements {
		writer.Write(append([]string{stamp, strconv.Itoa(run.options.rows), strconv.Itoa(run.options.dimensions), run.options.walSync}, measurement...))
	}

	writer.Flush()
}
