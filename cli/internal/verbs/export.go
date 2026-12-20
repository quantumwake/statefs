// The export verb: stream a namespace range out of the cluster into a
// CSV or single Parquet file. Rows flow page by page through the client
// SDK's Scan — constant memory at any namespace size. The output schema
// (CSV header / Parquet columns) is derived from the FIRST page; later
// rows with extra keys have those keys dropped, missing keys are empty —
// the honest trade for streaming over schemaless records.
package verbs

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

func NewExportCmd() *cobra.Command {
	var (
		namespace string
		start     int64
		end       int64
		page      int64
		format    string
		out       string
		all       bool
		pairs     []string
		sqlText   string
		queryURL  string
	)

	cmd := &cobra.Command{
		Use:   "export",
		Short: "Stream a namespace range to a CSV or Parquet file, or the rows of SQL (--sql) to Parquet",
		RunE: func(cmd *cobra.Command, _ []string) error {
			// SQL mode: the query service runs the SQL and sends Parquet
			// (export_sql.go).
			if sqlText != "" {
				return runSQLExport(cmd, namespace, sqlText, out, queryURL)
			}

			// BULK mode: every namespace matching the scope filter (or all
			// of them) — one file per namespace under -o (a directory).
			// Listing/export controls against signed caller claims are the
			// P12 seam (directory-side ScopeAuthorizer); the CLI just asks.
			if all || len(pairs) > 0 {
				if namespace != "" {
					return fmt.Errorf("--namespace and bulk flags (--all / -s) are mutually exclusive")
				}

				return runBulkExport(cmd, pairs, format, out, start, end, page)
			}

			if namespace == "" {
				return fmt.Errorf("--namespace is required (or --all / -s scope filters)")
			}

			// Infer the format from the output name when not forced.
			if format == "" {
				format = "csv"
				if len(out) > 8 && out[len(out)-8:] == ".parquet" {
					format = "parquet"
				}
			}

			if format != "csv" && format != "parquet" {
				return fmt.Errorf("--format must be csv or parquet (got %q)", format)
			}

			// Destination: a file, or stdout for "-".
			var w io.Writer = os.Stdout
			if out != "" && out != "-" {
				f, err := os.Create(out)
				if err != nil {
					return err
				}

				defer f.Close()
				w = f
			}

			// The transport: ingress-aware when configured (kind).
			c := ClientTimeout(60 * time.Second)

			// Where to read: an explicit member, or the routed leader.
			ctx := cmd.Context()
			memberURL := Conn.Member
			if memberURL == "" {
				t, err := c.Route(ctx, namespace)
				if err != nil {
					return fmt.Errorf("route %s: %w", namespace, err)
				}

				memberURL = t.ReadURL()
				fmt.Fprintf(os.Stderr, "reading %s from %s (group %s)\n", namespace, memberURL, t.NodeID)
			}

			return runExport(ctx, c, memberURL, namespace, client.ScanOptions{Start: start, End: end, Page: page}, format, w, out != "" && out != "-")
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "namespace to export (required)")
	cmd.Flags().Int64Var(&start, "start", 0, "first row (absolute position)")
	cmd.Flags().Int64Var(&end, "end", 0, "one past the last row (0 = head at scan start)")
	cmd.Flags().Int64Var(&page, "page", 4096, "rows per request")
	cmd.Flags().StringVarP(&format, "format", "f", "", "csv | parquet (default: from --out extension, else csv)")
	cmd.Flags().StringVarP(&out, "out", "o", "-", "output file (bulk mode: output DIRECTORY)")
	cmd.Flags().BoolVar(&all, "all", false, "bulk: export EVERY namespace")
	cmd.Flags().StringArrayVarP(&pairs, "scope", "s", nil, "bulk: export namespaces whose scope contains key=value (repeatable)")
	cmd.Flags().StringVar(&sqlText, "sql", "", "export the rows of this read-only SQL over `rows` as Parquet, run on the query service (needs -o <file>.parquet)")
	cmd.Flags().StringVar(&queryURL, "query-url", "", "with --sql: the query service URL (default: asked of the directory)")
	return cmd
}

// runBulkExport streams every matching namespace to <out>/<ns>.<format>.
func runBulkExport(cmd *cobra.Command, pairs []string, format, out string, start, end, page int64) error {
	scope, err := parseScope(pairs)
	if err != nil {
		return err
	}

	if format == "" {
		format = "csv"
	}

	if out == "" || out == "-" {
		return fmt.Errorf("bulk export needs -o <directory>")
	}

	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}

	c := Client()
	ctx := cmd.Context()
	metas, err := c.FindNamespaces(ctx, scope, 10000)
	if err != nil {
		return err
	}

	if len(metas) == 0 {
		return fmt.Errorf("no namespaces match")
	}

	for _, m := range metas {
		t, err := c.Route(ctx, m.Namespace)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: route failed: %v\n", m.Namespace, err)
			continue
		}

		path := out + "/" + m.Namespace + "." + format
		f, err := os.Create(path)
		if err != nil {
			return err
		}

		err = runExport(ctx, c, t.ReadURL(), m.Namespace, client.ScanOptions{Start: start, End: end, Page: page}, format, f, false)
		_ = f.Close()
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", m.Namespace, err)
			continue
		}

		fmt.Fprintf(os.Stderr, "%s -> %s\n", m.Namespace, path)
	}

	return nil
}

// exportWarnings is where a Parquet export names the columns the column
// rule typed because of a mix of kinds (a test reads it).
var exportWarnings io.Writer = os.Stderr

// runExport wires a Scan into the chosen encoder.
func runExport(
	ctx context.Context,
	c *client.Client,
	memberURL, namespace string,
	opts client.ScanOptions,
	format string,
	w io.Writer,
	// --
	progress bool) error {
	started := time.Now()

	// Parquet needs each column's type before the first row is written, and
	// a later page can hold a kind the first one did not (a null column, a
	// whole price before 10.5, a number beside a string). So a Parquet
	// export reads the range twice: once to type every column from every
	// page, by the seal's own rule (parquet.ColumnTyper), and once to write.
	// The second read is pinned to the end the first one reached. The cost
	// is a second read of the range.
	var columns []types.ColumnInfo
	if format == "parquet" {
		typer := parquet.NewColumnTyper()
		typed, err := c.Scan(ctx, memberURL, namespace, opts, func(_ int64, records []types.Record) error {
			typer.Add(records)
			return nil
		})
		if err != nil {
			return err
		}

		var report parquet.Report
		columns, report = typer.Columns()
		for _, column := range report.Rounded {
			fmt.Fprintf(exportWarnings, "column %q holds fractions and integers beyond 2^53: the Parquet column is DOUBLE and those integers round\n", column)
		}
		for _, column := range report.Mixed {
			fmt.Fprintf(exportWarnings, "column %q holds values of different kinds: written as text (with a string) or JSON\n", column)
		}

		opts.End = opts.Start + typed
		if typed == 0 {
			if progress {
				fmt.Fprintf(os.Stderr, "0 rows exported in %s\n", time.Since(started).Round(time.Millisecond))
			}
			return nil
		}
	}

	var enc rowEncoder
	rows, err := c.Scan(ctx, memberURL, namespace, opts, func(offset int64, records []types.Record) error {
		// First page: open the encoder (CSV takes its header from it).
		if enc == nil {
			var eerr error
			if enc, eerr = newEncoder(format, w, records, columns); eerr != nil {
				return eerr
			}
		}

		if err := enc.writeRows(records); err != nil {
			return err
		}

		if progress {
			fmt.Fprintf(os.Stderr, "\r%d rows…", offset+int64(len(records))-opts.Start)
		}

		return nil
	})
	if err != nil {
		return err
	}

	// Finalize (parquet footer / csv flush) even for zero rows.
	if enc != nil {
		if err := enc.close(); err != nil {
			return err
		}
	}

	if progress {
		fmt.Fprintf(os.Stderr, "\r%d rows exported in %s\n", rows, time.Since(started).Round(time.Millisecond))
	}

	return nil
}

// rowEncoder is the streaming sink: pages in, file out.
type rowEncoder interface {
	writeRows(records []types.Record) error
	close() error
}

// newEncoder opens the sink: Parquet with columns (typed from every page),
// CSV with a header from the first page.
func newEncoder(format string, w io.Writer, firstPage []types.Record, columns []types.ColumnInfo) (rowEncoder, error) {
	if format == "parquet" {
		sw, err := parquet.NewStreamingWriter(w, columns, 4096)
		if err != nil {
			return nil, err
		}

		return &parquetEncoder{sw: sw}, nil
	}

	cw := csv.NewWriter(w)
	header := parquet.DiscoverColumns(firstPage)
	names := make([]string, len(header))
	for i, col := range header {
		names[i] = col.Name
	}

	if err := cw.Write(names); err != nil {
		return nil, err
	}

	return &csvEncoder{cw: cw, columns: names}, nil
}

// --- csv ---

type csvEncoder struct {
	cw      *csv.Writer
	columns []string
	row     []string // reused per record
}

func (e *csvEncoder) writeRows(records []types.Record) error {
	if e.row == nil {
		e.row = make([]string, len(e.columns))
	}

	for _, rec := range records {
		for i, col := range e.columns {
			e.row[i] = csvValue(rec[col])
		}

		if err := e.cw.Write(e.row); err != nil {
			return err
		}
	}

	e.cw.Flush() // keep the stream moving page by page
	return e.cw.Error()
}

func (e *csvEncoder) close() error {
	e.cw.Flush()
	return e.cw.Error()
}

// csvValue renders one cell: scalars plainly, nested structures as JSON.
func csvValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		return strconv.FormatBool(x)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}

		return string(b)
	}
}

// --- parquet ---

type parquetEncoder struct {
	sw *parquet.StreamingWriter
}

func (e *parquetEncoder) writeRows(records []types.Record) error { return e.sw.WriteRecords(records) }

func (e *parquetEncoder) close() error { return e.sw.Close() }
