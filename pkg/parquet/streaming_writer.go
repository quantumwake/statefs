package parquet

import (
	"fmt"
	"io"
	"sort"

	goparquet "github.com/parquet-go/parquet-go"
	"github.com/quantumwake/statefs/pkg/types"
)

// defaultRowGroupSize bounds how many rows the parquet writer buffers in memory
// before flushing a row group to the underlying sink. It is the knob that keeps
// compaction memory flat regardless of the merged file's total size.
const defaultRowGroupSize = 5000

// StreamingWriter encodes records to parquet and writes them straight to a
// caller-supplied io.Writer (a pipe to the storage tier during compaction or
// a WAL seal), flushing a row group every rowGroupSize rows — or sooner, once
// WithMaxRowGroupBytes is set and estimated bytes since the last flush reach
// it. It never holds the whole file in memory — peak footprint is one row
// group's column buffers — which is what lets a namespace of any size be
// compacted or sealed within a tight memory budget.
//
// Schema must be provided upfront as the union of all blocks being merged
// (compaction) or the segment being sealed (RFC-0022 D-M7).
type StreamingWriter struct {
	pw          *goparquet.Writer
	schema      *goparquet.Schema
	fields      []goparquet.Field
	columnTypes []types.ColumnType
	rows        int

	rowGroupSize int
	sinceFlush   int

	// maxRowGroupBytes flushes early once ESTIMATED bytes since the last
	// flush reach it (0 = row-count trigger only). See WithMaxRowGroupBytes.
	maxRowGroupBytes int64
	sinceFlushBytes  int64
}

// StreamingWriterOption configures a StreamingWriter beyond its required
// constructor arguments.
type StreamingWriterOption func(*StreamingWriter)

// WithMaxRowGroupBytes flushes a row group once the estimated bytes written
// since the last flush reach maxBytes, in addition to the row-count trigger.
// This is the knob the WAL seal path (pkg/engine/wal_view.go, RFC-0022 D-M7)
// sets to a byte target (default 8 MiB) so a segment of a few thousand wide
// rows cannot buffer a whole row group of large cells before flushing —
// rowGroupSize alone bounds row COUNT, not the bytes those rows carry.
// Compaction leaves this unset (maxBytes<=0, the default): its merged blocks
// are read and re-written whole-column at a time regardless, so the
// row-count trigger alone already bounds its memory (see streamMerge).
func WithMaxRowGroupBytes(maxBytes int64) StreamingWriterOption {
	return func(sw *StreamingWriter) { sw.maxRowGroupBytes = maxBytes }
}

// UnionSchema merges multiple column lists into a single deduplicated, sorted schema.
// If the same column appears in multiple blocks with different types, the first
// non-string type wins (string is the fallback/zero value).
func UnionSchema(schemas ...[]types.ColumnInfo) []types.ColumnInfo {
	seen := make(map[string]types.ColumnInfo)
	for _, cols := range schemas {
		for _, col := range cols {
			existing, ok := seen[col.Name]
			if !ok {
				seen[col.Name] = col
			} else if existing.Type == types.ColumnTypeString && col.Type != types.ColumnTypeString {
				// Promote from default string to a more specific type.
				existing.Type = col.Type
				seen[col.Name] = existing
			}
		}
	}

	merged := make([]types.ColumnInfo, 0, len(seen))
	for _, col := range seen {
		col.Nullable = true // sparse columns are always nullable
		merged = append(merged, col)
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].Name < merged[j].Name
	})
	return merged
}

// NewStreamingWriter creates a writer with a pre-discovered union schema that
// streams its output to w. rowGroupSize is the number of rows buffered before a
// row group is flushed to w; pass 0 for the default. The writer does NOT close
// w — the caller owns it. columns' types drive the schema exactly as
// WriteBlock's do (buildSchema/columnTypesForFields are shared), so a vector
// column (types.ColumnTypeVector) is encoded — and marked via
// VectorColumnsKey — identically to a block WriteBlock produced.
func NewStreamingWriter(w io.Writer, columns []types.ColumnInfo, rowGroupSize int, opts ...StreamingWriterOption) (*StreamingWriter, error) {
	if len(columns) == 0 {
		return nil, fmt.Errorf("no columns provided")
	}
	if rowGroupSize <= 0 {
		rowGroupSize = defaultRowGroupSize
	}

	schema, vectorColumns := buildSchema(columns)
	fields := schema.Fields()

	sw := &StreamingWriter{
		schema:       schema,
		fields:       fields,
		columnTypes:  columnTypesForFields(fields, vectorColumns),
		rowGroupSize: rowGroupSize,
	}
	for _, opt := range opts {
		opt(sw)
	}

	sw.pw = goparquet.NewWriter(w, writerOptions(schema, vectorColumns)...)
	return sw, nil
}

// WriteRecords writes a batch of records to the output, flushing a row group
// each time rowGroupSize rows — or, with WithMaxRowGroupBytes set,
// maxRowGroupBytes estimated bytes — have accumulated, so memory stays
// bounded either way. Can be called multiple times.
func (sw *StreamingWriter) WriteRecords(records []types.Record) error {
	for _, rec := range records {
		if _, err := sw.pw.WriteRows([]goparquet.Row{rowFromRecord(rec, sw.fields, sw.columnTypes)}); err != nil {
			return fmt.Errorf("write row: %w", err)
		}
		sw.rows++
		sw.sinceFlush++
		if sw.maxRowGroupBytes > 0 {
			sw.sinceFlushBytes += estimateRowBytes(rec)
		}

		if sw.sinceFlush >= sw.rowGroupSize || (sw.maxRowGroupBytes > 0 && sw.sinceFlushBytes >= sw.maxRowGroupBytes) {
			if err := sw.pw.Flush(); err != nil {
				return fmt.Errorf("flush row group: %w", err)
			}
			sw.sinceFlush = 0
			sw.sinceFlushBytes = 0
		}
	}
	return nil
}

// estimateRowBytes is a cheap, consistent estimate of one record's payload
// — key-name lengths plus each value's, RECURSING into nested maps and
// slices. It only decides WHEN WriteRecords flushes a row group early,
// never what gets encoded, so it need not be exact — but it must not be
// blind to a shape, which is why the recursion matters: the member's append
// route decodes a body with json.Unmarshal into types.Record
// (map[string]any), so a nested JSON object arrives as map[string]any and a
// JSON array as []any, and segment.snapshotRecords hands those maps to the
// encoder untouched. Charging them a flat 8 bytes (as the first cut of this
// function did) made the byte trigger silently never fire for exactly the
// payload shape D-M7 exists to bound: measured, 60 records of a 200 KB
// nested map sealed as ONE row group, while the same data as a
// pre-serialized string column sealed as ten.
//
// pkg/engine/read.go's estimateRecordBytes is the same idea for the READ
// budget and is deliberately not shared: it sizes a JSON RESPONSE (a vector
// element is a number in text, 8 bytes), where this sizes what the parquet
// encoder buffers (a vector element is 4 raw bytes).
func estimateRowBytes(rec types.Record) int64 {
	var n int64
	for k, v := range rec {
		n += int64(len(k))
		n += estimateValueBytes(v)
	}
	return n
}

// estimateValueBytes is estimateRowBytes for one value.
func estimateValueBytes(v any) int64 {
	switch val := v.(type) {
	case nil:
		return 0
	case string:
		return int64(len(val))
	case []byte:
		return int64(len(val))
	case []float32:
		// A vector column: raw little-endian float32s, 4 bytes each.
		return int64(4 * len(val))
	case []float64:
		return int64(8 * len(val))
	case map[string]any:
		// makeValue renders this to JSON text; the recursion undercounts
		// the punctuation, which is fine for a flush trigger.
		var n int64
		for k, element := range val {
			n += int64(len(k))
			n += estimateValueBytes(element)
		}
		return n
	case []any:
		var n int64
		for _, element := range val {
			n += estimateValueBytes(element)
		}
		return n
	default:
		// Every number and bool kind, and anything unrecognized — charged
		// one 8-byte word rather than 0, so an unknown shape can never be
		// undercounted all the way to nothing.
		return 8
	}
}

// RowCount returns the number of rows written so far.
func (sw *StreamingWriter) RowCount() int {
	return sw.rows
}

// Close finalizes the parquet file (writes the trailing row group and footer)
// to the underlying writer. It does not close the underlying writer itself.
func (sw *StreamingWriter) Close() error {
	if err := sw.pw.Close(); err != nil {
		return fmt.Errorf("close writer: %w", err)
	}
	return nil
}
