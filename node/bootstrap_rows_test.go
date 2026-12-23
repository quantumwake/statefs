package node

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/node/door"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/manifest"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/replication"
	"github.com/quantumwake/statefs/replication/replicafeedpb"
)

func rowsFrom(start, n int) []types.Record {
	out := make([]types.Record, n)
	for i := range out {
		out[i] = types.Record{"i": int64(start + i)}
	}

	return out
}

// memberConfig seals only when the test says so.
func memberConfig(t *testing.T) engine.Config {
	dir := t.TempDir()
	cfg := engine.DefaultConfig()
	cfg.LocalPath, cfg.ManifestPath = filepath.Join(dir, "blocks"), filepath.Join(dir, "statefs.db")
	cfg.WALEnabled, cfg.WALRetainUnacked = true, true
	cfg.SegmentMaxAge = 0
	return cfg
}

func openMember(t *testing.T, cfg engine.Config) *engine.Engine {
	t.Helper()
	e, err := engine.NewEngine(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = e.Close() })
	return e
}

// serveLeader gives each name three sealed blocks of 20 rows and serves the
// feed.
func serveLeader(t *testing.T, names ...string) (*engine.Engine, cluster.Instance) {
	t.Helper()
	leader := openMember(t, memberConfig(t))
	for _, name := range names {
		for i := range 3 {
			if _, err := leader.Append(context.Background(), name, rowsFrom(20*i, 20)); err != nil {
				t.Fatal(err)
			}
			if _, err := leader.SealTail(context.Background(), name, false); err != nil {
				t.Fatal(err)
			}
		}
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	replicafeedpb.RegisterReplicaFeedServer(gs, replication.NewFeedServer(leader, replication.ServerOptions{}, slog.New(slog.DiscardHandler)))
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	return leader, cluster.Instance{ID: "leader", GRPCAddr: lis.Addr().String()}
}

func wantRows(t *testing.T, e *engine.Engine, name string, n int64) {
	t.Helper()
	for p := int64(0); p < n; p++ {
		page, err := e.Read(context.Background(), name, p, 1)
		if err != nil || len(page.Records) != 1 || page.Records[0]["i"] != p {
			t.Fatalf("%s: position %d gives %v, %v", name, p, page, err)
		}
	}

	if head, err := e.Head(context.Background(), name); err != nil || head != n {
		t.Fatalf("%s: head %d, %v, want %d", name, head, err, n)
	}
}

// TestBootstrapKeepsRowsThatAreOnlyInTheWAL: the follower's WAL ends where a
// block of the leader ends, or in the middle of one. A second pass brings
// nothing.
func TestBootstrapKeepsRowsThatAreOnlyInTheWAL(t *testing.T) {
	ctx := context.Background()
	_, primary := serveLeader(t, "ns")
	for _, tail := range []int{1, 20, 25, 40, 59} {
		cfg := memberConfig(t)
		follower := openMember(t, cfg)
		if _, err := follower.AppendAt(ctx, "ns", rowsFrom(0, tail), 0); err != nil {
			t.Fatal(err)
		}

		boot := &BlockBootstrap{Engine: follower}
		if err := boot.Bootstrap(ctx, primary); err != nil {
			t.Fatal(err)
		}
		wantRows(t, follower, "ns", 60)
		if boot.LastInstalled() == 0 {
			t.Fatalf("tail %d: nothing was installed", tail)
		}
		if err := boot.Bootstrap(ctx, primary); err != nil || boot.LastInstalled() != 0 {
			t.Fatalf("tail %d: the second pass installed %d blocks, %v", tail, boot.LastInstalled(), err)
		}

		if err := follower.Close(); err != nil {
			t.Fatal(err)
		}
		wantRows(t, openMember(t, cfg), "ns", 60)
	}
}

// TestBootstrapFetchesNothingForAWholeMember: rows of the leader's blocks that
// this member has only in its WAL are no reason to fetch them.
func TestBootstrapFetchesNothingForAWholeMember(t *testing.T) {
	ctx := context.Background()
	_, primary := serveLeader(t, "ns")
	follower := openMember(t, memberConfig(t))
	if _, err := follower.AppendAt(ctx, "ns", rowsFrom(0, 60), 0); err != nil {
		t.Fatal(err)
	}

	boot := &BlockBootstrap{Engine: follower}
	if err := boot.Bootstrap(ctx, primary); err != nil || boot.LastInstalled() != 0 {
		t.Fatalf("installed %d blocks, %v", boot.LastInstalled(), err)
	}
	wantRows(t, follower, "ns", 60)
}

// openWithGap makes a member with 60 rows of each name in three blocks, takes
// the middle one out of the names in gaps, as an older version could, and
// opens it again.
func openWithGap(t *testing.T, names, gaps []string) *engine.Engine {
	t.Helper()
	ctx := context.Background()
	cfg := memberConfig(t)
	e := openMember(t, cfg)
	var gone []string
	for _, name := range names {
		for i := range 3 {
			if _, err := e.AppendAt(ctx, name, rowsFrom(20*i, 20), int64(20*i)); err != nil {
				t.Fatal(err)
			}
			if _, err := e.SealTail(ctx, name, false); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, name := range gaps {
		blocks, err := e.SealedBlocks(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		gone = append(gone, blocks[1].ID)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	m, err := manifest.NewSQLiteManifest(cfg.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range gaps { // the files kept for followers would bring the rows back
		if err := os.RemoveAll(filepath.Join(cfg.LocalPath, name, "wal")); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.TombstoneBlocks(ctx, gone); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	return openMember(t, cfg)
}

// TestRepairFillsAGapFromTheLeader: the heads are equal, so only the check of
// the positions sees the gap. The repair brings the one block and leaves the
// whole namespace and the skipped one alone.
func TestRepairFillsAGapFromTheLeader(t *testing.T) {
	ctx := context.Background()
	_, primary := serveLeader(t, "a", "b", "c")
	follower := openWithGap(t, []string{"a", "b", "c"}, []string{"a", "c"})
	if got := follower.NamespacesMissingRows(); len(got) != 2 {
		t.Fatalf("namespaces with missing rows: %v", got)
	}

	boot := &BlockBootstrap{Engine: follower, Skip: func(name string) bool { return name == "c" }}
	if n, err := boot.Repair(ctx, primary); err != nil || n != 1 {
		t.Fatalf("repair installed %d, %v, want 1", n, err)
	}
	wantRows(t, follower, "a", 60)
	wantRows(t, follower, "b", 60)
	if got := follower.NamespacesMissingRows(); len(got) != 1 || got[0] != "c" {
		t.Fatalf("still missing rows: %v", got)
	}

	// The ordinary bootstrap fills it too.
	boot.Skip = nil
	if err := boot.Bootstrap(ctx, primary); err != nil || boot.LastInstalled() != 1 {
		t.Fatalf("bootstrap installed %d, %v, want 1", boot.LastInstalled(), err)
	}
	wantRows(t, follower, "c", 60)
	if n, err := boot.Repair(ctx, primary); err != nil || n != 0 || len(follower.NamespacesMissingRows()) != 0 {
		t.Fatalf("repair of a whole member installed %d, %v", n, err)
	}
}

// TestRepairGoesOnBehindAFailure: the leader cannot read a block of the first
// namespace. The second one is repaired, and the caller gets the error.
func TestRepairGoesOnBehindAFailure(t *testing.T) {
	ctx := context.Background()
	leader, primary := serveLeader(t, "a", "b")
	blocks, err := leader.SealedBlocks(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(leader.Config().LocalPath, blocks[1].Path)); err != nil {
		t.Fatal(err)
	}

	follower := openWithGap(t, []string{"a", "b"}, []string{"a", "b"})
	if n, err := (&BlockBootstrap{Engine: follower}).Repair(ctx, primary); err == nil || n != 1 {
		t.Fatalf("repair installed %d, %v, want 1 and an error", n, err)
	}
	wantRows(t, follower, "b", 60)
	if got := follower.NamespacesMissingRows(); len(got) != 1 || got[0] != "a" {
		t.Fatalf("still missing rows: %v", got)
	}
}

// TestFollowLoopRepairsOnce: the loop asks a leader once in a term, asks again
// after a failure, and asks a new leader.
func TestFollowLoopRepairsOnce(t *testing.T) {
	ctx := context.Background()
	leader, primary := serveLeader(t, "a")
	follower := openWithGap(t, []string{"a"}, []string{"a"})
	n := &Node{eng: follower, log: slog.New(slog.DiscardHandler)}
	n.repairMissingRows(ctx, primary) // no bootstrapper: nothing to ask with
	n.cfg.Bootstrap = &BlockBootstrap{Engine: follower}

	n.repairMissingRows(ctx, cluster.Instance{ID: "gone", GRPCAddr: "127.0.0.1:1"})
	if n.repairedFrom != "" {
		t.Fatal("a failed repair counts as done")
	}

	// This leader does not have the rows either.
	blocks, err := leader.SealedBlocks(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	empty, emptyPrimary := serveLeader(t)
	for _, i := range []int{0, 2} {
		data, meta, err := leader.ReadBlockFile(ctx, "a", blocks[i].ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := empty.InstallBlock(ctx, meta, data); err != nil {
			t.Fatal(err)
		}
	}
	emptyPrimary.ID = "gap"
	var out bytes.Buffer
	n.log = slog.New(slog.NewTextHandler(&out, nil))
	n.repairMissingRows(ctx, emptyPrimary)
	n.repairMissingRows(ctx, emptyPrimary)
	if asked := strings.Count(out.String(), "repair of missing rows done"); asked != 1 {
		t.Fatalf("one leader was asked %d times", asked)
	}
	if len(follower.NamespacesMissingRows()) != 1 || n.repairedFrom != "gap term 0" {
		t.Fatalf("after a leader with the same gap: %v, %q", follower.NamespacesMissingRows(), n.repairedFrom)
	}

	n.repairMissingRows(ctx, primary)
	wantRows(t, follower, "a", 60)
	n.repairMissingRows(ctx, primary)
	if n.repairedFrom != "" {
		t.Fatalf("a whole member remembers %q", n.repairedFrom)
	}
}

// TestAPromotedMemberNamesItsFaults: a member that leads with missing or with
// displaced rows says so, one line for each fault, and a whole member says
// nothing.
func TestAPromotedMemberNamesItsFaults(t *testing.T) {
	const missing, displaced = "do not have every row", "at other positions"
	for name, tc := range map[string]struct {
		gaps, displaced []string
		want            map[string]string
	}{
		"whole":     {},
		"missing":   {gaps: []string{"b"}, want: map[string]string{missing: "count=1 first=[b]"}},
		"displaced": {displaced: []string{"a", "b"}, want: map[string]string{displaced: `count=2 first="[a b]"`}},
		"both": {gaps: []string{"a"}, displaced: []string{"b"},
			want: map[string]string{missing: "count=1 first=[a]", displaced: "count=1 first=[b]"}},
	} {
		t.Run(name, func(t *testing.T) {
			eng := openWithGap(t, []string{"a", "b"}, tc.gaps)
			if len(tc.displaced) > 0 {
				eng = withDisplacedRows(t, eng, tc.displaced)
			}
			var out bytes.Buffer
			log := slog.New(slog.NewTextHandler(&out, nil))
			n := &Node{eng: eng, log: log, door: door.New(), feed: replication.NewFeedServer(eng, replication.ServerOptions{}, log)}
			n.enactPromotion(context.Background(), 3)
			if got := strings.Count(out.String(), "level=ERROR"); got != len(tc.want) {
				t.Fatalf("%d errors, want %d: %s", got, len(tc.want), out.String())
			}
			for _, line := range strings.Split(out.String(), "\n") {
				for fault, names := range tc.want {
					if strings.Contains(line, fault) != strings.Contains(line, names) {
						t.Errorf("want %q beside %q: %s", names, fault, line)
					}
				}
			}
			for fault := range tc.want {
				if !strings.Contains(out.String(), fault) {
					t.Errorf("no line says %q: %s", fault, out.String())
				}
			}
		})
	}
}

// withDisplacedRows opens the member again with one more block in each name
// that has more rows than positions, as an older version could leave it.
func withDisplacedRows(t *testing.T, e *engine.Engine, names []string) *engine.Engine {
	t.Helper()
	cfg := e.Config()
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	m, err := manifest.NewSQLiteManifest(cfg.ManifestPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := m.InsertBlock(context.Background(), &types.Block{
			ID: "displaced-" + name, Namespace: name, Path: name + "/blocks/displaced", RowStart: 60, RowEnd: 79, RowCount: 25,
			Status: types.BlockStatusActive, Tier: types.TierLocal,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	return openMember(t, cfg)
}

// TestAFollowerWithAGapRepairsItself drives the real follow loop. The heads of
// the two members are equal, so the feed has nothing to send.
func TestAFollowerWithAGapRepairsItself(t *testing.T) {
	_, primary := serveLeader(t, "a")
	primary.Role, primary.Status = cluster.RolePrimary, cluster.InstanceActive
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(directory.GroupView{NodeID: "g", Instances: []cluster.Instance{primary}})
	})
	web := httptest.NewServer(mux)
	defer web.Close()

	follower := openWithGap(t, []string{"a"}, []string{"a"})
	n, err := New(Config{GroupID: "g", InstanceID: "follower", Engine: follower, Directory: directory.New(web.URL, "", nil),
		Bootstrap: &BlockBootstrap{Engine: follower}})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); n.followLoop(ctx) }()
	for len(follower.NamespacesMissingRows()) > 0 && ctx.Err() == nil {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	wantRows(t, follower, "a", 60)
}
