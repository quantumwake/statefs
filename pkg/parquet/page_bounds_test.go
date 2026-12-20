package parquet

// page_bounds_test.go — RFC-0022 D-M11. writerOptions skips goparquet's
// per-page BOUNDS on every BYTE_ARRAY leaf, because the library retains
// every page's full, untruncated min and max until the file is closed (see
// writerOptions' doc comment for the mechanism and the measurement). Three
// properties have to hold, and none of them is checked anywhere else:
//
//   - the retention is actually gone, and stays gone as the file grows
//     (TestStreamingWriteHeapIsFlatInVolume — the regression guard);
//   - the file still says what it is meant to say: no row-group statistics
//     on a byte-array column, full statistics on the numeric ones
//     (TestWrittenBlockKeepsNumericStatisticsOnly);
//   - blocks written BEFORE the change — with page statistics and page
//     bounds both on — still read back identically
//     (TestReadsBlockWrittenWithPageBoundsOn), since a member upgrades into
//     a namespace full of them.

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"testing"
	"time"

	goparquet "github.com/parquet-go/parquet-go"
	"github.com/quantumwake/statefs/pkg/types"
)

// heapProfileRows / heapProfileRowBytes: 840 rows of 260 KiB is 213 MiB of
// payload — one default-config compaction merge's volume — and writes to
// io.Discard in well under a second, so the guard below runs in CI.
const (
	heapProfileRows     = 840
	heapProfileRowBytes = 260 << 10
)

// writeRowsToDiscard streams rows records of heapProfileRowBytes through a
// StreamingWriter to io.Discard and answers the peak HeapInuse observed
// over a pre-write baseline, plus the payload volume written.
func writeRowsToDiscard(t *testing.T, rows int) (delta, volume uint64) {
	t.Helper()

	payload := string(bytes.Repeat([]byte("v"), heapProfileRowBytes))
	columns := []types.ColumnInfo{
		{Name: "i", Type: types.ColumnTypeInt64, Nullable: true},
		{Name: "payload", Type: types.ColumnTypeString, Nullable: true},
	}
	volume = uint64(rows) * uint64(len(payload))

	debug.FreeOSMemory()
	var baseline runtime.MemStats
	runtime.ReadMemStats(&baseline)

	peak := &atomic.Uint64{}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.Load() {
				peak.Store(m.HeapInuse)
			}
			time.Sleep(500 * time.Microsecond)
		}
	}()

	writer, err := NewStreamingWriter(io.Discard, columns, 0, WithMaxRowGroupBytes(8<<20))
	if err != nil {
		close(stop)
		<-done
		t.Fatalf("new streaming writer: %v", err)
	}
	batch := make([]types.Record, 1)
	for i := 0; i < rows; i++ {
		batch[0] = types.Record{"i": int64(i), "payload": payload}
		if err := writer.WriteRecords(batch); err != nil {
			close(stop)
			<-done
			t.Fatalf("write records: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		close(stop)
		<-done
		t.Fatalf("close: %v", err)
	}
	close(stop)
	<-done

	if peak.Load() > baseline.HeapInuse {
		delta = peak.Load() - baseline.HeapInuse
	}
	return delta, volume
}

// TestStreamingWriteHeapIsFlatInVolume is the committed regression guard for
// D-M11: the streaming write path must cost a small, roughly CONSTANT amount
// of heap, not a multiple of the volume it writes. Before the fix the page
// bounds the column indexer retained until Close made the peak scale with
// the whole FILE — measured on this shape at 2.41x-2.45x the payload, and
// unmoved by flushing row groups more often, because the retention is
// per-file, not per-row-group. After it: 0.11x-0.23x, and 24.1 MiB at 106
// MiB of payload against 27.1 MiB at 853 MiB — 8x the volume for 1.13x the
// peak.
//
// The bound is expressed two ways on purpose. The RATIO (0.8x) is what
// fails on the pre-fix code: it sits 3x below the pre-fix floor and ~3.5x
// above the post-fix ceiling. The ABSOLUTE ceiling (96 MiB) is what catches
// a future regression that is flat but merely large.
func TestStreamingWriteHeapIsFlatInVolume(t *testing.T) {
	small, smallVolume := writeRowsToDiscard(t, heapProfileRows)
	large, largeVolume := writeRowsToDiscard(t, heapProfileRows*4)

	for _, m := range []struct {
		delta, volume uint64
	}{{small, smallVolume}, {large, largeVolume}} {
		const boundRatio = 0.8
		if float64(m.delta) > float64(m.volume)*boundRatio {
			t.Fatalf("streaming write of %d bytes peaked %d bytes above baseline (%.2fx), want <= %.1fx",
				m.volume, m.delta, float64(m.delta)/float64(m.volume), boundRatio)
		}

		const absoluteBound = 96 << 20
		if m.delta > absoluteBound {
			t.Fatalf("streaming write of %d bytes peaked %d bytes above baseline, want <= %d",
				m.volume, m.delta, uint64(absoluteBound))
		}
	}

	// FOUR times the volume must not cost anything like four times the
	// peak — that is the property, not just "the number is small". 2.5x
	// leaves room for allocator warm-up and sampler jitter (the two
	// measurements sit within ~1.1x-1.8x of each other across runs) while
	// still failing anything that scales.
	if float64(large) > float64(small)*2.5 {
		t.Fatalf("peak grew with volume: %d bytes for %d payload vs %d bytes for %d payload",
			large, largeVolume, small, smallVolume)
	}

	t.Logf("volume=%d peak_delta=%d (%.2fx); 4x volume=%d peak_delta=%d (%.2fx); growth=%.2fx",
		smallVolume, small, float64(small)/float64(smallVolume),
		largeVolume, large, float64(large)/float64(largeVolume),
		float64(large)/float64(small))
}

// TestWrittenBlockKeepsNumericStatisticsOnly pins what D-M11 costs an
// outside reader, so a future change cannot quietly widen or narrow it: a
// BYTE_ARRAY leaf (a string column, a vector column) carries NO row-group
// min/max, and every other leaf still carries both. Anything that reads
// these blocks — DuckDB in the query service — then prunes row groups on
// the numeric columns and scans the byte-array ones.
func TestWrittenBlockKeepsNumericStatisticsOnly(t *testing.T) {
	records := []types.Record{
		{"n": int64(1), "score": 1.5, "flag": true, "text": "alpha", "vec": []float32{1, 2}},
		{"n": int64(9), "score": 9.5, "flag": false, "text": "omega", "vec": []float32{3, 4}},
	}

	data, err := NewWriter().WriteBlock(records)
	if err != nil {
		t.Fatalf("write block: %v", err)
	}
	file, err := goparquet.OpenFile(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	wantBounds := map[string]bool{"flag": true, "n": true, "score": true, "text": false, "vec": false}
	seen := map[string]bool{}
	for _, column := range file.Metadata().RowGroups[0].Columns {
		name := column.MetaData.PathInSchema[0]
		want, known := wantBounds[name]
		if !known {
			t.Fatalf("unexpected column %q", name)
		}
		seen[name] = true

		hasBounds := column.MetaData.Statistics.MinValue != nil || column.MetaData.Statistics.MaxValue != nil
		if hasBounds != want {
			t.Errorf("column %q: row-group statistics present = %v, want %v (min=%q max=%q)",
				name, hasBounds, want, column.MetaData.Statistics.MinValue, column.MetaData.Statistics.MaxValue)
		}
	}
	if len(seen) != len(wantBounds) {
		t.Fatalf("saw %d columns, want %d", len(seen), len(wantBounds))
	}
}

// TestReadsBlockWrittenWithPageBoundsOn: a block sealed by an OLDER member —
// page statistics AND page bounds both on, which is every block written
// before RFC-0022 D-M9/D-M11 — must read back through both readers exactly
// as the same records written by today's writer do. A member upgrades into
// a namespace full of these, and compaction merges them.
func TestReadsBlockWrittenWithPageBoundsOn(t *testing.T) {
	const rowCount = 501

	records := equivalenceRows(rowCount)
	want := expectedRecords(rowCount, writeEquivalenceBlock)

	// The pre-D-M9/D-M11 writer configuration: everything today's
	// writerOptions sets, minus the two size fixes.
	schema, vectorColumns := buildSchema(DiscoverColumns(records))
	fields := schema.Fields()
	columnTypes := columnTypesForFields(fields, vectorColumns)

	var buf bytes.Buffer
	names, err := json.Marshal(vectorColumns)
	if err != nil {
		t.Fatal(err)
	}
	writer := goparquet.NewWriter(&buf, schema,
		goparquet.DataPageStatistics(true),
		goparquet.KeyValueMetadata(VectorColumnsKey, string(names)))
	for _, record := range records {
		row, err := rowFromRecord(record, fields, columnTypes)
		if err != nil {
			t.Fatalf("row: %v", err)
		}
		if _, err := writer.WriteRows([]goparquet.Row{row}); err != nil {
			t.Fatalf("write row: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	path, size := writeToTemp(t, buf.Bytes())
	reader := NewReader()

	whole, err := reader.ReadBlock(buf.Bytes(), 0, rowCount)
	if err != nil {
		t.Fatalf("ReadBlock: %v", err)
	}
	if !reflect.DeepEqual(whole, want) {
		t.Fatal("ReadBlock diverges on a block written with page bounds on")
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	batchReader, err := NewBlockBatchReader(f, size)
	if err != nil {
		t.Fatalf("new batch reader: %v", err)
	}
	defer batchReader.Close()

	var got []types.Record
	for {
		batch, err := batchReader.Next(37, 0)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if len(batch) == 0 {
			break
		}
		got = append(got, batch...)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("BlockBatchReader diverges on a block written with page bounds on")
	}
}

// TestBlockBatchReaderEmptyBlock: a footer-only file (a streaming writer
// closed without a single record — what a merge of empty sources produces
// before mergeBatch deletes it) reads as zero rows, not as an error.
func TestBlockBatchReaderEmptyBlock(t *testing.T) {
	var buf bytes.Buffer
	writer, err := NewStreamingWriter(&buf, []types.ColumnInfo{{Name: "i", Type: types.ColumnTypeInt64, Nullable: true}}, 0)
	if err != nil {
		t.Fatalf("new streaming writer: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	path, size := writeToTemp(t, buf.Bytes())
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	batchReader, err := NewBlockBatchReader(f, size)
	if err != nil {
		t.Fatalf("new batch reader: %v", err)
	}
	defer batchReader.Close()

	if batchReader.NumRows() != 0 {
		t.Fatalf("NumRows() = %d, want 0", batchReader.NumRows())
	}
	batch, err := batchReader.Next(256, 0)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if len(batch) != 0 {
		t.Fatalf("Next answered %d records for an empty block", len(batch))
	}
}
