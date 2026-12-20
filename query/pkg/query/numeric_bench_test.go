package query

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

// BenchmarkPlanCasts measures the cast plan's cost on the query path (D3)
// over 8 blocks of 500,000 rows with an id column as DOUBLE, written with
// no statefs footer key (as every block before this release), and one new
// block with id as INT64:
//
//	cold    the first query after a restart: footers read, and the id column
//	        of the 8 old blocks scanned
//	warm    every later query: a stat per file, the rest from the cache
//	footer  cold, but the 8 DOUBLE blocks written by this release's writer:
//	        the answer is in each footer, no column is scanned
func BenchmarkPlanCasts(b *testing.B) {
	dir := b.TempDir()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		b.Fatal(err)
	}

	var files []string
	for i := 0; i < 8; i++ {
		file := filepath.Join(dir, fmt.Sprintf("old%d.parquet", i))
		stmt := fmt.Sprintf("COPY (SELECT (r * 1000)::DOUBLE AS id, 'event-' || r AS name FROM range(500000) t(r)) TO '%s' (FORMAT parquet)", file)
		if _, err := db.Exec(stmt); err != nil {
			b.Fatal(err)
		}

		files = append(files, file)
	}
	db.Close()

	data, err := parquet.NewWriter().WriteBlock([]types.Record{{"id": int64(1<<60 + 1), "name": "new"}})
	if err != nil {
		b.Fatal(err)
	}

	newFile := filepath.Join(dir, "new.parquet")
	if err := os.WriteFile(newFile, data, 0o644); err != nil {
		b.Fatal(err)
	}

	files = append(files, newFile)

	b.Run("cold", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			numericCache.Lock()
			clear(numericCache.schemas)
			clear(numericCache.answers)
			numericCache.Unlock()
			plan, err := planCasts(context.Background(), files, "")
			if err != nil || len(plan.files) != 8 {
				b.Fatalf("plan %v (%v)", plan.files, err)
			}
		}
	})

	var footerFiles []string
	for i := 0; i < 8; i++ {
		records := make([]types.Record, 500000)
		for r := range records {
			records[r] = types.Record{"id": float64(r * 1000), "name": fmt.Sprintf("event-%d", r)}
		}

		data, err := parquet.NewWriter().WriteBlock(records)
		if err != nil {
			b.Fatal(err)
		}

		file := filepath.Join(dir, fmt.Sprintf("footer%d.parquet", i))
		if err := os.WriteFile(file, data, 0o644); err != nil {
			b.Fatal(err)
		}

		footerFiles = append(footerFiles, file)
	}
	footerFiles = append(footerFiles, newFile)

	b.Run("footer", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			numericCache.Lock()
			clear(numericCache.schemas)
			clear(numericCache.answers)
			numericCache.Unlock()
			plan, err := planCasts(context.Background(), footerFiles, "")
			if err != nil || len(plan.files) != 8 {
				b.Fatalf("plan %v (%v)", plan.files, err)
			}
		}
	})

	b.Run("warm", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := planCasts(context.Background(), files, ""); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkTailKinds measures the FALLBACK tail read (a tail not written by
// SDKTail): 50,000 rows (the member's default segment size) of 8 fields.
// SDKTail records the kinds while it writes, so a query pays none of this.
func BenchmarkTailKinds(b *testing.B) {
	file := filepath.Join(b.TempDir(), "tail.jsonl")
	f, err := os.Create(file)
	if err != nil {
		b.Fatal(err)
	}

	for r := 0; r < 50000; r++ {
		fmt.Fprintf(f, `{"id":%d,"seq":%d,"ts":%d,"amount":%d.25,"user":"user-%d","event":"click","ok":true,"meta":"{\"page\":%d}"}`+"\n",
			1234567890123456789+r, r, 1785086675490691000+r, r%1000, r%97, r%13)
	}
	f.Close()

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := tailKinds(file); err != nil {
			b.Fatal(err)
		}
	}
}
