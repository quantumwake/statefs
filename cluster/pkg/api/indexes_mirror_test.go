package api_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/index"
)

// TestIndexDefinitionMirrorsPkgIndex is the guard on the one risk the
// mirror in cluster/pkg/cluster/indexes.go buys: the directory declares
// its own copy of pkg/index's declaration types so the directory binary
// does not link Pebble (measured: 58 packages, 11.3 MB -> 23.6 MB), and a
// copy can drift. It lives beside the validation mirror it protects
// (indexes.go), which is the other half of the same bargain.
//
// This is a TEST-only import of pkg/index — a test binary may link
// whatever it likes; cmd/statefs-node-cluster still links none of it
// (`go list -deps ./cmd/statefs-node-cluster | grep pebble` answers
// nothing, and that is the check to re-run if this import ever migrates
// into non-test code).
//
// It asserts field-for-field identity, not merely "decodes without
// error", because the declaration is compared BY ITS ENCODED BYTES on the
// member (pkg/index/maintainer.go's reconcileDefinitions): a field the
// directory drops on the floor is an index the member silently rebuilds,
// or never builds at all.
func TestIndexDefinitionMirrorsPkgIndex(t *testing.T) {
	assertSameShape(t, "Definition", reflect.TypeOf(index.Definition{}), reflect.TypeOf(cluster.IndexDefinition{}))
	assertSameShape(t, "State", reflect.TypeOf(index.State{}), reflect.TypeOf(cluster.IndexState{}))

	if index.MetricCosine != cluster.MetricCosine ||
		index.MetricDot != cluster.MetricDot ||
		index.MetricL2 != cluster.MetricL2 {
		t.Error("the vector metric constants have drifted from pkg/index's")
	}

	if index.StateReady != cluster.IndexStateReady {
		t.Errorf("ready state: pkg/index %q vs cluster %q", index.StateReady, cluster.IndexStateReady)
	}

	if index.StateBuilding != cluster.IndexStateBuilding {
		t.Errorf("building state: pkg/index %q vs cluster %q", index.StateBuilding, cluster.IndexStateBuilding)
	}

	// And the encodings agree byte for byte, sparse and full — omitempty
	// included, since that is what decides whether a vector-only field
	// rides on a hash index's declaration.
	for _, tc := range []struct {
		name     string
		original index.Definition
		mirror   cluster.IndexDefinition
	}{
		{"scalar", index.Definition{Name: "by_user", Type: "hash", Column: "user"},
			cluster.IndexDefinition{Name: "by_user", Type: "hash", Column: "user"}},
		{"vector", index.Definition{Name: "v", Type: "vector", Column: "embedding", Dimensions: 8, Metric: index.MetricCosine, Model: "m"},
			cluster.IndexDefinition{Name: "v", Type: "vector", Column: "embedding", Dimensions: 8, Metric: cluster.MetricCosine, Model: "m"}},
		{"rebuilt", index.Definition{Name: "by_user", Type: "hash", Column: "user", Generation: 3},
			cluster.IndexDefinition{Name: "by_user", Type: "hash", Column: "user", Generation: 3}},
	} {
		want, err := json.Marshal(tc.original)
		if err != nil {
			t.Fatalf("%s: marshal pkg/index definition: %v", tc.name, err)
		}

		got, err := json.Marshal(tc.mirror)
		if err != nil {
			t.Fatalf("%s: marshal mirror: %v", tc.name, err)
		}

		if string(got) != string(want) {
			t.Errorf("%s: mirror encodes %s, pkg/index encodes %s", tc.name, got, want)
		}
	}
}

// assertSameShape compares two structs field by field: order, name, type,
// and json tag.
func assertSameShape(t *testing.T, what string, original, mirror reflect.Type) {
	t.Helper()
	if original.NumField() != mirror.NumField() {
		t.Fatalf("%s: pkg/index has %d fields, the mirror has %d", what, original.NumField(), mirror.NumField())
	}

	for i := range original.NumField() {
		want, got := original.Field(i), mirror.Field(i)
		if want.Name == got.Name && want.Type == got.Type && want.Tag.Get("json") == got.Tag.Get("json") {
			continue
		}

		t.Errorf("%s field %d: pkg/index %s %s `json:%q`, mirror %s %s `json:%q`",
			what, i, want.Name, want.Type, want.Tag.Get("json"), got.Name, got.Type, got.Tag.Get("json"))
	}
}
