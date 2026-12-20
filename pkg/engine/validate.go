package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"

	"github.com/quantumwake/statefs/pkg/types"
)

// ErrBinaryUnsupported is returned by Append/AppendAt when a record field holds
// raw binary ([]byte or any named byte-slice type such as json.RawMessage).
//
// statefs has no bytes column type: the WAL codec and the parquet writer would
// both fall back to their JSON string encoding — base64 for []byte, raw
// embedding for json.Marshaler types like json.RawMessage — a silent type and
// representation change the caller never chose (the value reads back as a
// string). Until a blob/pointer tier exists (see the cluster docs'
// blob-pointers proposal), the contract is FAIL FAST: callers carry binary as
// an explicit string encoding (base64/hex) — or a pointer to bytes stored
// elsewhere — and manage its size.
var ErrBinaryUnsupported = errors.New("statefs: raw binary ([]byte) record values are not supported — encode to string (base64/hex) or store a pointer")

// validateRecords rejects record values that would be silently corrupted by the
// string fallback. Checked once at the engine ingress (Append / AppendAt), which
// covers every write path — HTTP node, replica apply, and direct embedders.
//
// It also keeps numbers exact at that ingress. A json.Number (an embedder
// that decoded with UseNumber) becomes its int64 or float64 value, in place,
// through types.NumberValue, the same rule the member's append route
// applies; without this the WAL codec and the parquet writer would store it
// as a string. An unsigned integer above the int64 range is refused: the
// codec would wrap it to a negative int64.
func validateRecords(records []types.Record) error {
	for i, rec := range records {
		for k, v := range rec {
			if v == nil {
				continue
			}

			if err := normalizeNumber(rec, k, v); err != nil {
				return fmt.Errorf("record %d field %q: %w", i, k, err)
			}
			// reflect (not a type assertion) so NAMED byte-slice types —
			// json.RawMessage and friends — are caught as well; the codec's type
			// switch would miss them and JSON-stringify identically.
			t := reflect.TypeOf(v)
			if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
				return fmt.Errorf("record %d field %q (%T): %w", i, k, v, ErrBinaryUnsupported)
			}
		}
	}
	return nil
}

// normalizeNumber applies validateRecords' number rule to one field of rec.
// Every other value passes unchanged.
func normalizeNumber(rec types.Record, key string, value any) error {
	switch typed := value.(type) {
	case json.Number:
		number, err := types.NumberValue(typed)
		if err != nil {
			return err
		}

		rec[key] = number
	case uint64:
		if typed > math.MaxInt64 {
			return fmt.Errorf("unsigned integer %d: %w", typed, types.ErrNumberOutOfRange)
		}
	case uint:
		if uint64(typed) > math.MaxInt64 {
			return fmt.Errorf("unsigned integer %d: %w", typed, types.ErrNumberOutOfRange)
		}
	}

	return nil
}
