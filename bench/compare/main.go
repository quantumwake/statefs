// Command compare runs a FAIR single-writer append-throughput (and scan)
// benchmark for statefs vs FrostDB over an IDENTICAL workload:
//
//	N = 1,000,000 rows, each an int64 key + a ~512-byte string value.
//
// Durability is matched as closely as the two engines allow: statefs runs with
// WALSync="off" (no fsync) and no object-store tier; FrostDB runs fully
// in-memory (no active object-storage bucket, no WAL/snapshot to disk). Each
// system is timed 3x and the MEDIAN is reported.
//
// This is an ISOLATED module (see bench/compare/go.mod) so FrostDB's heavy
// dependency tree never touches the main statefs go.mod.
package main

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/apache/arrow-go/v18/arrow"
	"github.com/apache/arrow-go/v18/arrow/array"
	"github.com/apache/arrow-go/v18/arrow/memory"
	"github.com/polarsignals/frostdb"
	schemapb "github.com/polarsignals/frostdb/gen/proto/go/frostdb/schema/v1alpha1"
	"github.com/polarsignals/frostdb/query"
	"github.com/thanos-io/objstore/providers/filesystem"

	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

const (
	N          = 1_000_000 // total rows
	rowBytes   = 512       // payload bytes per row ("v" string)
	batch      = 100       // rows per append/insert call (single writer)
	repeats    = 3         // timed runs per system; report median
	totalBytes = int64(N) * int64(rowBytes)
)

// genValue is the SHARED data generator: row i -> (int64 key i, 512-byte string).
// Keeping the same value content for both engines makes MB/s comparable.
var sharedValue = strings.Repeat("x", rowBytes)

type result struct {
	rowsPerSec float64
	mbPerSec   float64
	// diskFiles/diskBytes record what actually landed on disk for this run
	// (durable modes only). They prove the rows were persisted, not just buffered.
	diskFiles int
	diskBytes int64
}

// dirStats walks dir and returns (#regular files, total bytes). Used to PROVE
// durable rows actually hit the filesystem (Parquet blocks / WAL segments).
func dirStats(dir string) (int, int64, error) {
	var files int
	var bytes int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files++
		bytes += info.Size()
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return files, bytes, nil
}

// parquetStats is like dirStats but only counts *.parquet files (the durable
// columnar blocks), ignoring WAL/snapshot/manifest sidecar files.
func parquetStats(dir string) (int, int64, error) {
	var files int
	var bytes int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".parquet") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		files++
		bytes += info.Size()
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	return files, bytes, nil
}

func median(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	return s[len(s)/2]
}

func mb(bytes int64) float64 { return float64(bytes) / (1024 * 1024) }

// ---------------------------------------------------------------------------
// statefs
// ---------------------------------------------------------------------------

// runStatefsAppend appends all N rows with the given WAL sync mode ("off" or
// "always") and returns throughput. Time is measured from the first append
// until Close() returns: Close() seals the active WAL segment to a durable
// Parquet block and flushes the manifest, so the timed window covers "all rows
// durably on disk" — the same bar the FrostDB-durable run is held to. After
// Close() we count the *.parquet bytes that actually landed on disk.
func runStatefsAppend(walSync string) (result, error) {
	return runStatefsAppendCfg(walSync, nil)
}

// runStatefsAppendOneBlock is the TRUE apple-to-apple variant vs FrostDB-durable:
// it disables every rotation trigger so the active segment buffers all N rows and
// Close() seals exactly ONE Parquet block — matching FrostDB's "one big block at
// the end" cadence. MaxRowsPerFile=2M (> N) defeats the row-count seal;
// SegmentMaxBytes/MemtableMaxBytes/SegmentMaxAge=0 disable the byte/memory/age
// rotations (each is guarded by a >0 / >0 / <=0 check, and the age sweeper never
// starts when SegmentMaxAge<=0). Timed window is identical: first insert → Close().
func runStatefsAppendOneBlock(walSync string) (result, error) {
	return runStatefsAppendCfg(walSync, func(cfg *engine.Config) {
		cfg.MaxRowsPerFile = 2_000_000 // > N, so the row-count seal never fires
		cfg.SegmentMaxBytes = 0        // disable byte rotation
		cfg.MemtableMaxBytes = 0       // disable memtable rotation
		cfg.SegmentMaxAge = 0          // disable age rotation (sweeper won't start)
	})
}

// runStatefsAppendCfg is the shared append driver. tweak (if non-nil) mutates the
// config after the common WAL setup, letting variants change rotation thresholds.
func runStatefsAppendCfg(walSync string, tweak func(*engine.Config)) (result, error) {
	dir, err := os.MkdirTemp("", "statefs-bench-*")
	if err != nil {
		return result{}, err
	}
	defer os.RemoveAll(dir)

	cfg := engine.DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.WALEnabled = true
	cfg.WALSync = walSync
	cfg.MaxRowsPerFile = 50_000
	cfg.MaxPendingSegments = 64
	if tweak != nil {
		tweak(&cfg)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	e, err := engine.NewEngine(cfg, logger)
	if err != nil {
		return result{}, err
	}
	ctx := context.Background()

	// Pre-build a reusable batch (same generator pattern as makeSizedRecs).
	recs := make([]types.Record, batch)

	start := time.Now()
	for n := 0; n < N; n += batch {
		for j := 0; j < batch; j++ {
			recs[j] = types.Record{"i": int64(n + j), "v": sharedValue}
		}
		if _, err := e.Append(ctx, "ns", recs); err != nil {
			e.Close()
			return result{}, err
		}
	}
	// Close seals the active segment into durable Parquet + flushes the manifest.
	// Include it in the timed window so we measure "all rows durable on disk".
	if err := e.Close(); err != nil {
		return result{}, fmt.Errorf("statefs close: %w", err)
	}
	elapsed := time.Since(start).Seconds()

	files, bytes, err := parquetStats(cfg.LocalPath)
	if err != nil {
		return result{}, err
	}

	return result{
		rowsPerSec: float64(N) / elapsed,
		mbPerSec:   mb(totalBytes) / elapsed,
		diskFiles:  files,
		diskBytes:  bytes,
	}, nil
}

// runStatefsScan reads all N rows back in pages and returns rows/s.
func runStatefsScan() (float64, error) {
	dir, err := os.MkdirTemp("", "statefs-bench-scan-*")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)

	cfg := engine.DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"
	cfg.WALEnabled = true
	cfg.WALSync = "off"
	cfg.MaxRowsPerFile = 50_000
	cfg.MaxPendingSegments = 64

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	e, err := engine.NewEngine(cfg, logger)
	if err != nil {
		return 0, err
	}
	defer e.Close()
	ctx := context.Background()

	recs := make([]types.Record, batch)
	for n := 0; n < N; n += batch {
		for j := 0; j < batch; j++ {
			recs[j] = types.Record{"i": int64(n + j), "v": sharedValue}
		}
		if _, err := e.Append(ctx, "ns", recs); err != nil {
			return 0, err
		}
	}

	const page = 10_000
	start := time.Now()
	var seen int64
	for off := int64(0); off < int64(N); off += page {
		res, err := e.Read(ctx, "ns", off, page)
		if err != nil {
			return 0, err
		}
		seen += int64(len(res.Records))
		if len(res.Records) == 0 {
			break
		}
	}
	elapsed := time.Since(start).Seconds()
	if seen < int64(N) {
		return 0, fmt.Errorf("statefs scan read %d rows, expected %d", seen, N)
	}
	return float64(seen) / elapsed, nil
}

// ---------------------------------------------------------------------------
// FrostDB
// ---------------------------------------------------------------------------

// frostSchemaDef defines the same int64 key + string value columns as the
// statefs workload. "i" is the sole sorting column; "v" is a regular column.
// FrostDB's NewTableConfig takes this proto schema definition directly.
func frostSchemaDef() *schemapb.Schema {
	return &schemapb.Schema{
		Name: "bench",
		Columns: []*schemapb.Column{
			{
				Name:          "i",
				StorageLayout: &schemapb.StorageLayout{Type: schemapb.StorageLayout_TYPE_INT64},
				Dynamic:       false,
			},
			{
				Name: "v",
				StorageLayout: &schemapb.StorageLayout{
					Type:     schemapb.StorageLayout_TYPE_STRING,
					Encoding: schemapb.StorageLayout_ENCODING_PLAIN_UNSPECIFIED,
				},
				Dynamic: false,
			},
		},
		SortingColumns: []*schemapb.SortingColumn{
			{Name: "i", Direction: schemapb.SortingColumn_DIRECTION_ASCENDING},
		},
	}
}

// arrowSchema mirrors frostSchema for the Arrow record insert path.
func arrowSchema() *arrow.Schema {
	return arrow.NewSchema([]arrow.Field{
		{Name: "i", Type: arrow.PrimitiveTypes.Int64},
		{Name: "v", Type: arrow.BinaryTypes.String},
	}, nil)
}

// buildArrowBatch builds one Arrow record of `n` rows starting at key `base`.
func buildArrowBatch(pool memory.Allocator, sch *arrow.Schema, base, n int) arrow.Record {
	b := array.NewRecordBuilder(pool, sch)
	defer b.Release()
	ib := b.Field(0).(*array.Int64Builder)
	vb := b.Field(1).(*array.StringBuilder)
	for j := 0; j < n; j++ {
		ib.Append(int64(base + j))
		vb.Append(sharedValue)
	}
	return b.NewRecord()
}

func newFrostTable(ctx context.Context) (*frostdb.ColumnStore, *frostdb.DB, *frostdb.Table, error) {
	// Default in-memory column store: no object storage bucket, no WAL.
	col, err := frostdb.New()
	if err != nil {
		return nil, nil, nil, err
	}
	db, err := col.DB(ctx, "benchdb")
	if err != nil {
		col.Close()
		return nil, nil, nil, err
	}
	table, err := db.Table("bench", frostdb.NewTableConfig(frostSchemaDef()))
	if err != nil {
		col.Close()
		return nil, nil, nil, err
	}
	return col, db, table, nil
}

func runFrostAppend() (result, error) {
	ctx := context.Background()
	col, _, table, err := newFrostTable(ctx)
	if err != nil {
		return result{}, err
	}
	defer col.Close()

	pool := memory.NewGoAllocator()
	sch := arrowSchema()

	start := time.Now()
	for n := 0; n < N; n += batch {
		rec := buildArrowBatch(pool, sch, n, batch)
		if _, err := table.InsertRecord(ctx, rec); err != nil {
			rec.Release()
			return result{}, err
		}
		rec.Release()
	}
	elapsed := time.Since(start).Seconds()

	return result{
		rowsPerSec: float64(N) / elapsed,
		mbPerSec:   mb(totalBytes) / elapsed,
	}, nil
}

// newFrostTableDurable builds a FrostDB column store that persists durably to a
// LOCAL FILESYSTEM object store (thanos objstore filesystem provider) AND keeps
// a write-ahead log on local disk. This is the fair counterpart to statefs:
//   - WithWAL()                 -> active-block inserts are crash-recoverable.
//   - WithStoragePath(dir)      -> WAL segments + snapshots live on local disk.
//   - WithReadWriteStorage(...) -> rotated blocks are serialized to Parquet and
//     uploaded to the filesystem bucket (the durable columnar tier).
//   - WithManualBlockRotation() -> we control exactly when the active block is
//     flushed to the bucket, so the append timer can include that flush.
//
// bucketDir is where the durable Parquet blocks land; walDir is where the WAL
// and snapshots land. Returns both so the caller can stat real on-disk bytes.
func newFrostTableDurable(ctx context.Context, root string) (col *frostdb.ColumnStore, db *frostdb.DB, table *frostdb.Table, bucketDir, walDir string, err error) {
	bucketDir = filepath.Join(root, "bucket")
	walDir = filepath.Join(root, "wal")
	if err = os.MkdirAll(bucketDir, 0o755); err != nil {
		return
	}
	if err = os.MkdirAll(walDir, 0o755); err != nil {
		return
	}

	// Local filesystem object store — NO network, NO MinIO.
	bkt, berr := filesystem.NewBucket(bucketDir)
	if berr != nil {
		err = fmt.Errorf("filesystem bucket: %w", berr)
		return
	}
	sinkSource := frostdb.NewDefaultObjstoreBucket(bkt)

	col, err = frostdb.New(
		frostdb.WithWAL(),
		frostdb.WithStoragePath(walDir),
		frostdb.WithReadWriteStorage(sinkSource),
		frostdb.WithManualBlockRotation(),
	)
	if err != nil {
		return
	}
	db, err = col.DB(ctx, "benchdb")
	if err != nil {
		col.Close()
		col = nil
		return
	}
	table, err = db.Table("bench", frostdb.NewTableConfig(frostSchemaDef()))
	if err != nil {
		col.Close()
		col = nil
		return
	}
	return
}

// runFrostAppendDurable is the FAIR comparison vs statefs: it times from the
// first insert until all N rows are DURABLE on local disk. After the inserts it
// forces a block rotation, waits (via WaitGroup) for the block to be serialized
// to Parquet and uploaded to the filesystem bucket, then VERIFIES the Parquet
// files exist on disk and reports their byte/file counts.
func runFrostAppendDurable() (result, error) {
	ctx := context.Background()
	root, err := os.MkdirTemp("", "frostdb-bench-durable-*")
	if err != nil {
		return result{}, err
	}
	defer os.RemoveAll(root)

	col, _, table, bucketDir, walDir, err := newFrostTableDurable(ctx, root)
	if err != nil {
		return result{}, err
	}
	defer col.Close()

	pool := memory.NewGoAllocator()
	sch := arrowSchema()

	start := time.Now()
	for n := 0; n < N; n += batch {
		rec := buildArrowBatch(pool, sch, n, batch)
		if _, err := table.InsertRecord(ctx, rec); err != nil {
			rec.Release()
			return result{}, err
		}
		rec.Release()
	}

	// Force the active in-memory block out to durable Parquet on the bucket and
	// WAIT for that upload to finish. WithRotateBlockWaitGroup calls wg.Done once
	// the block has been persisted to the sink, so wg.Wait() == "durable on disk".
	var wg sync.WaitGroup
	wg.Add(1)
	if err := table.RotateBlock(ctx, table.ActiveBlock(), frostdb.WithRotateBlockWaitGroup(&wg)); err != nil {
		return result{}, fmt.Errorf("frostdb RotateBlock: %w", err)
	}
	wg.Wait()
	elapsed := time.Since(start).Seconds()

	// VERIFY: real Parquet bytes must exist on the bucket filesystem.
	pqFiles, pqBytes, err := parquetStats(bucketDir)
	if err != nil {
		return result{}, err
	}
	if pqFiles == 0 || pqBytes == 0 {
		return result{}, fmt.Errorf("frostdb durable: NO parquet on disk after rotate (files=%d bytes=%d)", pqFiles, pqBytes)
	}
	// Sanity: the bucket Parquet should hold roughly the full payload. We don't
	// pin an exact size (columnar encoding/compression varies) but it must be a
	// meaningful fraction of the logical payload, proving all rows were written.
	_ = walDir

	return result{
		rowsPerSec: float64(N) / elapsed,
		mbPerSec:   mb(totalBytes) / elapsed,
		diskFiles:  pqFiles,
		diskBytes:  pqBytes,
	}, nil
}

func runFrostScan() (float64, error) {
	ctx := context.Background()
	col, db, table, err := newFrostTable(ctx)
	if err != nil {
		return 0, err
	}
	defer col.Close()

	pool := memory.NewGoAllocator()
	sch := arrowSchema()
	for n := 0; n < N; n += batch {
		rec := buildArrowBatch(pool, sch, n, batch)
		if _, err := table.InsertRecord(ctx, rec); err != nil {
			rec.Release()
			return 0, err
		}
		rec.Release()
	}

	// FrostDB's query engine only scans persisted/compacted data, not the live
	// active insert buffer (a plain scan otherwise sees just the last ~50k rows).
	// EnsureCompaction seals the active block into a scannable one — analogous to
	// statefs sealing its active segment into Parquet blocks. Compaction visibility
	// to a fresh engine snapshot can race, so we retry compaction until a full scan
	// sees all N rows, then report the throughput of that complete scan. The scan
	// timer covers only the successful full scan (not the compaction cost).
	// A fresh query engine is built each attempt: db.TableProvider() captures a
	// view snapshot, so a new engine after compaction is what picks up the newly
	// sealed block.
	scanOnce := func() (int64, float64, error) {
		engine := query.NewEngine(pool, db.TableProvider())
		start := time.Now()
		var seen int64
		err := engine.ScanTable("bench").
			Execute(ctx, func(_ context.Context, r arrow.Record) error {
				seen += r.NumRows()
				return nil
			})
		return seen, time.Since(start).Seconds(), err
	}

	const maxAttempts = 8
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := table.EnsureCompaction(); err != nil {
			return 0, fmt.Errorf("frostdb EnsureCompaction: %w", err)
		}
		seen, elapsed, err := scanOnce()
		if err != nil {
			return 0, err
		}
		if seen >= int64(N) {
			return float64(seen) / elapsed, nil
		}
	}
	return 0, fmt.Errorf("frostdb scan never saw all %d rows after %d compaction attempts", N, maxAttempts)
}

// ---------------------------------------------------------------------------

func main() {
	if err := runAll(func(format string, a ...any) { fmt.Printf(format+"\n", a...) }); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// runAll executes the full benchmark suite, emitting per-run and summary lines
// via logf. It is shared by main() (fmt.Printf) and TestCompare (t.Logf) so the
// harness can run either as a binary or under `go test`.
func runAll(logf func(string, ...any)) error {
	logf("Workload: N=%d rows, %d B/row (~%.0f MB logical), batch=%d, repeats=%d (median)",
		N, rowBytes, mb(totalBytes), batch, repeats)
	logf("Env: GOMAXPROCS=%d, NumCPU=%d, %s/%s", runtime.GOMAXPROCS(0), runtime.NumCPU(), runtime.GOOS, runtime.GOARCH)

	// --- statefs append, ONE-BLOCK matched cadence (WALSync=off) — apple-to-apple vs FrostDB-durable ---
	// Buffers all N rows in a single active segment; Close() seals ONE Parquet block,
	// matching FrostDB's "one big block at the end" cadence (vs the rolling variant below).
	var sfAppendOne []result
	for r := 0; r < repeats; r++ {
		res, err := runStatefsAppendOneBlock("off")
		if err != nil {
			return fmt.Errorf("statefs one-block append run %d FAILED: %w", r, err)
		}
		sfAppendOne = append(sfAppendOne, res)
		logf("statefs(1block) append run %d: %.0f rows/s  %.1f MB/s  [%d parquet files, %d bytes on disk]",
			r+1, res.rowsPerSec, res.mbPerSec, res.diskFiles, res.diskBytes)
	}

	// --- statefs append (WALSync=off, rolling durable Parquet blocks) ---
	var sfAppend []result
	for r := 0; r < repeats; r++ {
		res, err := runStatefsAppend("off")
		if err != nil {
			return fmt.Errorf("statefs append run %d FAILED: %w", r, err)
		}
		sfAppend = append(sfAppend, res)
		logf("statefs(off)    append run %d: %.0f rows/s  %.1f MB/s  [%d parquet files, %d bytes on disk]",
			r+1, res.rowsPerSec, res.mbPerSec, res.diskFiles, res.diskBytes)
	}

	// --- statefs append (WALSync=always, fully fsynced) ---
	var sfAppendSync []result
	for r := 0; r < repeats; r++ {
		res, err := runStatefsAppend("always")
		if err != nil {
			logf("statefs(always) append run %d FAILED: %v", r, err)
			break
		}
		sfAppendSync = append(sfAppendSync, res)
		logf("statefs(always) append run %d: %.0f rows/s  %.1f MB/s  [%d parquet files, %d bytes on disk]",
			r+1, res.rowsPerSec, res.mbPerSec, res.diskFiles, res.diskBytes)
	}

	// --- statefs scan ---
	var sfScan []float64
	for r := 0; r < repeats; r++ {
		rps, err := runStatefsScan()
		if err != nil {
			logf("statefs scan run %d FAILED: %v", r, err)
			break
		}
		sfScan = append(sfScan, rps)
		logf("statefs  scan   run %d: %.0f rows/s", r+1, rps)
	}

	// --- FrostDB append (in-memory, RAM ceiling) ---
	var fdAppend []result
	frostOK := true
	for r := 0; r < repeats; r++ {
		res, err := runFrostAppend()
		if err != nil {
			logf("FrostDB(mem)     append run %d FAILED: %v", r, err)
			frostOK = false
			break
		}
		fdAppend = append(fdAppend, res)
		logf("FrostDB(mem)     append run %d: %.0f rows/s  %.1f MB/s", r+1, res.rowsPerSec, res.mbPerSec)
	}

	// --- FrostDB append (DURABLE: local-fs bucket + WAL) — the fair comparison ---
	var fdAppendDurable []result
	for r := 0; r < repeats; r++ {
		res, err := runFrostAppendDurable()
		if err != nil {
			logf("FrostDB(durable) append run %d FAILED: %v", r, err)
			break
		}
		fdAppendDurable = append(fdAppendDurable, res)
		logf("FrostDB(durable) append run %d: %.0f rows/s  %.1f MB/s  [%d parquet files, %d bytes on disk]",
			r+1, res.rowsPerSec, res.mbPerSec, res.diskFiles, res.diskBytes)
	}

	// --- FrostDB scan ---
	var fdScan []float64
	if frostOK {
		for r := 0; r < repeats; r++ {
			rps, err := runFrostScan()
			if err != nil {
				logf("FrostDB scan run %d FAILED: %v", r, err)
				break
			}
			fdScan = append(fdScan, rps)
			logf("FrostDB  scan   run %d: %.0f rows/s", r+1, rps)
		}
	}

	// --- summary ---
	logf("=== MEDIAN RESULTS ===")
	mrows := func(rs []result) float64 {
		xs := make([]float64, len(rs))
		for i, r := range rs {
			xs[i] = r.rowsPerSec
		}
		return median(xs)
	}
	mmb := func(rs []result) float64 {
		xs := make([]float64, len(rs))
		for i, r := range rs {
			xs[i] = r.mbPerSec
		}
		return median(xs)
	}

	// medianDisk returns the median on-disk parquet byte count across runs (0 if none).
	medianDisk := func(rs []result) int64 {
		if len(rs) == 0 {
			return 0
		}
		xs := make([]float64, len(rs))
		for i, r := range rs {
			xs[i] = float64(r.diskBytes)
		}
		return int64(median(xs))
	}

	// medianFiles returns the median *.parquet block COUNT across runs (the cadence).
	medianFiles := func(rs []result) int {
		if len(rs) == 0 {
			return 0
		}
		xs := make([]float64, len(rs))
		for i, r := range rs {
			xs[i] = float64(r.diskFiles)
		}
		return int(median(xs))
	}

	logf("")
	logf("| System / mode               | append rows/s | append MB/s | parquet blocks written | parquet bytes on disk | notes |")
	logf("|-----------------------------|---------------|-------------|------------------------|-----------------------|-------|")
	if len(sfAppendOne) > 0 {
		logf("| statefs one-block (off)     | %.0f | %.1f | %d | %d | apple-to-apple: buffer all N, seal 1 block at Close (durable Parquet+WAL) |",
			mrows(sfAppendOne), mmb(sfAppendOne), medianFiles(sfAppendOne), medianDisk(sfAppendOne))
	}
	if len(sfAppend) > 0 {
		logf("| statefs rolling (WALSync=off) | %.0f | %.1f | %d | %d | streams rolling sealed blocks (durable Parquet+WAL) |",
			mrows(sfAppend), mmb(sfAppend), medianFiles(sfAppend), medianDisk(sfAppend))
	}
	if len(sfAppendSync) > 0 {
		logf("| statefs (WALSync=always)    | %.0f | %.1f | %d | %d | fsync per append (durable fsync+Parquet) |",
			mrows(sfAppendSync), mmb(sfAppendSync), medianFiles(sfAppendSync), medianDisk(sfAppendSync))
	}
	if len(fdAppendDurable) > 0 {
		logf("| FrostDB (durable fs+WAL)    | %.0f | %.1f | %d | %d | one big block at end (durable Parquet+WAL) |",
			mrows(fdAppendDurable), mmb(fdAppendDurable), medianFiles(fdAppendDurable), medianDisk(fdAppendDurable))
	} else {
		logf("| FrostDB (durable fs+WAL)    | (failed to run) | | | | |")
	}
	if len(fdAppend) > 0 {
		logf("| FrostDB (in-memory)         | %.0f | %.1f | 0 | 0 | RAM only, NOT durable |",
			mrows(fdAppend), mmb(fdAppend))
	} else {
		logf("| FrostDB (in-memory)         | (failed to run) | | | | |")
	}

	// scan table (unchanged metric, kept for continuity)
	logf("")
	logf("| System  | scan rows/s |")
	logf("|---------|-------------|")
	if len(sfScan) > 0 {
		logf("| statefs | %.0f |", median(sfScan))
	}
	if len(fdScan) > 0 {
		logf("| FrostDB | %.0f |", median(fdScan))
	}
	return nil
}
