package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
)

// benchAppendBody builds an append body of rows records shaped like a
// typical event row: integers (two beyond 2^53), a decimal, strings, a
// bool and a small nested object, then extra string fields up to fields
// top-level fields in all.
func benchAppendBody(rows, fields int) []byte {
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < rows; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"seq":%d,"ts":%d,"amount":%d.25,"user":"user-%d","event":"click","ok":true,"meta":{"page":%d,"ref":"home"}`,
			1234567890123456789+i, i, 1785086675490691000+i, i%1000, i%97, i%13)
		for extra := 8; extra < fields; extra++ {
			fmt.Fprintf(&b, `,"tag%d":"value-%d"`, extra, i%7)
		}
		b.WriteByte('}')
	}
	b.WriteByte(']')
	return []byte(b.String())
}

// BenchmarkPrepareAppendDecode measures the append route's pre-engine step
// (body read, caps, record decode, kinds, stamp) over a 1,000-row body: the
// step whose decode keeps numbers exact. The row width varies because Go's
// map cost does: a map of exactly 8 entries is full, and the first write
// to it (the number conversion, after the decode) grows it to a table.
func BenchmarkPrepareAppendDecode(b *testing.B) {
	dir := b.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer eng.Close()

	member, err := node.New(node.Config{GroupID: "g", InstanceID: "i", Engine: eng, Directory: directory.New("http://unused.invalid", "", nil)})
	if err != nil {
		b.Fatal(err)
	}

	gate := newTicketGate(nil, nil, admission{})
	caps := defaultTestCaps()
	for _, fields := range []int{8, 12, 24} {
		b.Run(fmt.Sprintf("fields=%d", fields), func(b *testing.B) {
			body := benchAppendBody(1000, fields)
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/state/bench-ns", bytes.NewReader(body))
				w := httptest.NewRecorder()
				if _, _, ok := prepareAppend(w, req, member, gate, caps, "bench-ns"); !ok {
					b.Fatalf("refused: %d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}
