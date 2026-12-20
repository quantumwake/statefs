// Package parquet handles reading and writing records as parquet files.
// It discovers schema dynamically from the records and handles sparse columns
// (different records may have different keys) by unioning all columns.
package parquet

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	goparquet "github.com/parquet-go/parquet-go"
	"github.com/quantumwake/statefs/pkg/types"
)

// Writer implements types.BlockWriter.
type Writer struct{}

// NewWriter returns a stateless parquet block writer.
func NewWriter() *Writer {
	return &Writer{}
}

// WriteBlock serializes records into a parquet file, ONE row group, held
// whole in memory (buf). This is the right shape for a small-to-medium
// batch (the non-WAL Append path, materialize, export); the WAL seal path
// (pkg/engine/wal_view.go's sealSegmentToBlock) instead streams through
// StreamingWriter so a large frozen segment never needs its whole encoded
// block resident at once (RFC-0022 D-M7). Columns are discovered from the
// union of all record keys; missing values are written as null.
func (w *Writer) WriteBlock(records []types.Record) ([]byte, error) {
	if len(records) == 0 {
		return nil, fmt.Errorf("cannot write empty block")
	}

	columns := discoverColumns(records)
	if len(columns) == 0 {
		return nil, fmt.Errorf("no columns discovered")
	}

	// One row group: the streaming writer flushes when the row count
	// reaches len(records), which is at the last record.
	var buf bytes.Buffer
	sw, err := NewStreamingWriter(&buf, columns, len(records))
	if err != nil {
		return nil, err
	}

	if err := sw.WriteRecords(records); err != nil {
		return nil, err
	}

	if err := sw.Close(); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// VectorColumnsKey is the parquet file metadata key under which the writer
// records, as a JSON array of names, which byte-array columns hold vectors.
const VectorColumnsKey = "statefs.vector_columns"

// buildSchema builds the parquet Group schema for columns and reports which
// of them are vectors (stored as raw byte arrays — parquet has no vector
// type; VectorColumnsKey is how the reader tells those columns apart from
// an ordinary string column of the same physical type). Shared by
// WriteBlock and NewStreamingWriter so a vector column is encoded
// identically — and stays readable — no matter which writer sealed it.
func buildSchema(columns []types.ColumnInfo) (schema *goparquet.Schema, vectorColumns []string) {
	group := goparquet.Group{}
	for _, col := range columns {
		var node goparquet.Node
		switch col.Type {
		case types.ColumnTypeInt64:
			node = goparquet.Optional(goparquet.Int(64))
		case types.ColumnTypeFloat64:
			node = goparquet.Optional(goparquet.Leaf(goparquet.DoubleType))
		case types.ColumnTypeBool:
			node = goparquet.Optional(goparquet.Leaf(goparquet.BooleanType))
		case types.ColumnTypeVector:
			// Raw little-endian float32 bytes; see VectorColumnsKey above.
			node = goparquet.Optional(goparquet.Leaf(goparquet.ByteArrayType))
			vectorColumns = append(vectorColumns, col.Name)
		case types.ColumnTypeJSON:
			// A column of mixed kinds; see columns.go.
			node = goparquet.Optional(goparquet.JSON())
		default:
			node = goparquet.Optional(goparquet.String())
		}
		group[col.Name] = node
	}
	return goparquet.NewSchema("record", group), vectorColumns
}

// writerOptions is the ONE goparquet writer configuration every statefs
// block is written with, whichever writer writes it (WriteBlock's
// one-row-group path, StreamingWriter's row-group-at-a-time path) — so a
// block's bytes depend only on its records, never on which code path sealed
// it.
//
// DataPageStatistics(false) is the one non-default here, and it is a size
// fix, not a taste: goparquet's per-data-page header statistics carry the
// page's min AND max value, each written TWICE (Statistics.Min/Max, the
// deprecated pair, plus Statistics.MinValue/MaxValue — see the library's
// makePageStatistics). For a column of large strings that is four whole
// values per page, and pages hold only ~2 values at the 256 KiB default page
// size, so the statistics come to roughly twice the data. Measured on 280
// records of 250 KiB (68.4 MiB of payload): 205.6 MiB written with page
// statistics on, 68.9 MiB with them off — 3.01x the payload down to 1.01x.
// Narrow rows are unaffected (20,000 x 200 B measured 4.178 MB vs 4.165 MB).
//
// Nothing in statefs reads page statistics: the reader decodes values
// (pkg/parquet/reader.go), and no prune path consults parquet bounds. Null
// handling is untouched: statefs writes v2 data pages (goparquet's
// DefaultDataPageVersion), whose NumNulls is its own header field, not a
// statistics field. Blocks written before this change keep their page
// statistics and read back exactly as they always did.
//
// SkipPageBounds, on every BYTE_ARRAY leaf, is the second non-default, and
// it is the fix for a retention defect DataPageStatistics(false) does NOT
// reach (RFC-0022 D-M11). Turning the page-header statistics off stops the
// bounds being WRITTEN into each page header; the library still records
// them for the file's ColumnIndex, and that path RETAINS them until Close:
// byteArrayColumnIndexer.IndexPage appends each page's full, untruncated min
// and max to one buffer per column chunk, and at every row-group flush
// splitByteArrays COPIES that whole buffer — the 16-byte truncation is then
// only a re-slice INTO the copy, so the copy stays alive, pinned by the
// truncated slices, in the writer's file-level columnIndexes until the
// footer is written. A 256 KiB page holds ONE 250 KiB value, which is then
// both that page's min and its max, so the retention is ~1-2x the whole
// FILE's payload no matter how small the row groups are — measured on the
// streaming write path at 213 MiB of 260 KiB rows: 370.9 MiB live at peak,
// of which 325 MiB (87.6%) was splitByteArrays under
// byteArrayColumnIndexer.ColumnIndex, and peak HeapInuse 2.41x the volume.
// With bounds skipped: 11.9 MiB live at peak, peak HeapInuse 0.11x the
// volume, and FLAT in it — 24.1 MiB at 106 MiB of payload against 27.1 MiB
// at 853 MiB. Numeric and boolean leaves KEEP their bounds — 8 bytes a page
// is not a budget problem, and theirs are the bounds a range predicate can
// actually use.
//
// What that costs an OUTSIDE reader, measured (duckdb v1.4.4, a 400-row
// file forced to one row per page): a BYTE_ARRAY column's row-group
// statistics become absent (parquet_metadata reports stats_min_value /
// stats_max_value NULL), so DuckDB cannot prune row groups on a string or
// vector column — it reads them and filters. Results stay CORRECT: the
// ColumnIndex the library still emits carries empty bounds, and DuckDB
// v1.4.4 does not prune on it (`where n = 357`, `where s like 'val-0357%'`
// and a full-value equality each returned the same rows as the same file
// written with bounds on).
func writerOptions(schema *goparquet.Schema, vectorColumns []string) []goparquet.WriterOption {
	options := []goparquet.WriterOption{schema, goparquet.DataPageStatistics(false)}
	for _, field := range schema.Fields() {
		if !isByteArrayLeaf(field) {
			continue
		}
		options = append(options, goparquet.SkipPageBounds(field.Name()))
	}
	if len(vectorColumns) == 0 {
		return options
	}

	names, _ := json.Marshal(vectorColumns)
	return append(options, goparquet.KeyValueMetadata(VectorColumnsKey, string(names)))
}

// isByteArrayLeaf reports whether field is a leaf of physical type
// BYTE_ARRAY — a string column or a vector column, the two whose values
// carry no size bound and so are the only ones whose page bounds can cost a
// merge its memory budget (see writerOptions). Non-leaf fields are excluded
// the same way fieldType excludes them: Type() is only meaningful on a leaf.
func isByteArrayLeaf(field goparquet.Field) bool {
	if !field.Leaf() {
		return false
	}

	node := field.Type()
	return node != nil && node.Kind() == goparquet.ByteArray
}

// columnTypesForFields answers, in field order, the ColumnType each schema
// field should be encoded as. fieldType reads a field's PHYSICAL parquet
// type, which cannot tell a vector (ByteArrayType) apart from an ordinary
// string column of the same physical type, so vectorColumns overrides those
// fields by name. Shared by WriteBlock and StreamingWriter.WriteRecords so
// there is exactly one place that decides "is this column a vector".
func columnTypesForFields(fields []goparquet.Field, vectorColumns []string) []types.ColumnType {
	isVector := make(map[string]bool, len(vectorColumns))
	for _, name := range vectorColumns {
		isVector[name] = true
	}

	columnTypes := make([]types.ColumnType, len(fields))
	for i, field := range fields {
		if isVector[field.Name()] {
			columnTypes[i] = types.ColumnTypeVector
			continue
		}
		columnTypes[i] = fieldType(field)
	}
	return columnTypes
}

// rowFromRecord converts one record into a parquet Row in field order,
// nulling any column the record does not carry a value for. This is the
// ONE record-to-row mapping every writer (WriteBlock's one-row-group path
// and StreamingWriter's row-group-at-a-time path) encodes through, so a
// record — vectors included — round-trips identically regardless of which
// wrote it. A value its column cannot hold unchanged is an error, never a
// changed value (see makeValue).
func rowFromRecord(rec types.Record, fields []goparquet.Field, columnTypes []types.ColumnType) (goparquet.Row, error) {
	row := make(goparquet.Row, 0, len(fields))
	for i, field := range fields {
		val, exists := rec[field.Name()]
		if !exists || val == nil {
			row = append(row, goparquet.Value{}.Level(0, 0, i))
			continue
		}

		value, err := makeValue(val, columnTypes[i], i)
		if err != nil {
			return nil, fmt.Errorf("column %q: %w", field.Name(), err)
		}

		row = append(row, value)
	}
	return row, nil
}

// fieldType returns the ColumnType for a parquet field: its physical
// type, and the JSON logical type for a JSON column.
func fieldType(field goparquet.Field) types.ColumnType {
	if isJSONLeaf(field) {
		return types.ColumnTypeJSON
	}

	if field.Leaf() {
		node := field.Type()
		if node != nil {
			switch node.Kind() {
			case goparquet.Boolean:
				return types.ColumnTypeBool
			case goparquet.Int32, goparquet.Int64:
				return types.ColumnTypeInt64
			case goparquet.Float, goparquet.Double:
				return types.ColumnTypeFloat64
			}
		}
	}
	return types.ColumnTypeString
}

// errValueChange is the error of a value its column cannot hold
// unchanged. The column rule (columns.go) gives every column a type that
// holds all of its values, so this is a defect if it is ever returned; it
// fails the write instead of storing 0 or a truncated value, which is what
// the writer did before.
type errValueChange struct {
	value  any
	column types.ColumnType
}

func (e errValueChange) Error() string {
	return fmt.Sprintf("a %T value (%v) does not fit a %s column unchanged", e.value, e.value, e.column)
}

// makeValue creates a parquet Value from a Go value in the target column
// type. It never changes a value: one the column cannot hold exactly is an
// errValueChange.
func makeValue(val any, colType types.ColumnType, colIndex int) (goparquet.Value, error) {
	switch colType {
	case types.ColumnTypeInt64:
		v, ok := asInt64(val)
		if !ok {
			return goparquet.Value{}, errValueChange{val, colType}
		}
		return goparquet.Int64Value(v).Level(0, 1, colIndex), nil
	case types.ColumnTypeFloat64:
		v, ok := asFloat64(val)
		if !ok {
			return goparquet.Value{}, errValueChange{val, colType}
		}
		return goparquet.DoubleValue(v).Level(0, 1, colIndex), nil
	case types.ColumnTypeBool:
		b, ok := val.(bool)
		if !ok {
			return goparquet.Value{}, errValueChange{val, colType}
		}
		return goparquet.BooleanValue(b).Level(0, 1, colIndex), nil
	case types.ColumnTypeVector:
		vector, ok := val.([]float32)
		if !ok {
			return goparquet.Value{}, errValueChange{val, colType}
		}
		return goparquet.ByteArrayValue(VectorBytes(vector)).Level(0, 1, colIndex), nil
	case types.ColumnTypeJSON:
		cell, err := encodeJSONCell(val)
		if err != nil {
			return goparquet.Value{}, err
		}
		return goparquet.ByteArrayValue(cell).Level(0, 1, colIndex), nil
	}

	// A string column. Strings pass through raw; structured values (maps,
	// slices) persist as JSON — fmt.Sprint's Go syntax was an irreversible
	// mangle (see the WAL codec's identical fallback). A number or a bool
	// here would change kind, so it is refused.
	if kind := kindOfValue(val); kind != kindString {
		return goparquet.Value{}, errValueChange{val, colType}
	}

	return goparquet.ByteArrayValue([]byte(structuredText(val))).Level(0, 1, colIndex), nil
}

// discoverColumns inspects all records and builds a sorted list of columns,
// each typed by the column rule (columns.go) over every value it holds.
func discoverColumns(records []types.Record) []types.ColumnInfo {
	columns, _ := Discover(records)
	return columns
}

// Report names the columns of a write that the column rule (columns.go)
// typed because of a mix of kinds: Mixed are JSON columns, Rounded are
// float64 columns that round an integer with no exact float64 (the one
// value change the rule allows). The engine and compaction count and log
// them.
type Report struct {
	Mixed   []string
	Rounded []string
}

// Discover is discoverColumns with the Report of the columns a mix typed.
func Discover(records []types.Record) ([]types.ColumnInfo, Report) {
	typer := NewColumnTyper()
	typer.Add(records)
	return typer.Columns()
}

// ColumnTyper applies the column rule over records added in parts, so a
// caller that reads its rows page by page (an export) types each column
// from every page, the way a seal types it from every row.
type ColumnTyper struct {
	mixes map[string]*columnMix
}

// NewColumnTyper answers an empty ColumnTyper.
func NewColumnTyper() *ColumnTyper {
	return &ColumnTyper{mixes: map[string]*columnMix{}}
}

// Add records every value of records.
func (c *ColumnTyper) Add(records []types.Record) {
	for _, rec := range records {
		for key, val := range rec {
			mix := c.mixes[key]
			if mix == nil {
				mix = &columnMix{}
				c.mixes[key] = mix
			}
			mix.add(val)
		}
	}
}

// Columns answers the sorted columns seen so far and the Report.
func (c *ColumnTyper) Columns() ([]types.ColumnInfo, Report) {
	var report Report
	cols := make([]types.ColumnInfo, 0, len(c.mixes))
	for key, mix := range c.mixes {
		columnType := mix.columnType()
		cols = append(cols, types.ColumnInfo{Name: key, Type: columnType, Nullable: true})
		if columnType == types.ColumnTypeJSON {
			report.Mixed = append(report.Mixed, key)
		}
		if mix.rounds() {
			report.Rounded = append(report.Rounded, key)
		}
	}
	sort.Slice(cols, func(i, j int) bool {
		return cols[i].Name < cols[j].Name
	})
	sort.Strings(report.Mixed)
	sort.Strings(report.Rounded)

	return cols, report
}

// DiscoverColumns derives a sorted, nullable column schema from a sample of
// records (export/streaming callers sample their first page). Types come
// from the column rule (columns.go) over every value seen; never-seen-non-nil
// keys stay string.
func DiscoverColumns(records []types.Record) []types.ColumnInfo {
	return discoverColumns(records)
}

// VectorBytes renders a vector as raw little-endian float32 bytes, the form
// it takes in a parquet block. The inverse is VectorFromBytes.
func VectorBytes(vector []float32) []byte {
	raw := make([]byte, 4*len(vector))
	for index, element := range vector {
		binary.LittleEndian.PutUint32(raw[index*4:], math.Float32bits(element))
	}

	return raw
}

// VectorFromBytes reads a vector back out of its raw bytes.
func VectorFromBytes(raw []byte) []float32 {
	vector := make([]float32, len(raw)/4)
	for index := range vector {
		vector[index] = math.Float32frombits(binary.LittleEndian.Uint32(raw[index*4:]))
	}

	return vector
}
