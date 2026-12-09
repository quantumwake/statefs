package progress

import (
	"bytes"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestFormatBytes(t *testing.T) {
	cases := map[int64]string{
		0:             "0 B",
		999:           "999 B",
		1000:          "1.0 KB",
		1500:          "1.5 KB",
		84_600_000:    "84.6 MB",
		200_000_000:   "200.0 MB",
		2_100_000_000: "2.1 GB",
		3 * 1e15:      "3000.0 TB",
	}
	for n, want := range cases {
		if got := FormatBytes(n); got != want {
			t.Errorf("FormatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestFormatCount(t *testing.T) {
	cases := map[int64]string{
		0:          "0",
		999:        "999",
		1000:       "1,000",
		12345:      "12,345",
		423000:     "423,000",
		1234567:    "1,234,567",
		-1234567:   "-1,234,567",
		1000000000: "1,000,000,000",
	}
	for n, want := range cases {
		if got := FormatCount(n); got != want {
			t.Errorf("FormatCount(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestFormatDuration(t *testing.T) {
	cases := map[time.Duration]string{
		0:                                     "0s",
		400 * time.Millisecond:                "0s",
		11 * time.Second:                      "11s",
		59*time.Second + 600*time.Millisecond: "1m00s",
		3*time.Minute + 5*time.Second:         "3m05s",
		time.Hour + 2*time.Minute + 9*time.Second: "1h02m",
	}
	for d, want := range cases {
		if got := FormatDuration(d); got != want {
			t.Errorf("FormatDuration(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestFormatElapsed(t *testing.T) {
	cases := map[time.Duration]string{
		4 * time.Millisecond:          "4ms",
		12340 * time.Millisecond:      "12.3s",
		3*time.Minute + 5*time.Second: "3m05s",
	}
	for d, want := range cases {
		if got := FormatElapsed(d); got != want {
			t.Errorf("FormatElapsed(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestSnapshotKnownTotal(t *testing.T) {
	s := Snapshot{Bytes: 50_000_000, Total: 200_000_000, Rows: 250_000, Elapsed: 5 * time.Second}

	if pct, ok := s.Percent(); !ok || pct != 25 {
		t.Fatalf("Percent = %v, %v; want 25, true", pct, ok)
	}

	if got := s.RowsPerSec(); got != 50_000 {
		t.Fatalf("RowsPerSec = %v, want 50000", got)
	}

	if got := s.BytesPerSec(); got != 10_000_000 {
		t.Fatalf("BytesPerSec = %v, want 1e7", got)
	}

	// 150 MB left at 10 MB/s.
	if eta, ok := s.ETA(); !ok || eta != 15*time.Second {
		t.Fatalf("ETA = %v, %v; want 15s, true", eta, ok)
	}

	want := " 25.0%  50.0 MB / 200.0 MB  250,000 rows  50,000 rows/s  10.0 MB/s  ETA 15s"
	if got := s.Line(); got != want {
		t.Fatalf("Line =\n%q\nwant\n%q", got, want)
	}
}

func TestSnapshotUnknownTotal(t *testing.T) {
	s := Snapshot{Bytes: 84_600_000, Total: -1, Rows: 423_000, Elapsed: 2 * time.Second}

	if _, ok := s.Percent(); ok {
		t.Fatal("Percent known for an unknown total")
	}

	if _, ok := s.ETA(); ok {
		t.Fatal("ETA known for an unknown total")
	}

	want := "84.6 MB  423,000 rows  211,500 rows/s  42.3 MB/s"
	if got := s.Line(); got != want {
		t.Fatalf("Line = %q, want %q", got, want)
	}
}

func TestSnapshotEdges(t *testing.T) {
	// Nothing moved yet: no rate, so no ETA (the line says "ETA --").
	start := Snapshot{Total: 100}
	if _, ok := start.ETA(); ok {
		t.Fatal("ETA known before any byte moved")
	}

	if !strings.HasSuffix(start.Line(), "ETA --") {
		t.Fatalf("Line = %q, want an ETA --", start.Line())
	}

	// Done (or past the stat size: the file grew): 100%, ETA 0.
	done := Snapshot{Bytes: 120, Total: 100, Elapsed: time.Second}
	if pct, _ := done.Percent(); pct != 100 {
		t.Fatalf("Percent = %v, want 100", pct)
	}

	if eta, ok := done.ETA(); !ok || eta != 0 {
		t.Fatalf("ETA = %v, %v; want 0, true", eta, ok)
	}

	// An empty file is done at once.
	if pct, ok := (Snapshot{Total: 0}).Percent(); !ok || pct != 100 {
		t.Fatalf("empty Percent = %v, %v", pct, ok)
	}
}

func TestTotals(t *testing.T) {
	s := Snapshot{Bytes: 200_000_000, Total: 200_000_000, Rows: 1_000_000, Elapsed: 12300 * time.Millisecond}
	want := "1,000,000 rows (200.0 MB read) in 12.3s, 81,300 rows/s"
	if got := s.Totals(); got != want {
		t.Fatalf("Totals = %q, want %q", got, want)
	}
}

func TestCountingReader(t *testing.T) {
	data := strings.Repeat("row,1,2\n", 1000)

	// One byte per Read: every short read still counts.
	c := NewCountingReader(iotest.OneByteReader(strings.NewReader(data)))
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != data {
		t.Fatal("the counting reader changed the data")
	}

	if c.Count() != int64(len(data)) {
		t.Fatalf("Count = %d, want %d", c.Count(), len(data))
	}

	// A read error still counts the bytes returned with it.
	e := NewCountingReader(iotest.DataErrReader(strings.NewReader("abc")))
	if _, err := io.ReadAll(e); err != nil {
		t.Fatal(err)
	}

	if e.Count() != 3 {
		t.Fatalf("Count = %d, want 3", e.Count())
	}
}

func TestMeterCountsEveryReader(t *testing.T) {
	m := NewMeter(-1, time.Now())
	for _, part := range []string{"first file\n", "second\n"} {
		if _, err := io.Copy(io.Discard, m.Reader(strings.NewReader(part))); err != nil {
			t.Fatal(err)
		}
	}

	m.AddBytes(5)
	m.AddRows(7)
	s := m.Snapshot(time.Now())
	if s.Bytes != int64(len("first file\nsecond\n")+5) || s.Rows != 7 {
		t.Fatalf("Snapshot = %+v", s)
	}
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"": Auto, "auto": Auto, "ALWAYS": Always, " never ": Never} {
		got, err := ParseMode(in)
		if err != nil || got != want {
			t.Errorf("ParseMode(%q) = %v, %v; want %v", in, got, err, want)
		}
	}

	if _, err := ParseMode("sometimes"); err == nil {
		t.Error("ParseMode accepted an unknown mode")
	}
}

// waitFor polls until cond holds; it fails the test after a second.
func waitFor(t *testing.T, r *Reporter, cond func(string) bool, buf *bytes.Buffer) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		ok := cond(buf.String())
		r.mu.Unlock()
		if ok {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("condition not met; output %q", buf.String())
}

func TestReporterLiveOnTerminal(t *testing.T) {
	var buf bytes.Buffer
	m := NewMeter(100, time.Now())
	m.AddBytes(50)
	m.AddRows(3)
	r := start(&buf, m, Auto, true, time.Millisecond, time.Hour)
	waitFor(t, r, func(s string) bool { return strings.Contains(s, "3 rows") }, &buf)

	r.Printf("a.csv: %d rows\n", 3)
	r.Stop()
	r.Stop() // safe twice

	out := buf.String()
	if !strings.HasPrefix(out, clearLine) || !strings.Contains(out, " 50.0%") {
		t.Fatalf("live output = %q", out)
	}

	if !strings.Contains(out, clearLine+"a.csv: 3 rows\n") {
		t.Fatalf("Printf did not clear the live line first: %q", out)
	}

	if !strings.HasSuffix(out, clearLine) && !strings.HasSuffix(out, "a.csv: 3 rows\n") {
		t.Fatalf("Stop left the live line on screen: %q", out)
	}
}

func TestReporterSilentOffTerminal(t *testing.T) {
	for _, mode := range []Mode{Auto, Never} {
		var buf bytes.Buffer
		r := start(&buf, NewMeter(100, time.Now()), mode, false, time.Millisecond, time.Millisecond)
		time.Sleep(20 * time.Millisecond)
		r.Printf("a.csv: 1 rows\n")
		r.Stop()
		if buf.String() != "a.csv: 1 rows\n" {
			t.Fatalf("mode %v off a terminal wrote %q", mode, buf.String())
		}
	}

	var buf bytes.Buffer
	r := start(&buf, NewMeter(100, time.Now()), Never, true, time.Millisecond, time.Millisecond)
	time.Sleep(20 * time.Millisecond)
	r.Stop()
	if buf.Len() != 0 {
		t.Fatalf("Never on a terminal wrote %q", buf.String())
	}
}

func TestReporterAlwaysOffTerminalWritesPlainLines(t *testing.T) {
	var buf bytes.Buffer
	m := NewMeter(-1, time.Now())
	m.AddRows(42)
	r := start(&buf, m, Always, false, time.Hour, time.Millisecond)
	waitFor(t, r, func(s string) bool { return strings.Count(s, "\n") >= 2 }, &buf)
	r.Stop()

	out := buf.String()
	if strings.Contains(out, "\r") || strings.Contains(out, "\x1b") {
		t.Fatalf("plain mode wrote terminal controls: %q", out)
	}

	if !strings.Contains(out, "42 rows") {
		t.Fatalf("plain line = %q", out)
	}
}
