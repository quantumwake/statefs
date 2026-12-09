package query

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

// TestDuckDBFiltersStatefsWrittenBlocksCorrectly pins what RFC-0022 D-M11
// depends on and nothing else tested: that DuckDB — the reader this service
// hands block files to — answers string predicates CORRECTLY over a block
// written by statefs' own writer.
//
// Since D-M11 the writer skips page bounds on BYTE_ARRAY columns, and the
// library still emits a ColumnIndex whose bounds for those pages are empty.
// DuckDB v1.4.4 does not prune on the page index, so results are right. A
// reader that did would compare a predicate against empty bounds and could
// drop every row. This test is the tripwire for a DuckDB upgrade that
// starts doing so: it must fail here, in CI, not in a customer's query.
//
// The block is many data pages (40 KiB values, several to a 256 KiB page)
// across several row groups, the shape where a page index would matter.
func TestDuckDBFiltersStatefsWrittenBlocksCorrectly(t *testing.T) {
	const rows = 400
	pad := strings.Repeat("x", 40<<10)

	records := make([]types.Record, 0, rows)
	for i := 0; i < rows; i++ {
		records = append(records, types.Record{
			"n": float64(i),
			"s": fmt.Sprintf("val-%04d-%s", i, pad),
		})
	}

	file := filepath.Join(t.TempDir(), "statefs-written.parquet")
	out, err := os.Create(file)
	if err != nil {
		t.Fatal(err)
	}

	sw, err := parquet.NewStreamingWriter(out, parquet.DiscoverColumns(records), 0, parquet.WithMaxRowGroupBytes(4<<20))
	if err != nil {
		t.Fatal(err)
	}

	if err := sw.WriteRecords(records); err != nil {
		t.Fatal(err)
	}

	if err := sw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := out.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var groups int
	if err := db.QueryRow(fmt.Sprintf(
		`SELECT count(DISTINCT row_group_id) FROM parquet_metadata('%s')`, file)).Scan(&groups); err != nil {
		t.Fatal(err)
	}

	if groups < 2 {
		t.Fatalf("block has %d row group(s); the test needs several for a page index to matter", groups)
	}

	cases := []struct {
		name  string
		where string
		want  int
	}{
		{"all rows", "true", rows},
		{"string equality on a full value", fmt.Sprintf("s = 'val-0357-%s'", pad), 1},
		{"string prefix", "s LIKE 'val-0357-%'", 1},
		{"string range above", "s > 'val-0300'", 100}, // val-0300-… sorts after the bare prefix
		{"string range below", "s < 'val-0010'", 10},
		{"numeric equality", "n = 357", 1},
		{"numeric range", "n >= 300", 100},
		{"string and numeric together", "s LIKE 'val-03%' AND n < 350", 50},
	}

	for _, c := range cases {
		var got int
		query := fmt.Sprintf(`SELECT count(*) FROM read_parquet('%s') WHERE %s`, file, c.where)
		if err := db.QueryRow(query).Scan(&got); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}

		if got != c.want {
			t.Errorf("%s: DuckDB returned %d rows, want %d — a reader pruning on the block's empty page bounds would do this", c.name, got, c.want)
		}
	}
}
