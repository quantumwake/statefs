package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestAppenderAdoptsTheLeaderFromA307 pins OPS-3: a member that no longer
// leads answers 307 with a Location and leader_url. The transport must
// hand that back rather than re-POST the body to the leader itself, so the
// Appender adopts the leader and the next batch goes there once. Before:
// A saw every batch, B saw every batch, and a.url never moved.
func TestAppenderAdoptsTheLeaderFromA307(t *testing.T) {
	var aHits, bHits int32
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&bHits, 1)
		_ = json.NewEncoder(w).Encode(types.AppendResult{Namespace: "ns", RowCount: 1})
	}))
	defer b.Close()
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&aHits, 1)
		w.Header().Set("Location", b.URL+r.URL.Path)
		w.WriteHeader(http.StatusTemporaryRedirect)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "not the leader", "leader": "b", "leader_url": b.URL, "term": 2})
	}))
	defer a.Close()

	c := New("http://directory.invalid", "", nil)
	app := &Appender{c: c, namespace: "ns", url: a.URL}
	for i := 0; i < 2; i++ {
		if _, err := app.Append(context.Background(), []types.Record{{"i": int64(i)}}); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	if got := atomic.LoadInt32(&aHits); got != 1 {
		t.Fatalf("the old leader saw %d POSTs, want 1: every later batch is uploaded there first (twice the upload for the Appender's life)", got)
	}
	if got := atomic.LoadInt32(&bHits); got != 2 {
		t.Fatalf("the leader saw %d POSTs, want 2", got)
	}
	if app.url != b.URL {
		t.Fatalf("appender url = %s, want the leader %s", app.url, b.URL)
	}
}

// TestAppenderNamelessRedirectReResolves: a 307 that names no leader backs
// off and asks the directory, instead of falling into the 401 path.
func TestAppenderNamelessRedirectReResolves(t *testing.T) {
	var routeHits int32
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(types.AppendResult{Namespace: "ns", RowCount: 1})
	}))
	defer live.Close()
	settling := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTemporaryRedirect)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "not the leader"}) // no leader_url yet
	}))
	defer settling.Close()
	dirMux := http.NewServeMux()
	dirMux.HandleFunc("GET /api/v1/cluster/route/ns", func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&routeHits, 1)
		_ = json.NewEncoder(w).Encode(map[string]any{"namespace": "ns", "node_id": "g", "base_url": live.URL, "primary": map[string]any{"base_url": live.URL}})
	})
	directory := httptest.NewServer(dirMux)
	defer directory.Close()

	c := New(directory.URL, "", nil)
	app := &Appender{c: c, namespace: "ns", url: settling.URL}
	if _, err := app.Append(context.Background(), []types.Record{{"a": 1}}); err != nil {
		t.Fatalf("append after a nameless 307: %v", err)
	}
	if atomic.LoadInt32(&routeHits) != 1 || app.url != live.URL {
		t.Fatalf("route hits %d, url %s; want one re-route to %s", routeHits, app.url, live.URL)
	}
}

// A caller that hands New its own *http.Client keeps it exactly as it was:
// the client still follows redirects for whatever else it talks to, and the
// Transport (its connection pool) is shared by the copy New keeps.
func TestNewLeavesTheCallersClientAlone(t *testing.T) {
	hc := &http.Client{Transport: http.DefaultTransport}
	c := New("http://directory.invalid", "", hc)

	if hc.CheckRedirect != nil {
		t.Fatal("New mutated the caller's http.Client: CheckRedirect is set on it")
	}

	if c.HTTP == hc {
		t.Fatal("New kept the caller's *http.Client itself; it must keep a copy")
	}

	if c.HTTP.CheckRedirect == nil {
		t.Fatal("the client New keeps still follows redirects")
	}

	if c.HTTP.Transport != hc.Transport {
		t.Fatal("the copy does not share the caller's Transport")
	}
}

// A caller that brought its own CheckRedirect keeps it, and no copy is made.
func TestNewKeepsACallerSuppliedCheckRedirect(t *testing.T) {
	called := false
	hc := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { called = true; return http.ErrUseLastResponse }}
	c := New("http://directory.invalid", "", hc)

	if c.HTTP != hc {
		t.Fatal("New replaced a client that already had a CheckRedirect")
	}

	_ = c.HTTP.CheckRedirect(nil, nil)
	if !called {
		t.Fatal("the caller's CheckRedirect was replaced")
	}
}
