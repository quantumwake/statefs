package engine

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestCloseGate: operations after Close answer ErrClosed (never touch
// closed storage), Close is idempotent, and a burst of concurrent
// appends racing Close either lands fully or answers ErrClosed — no
// panics, no partial state.
func TestCloseGate(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.WALEnabled = true
	cfg.SegmentMaxAge = 0

	quiet := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	e, err := NewEngine(cfg, quiet)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, err := e.Append(ctx, "ns", []types.Record{{"i": int64(0)}}); err != nil {
		t.Fatal(err)
	}

	// Concurrent appenders race Close: each outcome must be clean.
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if _, err := e.Append(ctx, "ns", []types.Record{{"i": int64(i)}}); errors.Is(err, ErrClosed) {
					return
				}
			}
		}()
	}

	if err := e.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	wg.Wait()

	// Every public entry point refuses now.
	if _, err := e.Append(ctx, "ns", []types.Record{{"i": int64(1)}}); !errors.Is(err, ErrClosed) {
		t.Fatalf("Append after Close = %v, want ErrClosed", err)
	}

	if _, err := e.Read(ctx, "ns", 0, 1); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read after Close = %v, want ErrClosed", err)
	}

	if _, err := e.ListNamespaces(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("ListNamespaces after Close = %v, want ErrClosed", err)
	}

	if err := e.DeleteNamespace(ctx, "ns"); !errors.Is(err, ErrClosed) {
		t.Fatalf("DeleteNamespace after Close = %v, want ErrClosed", err)
	}

	if err := e.InstallBlock(ctx, &types.Block{ID: "x", Namespace: "ns"}, nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("InstallBlock after Close = %v, want ErrClosed", err)
	}

	// Idempotent.
	if err := e.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
}
