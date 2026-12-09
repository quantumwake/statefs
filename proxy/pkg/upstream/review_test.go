package upstream

import (
	"context"
	"testing"
	"time"
)

// A joiner behind the live position while the window is still empty must be
// backfilled, not handed live rows with a hole in front of them.
func TestReviewEmptyWindowJoinerBehindLiveIsBackfilled(t *testing.T) {
	f := &fakeMember{}
	f.append(100)
	m := New(Config{MaxUpstreams: 4}, f)
	a, err := m.Attach(context.Background(), "m", "ns", 100, alice) // creates the upstream at 100; nothing shipped yet
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := m.Attach(context.Background(), "m", "ns", 0, alice)
	if err != nil {
		t.Fatal(err)
	}
	seen, _ := collect(b)
	f.append(5)
	time.Sleep(300 * time.Millisecond)
	missing, dup := count(seen, 105)
	if missing != 0 || dup != 0 {
		t.Fatalf("joiner at 0 behind live 100 with an empty window: missing %d, dup %d (want 0, 0)", missing, dup)
	}
}

// A joiner ahead of this replica's live position must not be handed rows
// before its own position.
func TestReviewJoinerAheadOfLiveGetsNothingBeforeItsPosition(t *testing.T) {
	f := &fakeMember{}
	m := New(Config{MaxUpstreams: 4}, f)
	a, _ := m.Attach(context.Background(), "m", "ns", 0, alice)
	defer a.Close()
	b, _ := m.Attach(context.Background(), "m", "ns", 10, alice)
	seen, _ := collect(b)
	f.append(20)
	time.Sleep(300 * time.Millisecond)
	below := 0
	for p := int64(0); p < 10; p++ {
		if _, ok := seen.Load(p); ok {
			below++
		}
	}
	if below != 0 {
		t.Fatalf("joiner at 10 was handed %d rows before its position", below)
	}
}
