package index

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/quantumwake/statefs/pkg/types"
)

// A vector is translated ONCE, at the engine's edge, and never again. The
// client's request arrives as whatever the transport decoded: a JSON array
// ([]any of float64) over HTTP, a []float64 or []float32 from the Go SDK.
// Validate, which runs before the WAL append, canonicalises the declared
// column to []float32 in place. From then on the WAL codec, the memtable,
// the parquet writer, the replica feed (which uses the WAL codec), and the
// index all carry the same floats as bytes, and replay hands []float32
// straight back. No path parses a vector twice.
//
// One legacy shape remains: a block or WAL written before the vector column
// type existed holds the column as JSON text, and replay of such a row is
// the only place text is parsed. It stays until those blocks are rewritten.

// Metrics a vector index may declare (RFC-0016 §6.1).
const (
	MetricCosine = "cosine"
	MetricDot    = "dot"
	MetricL2     = "l2"
)

// canonicaliseVector turns a record's vector column into the []float32 the
// engine carries, in place, and reports whether the record carries one.
// A record without the column, or with something that is not a vector at
// all, is left alone and reports false, so the row is skipped as a row
// without the column is; a vector of the wrong length or with a value that
// is not a finite number is an error, which Validate turns into a refusal
// before anything is durable.
func canonicaliseVector(record types.Record, column string, dimensions int) (bool, error) {
	value, present := record[column]
	if !present || value == nil {
		return false, nil
	}

	vector, err := asFloat32s(value)
	if err != nil {
		return false, err
	}

	if vector == nil {
		return false, nil
	}

	if len(vector) != dimensions {
		return false, fmt.Errorf("vector has %d dimensions, the index has %d", len(vector), dimensions)
	}

	for index, element := range vector {
		if math.IsNaN(float64(element)) || math.IsInf(float64(element), 0) {
			return false, fmt.Errorf("element %d is not a finite number", index)
		}
	}

	record[column] = vector
	return true, nil
}

// asFloat32s answers the []float32 behind a value, aliasing a []float32 as
// it is and converting the other shapes once. Nil means not a vector.
func asFloat32s(value any) ([]float32, error) {
	switch typed := value.(type) {
	case []float32:
		return typed, nil
	case []float64:
		vector := make([]float32, len(typed))
		for index, element := range typed {
			vector[index] = float32(element)
		}

		return vector, nil
	case []any:
		vector := make([]float32, len(typed))
		for index, element := range typed {
			number, ok := elementFloat(element)
			if !ok {
				return nil, fmt.Errorf("element %d is %T, not a number", index, element)
			}

			vector[index] = float32(number)
		}

		return vector, nil
	case string:
		// Legacy text (see the file comment). Anything that is not a JSON
		// array is an ordinary string column and not a vector.
		if len(typed) == 0 || typed[0] != '[' {
			return nil, nil
		}

		var numbers []float64
		if err := json.Unmarshal([]byte(typed), &numbers); err != nil {
			return nil, fmt.Errorf("not a JSON array of numbers: %w", err)
		}

		return asFloat32s(numbers)
	}

	return nil, nil
}

// elementFloat answers one element of a JSON array as a float64. The
// member's append route decodes with UseNumber (types.DecodeRecord), so an
// element arrives as a json.Number; an embedder's []any can carry float64
// or an integer.
func elementFloat(element any) (float64, bool) {
	switch number := element.(type) {
	case float64:
		return number, true
	case json.Number:
		value, err := number.Float64()
		return value, err == nil
	case float32:
		return float64(number), true
	case int64:
		return float64(number), true
	case int:
		return float64(number), true
	}

	return 0, false
}
