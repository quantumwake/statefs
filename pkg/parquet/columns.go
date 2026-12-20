package parquet

// columns.go: the one rule for a column's type, and the JSON column.
//
// A namespace is schemaless, so one column can hold values of different
// kinds. The rule here gives each column of a block ONE parquet type that
// keeps EVERY value, unchanged, with no value turned into 0, truncated or
// rounded because another row holds a different kind:
//
//	kinds in the column                    column type
//	none (every value null)                string, as before
//	one kind                               that kind's type
//	int64 and float64, every int safe      float64
//	int64 and float64, else every float a  int64
//	safe whole number
//	int64 and float64, neither             JSON
//
// "Safe" is within ±2^53 (SafeInt, SafeWhole): there a number prints the
// same digits as an int64 and as a float64, so the conversion changes
// neither the value nor its text.
//	any other mix (a string and a number,  JSON
//	a bool and a number, ...)
//
// A JSON column is a parquet BYTE_ARRAY with the JSON logical type. Each
// cell holds the value's own JSON, so the kind travels with the value: the
// string "007" is "007" with its quotes, the number 7 is 7, true is true. The
// reader decodes each cell back to the Go value it was (decodeJSONCell), so
// a read answers exactly what the memtable answered. DuckDB reads the column
// as its JSON type. Before this rule the first value's kind won, and a later
// value of another kind was written as 0 (a string or a bool in a number
// column), truncated (1.5 in an int64 column) or rounded (an integer beyond
// 2^53 in a float64 column).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	goparquet "github.com/parquet-go/parquet-go"
	"github.com/quantumwake/statefs/pkg/types"
)

// valueKind is the kind of one record value, for the column rule.
type valueKind uint8

const (
	kindNull valueKind = iota
	kindString
	kindBool
	kindInt
	kindFloat
	kindVector
)

// kindOfValue answers the kind of v. A structured value (a map, a slice
// other than a vector) counts as a string: every writer has always stored
// it as its JSON text, and it reads back as that text.
func kindOfValue(v any) valueKind {
	switch v.(type) {
	case nil:
		return kindNull
	case bool:
		return kindBool
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		return kindInt
	case float32, float64:
		return kindFloat
	case []float32:
		return kindVector
	}

	return kindString
}

// columnMix records what one column holds across a set of records.
type columnMix struct {
	kinds uint8 // a bit per valueKind
	// fractional: some float64 is not a safe whole number (SafeWhole), so
	// an int64 column cannot hold it with the same text.
	fractional bool
	// wide: some integer is not safe (SafeInt), so a float64 column cannot
	// hold it with the same text.
	wide bool
}

// add records one value.
func (m *columnMix) add(v any) {
	kind := kindOfValue(v)
	if kind == kindNull {
		return
	}

	m.kinds |= 1 << kind
	switch n := v.(type) {
	case float64:
		m.fractional = m.fractional || !SafeWhole(n)
	case float32:
		m.fractional = m.fractional || !SafeWhole(float64(n))
	default:
		if kind == kindInt {
			i, ok := asInt64(v)
			m.wide = m.wide || !ok || !SafeInt(i)
		}
	}
}

// has reports whether the mix holds kind.
func (m columnMix) has(kind valueKind) bool { return m.kinds&(1<<kind) != 0 }

// columnType answers the column type for the mix (the table in the file
// comment).
func (m columnMix) columnType() types.ColumnType {
	switch m.kinds {
	case 0:
		return types.ColumnTypeString
	case 1 << kindString:
		return types.ColumnTypeString
	case 1 << kindBool:
		return types.ColumnTypeBool
	case 1 << kindInt:
		return types.ColumnTypeInt64
	case 1 << kindFloat:
		return types.ColumnTypeFloat64
	case 1 << kindVector:
		return types.ColumnTypeVector
	case 1<<kindInt | 1<<kindFloat:
		return numericType(!m.fractional, !m.wide)
	}

	return types.ColumnTypeJSON
}

// numericType answers the type of a column that holds int64 and float64
// values: float64 when every int64 is safe (intsNarrow), so a
// column that has always been float64 stays float64 while no digit is at
// stake; else int64 when every float64 is a safe whole number
// (floatsWhole), which keeps
// integers beyond 2^53 beside floats written before statefs kept integers
// exact; else JSON. Shared by the block writer (columnMix), the block merge
// (UnionSchema) and the query service.
func numericType(floatsWhole, intsNarrow bool) types.ColumnType {
	switch {
	case intsNarrow:
		return types.ColumnTypeFloat64
	case floatsWhole:
		return types.ColumnTypeInt64
	default:
		return types.ColumnTypeJSON
	}
}

// IntegralFloat reports whether f is a whole number that converts to an
// int64 exactly: no fraction, not NaN or an infinity, and inside
// [-2^63, 2^63).
func IntegralFloat(f float64) bool {
	const twoTo63 = float64(1 << 63)
	return f == math.Trunc(f) && f >= -twoTo63 && f < twoTo63
}

// maxSafe is 2^53, the largest magnitude at which every integer is a
// float64 (JavaScript's Number.MAX_SAFE_INTEGER plus one).
const maxSafe = 1 << 53

// SafeInt reports whether i is within ±2^53. Such an integer and its
// float64 are the same number AND print the same digits, so a float64
// column holds it with no reader able to tell. A larger integer, even one a
// float64 holds exactly (2^60), prints differently as a float64
// (1152921504606847000), and a reader that parses that text as an integer
// (Python, a decimal parser) gets another number.
func SafeInt(i int64) bool { return i >= -maxSafe && i <= maxSafe }

// SafeWhole reports whether f is a whole number within ±2^53: an int64
// column holds it with the same digits a float64 prints. A larger whole
// float64 (1.2345678901234568e18, printed 1234567890123456800) would print
// every digit as an int64 (1234567890123456768).
func SafeWhole(f float64) bool { return f == math.Trunc(f) && math.Abs(f) <= maxSafe }

// asInt64 answers an integer value as the int64 an int64 column stores,
// and a whole float64 (IntegralFloat) as its exact int64. Anything else,
// a uint64 above the int64 range included, answers false: the caller
// refuses it rather than storing a changed value.
func asInt64(val any) (int64, bool) {
	switch n := val.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case int8:
		return int64(n), true
	case int16:
		return int64(n), true
	case int32:
		return int64(n), true
	case uint:
		return int64(n), uint64(n) <= math.MaxInt64
	case uint8:
		return int64(n), true
	case uint16:
		return int64(n), true
	case uint32:
		return int64(n), true
	case uint64:
		return int64(n), n <= math.MaxInt64
	case float64:
		return int64(n), IntegralFloat(n)
	case float32:
		return int64(n), IntegralFloat(float64(n))
	}

	return 0, false
}

// asFloat64 answers a float value, or a safe integer (SafeInt), as the
// float64 a float64 column stores. Anything else answers false.
func asFloat64(val any) (float64, bool) {
	switch n := val.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	}

	i, ok := asInt64(val)
	if !ok || !isInteger(val) || !SafeInt(i) {
		return 0, false
	}

	return float64(i), true
}

// isInteger reports whether val is of an integer kind.
func isInteger(val any) bool { return kindOfValue(val) == kindInt }

// jsonFloatKey is the one object a JSON cell uses, for a float64 that JSON
// cannot write (NaN, an infinity). A structured value is never an object
// in a JSON cell (encodeJSONCell writes it as a string), so the object
// cannot be mistaken for one.
const jsonFloatKey = "float"

// encodeJSONCell answers the JSON of one value of a JSON column. The kind
// travels with the value, so decodeJSONCell answers the same Go value:
//
//	string            a JSON string
//	bool              true or false
//	integer kinds     the integer's digits (an int64, exactly)
//	float64, float32  a JSON number with a '.' or an exponent, so it reads
//	                  back as a float64 (3.0, not 3); NaN and the
//	                  infinities as {"float":"NaN"} and so on
//	[]float32         a JSON array (a vector)
//	anything else     a JSON string holding the value's JSON text: the
//	                  value a string column has always stored for it
func encodeJSONCell(v any) ([]byte, error) {
	switch n := v.(type) {
	case string:
		return json.Marshal(n)
	case bool:
		return json.Marshal(n)
	case float64:
		return floatCell(n), nil
	case float32:
		return floatCell(float64(n)), nil
	case []float32:
		return json.Marshal(n)
	}

	if isInteger(v) {
		i, ok := asInt64(v)
		if !ok {
			return nil, fmt.Errorf("integer %v is outside the int64 range", v)
		}

		return strconv.AppendInt(nil, i, 10), nil
	}

	return json.Marshal(structuredText(v))
}

// floatCell writes f as a JSON number that keeps its float kind.
func floatCell(f float64) []byte {
	switch {
	case math.IsNaN(f):
		return []byte(`{"float":"NaN"}`)
	case math.IsInf(f, 1):
		return []byte(`{"float":"+Inf"}`)
	case math.IsInf(f, -1):
		return []byte(`{"float":"-Inf"}`)
	}

	text := strconv.FormatFloat(f, 'g', -1, 64)
	if !strings.ContainsAny(text, ".e") {
		text += ".0"
	}

	return []byte(text)
}

// decodeJSONCell is encodeJSONCell's inverse. A cell that does not decode
// (it was not written by encodeJSONCell) answers its text, so a read never
// fails on it.
func decodeJSONCell(cell []byte) any {
	decoder := json.NewDecoder(bytes.NewReader(cell))
	decoder.UseNumber()

	var value any
	if err := decoder.Decode(&value); err != nil {
		return string(cell)
	}

	switch v := value.(type) {
	case json.Number:
		return cellNumber(v)
	case []any:
		return cellVector(v)
	case map[string]any:
		return cellFloat(v, cell)
	}

	return value
}

// cellNumber reads a JSON cell's number: an integer literal is the int64
// it was written from, anything else a float64.
func cellNumber(number json.Number) any {
	text := number.String()
	if !strings.ContainsAny(text, ".eE") {
		if i, err := strconv.ParseInt(text, 10, 64); err == nil {
			return i
		}
	}

	f, _ := strconv.ParseFloat(text, 64)
	return f
}

// cellVector reads a JSON cell's array: the vector it was written from.
func cellVector(elements []any) []float32 {
	vector := make([]float32, len(elements))
	for i, element := range elements {
		if number, ok := element.(json.Number); ok {
			f, _ := number.Float64()
			vector[i] = float32(f)
		}
	}

	return vector
}

// cellFloat reads a JSON cell's {"float": ...} object; any other object
// answers the cell's text.
func cellFloat(object map[string]any, cell []byte) any {
	switch object[jsonFloatKey] {
	case "NaN":
		return math.NaN()
	case "+Inf":
		return math.Inf(1)
	case "-Inf":
		return math.Inf(-1)
	}

	return string(cell)
}

// structuredText answers the JSON text a string column stores for a
// structured value (fmt's form only when it cannot be marshaled).
func structuredText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}

	if b, err := json.Marshal(v); err == nil {
		return string(b)
	}

	return fmt.Sprintf("%v", v)
}

// isJSONLeaf reports whether field is a JSON column (the JSON logical
// type on a BYTE_ARRAY leaf).
func isJSONLeaf(field goparquet.Field) bool {
	if !field.Leaf() || field.Type() == nil {
		return false
	}

	logical := field.Type().LogicalType()
	return logical != nil && logical.Json != nil
}

// NumberColumnsKey is the parquet file metadata key under which a writer
// records, as {"whole":[...],"narrow":[...]}, the float64 columns whose
// every value is a safe whole number (SafeWhole) and the int64 columns
// whose every value is a safe integer (SafeInt).
// A reader that merges blocks (compaction, the query service) answers its
// question from the footer and never scans such a block's values. A block
// written before the key existed is scanned (FloatColumnIntegral,
// IntColumnNarrow).
const NumberColumnsKey = "statefs.number_columns"

// numberColumns is NumberColumnsKey's value.
type numberColumns struct {
	Whole  []string `json:"whole"`
	Narrow []string `json:"narrow"`
}

// numberStats tracks NumberColumnsKey's answer while rows are written.
// holds[i] stays true while column i is a float64 column with only whole
// values, or an int64 column with only narrow values.
type numberStats struct {
	types []types.ColumnType
	holds []bool
}

func newNumberStats(columnTypes []types.ColumnType) numberStats {
	holds := make([]bool, len(columnTypes))
	for i := range holds {
		holds[i] = true
	}

	return numberStats{types: columnTypes, holds: holds}
}

// observe records one written row.
func (n *numberStats) observe(row goparquet.Row) {
	for i, value := range row {
		if i >= len(n.holds) || !n.holds[i] || value.IsNull() {
			continue
		}

		switch n.types[i] {
		case types.ColumnTypeFloat64:
			n.holds[i] = SafeWhole(value.Double())
		case types.ColumnTypeInt64:
			n.holds[i] = SafeInt(value.Int64())
		}
	}
}

// metadata answers NumberColumnsKey's value for fields.
func (n *numberStats) metadata(fields []goparquet.Field) string {
	answer := numberColumns{Whole: []string{}, Narrow: []string{}}
	for i, field := range fields {
		if !n.holds[i] {
			continue
		}

		switch n.types[i] {
		case types.ColumnTypeFloat64:
			answer.Whole = append(answer.Whole, field.Name())
		case types.ColumnTypeInt64:
			answer.Narrow = append(answer.Narrow, field.Name())
		}
	}

	encoded, _ := json.Marshal(answer)
	return string(encoded)
}
