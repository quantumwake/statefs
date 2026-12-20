package client

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// B1 on the read side: a member writes a whole float64 outside the int64
// range as an integer literal (10000000000000000000), as encoding/json
// does. The client reads it back as that float64, not as a string.
func TestNormalizeNumbersReadsWhatTheMemberWrites(t *testing.T) {
	wire, err := json.Marshal(types.Record{"g": 1e19, "u": 18446744073709551615.0, "m": float64(1 << 63), "i": int64(1234567890123456789), "f": 2.5})
	if err != nil {
		t.Fatal(err)
	}

	decoder := json.NewDecoder(bytes.NewReader(wire))
	decoder.UseNumber()
	var record types.Record
	if err := decoder.Decode(&record); err != nil {
		t.Fatal(err)
	}

	normalizeNumbers([]types.Record{record})
	want := types.Record{"g": 1e19, "u": 18446744073709551616.0, "m": float64(1 << 63), "i": int64(1234567890123456789), "f": 2.5}
	for field, value := range want {
		if record[field] != value {
			t.Errorf("%s = %v (%T), want %v (%T) (wire %s)", field, record[field], record[field], value, value, wire)
		}
	}
}
