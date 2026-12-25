package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// One identity's unsealed bytes stop at its share. The same tenant's other
// identity is admitted while no other tenant holds bytes. Once another
// tenant holds bytes, that identity stops at the tenant share. Deleting
// the namespaces gives the share back.
func TestWriteShareStopsOneIdentity(t *testing.T) {
	ctx := context.Background()
	one := bigRecs(0, 1, 3000)
	size := walEncodedSize(one)
	budget := size * 8
	share := budget - budget/4
	cfg := writeBudgetConfig(t.TempDir(), budget)
	cfg.WriteIdentityShareBytes = share
	cfg.WriteTenantShareBytes = share
	e := openEngine(t, cfg)
	defer e.Close()

	alice := WithWriteHolder(ctx, "alice", "acme")
	bob := WithWriteHolder(ctx, "bob", "other")
	carol := WithWriteHolder(ctx, "carol", "acme")

	var held []string
	for i := 0; i < 20; i++ {
		ns := fmt.Sprintf("a%d", i)
		_, err := e.Append(alice, ns, bigRecs(i, 1, 3000))
		if errors.Is(err, ErrOverWriteBudget) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, ns)
	}
	if len(held) == 0 {
		t.Fatal("alice admitted nothing")
	}
	if got := budgetHeld(e); got > share {
		t.Fatalf("alice holds %d bytes, the share is %d and the member budget is larger", got, share)
	}
	if _, err := e.Append(carol, "carol", one); err != nil {
		t.Fatalf("same tenant while no other tenant holds bytes: %v", err)
	}
	if _, err := e.Append(bob, "bob", one); err != nil {
		t.Fatalf("another tenant: %v", err)
	}
	if _, err := e.Append(carol, "carol-more", one); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("same tenant while another tenant holds bytes: %v, want ErrOverWriteBudget", err)
	}
	if _, err := e.Append(alice, "a-more", one); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("alice past her share: %v", err)
	}

	for _, ns := range held {
		if err := e.DeleteNamespace(ctx, ns); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.Append(alice, "a-after", one); err != nil {
		t.Fatalf("alice after the namespaces were deleted: %v", err)
	}
}

// One tenant alone writes past half of the write budget. After another
// tenant holds bytes, the first tenant stops at that half.
func TestALoneTenantPassesTheHalf(t *testing.T) {
	ctx := context.Background()
	one := bigRecs(0, 1, 3000)
	size := walEncodedSize(one)
	budget := size * 8
	cfg := writeBudgetConfig(t.TempDir(), budget)
	cfg.WriteIdentityShareBytes = budget
	cfg.WriteTenantShareBytes = budget / 2
	e := openEngine(t, cfg)
	defer e.Close()

	alice := WithWriteHolder(ctx, "alice", "acme")
	for i := 0; i < 6; i++ {
		if _, err := e.Append(alice, fmt.Sprintf("n%d", i), one); err != nil {
			t.Fatalf("append %d while alone: %v", i, err)
		}
	}

	bob := WithWriteHolder(ctx, "bob", "other")
	if _, err := e.Append(bob, "bob", one); err != nil {
		t.Fatalf("another tenant: %v", err)
	}

	if _, err := e.Append(alice, "n-more", one); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("same tenant once another holds bytes: %v, want ErrOverWriteBudget", err)
	}
}

// A lone writer of three namespaces keeps writing past the identity share.
// No size rotation is set. Each record is at least the share-seal floor, so
// the namespace being written can be sealed without cutting a one-row block.
// The test counts refusals and wants none.
func TestALoneWriterIsNotRefused(t *testing.T) {
	ctx := context.Background()
	one := []types.Record{{"p": strings.Repeat("x", int(minSealBytes))}}
	size := walEncodedSize(one)
	if size < minSealBytes {
		t.Fatalf("record is %d bytes, the floor is %d", size, minSealBytes)
	}
	share := 3 * size
	cfg := writeBudgetConfig(t.TempDir(), share*4)
	cfg.SegmentMaxBytes = 0
	cfg.MaxRowsPerFile = 0
	cfg.MemtableMaxBytes = 0
	cfg.FlushThreshold = 1000
	cfg.SegmentMaxAge = time.Second
	cfg.WriteIdentityShareBytes = share
	cfg.WriteTenantShareBytes = share * 2
	e := openEngine(t, cfg)
	defer e.Close()

	alice := WithWriteHolder(ctx, "alice", "acme")
	namespaces := []string{"n0", "n1", "n2"}
	var admitted int64
	target := share + 3*size
	var n int
	for admitted < target {
		ns := namespaces[n%len(namespaces)]
		n++
		if n > 30 {
			t.Fatalf("still short after %d appends; admitted %d share %d held %d", n, admitted, share, budgetHeld(e))
		}
		_, err := e.Append(alice, ns, one)
		if errors.Is(err, ErrOverWriteBudget) {
			t.Fatalf("refused append %d to %s; admitted %d share %d held %d", n, ns, admitted, share, budgetHeld(e))
		}
		if err != nil {
			t.Fatal(err)
		}
		admitted += size
	}
	if admitted <= share {
		t.Fatalf("admitted %d, share %d", admitted, share)
	}
	for _, ns := range namespaces {
		waitForSealed(t, e, ns, 1)
	}
}

// A segment under the floor is not sealed to free a share. One small row
// stays one row, and the next append is refused.
func TestAShareSealDoesNotMakeATinyBlock(t *testing.T) {
	ctx := context.Background()
	one := []types.Record{{"p": "x"}}
	size := walEncodedSize(one)
	cfg := writeBudgetConfig(t.TempDir(), size*2)
	cfg.FlushThreshold = 1000
	cfg.WriteIdentityShareBytes = size
	cfg.WriteTenantShareBytes = size * 2
	e := openEngine(t, cfg)
	defer e.Close()

	alice := WithWriteHolder(ctx, "alice", "acme")
	if _, err := e.Append(alice, "ns", one); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Append(alice, "ns", one); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("second append = %v, want ErrOverWriteBudget", err)
	}
	rows, err := e.logicalRowCount(ctx, "ns")
	if err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("rows = %d, want 1 (a one-row segment was sealed and rewritten)", rows)
	}
	if got := budgetHeld(e); got != size {
		t.Fatalf("held %d, want %d", got, size)
	}
}

// A WAL write that fails after the share was taken gives the share back.
// The next append of the same identity is admitted.
func TestAFailedWALWriteGivesTheShareBack(t *testing.T) {
	ctx := context.Background()
	one := bigRecs(0, 1, 3000)
	size := walEncodedSize(one)
	cfg := writeBudgetConfig(t.TempDir(), size*8)
	cfg.WriteIdentityShareBytes = size * 2
	cfg.WriteTenantShareBytes = size * 8
	e := openEngine(t, cfg)
	defer e.Close()

	alice := WithWriteHolder(ctx, "alice", "acme")
	if _, err := e.Append(alice, "ns", one); err != nil {
		t.Fatal(err)
	}
	h, ok := e.nsHandleFor("ns", false)
	if !ok || h.view.Load() == nil || h.view.Load().active == nil {
		t.Fatal("no active segment")
	}
	active := h.view.Load().active
	active.walMu.Lock()
	active.walClosed = true
	active.walMu.Unlock()

	if _, err := e.Append(alice, "ns", one); err == nil {
		t.Fatal("a closed wal accepted the append")
	}
	if got := budgetHeld(e); got != size {
		t.Fatalf("held %d after the failed append, want %d", got, size)
	}
	if got := active.writeBudgetReserved(); got != size {
		t.Fatalf("segment holds %d, want %d", got, size)
	}

	active.walMu.Lock()
	active.walClosed = false
	active.walMu.Unlock()
	if _, err := e.Append(alice, "ns", one); err != nil {
		t.Fatalf("the share was not given back: %v", err)
	}
}

// The lone-tenant rule is one function. tryAdmit, shareWouldRefuse and
// noteShareRefusal each use it. A zero share becomes half of the budget.
func TestTheLoneTenantRuleHasOneAnswer(t *testing.T) {
	b := newWriteBudget(800)
	if b.identityShare != 400 || b.tenantShare != 400 {
		t.Fatalf("default shares identity %d tenant %d, want half of 800", b.identityShare, b.tenantShare)
	}

	alone := writeHolder{identity: "alice", tenant: "acme"}
	if err := b.tryAdmit(500, alone); err != nil {
		t.Fatalf("a lone tenant below the high mark: %v", err)
	}
	if b.shareWouldRefuse(50, alone) {
		t.Fatal("shareWouldRefuse refused a lone tenant below the high mark")
	}
	b.noteShareRefusal(50, alone)
	if shares := b.takeShares(); len(shares) != 0 {
		t.Fatalf("noteShareRefusal recorded a lone tenant: %v", shares)
	}

	other := writeHolder{identity: "bob", tenant: "other"}
	if err := b.tryAdmit(10, other); err != nil {
		t.Fatalf("the other tenant: %v", err)
	}
	if b.shareWouldRefuse(50, alone) {
		t.Fatal("shareWouldRefuse refused below the high mark while another tenant holds bytes")
	}

	// 510 held. The high mark of 800 is 600. This append passes it, and the
	// tenant share is 400.
	if err := b.tryAdmit(100, alone); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("tryAdmit past the high mark with another tenant = %v", err)
	}
	if !b.shareWouldRefuse(100, alone) {
		t.Fatal("shareWouldRefuse admitted past the high mark")
	}
	b.noteShareRefusal(100, alone)
	shares := b.takeShares()
	if _, ok := shares[writeHolder{tenant: "acme"}]; !ok {
		t.Fatalf("noteShareRefusal did not record the tenant share: %v", shares)
	}
}

// A lone tenant past the high mark is not a share refusal. The tenant share
// stays off until another tenant holds bytes.
func TestALoneTenantPastTheHighMarkIsNotAShareRefusal(t *testing.T) {
	b := newWriteBudgetWithShares(800, 800, 400)
	alone := writeHolder{identity: "alice", tenant: "acme"}
	if err := b.tryAdmit(500, alone); err != nil {
		t.Fatal(err)
	}

	// 500 + 150 passes the high mark of 600. The tenant share is 400.
	if b.shareWouldRefuse(150, alone) {
		t.Fatal("shareWouldRefuse refused a lone tenant past the high mark")
	}
	if err := b.tryAdmit(150, alone); err != nil {
		t.Fatalf("tryAdmit past the high mark for a lone tenant: %v", err)
	}
	b.noteShareRefusal(150, alone)
	if shares := b.takeShares(); len(shares) != 0 {
		t.Fatalf("noteShareRefusal recorded a lone tenant past the high mark: %v", shares)
	}
}

// Another tenant past the high mark makes the tenant share refuse. The
// identity share still fits, so only the tenant rule can refuse.
func TestAnotherTenantShareRefusalPastTheHighMark(t *testing.T) {
	b := newWriteBudgetWithShares(800, 800, 400)
	alone := writeHolder{identity: "alice", tenant: "acme"}
	other := writeHolder{identity: "bob", tenant: "other"}
	if err := b.tryAdmit(500, alone); err != nil {
		t.Fatal(err)
	}
	if err := b.tryAdmit(10, other); err != nil {
		t.Fatal(err)
	}
	if !b.shareWouldRefuse(100, alone) {
		t.Fatal("shareWouldRefuse admitted past the high mark")
	}
	b.noteShareRefusal(100, alone)
	if _, ok := b.takeShares()[writeHolder{tenant: "acme"}]; !ok {
		t.Fatal("noteShareRefusal did not record the tenant share")
	}
}

// A tenant the member total refused counts as another tenant for the relief
// hold, even after it holds no bytes.
func TestARefusedTenantKeepsTheShare(t *testing.T) {
	b := newWriteBudgetWithShares(100, 100, 50)
	full := writeHolder{identity: "alice", tenant: "acme"}
	if err := b.tryAdmit(100, full); err != nil {
		t.Fatal(err)
	}
	if err := b.tryAdmit(1, writeHolder{identity: "bob", tenant: "other"}); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("a full member = %v", err)
	}
	b.release(reservationOf(40, full))
	b.mu.Lock()
	holds := anotherTenantHolds(b.byTenant, "acme")
	applies := b.tenantShareApplies("acme")
	b.mu.Unlock()
	if holds {
		t.Fatal("the other tenant holds bytes")
	}
	if !applies {
		t.Fatal("the refused tenant did not keep the share")
	}
	if !b.shareWouldRefuse(20, full) {
		t.Fatal("shareWouldRefuse admitted during the relief hold")
	}
	b.noteShareRefusal(20, full)
	if _, ok := b.takeShares()[writeHolder{tenant: "acme"}]; !ok {
		t.Fatal("noteShareRefusal did not record the tenant during the relief hold")
	}
	if err := b.tryAdmit(20, full); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("tryAdmit after the total refusal = %v", err)
	}
}

// The relief hold ends. After it, a lone tenant is not on the tenant share.
func TestTheReliefHoldEnds(t *testing.T) {
	b := newWriteBudgetWithShares(100, 100, 50)
	full := writeHolder{identity: "alice", tenant: "acme"}
	if err := b.tryAdmit(100, full); err != nil {
		t.Fatal(err)
	}
	if err := b.tryAdmit(1, writeHolder{identity: "bob", tenant: "other"}); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("a full member = %v", err)
	}
	b.release(reservationOf(40, full))
	b.mu.Lock()
	b.refusedUntil["other"] = time.Now().Add(-time.Second)
	applies := b.tenantShareApplies("acme")
	b.mu.Unlock()
	if applies {
		t.Fatal("the relief hold did not end")
	}
}

// The identity share still refuses past the high mark when the tenant share
// is the whole budget.
func TestTheIdentityShareRefusesPastTheHighMark(t *testing.T) {
	b := newWriteBudgetWithShares(800, 400, 800)
	alice := writeHolder{identity: "alice", tenant: "acme"}
	if err := b.tryAdmit(500, alice); err != nil {
		t.Fatal(err)
	}
	if err := b.tryAdmit(150, alice); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("past the identity share = %v", err)
	}
}

// A tenant the member total refused does not count as another tenant
// for itself.
func TestARefusedTenantDoesNotBindItself(t *testing.T) {
	b := newWriteBudgetWithShares(100, 100, 50)
	other := writeHolder{identity: "bob", tenant: "other"}
	if err := b.tryAdmit(100, other); err != nil {
		t.Fatal(err)
	}
	if err := b.tryAdmit(1, writeHolder{identity: "alice", tenant: "acme"}); !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("a full member = %v", err)
	}
	b.release(reservationOf(100, other))
	b.mu.Lock()
	applies := b.tenantShareApplies("acme")
	b.mu.Unlock()
	if applies {
		t.Fatal("a refused tenant binds itself")
	}
}

// Old relief holds are removed while another tenant still holds bytes.
func TestOldRefusalsLeaveWhileAnotherTenantHolds(t *testing.T) {
	b := newWriteBudgetWithShares(1000, 1000, 500)
	if err := b.tryAdmit(100, writeHolder{identity: "a", tenant: "acme"}); err != nil {
		t.Fatal(err)
	}
	if err := b.tryAdmit(10, writeHolder{identity: "b", tenant: "other"}); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	if b.refusedUntil == nil {
		b.refusedUntil = map[string]time.Time{}
	}
	for i := 0; i < 20; i++ {
		b.refusedUntil[fmt.Sprintf("old-%d", i)] = time.Now().Add(-time.Second)
	}
	b.refusedUntil["live"] = time.Now().Add(time.Hour)
	applies := b.tenantShareApplies("acme")
	left := len(b.refusedUntil)
	_, live := b.refusedUntil["live"]
	b.mu.Unlock()
	if !applies {
		t.Fatal("a tenant that still holds does not keep the share")
	}
	if !live || left != 1 {
		t.Fatalf("refusedUntil holds %d entries", left)
	}
}
