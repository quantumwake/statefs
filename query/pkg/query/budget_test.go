package query

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// SR-42: one cell of repeat('x', N) names no table and passes every gate;
// the byte budget refuses it before the JSON encoder holds a third copy.
func TestCollectRowsRefusesAResultOverTheByteBudget(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	defer conn.Close()
	s := &Service{MaxRows: 100, MaxResultBytes: 1000}
	_, err = s.collectRows(context.Background(), conn, checkedStatement{sql: "SELECT repeat('x', 200000) AS big"})
	if !errors.Is(err, errResultTooLarge) {
		t.Fatalf("over budget: %v, want errResultTooLarge", err)
	}
	if got := publicMessage(err); got != "the result exceeds 1000 bytes; narrow the query or add a LIMIT" {
		t.Fatalf("public message: %q", got)
	}

	out, err := s.collectRows(context.Background(), conn, checkedStatement{sql: "SELECT repeat('x', 500) AS small, 1 AS n"})
	if err != nil || len(out.Rows) != 1 {
		t.Fatalf("under budget: %v %v", out, err)
	}
}

// One slot: a second caller with no deadline of its own is refused at
// once (within the tolerance), never queued behind the first.
func TestAcquireBoundsConcurrentQueries(t *testing.T) {
	s := &Service{MaxConcurrent: 1}
	release, ok := s.acquire(context.Background())
	if !ok {
		t.Fatal("first slot refused")
	}

	started := time.Now()
	if _, ok := s.acquire(context.Background()); ok {
		t.Fatal("a second query ran beside the first with one slot")
	}
	if waited := time.Since(started); waited > acquireTolerance+200*time.Millisecond {
		t.Fatalf("the second caller was queued for %v", waited)
	}

	release()
	if r, ok := s.acquire(context.Background()); !ok {
		t.Fatal("the slot was not released")
	} else {
		r()
	}
}
