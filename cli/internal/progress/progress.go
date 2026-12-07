// Package progress reports a long transfer while it runs: bytes against
// a known total (a percentage and an ETA) or against an unknown one (a
// pipe), the rows moved, and the rates. It is built for the CLI's bulk
// verbs (load today; export and query dumps can use it too).
//
// The parts are separate so each one can be tested alone:
//
//	Meter           counts bytes and rows; safe for concurrent use
//	CountingReader  wraps an io.Reader and adds what it reads to a counter
//	Snapshot        a Meter at one instant; it computes the rates and the
//	                ETA and renders the live line and the totals
//	Reporter        redraws the live line on a terminal (or, in mode
//	                Always on a non-terminal, writes a plain line every
//	                10 s); Printf writes a line above it
//
// The total comes from the input's size (os.Stat), never from a first
// pass over the data: a transfer is read once.
package progress

import (
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Mode is the --progress flag: when the live line is drawn.
type Mode int

const (
	// Auto draws the live line only when the output is a terminal.
	Auto Mode = iota
	// Always draws it on a terminal and writes a plain line every
	// PlainEvery otherwise (CI logs, agents that want a heartbeat).
	Always
	// Never draws no live line; only the caller's own lines appear.
	Never
)

// ParseMode reads a --progress value: auto, always or never.
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return Auto, nil
	case "always":
		return Always, nil
	case "never":
		return Never, nil
	}

	return Auto, fmt.Errorf("--progress must be auto, always or never (got %q)", s)
}

// Meter counts what a transfer has done. The loader adds to it and the
// Reporter reads it from another goroutine, so every field is atomic.
type Meter struct {
	total   int64 // bytes expected; < 0 = unknown (a pipe)
	started time.Time
	bytes   atomic.Int64
	rows    atomic.Int64
}

// NewMeter starts a Meter. total < 0 means the size is unknown.
func NewMeter(total int64, started time.Time) *Meter {
	return &Meter{total: total, started: started}
}

// Reader wraps r so every byte read from it counts toward the Meter.
func (m *Meter) Reader(r io.Reader) *CountingReader {
	return &CountingReader{r: r, n: &m.bytes}
}

// AddBytes counts n bytes done that did not come through Reader.
func (m *Meter) AddBytes(n int64) { m.bytes.Add(n) }

// AddRows counts n rows done.
func (m *Meter) AddRows(n int64) { m.rows.Add(n) }

// Snapshot answers the Meter as it stands at now.
func (m *Meter) Snapshot(now time.Time) Snapshot {
	return Snapshot{
		Bytes:   m.bytes.Load(),
		Total:   m.total,
		Rows:    m.rows.Load(),
		Elapsed: now.Sub(m.started),
	}
}

// CountingReader is an io.Reader that counts the bytes read through it.
type CountingReader struct {
	r io.Reader
	n *atomic.Int64
}

// NewCountingReader wraps r with its own counter.
func NewCountingReader(r io.Reader) *CountingReader {
	return &CountingReader{r: r, n: new(atomic.Int64)}
}

// Read reads from the wrapped reader and counts what it returned.
func (c *CountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// Count answers the bytes read so far.
func (c *CountingReader) Count() int64 { return c.n.Load() }

// Snapshot is a Meter at one instant.
type Snapshot struct {
	Bytes   int64
	Total   int64 // < 0 = unknown
	Rows    int64
	Elapsed time.Duration
}

// KnownTotal reports whether the transfer's size is known.
func (s Snapshot) KnownTotal() bool { return s.Total >= 0 }

// RowsPerSec is the average row rate since the start (0 before any time
// has passed).
func (s Snapshot) RowsPerSec() float64 { return perSec(s.Rows, s.Elapsed) }

// BytesPerSec is the average byte rate since the start.
func (s Snapshot) BytesPerSec() float64 { return perSec(s.Bytes, s.Elapsed) }

// Percent answers the share of the total done, 0-100; false when the
// total is unknown.
func (s Snapshot) Percent() (float64, bool) {
	if !s.KnownTotal() {
		return 0, false
	}

	if s.Total == 0 || s.Bytes >= s.Total {
		return 100, true
	}

	return 100 * float64(s.Bytes) / float64(s.Total), true
}

// ETA answers the time left at the average byte rate; false when the
// total is unknown or nothing has moved yet.
func (s Snapshot) ETA() (time.Duration, bool) {
	if !s.KnownTotal() {
		return 0, false
	}

	if s.Bytes >= s.Total {
		return 0, true
	}

	rate := s.BytesPerSec()
	if rate <= 0 {
		return 0, false
	}

	return time.Duration(float64(s.Total-s.Bytes) / rate * float64(time.Second)), true
}

// Line renders the live line:
//
//	 42.3%  84.6 MB / 200.0 MB  423,000 rows  52,100 rows/s  10.4 MB/s  ETA 11s
//	84.6 MB  423,000 rows  52,100 rows/s  10.4 MB/s          (size unknown)
func (s Snapshot) Line() string {
	rates := FormatCount(int64(s.RowsPerSec())) + " rows/s  " + FormatBytes(int64(s.BytesPerSec())) + "/s"
	rows := FormatCount(s.Rows) + " rows"
	if !s.KnownTotal() {
		return FormatBytes(s.Bytes) + "  " + rows + "  " + rates
	}

	pct, _ := s.Percent()
	eta := "ETA --"
	if d, ok := s.ETA(); ok {
		eta = "ETA " + FormatDuration(d)
	}

	return fmt.Sprintf("%5.1f%%  %s / %s  %s  %s  %s", pct, FormatBytes(s.Bytes), FormatBytes(s.Total), rows, rates, eta)
}

// Totals renders the summary's figures:
//
//	1,000,000 rows (200.0 MB read) in 12.3s, 81,301 rows/s
func (s Snapshot) Totals() string {
	return fmt.Sprintf("%s rows (%s read) in %s, %s rows/s",
		FormatCount(s.Rows), FormatBytes(s.Bytes), FormatElapsed(s.Elapsed), FormatCount(int64(s.RowsPerSec())))
}

// perSec is n over d in units per second; 0 when no time has passed.
func perSec(n int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}

	return float64(n) / d.Seconds()
}

// FormatBytes renders n in decimal units (1 KB = 1000 B, as file
// managers show sizes): 512 B, 1.5 KB, 84.6 MB, 2.1 GB.
func FormatBytes(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10) + " B"
	}

	value := float64(n)
	for _, unit := range []string{"KB", "MB", "GB", "TB"} {
		value /= 1000
		if value < 1000 || unit == "TB" {
			return strconv.FormatFloat(value, 'f', 1, 64) + " " + unit
		}
	}

	return "" // unreachable: TB ends the loop
}

// FormatCount renders n with thousands separators: 1,234,567.
func FormatCount(n int64) string {
	if n < 0 {
		return "-" + FormatCount(-n)
	}

	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		return s
	}

	var b strings.Builder
	head := len(s) % 3
	if head > 0 {
		b.WriteString(s[:head])
	}

	for i := head; i < len(s); i += 3 {
		if b.Len() > 0 {
			b.WriteByte(',')
		}

		b.WriteString(s[i : i+3])
	}

	return b.String()
}

// FormatDuration renders an ETA in whole seconds: 9s, 3m05s, 1h02m.
func FormatDuration(d time.Duration) string {
	secs := int64((d + time.Second/2) / time.Second)
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}

	if secs < 3600 {
		return fmt.Sprintf("%dm%02ds", secs/60, secs%60)
	}

	return fmt.Sprintf("%dh%02dm", secs/3600, (secs%3600)/60)
}

// FormatElapsed renders a finished transfer's time: 4ms, 12.3s, 3m05s.
func FormatElapsed(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}

	if d < time.Minute {
		return d.Round(100 * time.Millisecond).String()
	}

	return FormatDuration(d)
}
