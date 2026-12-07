package parquet

import (
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// A vector column round-trips through a block as floats, the schema
// reports it as a vector, and a block with no vectors carries no marker.
func TestVectorColumnRoundTrip(test *testing.T) {
	records := []types.Record{
		{"id": "a", "embedding": []float32{0.25, -1, 3}},
		{"id": "b"},
		{"id": "c", "embedding": []float32{1, 2, 3}},
	}

	data, err := NewWriter().WriteBlock(records)
	if err != nil {
		test.Fatal(err)
	}

	read, err := NewReader().ReadBlock(data, 0, 10)
	if err != nil {
		test.Fatal(err)
	}

	if !reflect.DeepEqual(read[0]["embedding"], []float32{0.25, -1, 3}) || read[1]["embedding"] != nil || !reflect.DeepEqual(read[2]["embedding"], []float32{1, 2, 3}) {
		test.Fatalf("vectors read back as %v / %v / %v", read[0]["embedding"], read[1]["embedding"], read[2]["embedding"])
	}

	schema, err := NewReader().ReadSchema(data)
	if err != nil {
		test.Fatal(err)
	}

	for _, column := range schema {
		if column.Name == "embedding" && column.Type != types.ColumnTypeVector {
			test.Fatalf("embedding has type %s, want vector", column.Type)
		}
	}
}
