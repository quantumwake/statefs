// Package profile computes column statistics and data samples for a namespace.
// Profiles are computed during compaction (when data is already in memory) and
// cached in the manifest for fast retrieval via the API.
package profile

import (
	"fmt"
	"math"
	"sort"

	"github.com/quantumwake/statefs/pkg/types"
)

// MaxTopValues is the number of most-frequent values to keep per column.
const MaxTopValues = 10

// MaxSampleRows is the number of evenly-spaced sample rows to include in a profile.
const MaxSampleRows = 20

// Computer computes a NamespaceProfile from a set of records and their schema.
type Computer struct{}

// NewComputer creates a new profile Computer.
func NewComputer() *Computer {
	return &Computer{}
}

// Compute builds a NamespaceProfile from the given records and column schema.
// It performs a single pass over the records, collecting per-column statistics.
// The returned profile has Namespace and UpdatedAt left zero-valued for the caller to fill.
func (c *Computer) Compute(records []types.Record, columns []types.ColumnInfo) *types.NamespaceProfile {
	if len(records) == 0 {
		return &types.NamespaceProfile{
			Columns:    []types.ColumnStats{},
			SampleRows: []types.Record{},
		}
	}

	// Build accumulators for each column.
	accumulators := make(map[string]*columnAccumulator, len(columns))
	for _, col := range columns {
		accumulators[col.Name] = newColumnAccumulator(col)
	}

	// Single pass: feed each record's values into the accumulators.
	for _, rec := range records {
		for _, col := range columns {
			val := rec[col.Name] // nil if missing
			accumulators[col.Name].add(val)
		}
	}

	// Collect results.
	stats := make([]types.ColumnStats, 0, len(columns))
	for _, col := range columns {
		stats = append(stats, accumulators[col.Name].stats())
	}

	sample := sampleRows(records, MaxSampleRows)

	return &types.NamespaceProfile{
		Columns:    stats,
		SampleRows: sample,
		TotalRows:  int64(len(records)),
	}
}

// sampleRows picks up to n evenly-spaced rows from the slice.
func sampleRows(records []types.Record, n int) []types.Record {
	total := len(records)
	if total <= n {
		cp := make([]types.Record, total)
		copy(cp, records)
		return cp
	}

	sample := make([]types.Record, 0, n)
	step := float64(total-1) / float64(n-1)
	for i := 0; i < n; i++ {
		idx := int(math.Round(float64(i) * step))
		sample = append(sample, records[idx])
	}
	return sample
}

// columnAccumulator collects statistics for a single column during a single pass.
type columnAccumulator struct {
	info types.ColumnInfo

	rowCount  int64
	nullCount int64
	distinct  map[string]struct{} // tracks distinct string representations

	// String stats.
	totalLength int64
	minLength   int
	maxLength   int

	// Numeric stats.
	numericSum   float64
	numericMin   float64
	numericMax   float64
	numericCount int64

	// Frequency tracking for top values.
	freq map[string]int
}

// newColumnAccumulator initializes an accumulator with min trackers at their
// identity values so the first observation always replaces them.
func newColumnAccumulator(col types.ColumnInfo) *columnAccumulator {
	return &columnAccumulator{
		info:       col,
		distinct:   make(map[string]struct{}),
		freq:       make(map[string]int),
		minLength:  math.MaxInt,
		numericMin: math.MaxFloat64,
		numericMax: -math.MaxFloat64,
	}
}

// add processes a single value for this column.
func (a *columnAccumulator) add(val any) {
	a.rowCount++

	if val == nil {
		a.nullCount++
		return
	}

	str := fmt.Sprintf("%v", val)
	a.distinct[str] = struct{}{}
	a.freq[str]++

	switch a.info.Type {
	case types.ColumnTypeString:
		l := len(str)
		a.totalLength += int64(l)
		if l < a.minLength {
			a.minLength = l
		}
		if l > a.maxLength {
			a.maxLength = l
		}

	case types.ColumnTypeInt64, types.ColumnTypeFloat64:
		n := toFloat64(val)
		a.numericSum += n
		a.numericCount++
		if n < a.numericMin {
			a.numericMin = n
		}
		if n > a.numericMax {
			a.numericMax = n
		}
	}
}

// stats produces the final ColumnStats from the accumulated data.
func (a *columnAccumulator) stats() types.ColumnStats {
	cs := types.ColumnStats{
		Name:          a.info.Name,
		Type:          a.info.Type,
		RowCount:      a.rowCount,
		NullCount:     a.nullCount,
		DistinctCount: int64(len(a.distinct)),
	}

	nonNull := a.rowCount - a.nullCount

	switch a.info.Type {
	case types.ColumnTypeString:
		if nonNull > 0 {
			cs.MinLength = a.minLength
			cs.MaxLength = a.maxLength
			cs.AvgLength = float64(a.totalLength) / float64(nonNull)
		}
		cs.TopValues = topN(a.freq, MaxTopValues)

	case types.ColumnTypeInt64, types.ColumnTypeFloat64:
		if a.numericCount > 0 {
			cs.Min = a.numericMin
			cs.Max = a.numericMax
			cs.Avg = a.numericSum / float64(a.numericCount)
		}
	}

	return cs
}

// toFloat64 converts a numeric value to float64 for stats computation.
func toFloat64(val any) float64 {
	switch v := val.(type) {
	case int64:
		return float64(v)
	case int:
		return float64(v)
	case float64:
		return v
	case float32:
		return float64(v)
	default:
		return 0
	}
}

// topN returns the n most frequent values, sorted by frequency descending.
func topN(freq map[string]int, n int) []string {
	if len(freq) == 0 {
		return nil
	}

	type entry struct {
		val   string
		count int
	}
	entries := make([]entry, 0, len(freq))
	for v, c := range freq {
		entries = append(entries, entry{v, c})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].count != entries[j].count {
			return entries[i].count > entries[j].count
		}
		return entries[i].val < entries[j].val
	})

	if len(entries) > n {
		entries = entries[:n]
	}
	result := make([]string, len(entries))
	for i, e := range entries {
		result[i] = e.val
	}
	return result
}
