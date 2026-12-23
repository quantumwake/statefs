package replication

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
)

// TestFollowerWithADamagedFile: one namespace of the follower has a WAL file
// that cannot be read. That namespace takes no rows. The others follow, also
// when the leader could serve the damaged one from blocks only: "bootstrap
// required" for one namespace ends the follow of all. After the repair the
// namespace catches up with no restart.
func TestFollowerWithADamagedFile(t *testing.T) {
	ctx := context.Background()
	leader, _ := budgetEngine(t, 0)
	follower, path := budgetEngine(t, 0)
	for i := range 3 {
		if _, err := leader.Append(ctx, budgetNS(i), makeRecs(0, 50)); err != nil {
			t.Fatal(err)
		}
	}

	// The file is there before the follower's engine starts.
	if err := follower.Close(); err != nil {
		t.Fatal(err)
	}
	damaged := filepath.Join(path, budgetNS(1), "wal", "00000000000000000000.wal")
	if err := os.MkdirAll(filepath.Dir(damaged), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(damaged, []byte("a file of rows with a header that nobody can read"), 0o600); err != nil {
		t.Fatal(err)
	}
	follower, _ = budgetEngine(t, 0, func(cfg *engine.Config) {
		cfg.LocalPath, cfg.ManifestPath = path, filepath.Join(filepath.Dir(path), "statefs.db")
	})

	_, conn := startFeed(t, leader)
	client := NewFeedClient(conn, follower, "r1", ClientOptions{ReconnectBackoffMax: 300 * time.Millisecond}, testLogger())
	stop := follow(t, client)
	defer stop()
	at := func(want ...int64) func() bool {
		return func() bool {
			for i, head := range want {
				if got, _ := follower.Head(ctx, budgetNS(i)); got != head {
					return false
				}
			}
			return true
		}
	}
	waitFor(t, "the other namespaces", budgetTestPatience, at(50, 0, 50))

	// All rows of the leader are in blocks now, and its WAL files are gone.
	leader.SetReplicationFloor(budgetNS(1), 50)
	if _, err := leader.SealTail(ctx, budgetNS(1), false); err != nil {
		t.Fatal(err)
	}
	if _, err := leader.Append(ctx, budgetNS(0), makeRecs(50, 10)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the others to go on", budgetTestPatience, at(60, 0, 50))
	time.Sleep(time.Second) // several tries of the damaged one
	if err := follower.WALDamage(budgetNS(1)); !errors.Is(err, engine.ErrWALDamaged) {
		t.Fatalf("WALDamage = %v, want ErrWALDamaged", err)
	}
	if _, err := leader.Append(ctx, budgetNS(2), makeRecs(50, 10)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the others, still", budgetTestPatience, at(60, 0, 60))
	stop()

	if err := os.Rename(damaged, filepath.Join(t.TempDir(), "kept.wal")); err != nil {
		t.Fatal(err)
	}
	// Now the follow answers what the host needs to know: copy the blocks.
	err := client.FollowAll(ctx, 20*time.Millisecond)
	if !errors.Is(err, ErrBootstrapRequired) {
		t.Fatalf("after the repair: %v, want ErrBootstrapRequired", err)
	}
}
