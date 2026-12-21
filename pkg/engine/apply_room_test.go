package engine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// apply_room_test.go pins what keeps a follower inside its write budget
// (apply_room.go): no batch goes in without room, none is refused for ever,
// and a wait ends with its context and with the engine.

// waitAsync runs a Wait and hands over its answer.
func waitAsync(ctx context.Context, room *ApplyRoom, size int64) <-chan error {
	answer := make(chan error, 1)
	go func() { answer <- room.Wait(ctx, size) }()
	return answer
}

// waitForLine waits until n applies stand in line.
func waitForLine(t *testing.T, b *writeBudget, n int) {
	t.Helper()
	deadline := time.Now().Add(testPatience)
	for b.stats().AppliesWaiting != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d applies wait, want %d", b.stats().AppliesWaiting, n)
		}
		time.Sleep(time.Millisecond)
	}
}

// answered fails the test unless the wait ended with want.
func answered(t *testing.T, name string, answer <-chan error, want error) {
	t.Helper()
	select {
	case err := <-answer:
		if !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", name, err, want)
		}
	case <-time.After(testPatience):
		t.Fatalf("%s still waits", name)
	}
}

// waits fails the test if the wait ended.
func waits(t *testing.T, name string, answer <-chan error) {
	t.Helper()
	select {
	case err := <-answer:
		t.Fatalf("%s did not wait: %v", name, err)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestApplyRoomGoesInOrder(t *testing.T) {
	ctx := context.Background()
	b := newWriteBudget(100)
	b.admit(100)
	large, small, late := &ApplyRoom{budget: b}, &ApplyRoom{budget: b}, &ApplyRoom{budget: b}
	if large.Take(40) {
		t.Fatal("room in a full budget")
	}

	largeWait := waitAsync(ctx, large, 40)
	waitForLine(t, b, 1)
	smallWait := waitAsync(ctx, small, 7)
	waitForLine(t, b, 2)

	b.release(writeReservation{bytes: 10}) // enough for the small one, which is second
	waits(t, "the large batch", largeWait)
	waits(t, "the small batch behind it", smallWait)
	if late.Take(1) {
		t.Fatal("a batch went past the ones in line")
	}

	b.release(writeReservation{bytes: 30}) // held 60: the large one fits exactly, the small one does not
	answered(t, "the large batch", largeWait, nil)
	waits(t, "the small batch", smallWait)
	if err := b.tryAdmit(1, writeHolder{}); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("a client append took room that is promised: %v", err)
	}

	// The apply charges its bytes and then gives the room back.
	b.admit(40)
	large.Spend(40)
	waits(t, "the small batch in a full budget", smallWait)
	b.release(writeReservation{bytes: 7})
	answered(t, "the small batch", smallWait, nil)
	small.Release()
	small.Release() // nothing in hand: no effect
	small.Spend(3)
	if b.promised != 0 || b.current != 93 {
		t.Fatalf("promised %d held %d at the end, want 0 and 93", b.promised, b.current)
	}
	if !late.Take(7) || late.Take(8) {
		t.Fatal("Take does not end at the limit")
	}
}

// TestOneReleaseLetsInAllThatFit: bytes come free once, and there may be no
// second release after it.
func TestOneReleaseLetsInAllThatFit(t *testing.T) {
	b := newWriteBudget(100)
	b.admit(100)
	var answers []<-chan error
	for i := range 3 {
		answers = append(answers, waitAsync(context.Background(), &ApplyRoom{budget: b}, 20))
		waitForLine(t, b, i+1)
	}
	b.release(writeReservation{bytes: 50})
	answered(t, "the first", answers[0], nil)
	answered(t, "the second", answers[1], nil)
	waits(t, "the third, with room for a half", answers[2])
	b.release(writeReservation{bytes: 50})
	answered(t, "the third", answers[2], nil)
}

// TestApplyRoomTurn: a turn is room for a pull and not only for the batch that
// waited, and it lasts for more than one batch. A stream that wants more than
// its turn does not pass the ones in line.
func TestApplyRoomTurn(t *testing.T) {
	ctx := context.Background()
	b := newWriteBudget(1600)
	b.admit(1590)
	first, second := &ApplyRoom{budget: b}, &ApplyRoom{budget: b}
	firstWait := waitAsync(ctx, first, 20)
	waitForLine(t, b, 1)
	b.release(writeReservation{bytes: 89}) // 99 free
	waits(t, "the first", firstWait)
	b.release(writeReservation{bytes: 1}) // 100 free, a sixteenth
	answered(t, "the first", firstWait, nil)
	if first.bytes != 100 || b.promised != 100 {
		t.Fatalf("in hand %d, promised %d, want 100", first.bytes, b.promised)
	}

	secondWait := waitAsync(ctx, second, 300)
	waitForLine(t, b, 1)
	for _, size := range []int64{20, 50, 30} {
		if !first.Take(size) {
			t.Fatalf("no room for %d with %d in hand", size, first.bytes)
		}
		b.admit(size)
		first.Spend(size)
	}
	if first.bytes != 0 || b.promised != 0 || b.current != 1600 {
		t.Fatalf("in hand %d, promised %d, held %d after the turn", first.bytes, b.promised, b.current)
	}

	b.release(writeReservation{bytes: 200})
	if first.Take(1) {
		t.Fatal("it passed the one in line")
	}
	b.release(writeReservation{bytes: 100})
	answered(t, "the second", secondWait, nil)
	second.Release()
	if !first.Take(300) || !first.Take(200) || b.promised != 300 || first.Take(301) {
		t.Fatalf("Take with nobody in line: promised %d, want 300", b.promised)
	}
	if maxTurn := newWriteBudget(1 << 30); (&ApplyRoom{budget: maxTurn}).Wait(ctx, 1) != nil || maxTurn.promised != applyTurn {
		t.Fatalf("a turn of a large budget is %d, want %d", maxTurn.promised, applyTurn)
	}
}

func TestApplyRoomWaitEnds(t *testing.T) {
	t.Run("with its context", func(t *testing.T) {
		b := newWriteBudget(100)
		b.admit(80)
		ctx, cancel := context.WithCancel(context.Background())
		gone, next := &ApplyRoom{budget: b}, &ApplyRoom{budget: b}
		goneWait := waitAsync(ctx, gone, 50)
		waitForLine(t, b, 1)
		nextWait := waitAsync(context.Background(), next, 10)
		waitForLine(t, b, 2)
		cancel()
		answered(t, "the cancelled one", goneWait, context.Canceled)
		answered(t, "the one behind it", nextWait, nil)
	})

	t.Run("when room and the end of the context come together", func(t *testing.T) {
		b := newWriteBudget(100)
		waiter, err := b.join(60)
		if err != nil || !waiter.granted {
			t.Fatalf("no room in an empty budget: %v", err)
		}
		b.leave(waiter)
		if b.promised != 0 {
			t.Fatalf("promised %d after the leave, want 0", b.promised)
		}
	})

	t.Run("with the engine", func(t *testing.T) {
		e := openEngine(t, reliefConfig(t.TempDir(), 1<<20))
		e.writeBudget.admit(1 << 20)
		wait := waitAsync(context.Background(), e.ApplyRoom(), 1)
		waitForLine(t, e.writeBudget, 1)
		if err := e.Close(); err != nil {
			t.Fatal(err)
		}
		answered(t, "the wait", wait, ErrClosed)
		answered(t, "a wait on a closed engine", waitAsync(context.Background(), e.ApplyRoom(), 1), ErrClosed)
	})

	t.Run("at once without a budget", func(t *testing.T) {
		room := &ApplyRoom{}
		if err := room.Wait(context.Background(), 1<<40); err != nil || !room.Take(1<<40) {
			t.Fatalf("a budget that is off has no room: %v", err)
		}
		room.Release()
	})
}

// A batch larger than the whole budget can never fit. It goes in at the low
// mark, so the feed does not stop at it.
func TestApplyRoomForABatchLargerThanTheBudget(t *testing.T) {
	b := newWriteBudget(100)
	b.admit(60)
	room := &ApplyRoom{budget: b}
	if room.Take(500) {
		t.Fatal("it went in above the low mark")
	}
	wait := waitAsync(context.Background(), room, 500)
	waitForLine(t, b, 1)
	if use := b.takeUse(); use.refused != 50 || use.waiting != 1 {
		t.Fatalf("the relief sees %+v, want a demand of half the budget from 1", use)
	}
	b.release(writeReservation{bytes: 9})
	waits(t, "the batch", wait)
	b.release(writeReservation{bytes: 1})
	answered(t, "the batch", wait, nil)
	if (&ApplyRoom{budget: b}).Take(1) {
		t.Fatal("a second batch went in beside it")
	}
}

// TestReliefWorksForAWaitingApply: a waiting feed asks nothing twice, so the
// relief must see it at each check. All segments here are younger than
// SegmentMaxAge, and the use is under the limit: the high mark alone takes
// none of them.
func TestReliefWorksForAWaitingApply(t *testing.T) {
	ctx := context.Background()
	cfg := reliefConfig(t.TempDir(), 1<<20)
	cfg.SegmentMaxAge = time.Hour
	e, relief := openManual(t, cfg)
	setBudget(e, seedQuiet(t, e, 20)+10)
	ageSegments(e, -time.Hour) // seedQuiet made them old
	now := time.Now()
	relief.check(ctx, now.Add(2*time.Second))
	if n := countSealed(t, e, 20); n != 0 {
		t.Fatalf("%d young segments sealed with nobody waiting", n)
	}

	room := e.ApplyRoom()
	size := e.writeBudget.limit / 20
	if room.Take(size) {
		t.Fatal("there is room")
	}
	wait := waitAsync(ctx, room, size)
	waitForLine(t, e.writeBudget, 1)
	relief.check(ctx, now.Add(4*time.Second))
	answered(t, "the apply", wait, nil)
	if stats := e.WriteBudgetStats(); stats.RefusedTotal != 0 || stats.HeldBytes > stats.LimitBytes/2 {
		t.Fatalf("stats after the relief: %+v, want no refusal and half the budget at most", stats)
	}
}

// TestReliefStartsOverTheLimit: a follower that stands over its limit comes
// back although young segments alone hold more than the low mark. Before, the
// relief sealed nothing there, because no append was refused.
func TestReliefStartsOverTheLimit(t *testing.T) {
	ctx := context.Background()
	cfg := reliefConfig(t.TempDir(), 1<<20)
	cfg.SegmentMaxAge = 30 * time.Second
	e, relief := openManual(t, cfg)
	apply := func(name string) {
		if _, err := e.AppendAt(ctx, name, makeRecs(0, 20), 0); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 60 {
		apply(fmt.Sprintf("quiet-%04d", i))
	}
	limit := budgetHeld(e) / 6
	ageSegments(e, time.Hour)
	for i := range 8 { // 8/60 of the quiet bytes: 80% of the limit
		apply(fmt.Sprintf("young-%04d", i))
	}
	setBudget(e, limit)

	now := time.Now()
	for i := range 5 {
		relief.check(ctx, now.Add(time.Duration(i)*time.Second))
	}
	if held := budgetHeld(e); held > limit/2 {
		t.Fatalf("the follower holds %d of a limit of %d after 5 checks, want at most half", held, limit)
	}
}

// TestFollowerStaysInsideTheBudget runs many streams against the live relief.
// Each one applies its rows the way the feed does. The use must never pass the
// limit, and each stream must come to its end.
func TestFollowerStaysInsideTheBudget(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 24<<10)
	cfg.SegmentMaxAge = time.Hour
	e := openEngine(t, cfg)
	defer e.Close()
	const streams, batches, rows = 40, 6, 20
	var waited atomic.Int64
	var wg sync.WaitGroup
	for i := range streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("feed-%02d", i)
			room := e.ApplyRoom()
			defer room.Release()
			for batch := range batches {
				records := makeRecs(batch*rows, rows)
				if err := applyWithRoom(e, room, name, records, int64(batch*rows), &waited); err != nil {
					t.Errorf("%s batch %d: %v", name, batch, err)
					return
				}
				if held := budgetHeld(e); held > cfg.WriteBudgetBytes {
					t.Errorf("%d bytes held of a limit of %d", held, cfg.WriteBudgetBytes)
				}
			}
		}()
	}
	wg.Wait()

	if waited.Load() == 0 {
		t.Fatal("no stream waited: the test proves nothing")
	}
	for i := range streams {
		got := readAll(t, e, fmt.Sprintf("feed-%02d", i), batches*rows+10)
		if len(got) != batches*rows {
			t.Fatalf("feed-%02d has %d rows, want %d", i, len(got), batches*rows)
		}
		assertContiguous(t, got, 0)
	}
	if b := e.writeBudget; b.promised != 0 || len(b.waiting) != 0 {
		t.Fatalf("promised %d, %d in line after the last stream", b.promised, len(b.waiting))
	}
}

// applyWithRoom is one batch of a follower: take room or wait for it, apply,
// give the room back.
func applyWithRoom(e *Engine, room *ApplyRoom, name string, records []types.Record, position int64, waited *atomic.Int64) error {
	size := walEncodedSize(records)
	for !room.Take(size) {
		waited.Add(1)
		if err := room.Wait(context.Background(), size); err != nil {
			return err
		}
	}
	defer room.Spend(size)
	_, err := e.AppendAt(context.Background(), name, records, position)
	return err
}
