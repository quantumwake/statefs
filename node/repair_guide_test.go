package node

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/engine"
	"github.com/quantumwake/statefs/pkg/wal"
)

// caseC answers the commands of case C in docs/guides/damaged-wal-file.md.
func caseC(t *testing.T) string {
	t.Helper()
	guide, err := os.ReadFile("../docs/guides/damaged-wal-file.md")
	if err != nil {
		t.Fatal(err)
	}
	section := regexp.MustCompile("(?ms)^### Case C:.*?^```sh\n(.*?)^```").FindSubmatch(guide)
	if section == nil {
		t.Fatal("the guide has no commands under case C")
	}

	return string(section[1])
}

func moveAway(t *testing.T, file, safe string) {
	t.Helper()
	sh := exec.Command("sh", "-e", "-c", caseC(t))
	sh.Env = append(os.Environ(), "FILE="+file, "SAFE="+safe)
	if said, err := sh.CombinedOutput(); err != nil || !strings.Contains(string(said), "the file is gone") {
		t.Fatalf("%v: %s", err, said)
	}
}

// lockedBuffer is a log that a running member writes and a test reads.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// runFollower opens a member on cfg and follows the leader, as a started
// process does. stop is its planned stop.
func runFollower(t *testing.T, cfg engine.Config, primary cluster.Instance) (e *engine.Engine, log *lockedBuffer, stop func()) {
	t.Helper()
	log = &lockedBuffer{}
	logger := slog.New(slog.NewTextHandler(log, nil))
	e, err := engine.NewEngine(cfg, logger)
	if err != nil {
		t.Fatal(err)
	}

	primary.Role, primary.Status = cluster.RolePrimary, cluster.InstanceActive
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/cluster/groups/{id}/instances", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(directory.GroupView{NodeID: "g", Instances: []cluster.Instance{primary}})
	})
	web := httptest.NewServer(mux)
	n, err := New(Config{GroupID: "g", InstanceID: "follower", Engine: e, Directory: directory.New(web.URL, "", nil),
		Bootstrap: &BlockBootstrap{Engine: e}, Reconcile: ArchiveTruncate{Engine: e}, Logger: logger,
		FollowPoll: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); n.followLoop(ctx) }()
	stop = sync.OnceFunc(func() {
		cancel()
		<-done
		web.Close()
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	t.Cleanup(stop)
	return e, log, stop
}

func waitUntil(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); !is(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("no result after 30 seconds: %s", what)
		}
	}
}

func headIs(e *engine.Engine, n int64) func() bool {
	return func() bool {
		head, err := e.Head(context.Background(), "ns")
		return err == nil && head == n
	}
}

// walFile writes a WAL file with rows start to start+19, as a crash leaves it.
func walFile(t *testing.T, cfg engine.Config, start int) string {
	t.Helper()
	path := filepath.Join(cfg.LocalPath, "ns", "wal", strings.Repeat("0", 18)+[]string{"00", "20", "40"}[start/20]+".wal")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := wal.Create(path, "ns", int64(start), time.Now().UnixNano())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Append(rowsFrom(start, 20)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	return path
}

func damage(t *testing.T, path string) {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content[2] ^= 0xFF
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

// killed answers a member with the files as they are on the disk now, which is
// what a kill leaves: nothing was sealed at a stop.
func killed(t *testing.T, cfg engine.Config) engine.Config {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(filepath.Dir(cfg.LocalPath))); err != nil {
		t.Fatal(err)
	}
	cfg.LocalPath, cfg.ManifestPath = filepath.Join(dir, "blocks"), filepath.Join(dir, "statefs.db")
	return cfg
}

// TestTheRepairGuideOnAFollower is case C of the guide from start to end: a
// WAL file in the middle is damaged, and the rows behind it are in files or in
// blocks. The operator moves the damaged file and restarts the member. The
// member finds the gap, gets the blocks from its primary and has each row.
func TestTheRepairGuideOnAFollower(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct{ inBlocks, kill, two bool }{
		"later rows in files":                     {},
		"later rows in files, a kill":             {kill: true},
		"later rows in blocks":                    {inBlocks: true},
		"later rows in blocks, a kill":            {inBlocks: true, kill: true},
		"a later file is damaged too":             {two: true},
		"a later file is damaged too, and a kill": {two: true, kill: true},
	} {
		t.Run(name, func(t *testing.T) {
			leader, primary := serveLeader(t, "ns")
			cfg := memberConfig(t)
			walFile(t, cfg, 0)
			later := walFile(t, cfg, 40)
			if tc.inBlocks {
				if err := openMember(t, cfg).Close(); err != nil { // seals both
					t.Fatal(err)
				}
				if err := os.RemoveAll(filepath.Dir(later)); err != nil {
					t.Fatal(err)
				}
			}
			files := []string{walFile(t, cfg, 20)}
			if tc.two {
				files = append(files, later)
			}
			for _, file := range files {
				damage(t, file)
			}

			// Section 5: total_rows is above the number in the name, or a file
			// with a higher number is there.
			follower, log, stop := runFollower(t, cfg, primary)
			if n := follower.DamagedWALFiles(); n != len(files) {
				t.Fatalf("damaged_wal_files = %d, want %d", n, len(files))
			}
			if !tc.two && !headIs(follower, 60)() {
				t.Fatal("total_rows does not show the rows behind the damaged file")
			}
			if _, err := leader.Append(ctx, "ns", rowsFrom(60, 20)); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, "the feed says why it waits", func() bool { return strings.Contains(log.String(), "takes no new rows") })
			if headIs(follower, 80)() {
				t.Fatal("the member took rows behind the damaged file")
			}

			safe := filepath.Join(t.TempDir(), "damaged")
			for _, file := range files {
				moveAway(t, file, safe)
				if _, err := os.Stat(filepath.Join(safe, "ns", filepath.Base(file))); err != nil {
					t.Fatal(err)
				}
			}

			// The warning of section 5: with no restart, the member takes the
			// new rows and does not have the lost ones.
			waitUntil(t, "the member follows again", headIs(follower, 80))
			if page, err := follower.Read(ctx, "ns", 20, 1); !tc.two && err == nil && len(page.Records) == 1 && page.Records[0]["i"] == int64(20) {
				t.Fatal("the lost rows are there with no restart: the warning of the guide is wrong")
			}

			next := cfg
			if tc.kill {
				next = killed(t, cfg)
			}
			stop()
			follower, log, stop = runFollower(t, next, primary)
			waitUntil(t, "the member has no gap", func() bool { return follower.RowFaults().Missing == 0 && headIs(follower, 80)() })
			wantRows(t, follower, "ns", 80)
			if faults := follower.RowFaults(); faults != (engine.RowFaultCounts{}) || follower.DamagedWALFiles() != 0 {
				t.Errorf("row_faults = %+v, damaged_wal_files = %d", faults, follower.DamagedWALFiles())
			}
			if !tc.two { // with both files moved, the feed brings the rows with no restart
				waitUntil(t, "the log says that the repair is complete", func() bool {
					return strings.Contains(log.String(), "repair of missing rows done") &&
						strings.Contains(log.String(), "the namespace has each row one time again")
				})
			}

			stop()
			wantRows(t, openMember(t, next), "ns", 80)
		})
	}
}

// TestARepairWaitsForTheBlocksOfThePrimary: the primary has the lost rows only
// in its WAL, so there is no block to get. The gap stays, and row_faults says
// so. When the primary has sealed the rows, one more restart of the follower
// completes the repair.
func TestARepairWaitsForTheBlocksOfThePrimary(t *testing.T) {
	ctx := context.Background()
	leader, primary := serveLeader(t)
	if _, err := leader.Append(ctx, "ns", rowsFrom(0, 60)); err != nil {
		t.Fatal(err)
	}
	cfg := memberConfig(t)
	walFile(t, cfg, 0)
	walFile(t, cfg, 40)
	file := walFile(t, cfg, 20)
	damage(t, file)
	if err := openMember(t, cfg).Close(); err != nil {
		t.Fatal(err)
	}
	moveAway(t, file, filepath.Join(t.TempDir(), "damaged"))

	follower, log, stop := runFollower(t, cfg, primary)
	waitUntil(t, "the member asked", func() bool { return strings.Contains(log.String(), "namespaces_still_missing_rows=1") })
	if n := follower.RowFaults().Missing; n != 1 {
		t.Fatalf("namespaces_missing_rows = %d, want 1", n)
	}
	stop()

	if _, err := leader.SealTail(ctx, "ns", false); err != nil {
		t.Fatal(err)
	}
	follower, _, _ = runFollower(t, cfg, primary)
	waitUntil(t, "the member has no gap", func() bool { return follower.RowFaults().Missing == 0 })
	wantRows(t, follower, "ns", 60)
}
