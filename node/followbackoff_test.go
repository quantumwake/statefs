package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
)

// TestFollowBackoffDoublesToTheCapAndResets pins STAB-REP-7's pacing:
// 200 ms, 400, 800, 1.6 s, 3.2 s, then 5 s for as long as the miss lasts;
// a reset starts over at 200 ms.
func TestFollowBackoffDoublesToTheCapAndResets(t *testing.T) {
	var b followBackoff
	want := []time.Duration{200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond,
		1600 * time.Millisecond, 3200 * time.Millisecond, 5 * time.Second, 5 * time.Second}
	for i, w := range want {
		if got := b.next(); got != w {
			t.Fatalf("delay %d = %v, want %v", i, got, w)
		}
	}

	b.reset()
	if got := b.next(); got != 200*time.Millisecond {
		t.Fatalf("after reset = %v, want 200ms", got)
	}
}

// TestFollowLoopBacksOffAFailingDirectory drives the real followLoop
// against a directory that answers 503 to every group view, and against
// one that answers a headless group, for three seconds each. Fixed 200 ms
// polling made ~15 requests; the backoff (200, 400, 800, 1600 ms, …)
// makes four or five.
func TestFollowLoopBacksOffAFailingDirectory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		serve func(w http.ResponseWriter)
	}{
		{"failing", func(w http.ResponseWriter) { http.Error(w, "directory down", http.StatusServiceUnavailable) }},
		{"headless", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"node_id": "bg", "term": 3, "instances": []cluster.Instance{
				{ID: "bg-b", NodeID: "bg", Role: cluster.RoleReplica, Status: cluster.InstanceActive},
			}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var views atomic.Int64
			mux := http.NewServeMux()
			mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, _ *http.Request) {
				views.Add(1)
				tc.serve(w)
			})
			web := httptest.NewServer(mux)
			defer web.Close()

			root := t.TempDir()
			cfg := engine.DefaultConfig()
			cfg.LocalPath = filepath.Join(root, "blocks")
			cfg.ManifestPath = filepath.Join(root, "statefs.db")
			eng, err := engine.NewEngine(cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer eng.Close()
			n, err := New(Config{GroupID: "bg", InstanceID: "bg-a", Engine: eng, Directory: directory.New(web.URL, "", nil)})
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			n.followLoop(ctx)

			if got := views.Load(); got > 6 {
				t.Fatalf("%s directory: %d group-view requests in 3 s, want at most 6 (fixed 200 ms polling makes ~15)", tc.name, got)
			}
		})
	}
}
