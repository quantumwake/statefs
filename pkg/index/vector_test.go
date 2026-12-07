package index

import (
	"math"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// Every shape a vector can arrive in canonicalises to the same []float32,
// and a []float32 is kept as it is rather than copied.
func TestCanonicaliseVectorAgreesAcrossShapes(test *testing.T) {
	shapes := map[string]any{
		"http":        []any{3.0, 4.0},
		"sdk 64":      []float64{3, 4},
		"sdk 32":      []float32{3, 4},
		"legacy text": "[3,4]",
	}

	for name, shape := range shapes {
		record := types.Record{"embedding": shape}
		present, err := canonicaliseVector(record, "embedding", 2)
		if err != nil || !present {
			test.Fatalf("%s: present %v, err %v", name, present, err)
		}

		if !reflect.DeepEqual(record["embedding"], []float32{3, 4}) {
			test.Fatalf("%s canonicalised to %v", name, record["embedding"])
		}
	}

	original := []float32{1, 2}
	record := types.Record{"embedding": original}
	if _, err := canonicaliseVector(record, "embedding", 2); err != nil {
		test.Fatal(err)
	}

	if &record["embedding"].([]float32)[0] != &original[0] {
		test.Fatal("a []float32 was copied instead of kept")
	}
}

// What is refused, what is skipped.
func TestCanonicaliseVectorRefusalsAndSkips(test *testing.T) {
	refused := map[string]any{
		"wrong length": []any{1.0},
		"not numbers":  []any{"a", "b"},
		"bad json":     "[1,",
		"nan":          []float32{1, float32(math.NaN())},
	}
	for name, shape := range refused {
		if _, err := canonicaliseVector(types.Record{"embedding": shape}, "embedding", 2); err == nil {
			test.Fatalf("%s was accepted", name)
		}
	}

	skipped := map[string]any{"a string": "hello", "an object": map[string]any{}, "a number": 4.0}
	for name, shape := range skipped {
		record := types.Record{"embedding": shape}
		present, err := canonicaliseVector(record, "embedding", 2)
		if err != nil || present {
			test.Fatalf("%s: present %v, err %v; want skipped", name, present, err)
		}
	}

	if present, err := canonicaliseVector(types.Record{}, "embedding", 2); err != nil || present {
		test.Fatal("a missing column was not skipped")
	}
}
