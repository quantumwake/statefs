package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/grpc"

	"github.com/quantumwake/statefs/node"
	"github.com/quantumwake/statefs/pkg/clustercred"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

const transferToken = "transfer-token"

// newTransferEngine builds a WAL engine that seals every 10 rows.
func newTransferEngine(t *testing.T) *engine.Engine {
	t.Helper()

	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.MaxRowsPerFile = 10
	cfg.SegmentMaxAge = 0

	eng, err := engine.NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

// transferServer serves the transfer routes over eng. leader and cordoned
// are what the member would answer.
func transferServer(t *testing.T, eng *engine.Engine, leader, cordoned bool) *httptest.Server {
	t.Helper()

	boot := &node.BlockBootstrap{Engine: eng}
	mux := http.NewServeMux()
	registerTransferRoutes(mux, transferDeps{
		Engine:   eng,
		IsLeader: func() bool { return leader },
		Cordoned: func(string) bool { return cordoned },
		Import:   boot.ImportNamespace,
		Blocks:   eng.SealedBlocks,
	}, transferToken)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// postTransfer posts body to path with token (empty: no header) and decodes the answer.
func postTransfer(t *testing.T, server *httptest.Server, path, token, body string) (int, map[string]any) {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, server.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}

	if token != "" {
		req.Header.Set(clustercred.Header, token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}

	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestTransferRoutesRefuse(t *testing.T) {
	eng := newTransferEngine(t)
	ok := transferServer(t, eng, true, true)
	follower := transferServer(t, eng, false, true)
	uncordoned := transferServer(t, eng, true, false)

	cases := []struct {
		name   string
		server *httptest.Server
		path   string
		token  string
		body   string
		want   int
	}{
		{"prepare, no token", ok, "/admin/transfer/prepare/a", "", `{"kind":"move"}`, 401},
		{"import, no token", ok, "/admin/transfer/import/a", "", `{"source":"127.0.0.1:1","head":0}`, 401},
		{"prepare, wrong token", ok, "/admin/transfer/prepare/a", "bad", `{"kind":"move"}`, 401},
		{"prepare, not leader", follower, "/admin/transfer/prepare/a", transferToken, `{"kind":"move"}`, 409},
		{"import, not leader", follower, "/admin/transfer/import/a", transferToken, `{"source":"127.0.0.1:1","head":0}`, 409},
		{"move without cordon", uncordoned, "/admin/transfer/prepare/a", transferToken, `{"kind":"move"}`, 409},
		{"bad kind", ok, "/admin/transfer/prepare/a", transferToken, `{"kind":"copy"}`, 400},
		{"no kind", ok, "/admin/transfer/prepare/a", transferToken, `{}`, 400},
		{"not json", ok, "/admin/transfer/prepare/a", transferToken, `nope`, 400},
		{"bad namespace", ok, "/admin/transfer/prepare/a%01b", transferToken, `{"kind":"move"}`, 400},
		{"import, no source", ok, "/admin/transfer/import/a", transferToken, `{"head":0}`, 400},
		{"import, scheme in source", ok, "/admin/transfer/import/a", transferToken, `{"source":"http://h:80","head":0}`, 400},
		{"import, path in source", ok, "/admin/transfer/import/a", transferToken, `{"source":"h:80/x","head":0}`, 400},
		{"import, no port", ok, "/admin/transfer/import/a", transferToken, `{"source":"h","head":0}`, 400},
		{"import, no head", ok, "/admin/transfer/import/a", transferToken, `{"source":"h:80"}`, 400},
		{"import, negative head", ok, "/admin/transfer/import/a", transferToken, `{"source":"h:80","head":-1}`, 400},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if status, out := postTransfer(t, c.server, c.path, c.token, c.body); status != c.want {
				t.Fatalf("status %d (%v), want %d", status, out, c.want)
			}
		})
	}
}

// A clone needs no cordon.
func TestPrepareCloneNeedsNoCordon(t *testing.T) {
	eng := newTransferEngine(t)
	if _, err := eng.Append(context.Background(), "a", []types.Record{{"i": 1}}); err != nil {
		t.Fatal(err)
	}

	status, out := postTransfer(t, transferServer(t, eng, true, false), "/admin/transfer/prepare/a", transferToken, `{"kind":"clone"}`)
	if status != 200 || out["head"] != float64(1) || out["watermark"] != float64(1) || out["kind"] != "clone" {
		t.Fatalf("status %d, %v", status, out)
	}
}

// TestPrepareThenImportMovesANamespace: the happy path between two engines,
// and a source that took a write after prepare is refused with 409.
func TestPrepareThenImportMovesANamespace(t *testing.T) {
	ctx := context.Background()
	source := newTransferEngine(t)
	target := newTransferEngine(t)
	for i := 0; i < 23; i++ {
		if _, err := source.Append(ctx, "mv", []types.Record{{"i": int64(i)}}); err != nil {
			t.Fatal(err)
		}
	}

	status, prep := postTransfer(t, transferServer(t, source, true, true), "/admin/transfer/prepare/mv", transferToken, `{"kind":"move"}`)
	if status != 200 || prep["head"] != float64(23) || prep["watermark"] != float64(23) {
		t.Fatalf("prepare: %d %v", status, prep)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, replication.NewFeedServer(source, replication.ServerOptions{}, slog.Default()))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	tserver := transferServer(t, target, true, false)
	body := `{"source":"` + lis.Addr().String() + `","head":23}`
	status, out := postTransfer(t, tserver, "/admin/transfer/import/mv", transferToken, body)
	if status != 200 || out["head"] != float64(23) || out["done"] != true {
		t.Fatalf("import: %d %v", status, out)
	}

	// The source takes a write after prepare and seals it (the freeze is
	// lifted first, as lifting the cordon would): a repeat import that still
	// expects 23 rows is refused.
	source.ReleaseTransfer("mv")
	if _, err := source.Append(ctx, "mv", []types.Record{{"i": int64(23)}}); err != nil {
		t.Fatal(err)
	}

	if _, err := source.SealTail(ctx, "mv", false); err != nil {
		t.Fatal(err)
	}

	status, out = postTransfer(t, tserver, "/admin/transfer/import/mv", transferToken, body)
	if status != 409 {
		t.Fatalf("import after a late write: %d %v, want 409", status, out)
	}

	// A source that cannot be reached is a 502.
	status, out = postTransfer(t, transferServer(t, newTransferEngine(t), true, false), "/admin/transfer/import/mv", transferToken,
		`{"source":"127.0.0.1:1","head":5}`)
	if status != 502 {
		t.Fatalf("unreachable source: %d %v, want 502", status, out)
	}
}

// gapDeps serves the prepare route over a block list with a hole, as when a
// tiered block is left out of SealedBlocks.
func gapServer(t *testing.T, eng *engine.Engine, blocks []*types.Block) *httptest.Server {
	t.Helper()

	mux := http.NewServeMux()
	registerTransferRoutes(mux, transferDeps{
		Engine:   eng,
		IsLeader: func() bool { return true },
		Cordoned: func(string) bool { return true },
		Blocks:   func(context.Context, string) ([]*types.Block, error) { return blocks, nil },
	}, transferToken)

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

// TestPrepareRefusesBlocksWithAGap: the head is 30 but the list has no block
// for rows 10-19, so a copy would lose them. Both a gap below the newest
// block and a short list are 409 for a move.
func TestPrepareRefusesBlocksWithAGap(t *testing.T) {
	eng := newTransferEngine(t)
	for i := 0; i < 30; i++ {
		if _, err := eng.Append(context.Background(), "gap", []types.Record{{"i": int64(i)}}); err != nil {
			t.Fatal(err)
		}
	}

	b := func(from, to int64) *types.Block { return &types.Block{RowStart: from, RowEnd: to} }
	for name, blocks := range map[string][]*types.Block{
		"gap below the newest block": {b(0, 9), b(20, 29)},
		"short list":                 {b(0, 9), b(10, 19)},
	} {
		status, out := postTransfer(t, gapServer(t, eng, blocks), "/admin/transfer/prepare/gap", transferToken, `{"kind":"move"}`)
		if status != 409 {
			t.Fatalf("%s: status %d %v, want 409", name, status, out)
		}
	}
}

// TestLateAppendIsRefusedAfterPrepare: a write that reaches the engine after
// a move's prepare gets the cordoned answer (423), and lands after the cordon
// is lifted.
func TestLateAppendIsRefusedAfterPrepare(t *testing.T) {
	ctx := context.Background()
	eng := newTransferEngine(t)
	if _, err := eng.Append(ctx, "late", []types.Record{{"i": 1}}); err != nil {
		t.Fatal(err)
	}

	status, _ := postTransfer(t, transferServer(t, eng, true, true), "/admin/transfer/prepare/late", transferToken, `{"kind":"move"}`)
	if status != 200 {
		t.Fatalf("prepare: %d", status)
	}

	_, err := eng.Append(ctx, "late", []types.Record{{"i": 2}})
	rec := httptest.NewRecorder()
	writeAppendError(rec, httptest.NewRequest(http.MethodPost, "/", nil), err)
	if rec.Code != http.StatusLocked {
		t.Fatalf("late append: err %v, status %d, want 423", err, rec.Code)
	}

	eng.ReleaseTransfer("late")
	if _, err := eng.Append(ctx, "late", []types.Record{{"i": 2}}); err != nil {
		t.Fatalf("append after unfreeze: %v", err)
	}
}

// TestStaleCordonPullDoesNotLiftTheFreeze: the reviewer's sequence. Prepare
// freezes; a settings pull whose snapshot predates the cordon applies
// SetCordon(ns, false); the next append must still refuse. Only the release
// route reopens the namespace.
func TestStaleCordonPullDoesNotLiftTheFreeze(t *testing.T) {
	ctx := context.Background()
	eng := newTransferEngine(t)
	member := newCapsTestMember(t, eng)
	if _, err := eng.Append(ctx, "stale", []types.Record{{"i": 1}}); err != nil {
		t.Fatal(err)
	}

	server := transferServer(t, eng, true, true)
	if status, _ := postTransfer(t, server, "/admin/transfer/prepare/stale", transferToken, `{"kind":"move"}`); status != 200 {
		t.Fatalf("prepare: %d", status)
	}

	member.SetCordon("stale", false) // the stale pull
	if _, err := eng.Append(ctx, "stale", []types.Record{{"i": 2}}); !errors.Is(err, engine.ErrNamespaceFrozen) {
		t.Fatalf("append after a stale pull: %v, want ErrNamespaceFrozen", err)
	}

	if status, _ := postTransfer(t, server, "/admin/transfer/release/stale", "", ``); status != 401 {
		t.Fatalf("release without a token: %d, want 401", status)
	}

	// Release works on a member that is not the leader, and twice.
	follower := transferServer(t, eng, false, false)
	for i := 0; i < 2; i++ {
		status, out := postTransfer(t, follower, "/admin/transfer/release/stale", transferToken, ``)
		if status != 200 || out["frozen"] != false {
			t.Fatalf("release %d: %d %v", i, status, out)
		}
	}

	if _, err := eng.Append(ctx, "stale", []types.Record{{"i": 2}}); err != nil {
		t.Fatalf("append after release: %v", err)
	}
}
