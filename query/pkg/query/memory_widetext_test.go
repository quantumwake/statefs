package query

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/quantumwake/statefs/query/pkg/memlimit"
)

// TestMemoryWideText is the OOM reproduction for wide-text namespaces. It
// runs only when STATEFS_QUERY_MEMTEST_DIR names a directory, because it
// writes about 2 GB of Parquet and is meant to run inside a container
// with a memory limit (for example docker run --memory=768m). See the
// pull request for the command.
//
// Step 1 (STATEFS_QUERY_MEMTEST_STEP=generate) writes the blocks. Step 2
// (=query) runs the query in STATEFS_QUERY_MEMTEST_SQL through
// executeLocked over those blocks, exactly as the access path binds them,
// under the memory split statefs-query derives from the cgroup limit
// (STATEFS_QUERY_MEMTEST_DUCKDB_MIB fixes DuckDB's instead, to compare).
// STATEFS_QUERY_MEMTEST_PATH picks the path: answer (default), old, or
// export (see measurePath).
//
//	go test -c -o query.test ./pkg/query/   (in a linux container)
//	docker run --memory=768m --memory-swap=768m --cpus=1 \
//	  -e STATEFS_QUERY_MEMTEST_DIR=/data -e STATEFS_QUERY_MEMTEST_SQL='SELECT * FROM rows ORDER BY user_prompt' \
//	  ... ./query.test -test.run TestMemoryWideText -test.v
func TestMemoryWideText(t *testing.T) {
	dir := os.Getenv("STATEFS_QUERY_MEMTEST_DIR")
	if dir == "" {
		t.Skip("set STATEFS_QUERY_MEMTEST_DIR to run the wide-text memory test")
	}

	switch os.Getenv("STATEFS_QUERY_MEMTEST_STEP") {
	case "generate":
		generateWideBlocks(t, dir)
	default:
		queryWideBlocks(t, dir)
	}
}

func generateWideBlocks(t *testing.T, dir string) {
	blocks := envIntDefault("STATEFS_QUERY_MEMTEST_BLOCKS", 40)
	perBlock := envIntDefault("STATEFS_QUERY_MEMTEST_ROWS", 2000)
	// words md5 words (33 bytes each with the space) per text column: 300
	// makes a cell of about 10 KB, so a row of three is about 30 KB.
	words := envIntDefault("STATEFS_QUERY_MEMTEST_WORDS", 300)
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	if _, err := db.Exec("SET memory_limit='256MB'"); err != nil {
		t.Fatal(err)
	}

	for b := 0; b < blocks; b++ {
		dest := filepath.Join(dir, fmt.Sprintf("b%03d.parquet", b))
		// Three random text columns: an LLM prompt dataset. Random words
		// keep Parquet from compressing the text away.
		stmt := fmt.Sprintf(`COPY (SELECT i AS seq,
			array_to_string(list_transform(range(%[4]d), x -> md5((random() + x)::VARCHAR)), ' ') AS user_prompt,
			array_to_string(list_transform(range(%[4]d), x -> md5((random() + x)::VARCHAR)), ' ') AS system_prompt,
			array_to_string(list_transform(range(%[4]d), x -> md5((random() + x)::VARCHAR)), ' ') AS response
			FROM range(%[1]d, %[2]d) t(i)) TO '%[3]s' (FORMAT parquet)`, b*perBlock, (b+1)*perBlock, dest, words)
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func queryWideBlocks(t *testing.T, dir string) {
	files, err := filepath.Glob(filepath.Join(dir, "*.parquet"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no blocks under %s (%v)", dir, err)
	}

	view := "CREATE VIEW rows AS SELECT * FROM read_parquet(["
	for i, f := range files {
		if i > 0 {
			view += ", "
		}
		view += "'" + escapeLit(f) + "'"
	}
	view += "], union_by_name=true)"

	// The service's memory split as statefs-query sets it from the
	// container's cgroup limit — or a fixed DuckDB limit to compare with.
	svc := &Service{
		MaxRows:           envIntDefault("STATEFS_QUERY_MEMTEST_MAXROWS", defaultMaxRows),
		MaxExportBytes:    defaultMaxExportBytes << 2,
		MaxResultBytes:    16 << 20,
		DuckDBMemoryLimit: memlimit.Share(memlimit.ContainerLimit(), memlimit.DefaultDuckDBFraction),
	}
	if mib := envIntDefault("STATEFS_QUERY_MEMTEST_DUCKDB_MIB", 0); mib > 0 {
		svc.DuckDBMemoryLimit = int64(mib) << 20
	}

	if share := memlimit.Share(memlimit.ContainerLimit(), memlimit.DefaultGoFraction); share > 0 {
		debug.SetMemoryLimit(share)
	}

	t.Logf("container limit %d MiB, DuckDB memory_limit %d MiB", memlimit.ContainerLimit()>>20, svc.duckDBMemoryLimit()>>20)
	userSQL := os.Getenv("STATEFS_QUERY_MEMTEST_SQL")
	if userSQL == "" {
		userSQL = "SELECT * FROM rows"
	}

	// STATEFS_QUERY_MEMTEST_PATH picks the path measured: "answer" (the
	// default: COPY to the result file, read back, JSON answer), "old"
	// (the direct read collectRows did for every statement before COPY),
	// or "export" (the export COPY, sent to a discarding response).
	path := os.Getenv("STATEFS_QUERY_MEMTEST_PATH")
	started := time.Now()
	ctx := context.Background()
	rowCap := svc.maxRows()
	if path == "export" {
		rowCap = uncapped
	}

	checked, err := svc.preflight(ctx, userSQL, rowCap)
	if err != nil {
		t.Fatalf("gate: %v", err)
	}

	plan := execution{allowedDir: dir, readable: files, viewSQL: view, userSQL: userSQL, kind: checked.kind, started: started}
	rows, sent, err := measurePath(ctx, t, svc, path, plan)
	if err != nil {
		t.Logf("REFUSED after %s: %s (peak RSS %d MiB)", time.Since(started).Round(time.Millisecond), publicMessage(err), peakRSS()>>20)
		return
	}

	t.Logf("ANSWERED after %s: %d rows, %d bytes sent (peak RSS %d MiB)", time.Since(started).Round(time.Millisecond), rows, sent, peakRSS()>>20)
}

// measurePath runs one memory-test path and answers the rows and bytes it
// produced.
func measurePath(ctx context.Context, t *testing.T, svc *Service, path string, plan execution) (int64, int64, error) {
	switch path {
	case "old":
		return oldPath(ctx, t, svc, plan)
	case "export":
		w := &countingResponse{header: http.Header{}}
		stream := &exportStream{w: w, limit: svc.MaxExportBytes, filename: "x.parquet"}
		out, err := svc.executeLocked(withDelivery(ctx, delivery{rowCap: uncapped, export: stream}), plan)
		if err != nil {
			return 0, w.n, err
		}

		return out.rowCount, w.n, nil
	default:
		out, err := svc.executeLocked(ctx, plan)
		if err != nil {
			return 0, 0, err
		}

		defer out.release()
		w := &countingResponse{header: http.Header{}}
		if err := writeAnswer(ctx, w, formatJSON, out, svc.resultBudget()); err != nil {
			return 0, w.n, err
		}

		return out.rowsAnswered(), w.n, nil
	}
}

// oldPath is the read before COPY: the checked statement straight
// through go-duckdb, under the byte budget (collectRows), with the
// DuckDB settings of that time.
func oldPath(ctx context.Context, t *testing.T, svc *Service, plan execution) (int64, int64, error) {
	spill, err := os.MkdirTemp(plan.allowedDir, spillDirPrefix+"*")
	if err != nil {
		t.Fatal(err)
	}

	defer os.RemoveAll(spill)
	plan.spillDir, plan.memoryLimit = spill, svc.duckDBMemoryLimit()
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()
	// The configuration before COPY (pull request #16): two threads,
	// insertion order preserved for every plan.
	for _, stmt := range []string{
		"SET allowed_directories=[]",
		fmt.Sprintf("SET allowed_paths=[%s]", quotedList(plan.readable)),
		fmt.Sprintf("SET temp_directory='%s'", escapeLit(plan.spillDir)),
		fmt.Sprintf("SET max_temp_directory_size='%s'", maxSpillSize),
		fmt.Sprintf("SET memory_limit='%dB'", plan.memoryLimit),
		"SET threads=2",
		"SET preserve_insertion_order=true",
		"SET enable_external_access=false",
		plan.viewSQL,
		"SET lock_configuration=true",
	} {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return 0, 0, err
		}
	}

	checked, err := checkStatement(ctx, conn, plan.userSQL, svc.maxRows())
	if err != nil {
		return 0, 0, err
	}

	out, err := svc.collectRows(ctx, conn, checked)
	if err != nil {
		return 0, 0, outOfMemory(err)
	}

	return int64(len(out.Rows)), 0, nil
}

// countingResponse is an http.ResponseWriter that counts and drops.
type countingResponse struct {
	header http.Header
	n      int64
}

func (c *countingResponse) Header() http.Header         { return c.header }
func (c *countingResponse) WriteHeader(int)             {}
func (c *countingResponse) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }
func (c *countingResponse) Flush()                      {}

// peakRSS answers the process's peak resident set, in bytes (Linux
// reports ru_maxrss in KiB).
func peakRSS() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}

	return int64(ru.Maxrss) << 10
}

func envIntDefault(key string, def int) int {
	n, err := strconv.Atoi(os.Getenv(key))
	if err != nil || n <= 0 {
		return def
	}

	return n
}
