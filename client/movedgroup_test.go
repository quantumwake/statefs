package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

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
	if _, err := app.Append(context.Background(), []types.Record{{"a": 1}}); err == nil {
		t.Fatal("the append passed")
	}

	if r.oldHits.Load() != 5 {
		t.Fatalf("old = %d, want 5 attempts", r.oldHits.Load())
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
