// export --sql: run read-only SQL on the tenant's query service and write
// its rows as one Parquet file. The service runs the SQL as it runs a
// query (the same checks), with no row cap and a far larger size cap than
// a query answer, and sends the file while DuckDB writes it. The file is
// written to <out>.partial and renamed to <out> only when it is complete.

package verbs

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
)

// sqlExportTimeout bounds one SQL export from the client's side.
const sqlExportTimeout = 30 * time.Minute

// progressEvery is how often export --sql reports on stderr.
const progressEvery = 2 * time.Second

// runSQLExport is export --sql.
func runSQLExport(cmd *cobra.Command, namespace, sqlText, out, queryURL string) error {
	if namespace == "" {
		return fmt.Errorf("--namespace is required with --sql")
	}

	if out == "" || out == "-" {
		return fmt.Errorf("--sql writes a Parquet file: give -o <file>.parquet")
	}

	ctx, cancel := context.WithTimeout(cmd.Context(), sqlExportTimeout)
	defer cancel()
	partial := out + ".partial"
	f, err := os.Create(partial)
	if err != nil {
		return err
	}

	report := newByteProgress(os.Stderr, progressEvery)
	defer report.stop()
	fmt.Fprintf(os.Stderr, "exporting %s to %s\n", namespace, out)
	res, err := ClientTimeout(0).Export(ctx, client.QueryRequest{Namespace: namespace, SQL: sqlText, QueryURL: queryURL}, f, report.update)
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}

	if err != nil {
		os.Remove(partial)
		return fmt.Errorf("export: %w", err)
	}

	if err := os.Rename(partial, out); err != nil {
		os.Remove(partial)
		return err
	}

	report.stop()
	rows := "rows not reported"
	if res.Rows >= 0 {
		rows = fmt.Sprintf("%d rows", res.Rows)
	}

	fmt.Fprintf(os.Stderr, "wrote %s: %s, %s\n", out, humanBytes(res.Bytes), rows)
	return nil
}

// byteProgress prints the bytes received so far, at most once per period,
// until it is stopped.
type byteProgress struct {
	w      io.Writer
	every  time.Duration
	mu     sync.Mutex
	last   time.Time
	start  time.Time
	n      int64
	closed bool
}

func newByteProgress(w io.Writer, every time.Duration) *byteProgress {
	now := time.Now()
	return &byteProgress{w: w, every: every, last: now, start: now}
}

// update records n bytes received and prints when a period has passed.
func (p *byteProgress) update(n int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n = n
	if p.closed || time.Since(p.last) < p.every {
		return
	}

	p.last = time.Now()
	fmt.Fprintf(p.w, "  %s received (%s)\n", humanBytes(n), time.Since(p.start).Round(time.Second))
}

// stop ends the reports.
func (p *byteProgress) stop() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
}

// humanBytes renders n as B, KiB, MiB or GiB.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}

	value, suffix := float64(n), []string{"KiB", "MiB", "GiB", "TiB"}
	i := -1
	for value >= unit && i < len(suffix)-1 {
		value /= unit
		i++
	}

	return fmt.Sprintf("%.1f %s", value, suffix[i])
}
