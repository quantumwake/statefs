package engine

import (
	"context"
	"os"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

func newTestEngine(t *testing.T) *Engine {
	t.Helper()

	dir, err := os.MkdirTemp("", "statefs-engine-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })

	cfg := DefaultConfig()
	cfg.LocalPath = dir + "/blocks"
	cfg.ManifestPath = dir + "/statefs.db"

	engine, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	t.Cleanup(func() { engine.Close() })

	return engine
}

func TestAppendAndRead(t *testing.T) {
	engine := newTestEngine(t)
	ctx := context.Background()

	records := []types.Record{
		{"name": "alice", "age": int64(30)},
		{"name": "bob", "age": int64(25), "email": "bob@example.com"},
		{"name": "carol"},
	}

	result, err := engine.Append(ctx, "users", records)
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if result.RowCount != 3 {
		t.Errorf("expected 3 rows, got %d", result.RowCount)
	}
	if result.RowStart != 0 || result.RowEnd != 2 {
		t.Errorf("expected [0, 2], got [%d, %d]", result.RowStart, result.RowEnd)
	}

	readResult, err := engine.Read(ctx, "users", 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(readResult.Records) != 3 {
		t.Fatalf("expected 3 records, got %d", len(readResult.Records))
	}
	if readResult.TotalRows != 3 {
		t.Errorf("expected total 3, got %d", readResult.TotalRows)
	}
	if readResult.HasMore {
		t.Error("should not have more")
	}

	if readResult.Records[0]["name"] != "alice" {
		t.Errorf("expected 'alice', got '%v'", readResult.Records[0]["name"])
	}
	if readResult.Records[1]["email"] != "bob@example.com" {
		t.Errorf("expected 'bob@example.com', got '%v'", readResult.Records[1]["email"])
	}
}

func TestAppendMultipleBlocks(t *testing.T) {
	engine := newTestEngine(t)
	ctx := context.Background()

	_, err := engine.Append(ctx, "events", []types.Record{
		{"type": "click", "page": "/home"},
		{"type": "view", "page": "/about"},
	})
	if err != nil {
		t.Fatalf("append 1: %v", err)
	}

	_, err = engine.Append(ctx, "events", []types.Record{
		{"type": "click", "page": "/pricing"},
		{"type": "signup", "page": "/register", "plan": "pro"},
	})
	if err != nil {
		t.Fatalf("append 2: %v", err)
	}

	result, err := engine.Read(ctx, "events", 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(result.Records) != 4 {
		t.Fatalf("expected 4 records, got %d", len(result.Records))
	}
	if result.TotalRows != 4 {
		t.Errorf("expected total 4, got %d", result.TotalRows)
	}
}

func TestPagination(t *testing.T) {
	engine := newTestEngine(t)
	ctx := context.Background()

	engine.Append(ctx, "data", []types.Record{
		{"id": "1"}, {"id": "2"}, {"id": "3"},
	})
	engine.Append(ctx, "data", []types.Record{
		{"id": "4"}, {"id": "5"},
	})

	// Page 1.
	r1, err := engine.Read(ctx, "data", 0, 2)
	if err != nil {
		t.Fatalf("read page 1: %v", err)
	}
	if len(r1.Records) != 2 {
		t.Fatalf("expected 2, got %d", len(r1.Records))
	}
	if !r1.HasMore {
		t.Error("should have more")
	}

	// Page 2.
	r2, err := engine.Read(ctx, "data", r1.NextOffset, 2)
	if err != nil {
		t.Fatalf("read page 2: %v", err)
	}
	if len(r2.Records) != 2 {
		t.Fatalf("expected 2, got %d", len(r2.Records))
	}
	if !r2.HasMore {
		t.Error("should have more")
	}

	// Page 3 (last).
	r3, err := engine.Read(ctx, "data", r2.NextOffset, 2)
	if err != nil {
		t.Fatalf("read page 3: %v", err)
	}
	if len(r3.Records) != 1 {
		t.Fatalf("expected 1, got %d", len(r3.Records))
	}
	if r3.HasMore {
		t.Error("should not have more")
	}
}

func TestReadEmptyNamespace(t *testing.T) {
	engine := newTestEngine(t)
	ctx := context.Background()

	result, err := engine.Read(ctx, "empty", 0, 100)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(result.Records) != 0 {
		t.Errorf("expected 0 records, got %d", len(result.Records))
	}
	if result.HasMore {
		t.Error("should not have more")
	}
}

func TestSchema(t *testing.T) {
	engine := newTestEngine(t)
	ctx := context.Background()

	engine.Append(ctx, "users", []types.Record{
		{"name": "alice", "age": int64(30), "active": true},
	})

	schema, err := engine.Schema(ctx, "users")
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	if schema.Namespace != "users" {
		t.Errorf("expected namespace 'users', got '%s'", schema.Namespace)
	}
	if len(schema.Columns) != 3 {
		t.Fatalf("expected 3 columns, got %d", len(schema.Columns))
	}
}

func TestCompaction(t *testing.T) {
	engine := newTestEngine(t)
	engine.config.Compaction.MinBlocksToCompact = 2
	ctx := context.Background()

	for i := 0; i < 5; i++ {
		_, err := engine.Append(ctx, "logs", []types.Record{
			{"msg": "hello", "seq": int64(i)},
		})
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}

	if err := engine.Compact(ctx, "logs"); err != nil {
		t.Fatalf("compact: %v", err)
	}

	result, err := engine.Read(ctx, "logs", 0, 100)
	if err != nil {
		t.Fatalf("read after compaction: %v", err)
	}
	if len(result.Records) != 5 {
		t.Fatalf("expected 5 records after compaction, got %d", len(result.Records))
	}
}

func TestMultipleNamespaces(t *testing.T) {
	engine := newTestEngine(t)
	ctx := context.Background()

	engine.Append(ctx, "users", []types.Record{{"name": "alice"}})
	engine.Append(ctx, "events", []types.Record{{"type": "click"}})

	users, _ := engine.Read(ctx, "users", 0, 100)
	events, _ := engine.Read(ctx, "events", 0, 100)

	if len(users.Records) != 1 || users.Records[0]["name"] != "alice" {
		t.Error("users namespace corrupted")
	}
	if len(events.Records) != 1 || events.Records[0]["type"] != "click" {
		t.Error("events namespace corrupted")
	}
}
