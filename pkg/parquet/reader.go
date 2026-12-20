package parquet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"

	goparquet "github.com/parquet-go/parquet-go"
	"github.com/quantumwake/statefs/pkg/types"
)

// Reader implements types.BlockReader.
type Reader struct{}

// NewReader returns a stateless parquet block reader.
func NewReader() *Reader {
	return &Reader{}
}

// ReadBlock reads records from parquet data, applying offset and limit within the block.
// offset is relative to the start of this block (0 = first row in the file).
// It is ReadBlockAt over a bytes.Reader — kept for callers that already
// hold the whole block as bytes (a cache hit, a direct tier read with no
// local file). Prefer ReadBlockAt directly against an already-open
// *os.File when one is available: see its doc comment for why that is the
// 2026-09-18 incident's actual fix.
func (r *Reader) ReadBlock(data []byte, offset, limit int64) ([]types.Record, error) {
	return r.ReadBlockAt(bytes.NewReader(data), int64(len(data)), offset, limit)
}

// ReadBlockAt is ReadBlock against any io.ReaderAt — a *bytes.Reader for an
// in-memory block, or an *os.File opened directly on the sealed block's
// path — plus its total size. Reading a block THROUGH ITS FILE, instead of
// loading the whole file into one byte slice first, is what actually fixed
// the 2026-09-18 OOM incident: measured, opening goparquet over a
// whole-block byte slice keeps each read's buffer reachable past the read,
// so the heap ratchets upward under a steady poll (a 164 MiB block, one
// row read every 300ms, climbed from ~168 MiB to over 1 GiB across 16
// reads); opening goparquet straight over the file instead avoids loading
// the block at all — it reads only the footer and the specific pages a
// row's columns live in — and peak measured under the same repro dropped
// to ~10 MiB, flat. The exact retention mechanism on the byte-slice path
// is not pinned down; the fix does not depend on knowing it.
func (r *Reader) ReadBlockAt(source io.ReaderAt, size, offset, limit int64) ([]types.Record, error) {
	file, err := goparquet.OpenFile(source, size)
	if err != nil {
		return nil, fmt.Errorf("open parquet: %w", err)
	}

	schema := file.Schema()
	fields := schema.Fields()
	numRows := file.NumRows()
	kinds := readKindsOf(file, fields)

	if offset >= numRows {
		return nil, nil
	}
	end := offset + limit
	if end > numRows {
		end = numRows
	}

	reader := goparquet.NewReader(file)
	defer reader.Close()

	if offset > 0 {
		if err := reader.SeekToRow(offset); err != nil {
			return nil, fmt.Errorf("seek to row %d: %w", offset, err)
		}
	}

	count := int(end - offset)
	records := make([]types.Record, 0, count)

	// Use ReadRows (low-level) to avoid reflection issues with map-based schemas.
	rowBuf := make([]goparquet.Row, 1)
	for i := 0; i < count; i++ {
		n, err := reader.ReadRows(rowBuf)
		if n == 0 {
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("read row: %w", err)
			}
			break
		}
		rec := rowToRecord(rowBuf[0], fields, kinds)
		records = append(records, rec)
	}

	return records, nil
}

// ReadSchema extracts column info from parquet file metadata. It is
// ReadSchemaAt over a bytes.Reader — see ReadSchemaAt for the file-backed
// form.
func (r *Reader) ReadSchema(data []byte) ([]types.ColumnInfo, error) {
	return r.ReadSchemaAt(bytes.NewReader(data), int64(len(data)))
}

// ReadSchemaAt is ReadSchema against any io.ReaderAt plus its size — a
// schema read only ever touches the parquet FOOTER (column metadata), so
// opening it straight over the block's file (Schema, read.go) costs a
// handful of bytes at the end of the file, never the block's full size.
func (r *Reader) ReadSchemaAt(source io.ReaderAt, size int64) ([]types.ColumnInfo, error) {
	file, err := goparquet.OpenFile(source, size)
	if err != nil {
		return nil, fmt.Errorf("open parquet: %w", err)
	}

	fields := file.Schema().Fields()
	vectorColumns := vectorColumnsOf(file)
	columns := make([]types.ColumnInfo, 0, len(fields))

	for _, field := range fields {
		col := types.ColumnInfo{
			Name:     field.Name(),
			Type:     parquetTypeToColumnType(field),
			Nullable: field.Optional(),
		}
		if vectorColumns[field.Name()] {
			col.Type = types.ColumnTypeVector
		}
		if isJSONLeaf(field) {
			col.Type = types.ColumnTypeJSON
		}
		columns = append(columns, col)
	}

	return columns, nil
}

// readKind says how a column's cells become Go values.
type readKind uint8

const (
	readPlain  readKind = iota // by physical type (valueToGo)
	readVector                 // raw float32 bytes (VectorColumnsKey)
	readJSON                   // a JSON column's cells (decodeJSONCell)
)

// readKindsOf answers, in field order, how each column of file is read.
func readKindsOf(file *goparquet.File, fields []goparquet.Field) []readKind {
	vectorColumns := vectorColumnsOf(file)
	kinds := make([]readKind, len(fields))
	for i, field := range fields {
		switch {
		case vectorColumns[field.Name()]:
			kinds[i] = readVector
		case isJSONLeaf(field):
			kinds[i] = readJSON
		}
	}

	return kinds
}

// rowToRecord converts one parquet row into a Record, omitting null values
// (a missing key stands for null).
func rowToRecord(row goparquet.Row, fields []goparquet.Field, kinds []readKind) types.Record {
	rec := make(types.Record, len(fields))
	for i, field := range fields {
		if i >= len(row) {
			break
		}
		val := row[i]
		if val.IsNull() {
			continue
		}
		switch kinds[i] {
		case readVector:
			rec[field.Name()] = VectorFromBytes(val.ByteArray())
		case readJSON:
			rec[field.Name()] = decodeJSONCell(val.ByteArray())
		default:
			rec[field.Name()] = valueToGo(val, field)
		}
	}
	return rec
}

// vectorColumnsOf reads which byte-array columns the writer marked as
// vectors (VectorColumnsKey). A block written before vectors existed has
// no marker and every column reads as before.
func vectorColumnsOf(file *goparquet.File) map[string]bool {
	encoded, found := file.Lookup(VectorColumnsKey)
	if !found {
		return nil
	}

	var names []string
	if err := json.Unmarshal([]byte(encoded), &names); err != nil {
		return nil
	}

	vectorColumns := make(map[string]bool, len(names))
	for _, name := range names {
		vectorColumns[name] = true
	}

	return vectorColumns
}

// valueToGo converts a parquet value to its Go representation by physical
// type: bool, int64 (Int32 widens), float64 (Float widens), string otherwise.
func valueToGo(val goparquet.Value, field goparquet.Field) any {
	node := field.Type()
	if node == nil {
		return val.String()
	}

	switch node.Kind() {
	case goparquet.Boolean:
		return val.Boolean()
	case goparquet.Int32:
		return val.Int64()
	case goparquet.Int64:
		return val.Int64()
	case goparquet.Float:
		return val.Double()
	case goparquet.Double:
		return val.Double()
	case goparquet.ByteArray, goparquet.FixedLenByteArray:
		return val.String()
	default:
		return val.String()
	}
}

// parquetTypeToColumnType maps a parquet field's physical type to a ColumnType.
func parquetTypeToColumnType(field goparquet.Field) types.ColumnType {
	node := field.Type()
	if node == nil {
		return types.ColumnTypeString
	}
	switch node.Kind() {
	case goparquet.Boolean:
		return types.ColumnTypeBool
	case goparquet.Int32, goparquet.Int64:
		return types.ColumnTypeInt64
	case goparquet.Float, goparquet.Double:
		return types.ColumnTypeFloat64
	default:
		return types.ColumnTypeString
	}
}
