package engine

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// newSealQueueEngine opens a WAL engine with this many seal workers.
func newSealQueueEngine(t *testing.T, workers int) *Engine {
	t.Helper()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(t.TempDir(), "blocks")
	cfg.ManifestPath = filepath.Join(t.TempDir(), "statefs.db")
	cfg.WALEnabled = true
	cfg.SegmentMaxAge = 0
	cfg.SealWorkers = workers
	cfg.DiskCacheMinFreeBytes = 1
	e, err := NewEngine(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	return e
}

// TestATruncateDoesNotWaitForTheSealer pins the deadlock of a full seal
// queue. A truncate holds sealMu while it hands the namespace back to the
// sealer. When that hand-over waited for room in the queue, and the sealer
// waited for the same sealMu, neither went on: no namespace of the member was
// sealed again until a restart.
//
// The sealer is held on one namespace, and more namespaces than any queue
// had room for are handed over. Each hand-over must return.
func TestATruncateDoesNotWaitForTheSealer(t *testing.T) {
	for _, workers := range []int{1, 2} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			ctx := context.Background()
			e := newSealQueueEngine(t, workers)
			const ns = "truncated"
			for i := range 4 {
				if _, err := e.Append(ctx, ns, []types.Record{{"n": i}}); err != nil {
					t.Fatal(err)
				}
			}

			h, _ := e.nsHandleFor(ns, false)
			h.sealMu.Lock() // what TruncateToFork holds
			handed := make(chan struct{})
			go func() {
				defer close(handed)
				for range workers {
					// Each worker takes one and waits for sealMu.
					e.seal.enqueue(ctx, ns, h)
					time.Sleep(20 * time.Millisecond)
				}

				for i := range 6000 {
					e.seal.enqueue(ctx, fmt.Sprintf("other-%d", i), &nsHandle{})
				}

				e.seal.enqueue(ctx, ns, h)
			}()

			select {
			case <-handed:
				h.sealMu.Unlock()
			case <-time.After(10 * time.Second):
				h.sealMu.Unlock() // lets the engine close
				t.Fatal("the hand-over waits for the sealer, and the sealer waits for the lock of the one that hands over")
			}
		})
	}
}

// TestTheSealQueueLosesNothing: every namespace that was handed over is
// sealed, one that is handed over many times too.
func TestTheSealQueueLosesNothing(t *testing.T) {
	for _, workers := range []int{1, 3} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			ctx := context.Background()
			e := newSealQueueEngine(t, workers)
			const namespaces = 40
			for i := range 8 {
				for n := range namespaces {
					ns := fmt.Sprintf("ns-%d", n)
					if _, err := e.Append(ctx, ns, []types.Record{{"i": i}}); err != nil {
						t.Fatal(err)
					}

					e.rotateActive(ctx, ns)
				}
			}

			deadline := time.Now().Add(20 * time.Second)
			for n := range namespaces {
				ns := fmt.Sprintf("ns-%d", n)
				for {
					h, ok := e.nsHandleFor(ns, false)
					if ok && len(h.view.Load().pending) == 0 {
						break
					}

					if time.Now().After(deadline) {
						t.Fatalf("%s still has segments that nobody seals", ns)
					}

					time.Sleep(time.Millisecond)
				}
			}
		})
	}
}
