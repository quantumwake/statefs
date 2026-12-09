package profile

import (
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

func TestComputeMixedTypes(t *testing.T) {
	c := NewComputer()

	columns := []types.ColumnInfo{
		{Name: "name", Type: types.ColumnTypeString},
		{Name: "age", Type: types.ColumnTypeInt64},
		{Name: "score", Type: types.ColumnTypeFloat64},
		{Name: "active", Type: types.ColumnTypeBool},
	}

	records := []types.Record{
		{"name": "alice", "age": int64(30), "score": 95.5, "active": true},
		{"name": "bob", "age": int64(25), "score": 80.0, "active": false},
		{"name": "alice", "age": int64(35), "score": 90.0, "active": true},
	}

	profile := c.Compute(records, columns)

	if profile.TotalRows != 3 {
		t.Errorf("expected TotalRows=3, got %d", profile.TotalRows)
	}
	if len(profile.Columns) != 4 {
		t.Fatalf("expected 4 columns, got %d", len(profile.Columns))
	}

	// Check name column (string stats).
	nameCol := profile.Columns[0]
	if nameCol.DistinctCount != 2 {
		t.Errorf("name: expected 2 distinct, got %d", nameCol.DistinctCount)
	}
	if nameCol.MinLength != 3 || nameCol.MaxLength != 5 {
		t.Errorf("name: expected lengths 3-5, got %d-%d", nameCol.MinLength, nameCol.MaxLength)
	}

	// Check age column (numeric stats).
	ageCol := profile.Columns[1]
	if ageCol.Min != 25 || ageCol.Max != 35 {
		t.Errorf("age: expected min=25 max=35, got min=%v max=%v", ageCol.Min, ageCol.Max)
	}
	if ageCol.Avg != 30 {
		t.Errorf("age: expected avg=30, got %v", ageCol.Avg)
	}
}

func TestComputeWithNulls(t *testing.T) {
	c := NewComputer()

	columns := []types.ColumnInfo{
		{Name: "value", Type: types.ColumnTypeString},
	}

	records := []types.Record{
		{"value": "hello"},
		{"value": nil},
		{}, // missing key = nil
	}

	profile := c.Compute(records, columns)
	col := profile.Columns[0]

	if col.NullCount != 2 {
		t.Errorf("expected 2 nulls, got %d", col.NullCount)
	}
	if col.DistinctCount != 1 {
		t.Errorf("expected 1 distinct, got %d", col.DistinctCount)
	}
}

func TestComputeEmpty(t *testing.T) {
	c := NewComputer()

	profile := c.Compute(nil, nil)

	if len(profile.Columns) != 0 {
		t.Errorf("expected 0 columns, got %d", len(profile.Columns))
	}
	if len(profile.SampleRows) != 0 {
		t.Errorf("expected 0 sample rows, got %d", len(profile.SampleRows))
	}
}

func TestSampleRowCount(t *testing.T) {
	c := NewComputer()

	columns := []types.ColumnInfo{
		{Name: "id", Type: types.ColumnTypeInt64},
	}

	// Generate 100 records.
	records := make([]types.Record, 100)
	for i := range records {
		records[i] = types.Record{"id": int64(i)}
	}

	profile := c.Compute(records, columns)

	if len(profile.SampleRows) != MaxSampleRows {
		t.Errorf("expected %d sample rows, got %d", MaxSampleRows, len(profile.SampleRows))
	}

	// First and last sample rows should be first and last records.
	if profile.SampleRows[0]["id"] != int64(0) {
		t.Errorf("first sample should be record 0, got %v", profile.SampleRows[0]["id"])
	}
	if profile.SampleRows[MaxSampleRows-1]["id"] != int64(99) {
		t.Errorf("last sample should be record 99, got %v", profile.SampleRows[MaxSampleRows-1]["id"])
	}
}

func TestSampleRowsSmallDataset(t *testing.T) {
	c := NewComputer()

	columns := []types.ColumnInfo{
		{Name: "id", Type: types.ColumnTypeInt64},
	}

	records := []types.Record{
		{"id": int64(1)},
		{"id": int64(2)},
	}

	profile := c.Compute(records, columns)

	// When records < MaxSampleRows, return all records.
	if len(profile.SampleRows) != 2 {
		t.Errorf("expected 2 sample rows, got %d", len(profile.SampleRows))
	}
}
