package parquet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	goparquet "github.com/parquet-go/parquet-go"
	"github.com/quantumwake/statefs/pkg/types"
)

// Merging blocks (compaction, the query service) meets the column rule
// (columns.go) across blocks: one column can be int64 in one block, float64
// in another, a string in a third. UnionSchema gives the merged column one
// type by the same table as a block, and asks a ColumnProbe the questions
// only a block's values can answer.
//
// Before statefs kept JSON integers exact, every JSON number reached the
// engine as a float64, so a block sealed then holds an integer column as
// DOUBLE. A block sealed after holds the same column as INT64. When every
// DOUBLE value is whole the merged column is int64 (BIGINT), so numeric SQL
// keeps working and the new integers stay exact.

// ColumnProbe answers what a merge needs to know about one column of one
// source block, by the block's index in the schemas given to UnionSchema.
type ColumnProbe interface {
	// AllNull reports whether the column holds no value in the block. A
	// block types a column that holds only nulls as a string column.
	AllNull(ctx context.Context, block int, column string) (bool, error)
	// FloatsWhole reports whether every value of the block's float64
	// column is a whole number inside the int64 range (IntegralFloat).
	FloatsWhole(ctx context.Context, block int, column string) (bool, error)
	// IntsNarrow reports whether every value of the block's int64 column
	// has an exact float64 (fitsFloat).
	IntsNarrow(ctx context.Context, block int, column string) (bool, error)
}

// UnionSchema merges the column lists of several blocks into one sorted,
// nullable schema, by the column rule (columns.go) across blocks:
//
//   - A string column that holds only nulls in a block does not count
//     (probe.AllNull): a block types an all-null column as a string.
//   - One type across the blocks: that type.
//   - int64 and float64: int64 when every float64 block's values are
//     whole numbers inside the int64 range (probe.FloatsWhole), else
//     float64. A float64 merge of an int64 block whose integers have no
//     exact float64 (probe.IntsNarrow false) rounds them; the Report names
//     the column (Rounded).
//   - A string block (not all null) beside any other type: string; the
//     other blocks' values are written as their JSON text (Report.Mixed).
//   - Any other mix, or a JSON column in any block with no string block:
//     JSON (Report.Mixed, when no source block held it as JSON already).
//
// The probe is asked only about a column whose blocks disagree.
func UnionSchema(ctx context.Context, probe ColumnProbe, schemas ...[]types.ColumnInfo) ([]types.ColumnInfo, Report, error) {
	byName := map[string][]typedIn{}
	for block, columns := range schemas {
		for _, column := range columns {
			byName[column.Name] = append(byName[column.Name], typedIn{block, column.Type})
		}
	}

	var report Report
	merged := make([]types.ColumnInfo, 0, len(byName))
	for name, sources := range byName {
		columnType, rounded, err := unionType(ctx, probe, name, sources)
		if err != nil {
			return nil, Report{}, fmt.Errorf("column %q: %w", name, err)
		}

		merged = append(merged, types.ColumnInfo{Name: name, Type: columnType, Nullable: true})
		if rounded {
			report.Rounded = append(report.Rounded, name)
		}
		if newlyMixed(columnType, sources) {
			report.Mixed = append(report.Mixed, name)
		}
	}

	sort.Slice(merged, func(i, j int) bool { return merged[i].Name < merged[j].Name })
	sort.Strings(report.Mixed)
	sort.Strings(report.Rounded)
	return merged, report, nil
}

// newlyMixed reports whether the merge made the column hold a mix of kinds
// that no source block held: a JSON column where no block was JSON, or a
// string column that takes a block of another type (the merge types a
// column as a string only when a block holds a string that is not null).
func newlyMixed(columnType types.ColumnType, sources []typedIn) bool {
	switch columnType {
	case types.ColumnTypeJSON:
		for _, source := range sources {
			if source.columnType == types.ColumnTypeJSON {
				return false
			}
		}
		return true
	case types.ColumnTypeString:
		for _, source := range sources {
			if source.columnType != types.ColumnTypeString {
				return true
			}
		}
	}

	return false
}

// typedIn is one block's type for a column.
type typedIn struct {
	block      int
	columnType types.ColumnType
}

// unionType answers the merged type of one column (see UnionSchema), and
// whether that type rounds a value.
func unionType(ctx context.Context, probe ColumnProbe, name string, sources []typedIn) (types.ColumnType, bool, error) {
	if agree(sources) {
		return sources[0].columnType, false, nil
	}

	present, err := withoutNullStrings(ctx, probe, name, sources)
	if err != nil {
		return "", false, err
	}

	kinds := map[types.ColumnType][]int{}
	for _, source := range present {
		kinds[source.columnType] = append(kinds[source.columnType], source.block)
	}

	switch {
	case len(kinds) == 0:
		return types.ColumnTypeString, false, nil
	case len(kinds) == 1:
		return present[0].columnType, false, nil
	case len(kinds[types.ColumnTypeString]) > 0:
		// Any string: a string column; every other block's values are
		// written as their JSON text (the column rule).
		return types.ColumnTypeString, false, nil
	case len(kinds) == 2 && len(kinds[types.ColumnTypeInt64]) > 0 && len(kinds[types.ColumnTypeFloat64]) > 0:
		return numericUnion(ctx, probe, name, kinds[types.ColumnTypeFloat64], kinds[types.ColumnTypeInt64])
	default:
		return types.ColumnTypeJSON, false, nil
	}
}

// agree reports whether every source has the same type.
func agree(sources []typedIn) bool {
	for _, source := range sources[1:] {
		if source.columnType != sources[0].columnType {
			return false
		}
	}

	return true
}

// withoutNullStrings drops the string sources that hold only nulls.
func withoutNullStrings(ctx context.Context, probe ColumnProbe, name string, sources []typedIn) ([]typedIn, error) {
	present := make([]typedIn, 0, len(sources))
	for _, source := range sources {
		if source.columnType == types.ColumnTypeString {
			empty, err := probe.AllNull(ctx, source.block, name)
			if err != nil {
				return nil, err
			}

			if empty {
				continue
			}
		}

		present = append(present, source)
	}

	return present, nil
}

// numericUnion is unionType for int64 blocks and float64 blocks: int64
// when every float64 block is whole, else float64, which rounds unless
// every int64 block is narrow.
func numericUnion(ctx context.Context, probe ColumnProbe, name string, floatBlocks, intBlocks []int) (types.ColumnType, bool, error) {
	whole, err := every(ctx, floatBlocks, name, probe.FloatsWhole)
	if err != nil || whole {
		return types.ColumnTypeInt64, false, err
	}

	narrow, err := every(ctx, intBlocks, name, probe.IntsNarrow)
	if err != nil {
		return "", false, err
	}

	return types.ColumnTypeFloat64, !narrow, nil
}

// every reports whether ask answers true for every block.
func every(ctx context.Context, blocks []int, name string, ask func(context.Context, int, string) (bool, error)) (bool, error) {
	for _, block := range blocks {
		yes, err := ask(ctx, block, name)
		if err != nil || !yes {
			return false, err
		}
	}

	return true, nil
}

// FileProbe is a ColumnProbe over parquet files, one per block.
type FileProbe []FileSource

// FileSource is one parquet file: its bytes and its size.
type FileSource struct {
	ReaderAt io.ReaderAt
	Size     int64
}

func (p FileProbe) AllNull(ctx context.Context, block int, column string) (bool, error) {
	return ColumnAllNull(ctx, p[block].ReaderAt, p[block].Size, column)
}

func (p FileProbe) FloatsWhole(ctx context.Context, block int, column string) (bool, error) {
	return FloatColumnIntegral(ctx, p[block].ReaderAt, p[block].Size, column)
}

func (p FileProbe) IntsNarrow(ctx context.Context, block int, column string) (bool, error) {
	return IntColumnNarrow(ctx, p[block].ReaderAt, p[block].Size, column)
}

// NumericConflicts answers, sorted, the columns that are int64 in at least
// one schema and float64 in at least one other. Names are compared as
// given; a caller that unions names without regard to case (DuckDB) folds
// them first.
func NumericConflicts(schemas ...[]types.ColumnInfo) []string {
	ints := make(map[string]bool)
	floats := make(map[string]bool)
	for _, columns := range schemas {
		for _, column := range columns {
			switch column.Type {
			case types.ColumnTypeInt64:
				ints[column.Name] = true
			case types.ColumnTypeFloat64:
				floats[column.Name] = true
			}
		}
	}

	var conflicts []string
	for name := range ints {
		if floats[name] {
			conflicts = append(conflicts, name)
		}
	}

	sort.Strings(conflicts)
	return conflicts
}

// FloatColumnIntegral reports whether every non-null value of the float64
// column named column, in the parquet file behind source, is a safe whole
// number inside the int64 range (IntegralFloat). A file whose footer carries
// NumberColumnsKey is answered from it, with no scan. An older file is
// scanned: that one column's pages, and no other column, stopping at the
// first value that is not whole or when ctx ends. A file without the column
// answers true. A column that is not a DOUBLE leaf is an error.
func FloatColumnIntegral(ctx context.Context, source io.ReaderAt, size int64, column string) (bool, error) {
	return scanNumbers(ctx, source, size, column, goparquet.Double, func(n numberColumns) []string { return n.Whole },
		func(value goparquet.Value) bool { return IntegralFloat(value.Double()) })
}

// IntColumnNarrow reports whether every non-null value of the int64 column
// named column has an exact float64 (fitsFloat). It is
// FloatColumnIntegral's twin for an INT64 leaf.
func IntColumnNarrow(ctx context.Context, source io.ReaderAt, size int64, column string) (bool, error) {
	return scanNumbers(ctx, source, size, column, goparquet.Int64, func(n numberColumns) []string { return n.Narrow },
		func(value goparquet.Value) bool { return fitsFloat(value.Int64()) })
}

// ColumnAllNull reports whether the column holds no value in the file. It
// stops at the first value it finds. A file without the column answers
// true.
func ColumnAllNull(ctx context.Context, source io.ReaderAt, size int64, column string) (bool, error) {
	file, leaf, found, err := openLeaf(source, size, column)
	if err != nil || !found {
		return true, err
	}

	return scanColumn(ctx, file, leaf.ColumnIndex, func(goparquet.Value) bool { return false })
}

// scanNumbers is FloatColumnIntegral and IntColumnNarrow: the footer's
// answer when it has one, else a scan with holds over every value.
func scanNumbers(
	ctx context.Context,
	source io.ReaderAt,
	size int64,
	column string,
	kind goparquet.Kind,
	listed func(numberColumns) []string,
	holds func(goparquet.Value) bool,
) (bool, error) {
	file, leaf, found, err := openLeaf(source, size, column)
	if err != nil || !found {
		return true, err
	}

	if leaf.Node.Type().Kind() != kind {
		return false, fmt.Errorf("column %q is %s, not %s", column, leaf.Node.Type(), kind)
	}

	if encoded, ok := file.Lookup(NumberColumnsKey); ok {
		var answer numberColumns
		if err := json.Unmarshal([]byte(encoded), &answer); err == nil {
			for _, name := range listed(answer) {
				if name == column {
					return true, nil
				}
			}

			return false, nil
		}
	}

	return scanColumn(ctx, file, leaf.ColumnIndex, holds)
}

// openLeaf opens source and finds column's leaf.
func openLeaf(source io.ReaderAt, size int64, column string) (*goparquet.File, goparquet.LeafColumn, bool, error) {
	file, err := goparquet.OpenFile(source, size)
	if err != nil {
		return nil, goparquet.LeafColumn{}, false, fmt.Errorf("open parquet: %w", err)
	}

	leaf, ok := file.Schema().Lookup(column)
	return file, leaf, ok, nil
}

// scanColumn reports whether holds answers true for every non-null value
// of column index in file. It stops at the first false, and when ctx ends.
func scanColumn(ctx context.Context, file *goparquet.File, index int, holds func(goparquet.Value) bool) (bool, error) {
	values := make([]goparquet.Value, 1024)
	for _, rowGroup := range file.RowGroups() {
		ok, err := scanChunk(ctx, rowGroup.ColumnChunks()[index], values, holds)
		if err != nil || !ok {
			return false, err
		}
	}

	return true, nil
}

// scanChunk is scanColumn for one column chunk; values is the read buffer.
func scanChunk(ctx context.Context, chunk goparquet.ColumnChunk, values []goparquet.Value, holds func(goparquet.Value) bool) (bool, error) {
	pages := chunk.Pages()
	defer pages.Close()

	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}

		page, err := pages.ReadPage()
		if errors.Is(err, io.EOF) {
			return true, nil
		}

		if err != nil {
			return false, fmt.Errorf("read page: %w", err)
		}

		ok, err := scanPage(page, values, holds)
		goparquet.Release(page)
		if err != nil || !ok {
			return false, err
		}
	}
}

// scanPage is scanColumn for one page.
func scanPage(page goparquet.Page, values []goparquet.Value, holds func(goparquet.Value) bool) (bool, error) {
	reader := page.Values()
	for {
		n, err := reader.ReadValues(values)
		for _, value := range values[:n] {
			if value.IsNull() {
				continue
			}

			if !holds(value) {
				return false, nil
			}
		}

		if errors.Is(err, io.EOF) {
			return true, nil
		}

		if err != nil {
			return false, fmt.Errorf("read values: %w", err)
		}
	}
}

// FoldName answers the name DuckDB unions a column under: its lower case,
// ASCII letters only. DuckDB folds identifiers with an ASCII lower-case, so
// "É" and "é" are two columns to it, and to this function.
func FoldName(name string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}, name)
}
