package parquet

import (
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

func TestWriteAndReadRoundTrip(t *testing.T) {
	w := NewWriter()
	r := NewReader()

	records := []types.Record{
		{"name": "alice", "age": int64(30), "active": true},
		{"name": "bob", "age": int64(25), "active": false},
		{"name": "carol", "score": 95.5},
	}

	data, err := w.WriteBlock(records)
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := r.ReadBlock(data, 0, 10)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3 records, got %d", len(got))
	}

	if got[0]["name"] != "alice" {
		t.Errorf("expected 'alice', got '%v'", got[0]["name"])
	}
	if got[0]["age"] != int64(30) {
		t.Errorf("expected 30, got '%v'", got[0]["age"])
	}
	if got[1]["active"] != false {
		t.Errorf("expected false, got '%v'", got[1]["active"])
	}
	if got[2]["score"] != 95.5 {
		t.Errorf("expected 95.5, got '%v'", got[2]["score"])
	}
}

func TestReadWithOffsetAndLimit(t *testing.T) {
	w := NewWriter()
	r := NewReader()

	records := []types.Record{
		{"id": "1"}, {"id": "2"}, {"id": "3"}, {"id": "4"}, {"id": "5"},
	}

	data, err := w.WriteBlock(records)
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	// Read middle slice.
	got, err := r.ReadBlock(data, 1, 3)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3, got %d", len(got))
	}
	if got[0]["id"] != "2" || got[2]["id"] != "4" {
		t.Errorf("wrong records: %v", got)
	}
}

func TestReadSchema(t *testing.T) {
	w := NewWriter()
	r := NewReader()

	records := []types.Record{
		{"name": "alice", "age": int64(30), "score": 95.5, "active": true},
	}

	data, err := w.WriteBlock(records)
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	cols, err := r.ReadSchema(data)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}

	if len(cols) != 4 {
		t.Fatalf("expected 4 columns, got %d", len(cols))
	}

	// Columns should be sorted alphabetically.
	expected := []struct {
		name string
		typ  types.ColumnType
	}{
		{"active", types.ColumnTypeBool},
		{"age", types.ColumnTypeInt64},
		{"name", types.ColumnTypeString},
		{"score", types.ColumnTypeFloat64},
	}
	for i, exp := range expected {
		if cols[i].Name != exp.name || cols[i].Type != exp.typ {
			t.Errorf("column %d: expected %s/%s, got %s/%s",
				i, exp.name, exp.typ, cols[i].Name, cols[i].Type)
		}
	}
}

func TestSparseColumns(t *testing.T) {
	w := NewWriter()
	r := NewReader()

	// Different records have different columns.
	records := []types.Record{
		{"name": "alice", "age": int64(30)},
		{"name": "bob", "email": "bob@test.com"},
		{"age": int64(40), "email": "carol@test.com"},
	}

	data, err := w.WriteBlock(records)
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	got, err := r.ReadBlock(data, 0, 10)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("expected 3, got %d", len(got))
	}

	// alice has name and age, no email.
	if got[0]["name"] != "alice" {
		t.Error("alice: wrong name")
	}
	if _, exists := got[0]["email"]; exists {
		t.Error("alice: should not have email")
	}

	// bob has name and email, no age.
	if got[1]["name"] != "bob" {
		t.Error("bob: wrong name")
	}
	if got[1]["email"] != "bob@test.com" {
		t.Error("bob: wrong email")
	}
	if _, exists := got[1]["age"]; exists {
		t.Error("bob: should not have age")
	}
}
