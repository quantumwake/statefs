package node

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
)

// stubDirectory is a scripted referee: a tiny HTTP server whose heartbeat
// answer we control from the test. Three modes:
//
//	answer "PRIMARY, term 2"  — normal life
//	answer nothing (HTTP 500) — the partition: transport silence
//	answer "REPLICA, term 3"  — you were replaced while unreachable
//
// This is what lets the zombie scenario (S9) run in milliseconds with no
// database: the lease only cares about whether acks arrive.
type stubDirectory struct {
	mode atomic.Int32 // 0 = primary@2, 1 = silent, 2 = replica@3
	url  string
}

const (
	modePrimary int32 = iota
	modeSilent
	modeDeposed
)

func newStubDirectory(t *testing.T) *stubDirectory {
	t.Helper()
	s := &stubDirectory{}

	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }

	mux.HandleFunc("POST /api/v1/cluster/register", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]string{"status": "registered"})
	})
	mux.HandleFunc("POST /api/v1/cluster/instances/register", func(w http.ResponseWriter, r *http.Request) {
		ok(w, map[string]string{"status": "registered"})
	})
	mux.HandleFunc("POST /api/v1/cluster/instances/{id}/heartbeat", func(w http.ResponseWriter, r *http.Request) {
		switch s.mode.Load() {
		case modeSilent:
			w.WriteHeader(http.StatusInternalServerError) // reads as transport silence
		case modeDeposed:
			ok(w, cluster.HeartbeatAck{Role: cluster.RoleReplica, Term: 3})
		default:
			ok(w, cluster.HeartbeatAck{Role: cluster.RolePrimary, Term: 2})
		}
	})
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, r *http.Request) {
		// After the deposal, someone else leads (at an address nobody
		// answers — the follower will keep retrying, which is fine here).
		v := map[string]any{"node_id": r.PathValue("id"), "term": 3, "instances": []cluster.Instance{
			{ID: "other", NodeID: r.PathValue("id"), Role: cluster.RolePrimary,
				Status: cluster.InstanceActive, BaseURL: "http://10.9.9.9:1", GRPCAddr: "10.9.9.9:1"},
		}}
		ok(w, v)
	})
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/terms/{term}", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no ledger", http.StatusNotFound) // gate adopts with a warning
	})

	web := httptest.NewServer(mux)
	t.Cleanup(web.Close)
	s.url = web.URL
	return s
}

// TestZombieLease is the S9 oracle: a leader that stops hearing from the
// directory must shut its own door BEFORE the directory could replace it —
// and the first answer that gets through decides blip vs replaced.
func TestZombieLease(t *testing.T) {
	stub := newStubDirectory(t)
	ctx := context.Background()

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	eng, err := engine.NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = eng.Close() })

	n, err := New(Config{
		GroupID: "zg", InstanceID: "zg-a", BaseURL: "http://10.9.9.1:9000",
		Engine: eng, Directory: directory.New(stub.url, "", nil),
		HeartbeatInterval: 50 * time.Millisecond,
		LeaseTTL:          400 * time.Millisecond, // small, so the test runs in ms
		Logger:            quiet,
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := n.Start(ctx); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = n.Close() })

	// Life is good: acks say PRIMARY, the door opens, writes land.
	await(t, "promotion", 5*time.Second, func() bool { return n.Role() == RolePrimary && n.Door() == door.Open })
	if _, err := n.Append(ctx, "z", []types.Record{{"i": int64(0)}}); err != nil {
		t.Fatalf("append while leading: %v", err)
	}

	// The partition: acks stop. Within LeaseTTL the node must fence ITSELF.
	stub.mode.Store(modeSilent)
	await(t, "self-fence on lease expiry", 3*time.Second, func() bool { return n.Door() == door.SelfFenced })

	// A fenced door refuses with "ask the directory" — it cannot name a
	// successor it cannot see.
	_, err = n.Append(ctx, "z", []types.Record{{"i": int64(1)}})
	var re *RefusalError
	if !errors.As(err, &re) || re.Refusal.Kind != door.KindReResolve {
		t.Fatalf("fenced refusal = %v, want ReResolve", err)
	}

	// THE BLIP: acks resume saying "still PRIMARY". The door reopens;
	// total damage was the pause.
	stub.mode.Store(modePrimary)
	await(t, "blip reopen", 3*time.Second, func() bool { return n.Door() == door.Open })
	if _, err := n.Append(ctx, "z", []types.Record{{"i": int64(2)}}); err != nil {
		t.Fatalf("append after blip: %v", err)
	}

	// Second partition, but this time the answer is "you were replaced":
	// demote, follow, and redirect writers at whoever leads now.
	stub.mode.Store(modeSilent)
	await(t, "second self-fence", 3*time.Second, func() bool { return n.Door() == door.SelfFenced })

	stub.mode.Store(modeDeposed)
	await(t, "deposed -> follower", 3*time.Second, func() bool {
		return n.Role() == RoleFollower && n.Term() == 3
	})

	_, err = n.Append(ctx, "z", []types.Record{{"i": int64(3)}})
	if !errors.As(err, &re) {
		t.Fatalf("deposed append = %v, want a refusal", err)
	}
}
