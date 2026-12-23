package engine

import (
	"context"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// leavingClient is a manifest whose caller goes away while the insert of a
// block commits. The SQLite driver then answers the error of the context,
// although the row is there.
type leavingClient struct {
	types.Manifest
	leave context.CancelFunc
}

func (l *leavingClient) InsertBlock(ctx context.Context, block *types.Block) error {
	if err := l.Manifest.InsertBlock(context.WithoutCancel(ctx), block); err != nil {
		return err
	}

	l.leave()
	return ctx.Err()
}

// TestAClientThatLeavesMakesNoSecondBlock: some seals run for a client, on
// its request: a rotation with a full backlog, a SealTail, a snapshot. When
// the client leaves during the commit, the seal must not count as failed. It
// would run again, and the namespace would hold the same rows two times.
func TestAClientThatLeavesMakesNoSecondBlock(t *testing.T) {
	seals := map[string]func(ctx context.Context, t *testing.T, e *Engine){
		"seal tail": func(ctx context.Context, t *testing.T, e *Engine) {
			ackMarked(t, e, 0, 5)
			_, _ = e.SealTail(ctx, "ns", false) // nobody waits for this answer
		},
		"a rotation with a full backlog": func(ctx context.Context, t *testing.T, e *Engine) {
			e.config.MaxPendingSegments, e.config.MaxRowsPerFile = 1, 5
			if _, err := e.Append(ctx, "ns", marked(0, 5, "acked")); err != nil {
				t.Error(err)
			}
		},
	}
	for name, seal := range seals {
		t.Run(name, func(t *testing.T) {
			e := openEngine(t, faultConfig(t.TempDir(), "always"))
			defer e.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e.manifest = &leavingClient{Manifest: e.manifest, leave: cancel}
			seal(ctx, t, e)
			waitNoTail(t, e)
			if _, err := e.SealTail(context.Background(), "ns", false); err != nil {
				t.Fatal(err)
			}

			blocks, err := e.SealedBlocks(context.Background(), "ns")
			if err != nil {
				t.Fatal(err)
			}
			if len(blocks) != 1 {
				t.Fatalf("%d blocks hold the five rows, want 1", len(blocks))
			}
			checkMarked(t, "a read", readAll(t, e, "ns", 50), 0, 5)
		})
	}
}

// TestAClientThatLeavesDoesNotStopTheSeal: the seal of a failed file runs for
// the append of a client, and not on its context.
func TestAClientThatLeavesDoesNotStopTheSeal(t *testing.T) {
	e := openEngine(t, faultConfig(t.TempDir(), "always"))
	defer e.Close()
	disk, seals := newFaultDisk(), holdSeals(e)
	disk.attach(e)
	ackMarked(t, e, 0, 5)
	seals.Store(true)
	disk.fail("sync", 0)
	refuseMarked(t, e, 5, 1)
	time.Sleep(20 * time.Millisecond) // the sealer gives up; nothing else seals now
	seals.Store(false)

	gone, cancel := context.WithCancel(context.Background())
	cancel()
	h, _ := e.nsHandleFor("ns", false)
	lock := e.getNamespaceLock("ns")
	lock.Lock()
	err := e.clearFailedWAL(gone, "ns", h)
	lock.Unlock()
	if err != nil {
		t.Fatalf("clear with a client that left: %v", err)
	}
	if mark := sealedWatermark(t, e, "ns"); mark != 5 {
		t.Fatalf("blocks up to row %d, want 5", mark)
	}
}
