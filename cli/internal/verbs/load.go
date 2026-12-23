// The load verb: stream rows INTO a namespace (existing or new — the
// resolve pins new ones to a group) from CSV or Parquet files, or whole
// directories of them. The mirror of export: batches flow through the
// client SDK's Appender, which follows leadership as it moves; nothing
// is held in memory beyond one batch (CSV) or one file (Parquet).
package verbs

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/quantumwake/statefs/cli/internal/progress"
	"github.com/quantumwake/statefs/client"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

func NewLoadCmd() *cobra.Command {
	var (
		namespace    string
		batch        int64
		progressFlag string
	)

	cmd := &cobra.Command{
		Use:   "load [files or directories...]",
		Short: "Stream rows into a namespace from CSV/Parquet files",
		Long: `Stream rows into a namespace from CSV/Parquet files.

While the load runs, a live line on stderr shows the bytes read against
the file size, the rows sent, the rates and an ETA. The line is drawn
only when stderr is a terminal (--progress auto). When the load stops,
one summary goes to stderr: the rows loaded, the bytes read, the time
and the average rate. On a failure or an interrupt (Ctrl-C), it also
gives the file and line where the load stopped and the last batch that
succeeded.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if namespace == "" {
				return fmt.Errorf("--namespace is required")
			}

			mode, err := progress.ParseMode(progressFlag)
			if err != nil {
				return err
			}

			files, err := collectFiles(args)
			if err != nil {
				return err
			}

			if len(files) == 0 {
				return fmt.Errorf("no .csv or .parquet files under %v", args)
			}

			// Ctrl-C ends the load through its context, so the summary
			// still says where it stopped.
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
			defer stop()

			l := &loader{batch: batch, meter: progress.NewMeter(totalSize(files), time.Now())}
			l.report = progress.Start(os.Stderr, l.meter, mode, progress.IsTerminal(os.Stderr))
			err = l.run(ctx, ClientTimeout(60*time.Second), namespace, files)
			l.report.Stop()
			fmt.Fprintln(os.Stderr, l.summary(namespace, err, time.Now()))
			return err
		},
	}

	cmd.Flags().StringVarP(&namespace, "namespace", "n", "", "target namespace (required; created/placed if new)")
	cmd.Flags().Int64Var(&batch, "batch", 1000, "rows per append")
	cmd.Flags().StringVar(&progressFlag, "progress", "auto", "live progress on stderr: auto (only on a terminal), always (on a non-terminal: a plain line every 10s), never")
	return cmd
}

// loader is one load: the write session, the batch size, the meter the
// progress line reads, and where the load stands (for the summary).
type loader struct {
	app    *client.Appender
	batch  int64
	meter  *progress.Meter
	report *progress.Reporter
	at     position
}

// position is where a load stands in the current file. Lines (CSV) and
// rows (Parquet) count from 1; 0 means none.
type position struct {
	file    string
	unit    string // "line" (CSV) or "row" (Parquet)
	batches int64  // batches of this file that succeeded
	lastOK  int64  // the line/row of the last row in the last good batch
	stopped string // why and where the load stopped ("" = it did not)
}

// run opens one write session for the whole load (the resolve places the
// namespace if it is new; the appender follows leadership) and loads
// every file through it.
func (l *loader) run(ctx context.Context, c *client.Client, namespace string, files []string) error {
	app, err := c.Appender(ctx, namespace)
	if err != nil {
		return err
	}

	l.app = app
	for _, f := range files {
		n, err := l.loadFile(ctx, f)
		if err != nil {
			return fmt.Errorf("%s: %w", f, err)
		}

		l.report.Printf("%s: %d rows\n", f, n)
	}

	return nil
}

// summary is the line printed when a load ends, on success or failure.
// A failure adds a second line: where in which file the load stopped.
func (l *loader) summary(namespace string, err error, now time.Time) string {
	totals := l.meter.Snapshot(now).Totals()
	if err == nil {
		return fmt.Sprintf("loaded into %s: %s", namespace, totals)
	}

	line := fmt.Sprintf("load into %s failed: %s", namespace, totals)
	if l.at.stopped == "" {
		return line
	}

	return line + "\nstopped in " + l.at.file + ": " + l.at.stopped
}

// start resets the position for a new file.
func (l *loader) start(file, unit string) { l.at = position{file: file, unit: unit} }

// sent records a good batch of n rows that ended at line/row last.
func (l *loader) sent(n, last int64) {
	l.meter.AddRows(n)
	l.at.batches++
	l.at.lastOK = last
}

// appendFailed records the batch that failed, lines/rows first..last.
func (l *loader) appendFailed(first, last int64) {
	l.at.stopped = fmt.Sprintf("batch #%d (%ss %s-%s) failed; %s",
		l.at.batches+1, l.at.unit, progress.FormatCount(first), progress.FormatCount(last), l.lastGood())
}

// readFailed records a read error at line/row at (0 = unknown).
func (l *loader) readFailed(at int64) {
	where := "a read error"
	if at > 0 {
		where = fmt.Sprintf("a read error at %s %s", l.at.unit, progress.FormatCount(at))
	}

	l.at.stopped = where + "; " + l.lastGood()
}

// lastGood names the last good batch of the current file.
func (l *loader) lastGood() string {
	if l.at.batches == 0 {
		return "no batch of this file succeeded"
	}

	return fmt.Sprintf("the last good batch #%d ended with the row at %s %s",
		l.at.batches, l.at.unit, progress.FormatCount(l.at.lastOK))
}

// totalSize answers the bytes the files hold, or -1 when one of them is
// not a regular file (a pipe such as /dev/stdin has no size to stat).
func totalSize(files []string) int64 {
	var total int64
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil || !info.Mode().IsRegular() {
			return -1
		}

		total += info.Size()
	}

	return total
}

// collectFiles expands files and directories into a sorted .csv/.parquet list.
func collectFiles(args []string) ([]string, error) {
	var files []string
	for _, arg := range args {
		info, err := os.Stat(arg)
		if err != nil {
			return nil, err
		}

		if !info.IsDir() {
			files = append(files, arg)
			continue
		}

		err = filepath.WalkDir(arg, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}

			switch strings.ToLower(filepath.Ext(path)) {
			case ".csv", ".parquet":
				files = append(files, path)
			}

			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	sort.Strings(files)
	return files, nil
}

// loadFile streams one file's rows through the appender in batches.
func (l *loader) loadFile(ctx context.Context, path string) (int64, error) {
	if strings.EqualFold(filepath.Ext(path), ".parquet") {
		return l.loadParquet(ctx, path)
	}

	return l.loadCSV(ctx, path)
}

// loadCSV streams rows: header line = column names; cells parse to the
// tightest type (int64 → float64 → bool → JSON for {…}/[…] → string);
// empty cells are omitted (null). The file is read once, through the
// meter's counting reader.
func (l *loader) loadCSV(ctx context.Context, path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}

	defer f.Close()
	l.start(path, "line")
	r := csv.NewReader(l.meter.Reader(f))
	r.ReuseRecord = true

	header, err := r.Read()
	if err != nil {
		l.readFailed(csvErrorLine(err))
		return 0, fmt.Errorf("read header: %w", err)
	}

	columns := append([]string(nil), header...)
	var total, first, last int64 // first/last: lines of the batch being built
	rows := make([]types.Record, 0, l.batch)

	flush := func() error {
		if len(rows) == 0 {
			return nil
		}

		if _, err := l.app.Append(ctx, rows); err != nil {
			l.appendFailed(first, last)
			return err
		}

		total += int64(len(rows))
		l.sent(int64(len(rows)), last)
		rows = rows[:0]
		return nil
	}

	for {
		cells, err := r.Read()
		if err == io.EOF {
			break
		}

		if err != nil {
			l.readFailed(csvErrorLine(err))
			return total, err
		}

		line, _ := r.FieldPos(len(cells) - 1)
		if len(rows) == 0 {
			first = int64(line)
		}

		last = int64(line)
		rec := types.Record{}
		for i, col := range columns {
			if i >= len(cells) || cells[i] == "" {
				continue
			}

			rec[col] = parseCell(cells[i])
		}

		rows = append(rows, rec)
		if int64(len(rows)) >= l.batch {
			if err := flush(); err != nil {
				return total, err
			}
		}
	}

	return total, flush()
}

// csvErrorLine answers the line a CSV read error names (0 = none).
func csvErrorLine(err error) int64 {
	var pe *csv.ParseError
	if !errors.As(err, &pe) {
		return 0
	}

	return int64(pe.Line)
}

// parseCell mirrors export's rendering: exact int64 first, then float,
// bool, JSON for structured cells, string otherwise.
func parseCell(s string) any {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}

	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f
	}

	if s == "true" || s == "false" {
		return s == "true"
	}

	if len(s) > 0 && (s[0] == '{' || s[0] == '[') {
		// UseNumber: a number inside the cell keeps its digits when the
		// structure is sent on and stored as JSON text.
		decoder := json.NewDecoder(strings.NewReader(s))
		decoder.UseNumber()
		var v any
		if err := decoder.Decode(&v); err == nil {
			if _, trailing := decoder.Token(); errors.Is(trailing, io.EOF) {
				return v
			}
		}
	}

	return s
}

// loadParquet pages a parquet file's rows through the appender. The FILE
// is read into memory (parquet needs random access); rows still flow in
// batches — fine for block-sized files, note for multi-GB ones. The bytes
// count toward the meter in step with the rows sent (the file's share per
// row, from the footer's row count), so the percentage tracks the rows
// and not the instant read.
func (l *loader) loadParquet(ctx context.Context, path string) (int64, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}

	l.start(path, "row")
	size, numRows := int64(len(data)), parquetRowCount(data)
	var total, credited int64
	reader := parquet.NewReader()
	for offset := int64(0); ; offset += l.batch {
		rows, err := reader.ReadBlock(data, offset, l.batch)
		if err != nil {
			l.readFailed(offset + 1)
			return total, err
		}

		if len(rows) == 0 {
			break
		}

		n := int64(len(rows))
		if _, err := l.app.Append(ctx, rows); err != nil {
			l.appendFailed(offset+1, offset+n)
			return total, err
		}

		total += n
		l.sent(n, offset+n)
		if numRows > 0 {
			share := min(size*(offset+n)/numRows, size)
			l.meter.AddBytes(share - credited)
			credited = share
		}
	}

	l.meter.AddBytes(size - credited)
	return total, nil
}

// parquetRowCount answers the row count in a parquet file's footer, or 0
// when it cannot be read (the bytes then count when the file ends).
func parquetRowCount(data []byte) int64 {
	b, err := parquet.NewBlockBatchReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return 0
	}

	defer b.Close()
	return b.NumRows()
}
