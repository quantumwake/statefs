package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/ticket"
	"github.com/quantumwake/statefs/pkg/types"
)

// movedRig is a namespace that moved: the old member answers wrong_group, and
// the directory names the new one.
type movedRig struct {
	old, live          *httptest.Server
	oldHits, liveHits  atomic.Int32
	routeHits          atomic.Int32
	client             *Client
	stillOld, plain421 bool
}

func newMovedRig(t *testing.T) *movedRig {
	t.Helper()
	r := &movedRig{}
	r.old = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.oldHits.Add(1)
		w.WriteHeader(http.StatusMisdirectedRequest)
		if r.plain421 {
			_, _ = w.Write([]byte(`a gateway's own 421`))
			return
		}
		_, _ = w.Write([]byte(`{"error":"another group","code":"wrong_group"}`))
	}))
	t.Cleanup(r.old.Close)
	r.live = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.liveHits.Add(1)
		if req.Method == http.MethodGet && req.URL.Query().Get("x") != "1" {
			http.Error(w, "the query was lost", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(types.AppendResult{Namespace: "ns", RowCount: 1})
	}))
	t.Cleanup(r.live.Close)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cluster/route/ns", func(w http.ResponseWriter, _ *http.Request) {
		r.routeHits.Add(1)
		url := r.live.URL
		if r.stillOld {
			url = r.old.URL
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g", "base_url": url,
			"primary": map[string]any{"base_url": url}})
	})
	mux.HandleFunc("GET /auth/ticket", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "ticket minting not enabled", http.StatusNotFound)
	})
	directory := httptest.NewServer(mux)
	t.Cleanup(directory.Close)
	r.client = New(directory.URL, "", nil)
	r.client.Bearer = "customer-jwt"
	return r
}

func TestAppendFollowsAMove(t *testing.T) {
	r := newMovedRig(t)
	app := &Appender{c: r.client, namespace: "ns", url: r.old.URL}
	for range 2 { // the second append goes to the new group at once
		if res, err := app.Append(context.Background(), []types.Record{{"a": 1}}); err != nil || res.RowCount != 1 {
			t.Fatalf("append: %+v, %v", res, err)
		}
	}

	if r.oldHits.Load() != 1 || r.liveHits.Load() != 2 {
		t.Fatalf("old = %d, live = %d, want 1 and 2", r.oldHits.Load(), r.liveHits.Load())
	}
}

// The directory still names the old group: the client stops, and reports it.
func TestAppendDoesNotLoopOnAMove(t *testing.T) {
	r := newMovedRig(t)
	r.stillOld = true
	app := &Appender{c: r.client, namespace: "ns", url: r.old.URL}
	_, err := app.Append(context.Background(), []types.Record{{"a": 1}})
	if err == nil || !strings.Contains(err.Error(), "another group") {
		t.Fatalf("err = %v, want the refusal of the member", err)
	}

	if r.oldHits.Load() != 2 {
		t.Fatalf("old = %d, want one retry", r.oldHits.Load())
	}
}

// A 421 that is not ours is an error, not a move.
func TestAppendReportsAnother421(t *testing.T) {
	r := newMovedRig(t)
	r.plain421 = true
	app := &Appender{c: r.client, namespace: "ns", url: r.old.URL}
	_, err := app.Append(context.Background(), []types.Record{{"a": 1}})
	if err == nil || !strings.Contains(err.Error(), "421") || r.oldHits.Load() != 1 || r.routeHits.Load() != 0 {
		t.Fatalf("err = %v, old = %d, route = %d", err, r.oldHits.Load(), r.routeHits.Load())
	}
}

func TestReadsFollowAMove(t *testing.T) {
	r := newMovedRig(t)
	ctx := context.Background()
	var out types.AppendResult
	if err := r.client.getJSONData(ctx, r.old.URL+"/api/v1/state/ns?x=1", "ns", &out); err != nil || out.RowCount != 1 {
		t.Fatalf("GET: %+v, %v", out, err)
	}

	if err := r.client.postJSONData(ctx, r.old.URL+"/api/v1/index/ns/v/search", "ns", map[string]int{"k": 1}, &out); err != nil {
		t.Fatalf("POST: %v", err)
	}

	r.stillOld = true
	before := r.oldHits.Load()
	err := r.client.getJSONData(ctx, r.old.URL+"/api/v1/state/ns?x=1", "ns", &out)
	if err == nil || !strings.Contains(err.Error(), "another group") || r.oldHits.Load()-before != 2 {
		t.Fatalf("a directory that names the old group: %v after %d requests", err, r.oldHits.Load()-before)
	}
}

// A caller that holds the address of the old group pays for the move once for
// each call, not once for each page.
func TestScanFollowsAMoveOnce(t *testing.T) {
	const total = 100
	var oldHits, liveHits, mints atomic.Int32
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		oldHits.Add(1)
		w.WriteHeader(http.StatusMisdirectedRequest)
		_, _ = w.Write([]byte(`{"error":"another group","code":"wrong_group"}`))
	}))
	defer old.Close()
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		liveHits.Add(1)
		offset, _ := strconv.Atoi(req.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(req.URL.Query().Get("limit"))
		records := []types.Record{}
		for i := offset; i < min(offset+limit, total); i++ {
			records = append(records, types.Record{"i": i})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"records": records, "total_rows": total})
	}))
	defer live.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cluster/route/ns", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g", "base_url": live.URL,
			"primary": map[string]any{"base_url": live.URL}})
	})
	mux.HandleFunc("GET /auth/ticket", func(w http.ResponseWriter, _ *http.Request) {
		mints.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"ticket": "e30.AAAA", "exp": time.Now().Add(5 * time.Minute).Unix()})
	})
	directory := httptest.NewServer(mux)
	defer directory.Close()

	c := New(directory.URL, "", nil)
	c.Bearer = "customer-jwt"
	next := int64(0)
	n, err := c.Scan(context.Background(), old.URL, "ns", ScanOptions{Page: 10}, func(offset int64, records []types.Record) error {
		if offset != next {
			t.Errorf("page at %d, want %d", offset, next)
		}
		next += int64(len(records))
		return nil
	})
	if err != nil || n != total {
		t.Fatalf("scan: %d rows, %v", n, err)
	}

	// The head and the first page each ask the old group; the other 9 pages do not.
	if oldHits.Load() != 2 || liveHits.Load() != 11 || mints.Load() != 3 {
		t.Fatalf("old = %d, live = %d, tickets = %d, want 2, 11 and 3: the first ticket, and one for each refusal",
			oldHits.Load(), liveHits.Load(), mints.Load())
	}
}

// After a move the ticket that names the old group must go: the new group
// refuses it too.
func TestAMoveTakesANewTicket(t *testing.T) {
	var mints atomic.Int32
	var live *httptest.Server
	refuse := func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusMisdirectedRequest)
		_, _ = w.Write([]byte(`{"error":"another group","code":"wrong_group"}`))
	}
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { refuse(w) }))
	defer old.Close()
	live = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.HasPrefix(req.Header.Get(ticket.HeaderTicket), "bmV3.") {
			refuse(w)
			return
		}
		_ = json.NewEncoder(w).Encode(types.AppendResult{Namespace: "ns", RowCount: 1})
	}))
	defer live.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cluster/route/ns", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g", "base_url": live.URL})
	})
	mux.HandleFunc("GET /auth/ticket", func(w http.ResponseWriter, _ *http.Request) {
		raw := "b2xk.AAAA" // the first ticket names the old group
		if mints.Add(1) > 1 {
			raw = "bmV3.AAAA"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ticket": raw, "exp": time.Now().Add(5 * time.Minute).Unix()})
	})
	directory := httptest.NewServer(mux)
	defer directory.Close()

	c := New(directory.URL, "", nil)
	c.Bearer = "customer-jwt"
	app := &Appender{c: c, namespace: "ns", url: old.URL}
	if _, err := app.Append(context.Background(), []types.Record{{"a": 1}}); err != nil {
		t.Fatalf("append: %v", err)
	}
}

// A tail that the old group refuses: the client forgets the group, so its next
// connection asks the directory.
func TestATailForgetsTheOldGroup(t *testing.T) {
	r := newMovedRig(t)
	if _, err := r.client.Events(context.Background(), r.old.URL, "ns", EventsOptions{},
		func(int64, []types.Record) error { return nil }); err == nil || !strings.Contains(err.Error(), "421") {
		t.Fatalf("err = %v, want the 421", err)
	}

	if r.routeHits.Load() != 1 {
		t.Fatalf("route = %d, want the directory asked again", r.routeHits.Load())
	}
}

// A proxy that opened the stream before it learned that the ticket names the
// old group can only say so in the last frame. The next connection then needs
// a new ticket. Another "moved" (a truncation) keeps the ticket.
func TestAStreamThatEndsForAnOldTicketTakesANewOne(t *testing.T) {
	for reason, want := range map[string]int32{"wrong_group": 2, "not_here": 1} {
		var mints atomic.Int32
		stream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("event: moved\ndata: {\"reason\":\"" + reason + "\"}\n\n"))
		}))
		defer stream.Close()
		mux := http.NewServeMux()
		mux.HandleFunc("GET /auth/ticket", func(w http.ResponseWriter, _ *http.Request) {
			mints.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"ticket": "b2xk.AAAA", "exp": time.Now().Add(5 * time.Minute).Unix()})
		})
		directory := httptest.NewServer(mux)
		defer directory.Close()

		c := New(directory.URL, "", nil)
		c.Bearer = "customer-jwt"
		for range 2 {
			if _, err := c.Events(context.Background(), stream.URL, "ns", EventsOptions{}, func(int64, []types.Record) error { return nil }); err != nil {
				t.Fatal(err)
			}
		}
		if mints.Load() != want {
			t.Errorf("%s: %d tickets for two connections, want %d", reason, mints.Load(), want)
		}
	}
}
