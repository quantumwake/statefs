package engine

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// memTier is an in-memory TierStorage used as the snapshot destination ("S3").
type memTier struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemTier() *memTier { return &memTier{data: map[string][]byte{}} }

func (m *memTier) Write(_ context.Context, path string, r io.Reader) (int64, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return 0, err
	}
	m.mu.Lock()
	m.data[path] = b
	m.mu.Unlock()
	return int64(len(b)), nil
}

func (m *memTier) Read(_ context.Context, path string) (io.ReadCloser, error) {
	m.mu.Lock()
	b, ok := m.data[path]
	m.mu.Unlock()
	if !ok {
		return nil, io.EOF
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (m *memTier) Delete(_ context.Context, path string) error {
	m.mu.Lock()
	delete(m.data, path)
	m.mu.Unlock()
	return nil
}

func (m *memTier) Exists(_ context.Context, path string) (bool, error) {
	m.mu.Lock()
	_, ok := m.data[path]
	m.mu.Unlock()
	return ok, nil
}

func (m *memTier) Size(_ context.Context, path string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[path]
	if !ok {
		return 0, fmt.Errorf("not found: %s", path)
	}
	return int64(len(b)), nil
}

func (m *memTier) get(path string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[path]
	return b, ok
}

func TestEngineSnapshot(t *testing.T) {
	engine := newTestEngine(t)
	ctx := context.Background()

	dst := newMemTier()
	engine.WithS3(dst)

	ns := "state-abc"
	// Two appends → two ACTIVE LOCAL blocks; a state is the union of both.
	if _, err := engine.Append(ctx, ns, []types.Record{{"a": "1"}, {"a": "2"}}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := engine.Append(ctx, ns, []types.Record{{"a": "3"}}); err != nil {
		t.Fatalf("append: %v", err)
	}

	res, err := engine.Snapshot(ctx, []string{ns}, "published/share1")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	if res.Location != "published/share1/" {
		t.Errorf("location = %q, want trailing-slash normalized", res.Location)
	}
	if len(res.States) != 1 {
		t.Fatalf("states = %d, want 1", len(res.States))
	}
	st := res.States[0]
	if st.Namespace != ns {
		t.Errorf("namespace = %q, want %q", st.Namespace, ns)
	}
	if st.RowCount != 3 {
		t.Errorf("row_count = %d, want 3", st.RowCount)
	}
	if len(st.ParquetKeys) != 2 {
		t.Fatalf("parquet_keys = %d, want 2 (one per block)", len(st.ParquetKeys))
	}
	for _, k := range st.ParquetKeys {
		if !strings.HasPrefix(k, "published/share1/"+ns+"/") || !strings.HasSuffix(k, ".parquet") {
			t.Errorf("unexpected key layout: %q", k)
		}
		b, ok := dst.get(k)
		if !ok {
			t.Errorf("key %q was not written to the destination tier", k)
			continue
		}
		if len(b) == 0 {
			t.Errorf("key %q is empty", k)
		}
	}
}

func TestEngineSnapshotRequiresS3(t *testing.T) {
	engine := newTestEngine(t)
	if _, err := engine.Snapshot(context.Background(), []string{"x"}, "p/"); err == nil {
		t.Fatal("expected error when S3 tier is not configured")
	}
}

func TestEngineSnapshotSkipsEmptyNamespace(t *testing.T) {
	engine := newTestEngine(t)
	engine.WithS3(newMemTier())
	res, err := engine.Snapshot(context.Background(), []string{"never-written"}, "p/")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if len(res.States) != 0 {
		t.Errorf("states = %d, want 0 for a namespace with no blocks", len(res.States))
	}
}
