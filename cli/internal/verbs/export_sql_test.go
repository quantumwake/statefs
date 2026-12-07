package verbs

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// TestSQLExport_WritesOrLeavesNothing: a complete export lands at -o; a
// cut one leaves neither the file nor its .partial.
func TestSQLExport_WritesOrLeavesNothing(t *testing.T) {
	file := []byte("PAR1" + strings.Repeat("x", 3000) + "PAR1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body bytes.Buffer
		_, _ = body.ReadFrom(r.Body)
		w.WriteHeader(http.StatusOK)
		if strings.Contains(body.String(), "cut") {
			_, _ = w.Write(file[:50])
			http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}

		_, _ = w.Write(file)
	}))
	defer srv.Close()

	saved := Conn
	defer func() { Conn = saved }()
	Conn.Directory, Conn.Ingress = srv.URL, ""
	cmd := &cobra.Command{}
	cmd.SetContext(context.Background())
	dir := t.TempDir()

	out := filepath.Join(dir, "ok.parquet")
	if err := runSQLExport(cmd, "ns-1", "SELECT * FROM rows", out, srv.URL); err != nil {
		t.Fatal(err)
	}

	if got, _ := os.ReadFile(out); !bytes.Equal(got, file) {
		t.Fatalf("file = %d bytes, want %d", len(got), len(file))
	}

	cut := filepath.Join(dir, "cut.parquet")
	if err := runSQLExport(cmd, "ns-1", "SELECT cut FROM rows", cut, srv.URL); err == nil {
		t.Fatal("a cut export succeeded")
	}

	for _, p := range []string{cut, cut + ".partial"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s left behind", p)
		}
	}

	if err := runSQLExport(cmd, "ns-1", "SELECT 1", "-", srv.URL); err == nil {
		t.Fatal("--sql to stdout was accepted")
	}
}
