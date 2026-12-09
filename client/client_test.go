package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// stubMember serves a fixed 250-row namespace over the member read API.
func stubMember(t *testing.T, total int64) *httptest.Server {
	t.Helper()

	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		limit, _ := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64)

		res := types.ReadResult{TotalRows: total}
		for i := offset; i < offset+limit && i < total; i++ {
			res.Records = append(res.Records, types.Record{"i": i})
		}

		res.NextOffset = offset + int64(len(res.Records))
		res.HasMore = res.NextOffset < total
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	}))
}

// TestScanStreamsInOrder: pages arrive in order, cover exactly [start,end),
// and no page exceeds the page size (streaming, not one big pull).
func TestScanStreamsInOrder(t *testing.T) {
	srv := stubMember(t, 250)
	defer srv.Close()

	c := New("", "", nil)
	var got []int64
	pages := 0

	rows, err := c.Scan(context.Background(), srv.URL, "ns", ScanOptions{Start: 10, End: 210, Page: 64},
		func(offset int64, records []types.Record) error {
			pages++
			if len(records) > 64 {
				t.Fatalf("page of %d rows exceeds the page size", len(records))
			}

			for k, rec := range records {
				if rec["i"].(int64) != offset+int64(k) {
					t.Fatalf("row at %d+%d carries %v (%T)", offset, k, rec["i"], rec["i"])
				}

				got = append(got, rec["i"].(int64))
			}

			return nil
		})
	if err != nil {
		t.Fatal(err)
	}

	if rows != 200 || len(got) != 200 || got[0] != 10 || got[199] != 209 {
		t.Fatalf("scan delivered %d rows [%d..%d], want 200 [10..209]", rows, got[0], got[len(got)-1])
	}

	if pages < 4 {
		t.Fatalf("scan used %d pages — expected paging, not one pull", pages)
	}
}

// TestScanUnboundedPinsHead: End<=0 pins the range to the head at scan
// start, so the scan terminates even though the server always has rows.
func TestScanUnboundedPinsHead(t *testing.T) {
	srv := stubMember(t, 250)
	defer srv.Close()

	c := New("", "", nil)
	rows, err := c.Scan(context.Background(), srv.URL, "ns", ScanOptions{Page: 100},
		func(int64, []types.Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	if rows != 250 {
		t.Fatalf("unbounded scan delivered %d rows, want 250 (head at start)", rows)
	}
}

// recordingMember is stubMember with a log: it records every read request's
// query and how many times it served each row, so a test can assert both
// what the client asked for and that nothing it was served was thrown away.
type recordingMember struct {
	server *httptest.Server
	mu     sync.Mutex
	asks   []url.Values
	served map[int64]int // absolute row position -> times the stub sent it
}

func newRecordingMember(t *testing.T, total int64) *recordingMember {
	t.Helper()
	rec := &recordingMember{served: map[int64]int{}}
	rec.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		limit, _ := strconv.ParseInt(r.URL.Query().Get("limit"), 10, 64)

		res := types.ReadResult{TotalRows: total}
		rec.mu.Lock()
		rec.asks = append(rec.asks, r.URL.Query())
		for i := offset; i < offset+limit && i < total; i++ {
			res.Records = append(res.Records, types.Record{"i": i})
			rec.served[i]++
		}
		rec.mu.Unlock()

		res.NextOffset = offset + int64(len(res.Records))
		res.HasMore = res.NextOffset < total
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(rec.server.Close)

	return rec
}

// TestScanUnboundedLearnsHeadWithoutRows: an unbounded scan must learn the
// head with a zero-limit request, never by fetching a page of rows and
// discarding it. A discarded page is a whole sealed block decoded on the
// member for nothing — the same defect class that OOM-killed a member
// through Head on 2026-09-18 (see the Head doc comment in named.go).
func TestScanUnboundedLearnsHeadWithoutRows(t *testing.T) {
	member := newRecordingMember(t, 250)

	c := New("", "", nil)
	yielded := map[int64]int{}
	rows, err := c.Scan(context.Background(), member.server.URL, "ns", ScanOptions{Page: 64},
		func(offset int64, records []types.Record) error {
			for _, rec := range records {
				yielded[rec["i"].(int64)]++
			}

			return nil
		})
	if err != nil {
		t.Fatal(err)
	}

	if rows != 250 {
		t.Fatalf("unbounded scan delivered %d rows, want 250", rows)
	}

	if len(member.asks) == 0 {
		t.Fatal("the stub was never asked for anything")
	}

	if got := member.asks[0].Get("limit"); got != "0" {
		t.Fatalf("first request asked for limit=%q, want %q: a scan must learn the head "+
			"without rows, since any non-zero limit decodes a whole block on the member", got, "0")
	}

	// Nothing the member served may be thrown away: every row it sent must
	// have reached fn exactly once.
	for row, times := range member.served {
		if times != 1 {
			t.Fatalf("row %d was served %d times, want 1 (a re-fetched row is a discarded page)", row, times)
		}

		if yielded[row] != 1 {
			t.Fatalf("row %d was served but yielded %d times, want 1 (discarded)", row, yielded[row])
		}
	}

	if len(yielded) != 250 || len(member.served) != 250 {
		t.Fatalf("served %d rows and yielded %d, want 250 of each", len(member.served), len(yielded))
	}
}

// TestScanEmptyNamespace: an unbounded scan of an empty namespace makes the
// one zero-limit head request and stops, without ever calling fn.
func TestScanEmptyNamespace(t *testing.T) {
	member := newRecordingMember(t, 0)

	c := New("", "", nil)
	rows, err := c.Scan(context.Background(), member.server.URL, "ns", ScanOptions{},
		func(int64, []types.Record) error {
			t.Fatal("fn called for an empty namespace")
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}

	if rows != 0 {
		t.Fatalf("scan of an empty namespace delivered %d rows, want 0", rows)
	}

	if len(member.asks) != 1 {
		t.Fatalf("scan of an empty namespace made %d requests, want 1", len(member.asks))
	}
}

// TestScanEndBeyondHead: an explicit End past the readable head stops at the
// head and still delivers every row below it.
func TestScanEndBeyondHead(t *testing.T) {
	member := newRecordingMember(t, 250)

	c := New("", "", nil)
	rows, err := c.Scan(context.Background(), member.server.URL, "ns", ScanOptions{Start: 200, End: 10_000, Page: 64},
		func(int64, []types.Record) error { return nil })
	if err != nil {
		t.Fatal(err)
	}

	if rows != 50 {
		t.Fatalf("scan [200,10000) delivered %d rows, want 50 (the head is 250)", rows)
	}
}
