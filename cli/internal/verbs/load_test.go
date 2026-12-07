package verbs

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cli/internal/progress"
	"github.com/quantumwake/statefs/pkg/parquet"
	"github.com/quantumwake/statefs/pkg/types"
)

// nginx413 is the page ingress-nginx answers for a body over its
// proxy-body-size: what the guard must never let through as markup.
const nginx413 = "<html>\r\n<head><title>413 Request Entity Too Large</title></head>\r\n<body>\r\n<center><h1>413 Request Entity Too Large</h1></center>\r\n<hr><center>nginx</center>\r\n</body>\r\n</html>\r\n"

// fakeCluster is one httptest server acting as both the directory (the
// route answer) and the member (appends). It records each append's row
// count; failAt (1-based) answers that append with nginx's HTML 413.
type fakeCluster struct {
	srv    *httptest.Server
	mu     sync.Mutex
	sizes  []int
	failAt int
}

func newFakeCluster(t *testing.T, failAt int) *fakeCluster {
	t.Helper()
	f := &fakeCluster{failAt: failAt}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)

	old := Conn
	t.Cleanup(func() { Conn = old })
	Conn.Directory, Conn.Ingress, Conn.Token, Conn.BasicAuth = f.srv.URL, "", "", nil
	return f
}

func (f *fakeCluster) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/v1/cluster/route/") {
		ns := strings.TrimPrefix(r.URL.Path, "/api/v1/cluster/route/")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"namespace":%q,"node_id":"g1","base_url":%q}`, ns, f.srv.URL)
		return
	}

	var rows []json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&rows); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	f.sizes = append(f.sizes, len(rows))
	n := len(f.sizes)
	f.mu.Unlock()

	if n == f.failAt {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		io.WriteString(w, nginx413)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"row_count":%d}`, len(rows))
}

// writeCSV writes a header and n rows to a temp file.
func writeCSV(t *testing.T, n int) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("id,sym,px\n")
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "%d,AAPL,%d.5\n", i, 100+i)
	}

	path := filepath.Join(t.TempDir(), "rows.csv")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	return path
}

// runLoad loads files the way the verb does, without the live line, and
// answers the loader (for its summary) and the error.
func runLoad(t *testing.T, batch int64, files ...string) (*loader, error) {
	t.Helper()
	l := &loader{batch: batch, meter: progress.NewMeter(totalSize(files), time.Now())}
	l.report = progress.Start(io.Discard, l.meter, progress.Never, false)
	defer l.report.Stop()
	err := l.run(context.Background(), ClientTimeout(5*time.Second), "ns-1", files)
	return l, err
}

func TestLoadSendsBatchesAsTheFlagSays(t *testing.T) {
	f := newFakeCluster(t, 0)
	path := writeCSV(t, 250)

	l, err := runLoad(t, 100, path)
	if err != nil {
		t.Fatal(err)
	}

	if fmt.Sprint(f.sizes) != "[100 100 50]" {
		t.Fatalf("append sizes = %v, want [100 100 50]", f.sizes)
	}

	info, _ := os.Stat(path)
	s := l.meter.Snapshot(time.Now())
	if s.Rows != 250 || s.Bytes != info.Size() || s.Total != info.Size() {
		t.Fatalf("meter = %+v, want 250 rows and %d bytes of %d", s, info.Size(), info.Size())
	}

	sum := l.summary("ns-1", nil, time.Now())
	if !strings.HasPrefix(sum, "loaded into ns-1: 250 rows (") || strings.Contains(sum, "\n") {
		t.Fatalf("summary = %q", sum)
	}
}

func TestLoadFailureSaysWhereItStopped(t *testing.T) {
	f := newFakeCluster(t, 3)
	path := writeCSV(t, 450)

	l, err := runLoad(t, 100, path)
	if err == nil {
		t.Fatal("load succeeded past a 413")
	}

	if fmt.Sprint(f.sizes) != "[100 100 100]" {
		t.Fatalf("append sizes = %v; the load must stop at the failed batch", f.sizes)
	}

	// The error names the status and the cause, never the page.
	msg := err.Error()
	if strings.Contains(msg, "<") || !strings.Contains(msg, "HTTP 413") || !strings.Contains(msg, "lower --batch") {
		t.Fatalf("error = %q", msg)
	}

	// Line 1 is the header: rows 1-100 are lines 2-101, so batch #3 is
	// lines 202-301 and batch #2 ended at line 201.
	sum := l.summary("ns-1", err, time.Now())
	want := "stopped in " + path + ": batch #3 (lines 202-301) failed; the last good batch #2 ended with the row at line 201"
	if !strings.HasPrefix(sum, "load into ns-1 failed: 200 rows (") || !strings.HasSuffix(sum, "\n"+want) {
		t.Fatalf("summary =\n%s\nwant it to end with\n%s", sum, want)
	}
}

func TestLoadFirstBatchFailure(t *testing.T) {
	newFakeCluster(t, 1)
	l, err := runLoad(t, 1000, writeCSV(t, 10))
	if err == nil {
		t.Fatal("load succeeded past a 413")
	}

	sum := l.summary("ns-1", err, time.Now())
	if !strings.Contains(sum, "batch #1 (lines 2-11) failed; no batch of this file succeeded") {
		t.Fatalf("summary = %q", sum)
	}
}

func TestLoadCSVReadErrorNamesTheLine(t *testing.T) {
	newFakeCluster(t, 0)
	path := filepath.Join(t.TempDir(), "bad.csv")
	if err := os.WriteFile(path, []byte("a,b\n1,2\n3,4\n5,6,7\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	l, err := runLoad(t, 1, path)
	if err == nil {
		t.Fatal("load accepted a row with an extra field")
	}

	sum := l.summary("ns-1", err, time.Now())
	if !strings.Contains(sum, "a read error at line 4; the last good batch #2 ended with the row at line 3") {
		t.Fatalf("summary = %q", sum)
	}
}

func TestLoadParquetCountsTheFileInStepWithRows(t *testing.T) {
	f := newFakeCluster(t, 0)
	records := make([]types.Record, 250)
	for i := range records {
		records[i] = types.Record{"id": int64(i), "sym": "AAPL"}
	}

	data, err := parquet.NewWriter().WriteBlock(records)
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "rows.parquet")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	l, err := runLoad(t, 100, path)
	if err != nil {
		t.Fatal(err)
	}

	if fmt.Sprint(f.sizes) != "[100 100 50]" {
		t.Fatalf("append sizes = %v, want [100 100 50]", f.sizes)
	}

	s := l.meter.Snapshot(time.Now())
	if s.Rows != 250 || s.Bytes != int64(len(data)) {
		t.Fatalf("meter = %+v, want 250 rows and %d bytes", s, len(data))
	}
}

func TestTotalSizeUnknownForAPipe(t *testing.T) {
	path := writeCSV(t, 3)
	info, _ := os.Stat(path)
	if got := totalSize([]string{path, path}); got != 2*info.Size() {
		t.Fatalf("totalSize = %d, want %d", got, 2*info.Size())
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}

	defer r.Close()
	defer w.Close()
	pipe := fmt.Sprintf("/dev/fd/%d", r.Fd())
	if _, err := os.Stat(pipe); err != nil {
		t.Skipf("no /dev/fd on this system: %v", err)
	}

	if got := totalSize([]string{path, pipe}); got != -1 {
		t.Fatalf("totalSize with a pipe = %d, want -1", got)
	}
}
