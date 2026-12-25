package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// shareConfig bounds one identity or one tenant to 8 KiB of a 1 MiB budget.
func shareConfig(dir, full string) Config {
	cfg := reliefConfig(dir, 1<<20)
	cfg.SegmentMaxAge = time.Hour // so only a refusal can start a relief
	cfg.WriteIdentityShareBytes, cfg.WriteTenantShareBytes = 8<<10, 1<<20
	if full == "tenant" {
		cfg.WriteIdentityShareBytes, cfg.WriteTenantShareBytes = 1<<20, 8<<10
	}
	return cfg
}

// fillShare writes small new namespaces until the share of ctx refuses one.
// Another tenant fills the member to its high mark first. A share refuses
// only then.
func fillShare(t *testing.T, e *Engine, ctx context.Context, prefix string) int {
	t.Helper()
	fillToHighMark(t, e)
	for i := range 1000 {
		_, err := e.Append(ctx, fmt.Sprintf("%s-%d", prefix, i), makeRecs(0, 20))
		if errors.Is(err, ErrOverWriteBudget) {
			return i
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Fatalf("%s: the share never refused", prefix)
	return 0
}

// fillToHighMark writes one other tenant past the member high mark, and
// leaves a quarter of the budget free. The first charge of that tenant may
// pass its own share. A later call finds the member already there.
func fillToHighMark(t *testing.T, e *Engine) {
	t.Helper()
	e.writeBudget.mu.Lock()
	limit := e.writeBudget.limit
	held := e.writeBudget.current + e.writeBudget.promised
	mark := limit - limit/4
	e.writeBudget.mu.Unlock()
	if held > mark {
		return
	}

	// One string field encodes as 14 bytes plus its text.
	payload := mark - held + 1 - 14
	if payload < 1 {
		payload = 1
	}
	rec := []types.Record{{"p": strings.Repeat("x", int(payload))}}
	size := walEncodedSize(rec)
	if held+size > limit {
		payload -= held + size - limit
		if payload < 1 {
			t.Fatal("the member has no room to reach its high mark")
		}
		rec = []types.Record{{"p": strings.Repeat("x", int(payload))}}
		size = walEncodedSize(rec)
	}
	if held+size <= mark {
		t.Fatalf("marker of %d bytes ends at %d, the high mark is %d", size, held+size, mark)
	}

	ctx := WithWriteHolder(context.Background(), "marker", "marker")
	if _, err := e.Append(ctx, "marker-ns", rec); err != nil {
		t.Fatalf("marker: %v", err)
	}
}

// shareHeld reads the tight share for full, which is "identity" or "tenant".
func shareHeld(e *Engine, full, identity, tenant string) int64 {
	e.writeBudget.mu.Lock()
	defer e.writeBudget.mu.Unlock()
	if full == "tenant" {
		return e.writeBudget.byTenant[tenant]
	}
	return e.writeBudget.byIdentity[identity]
}

// The relief of a refused share stops at half of that share. A small refusal
// must not leave the target at the full share.
func TestTheShareReliefTargetIsHalf(t *testing.T) {
	e, relief := openManual(t, reliefConfig(t.TempDir(), 100000))
	e.writeBudget.mu.Lock()
	e.writeBudget.identityShare = 100000
	e.writeBudget.tenantShare = 8000
	e.writeBudget.mu.Unlock()

	acme := writeHolder{identity: "alice", tenant: "acme"}
	other := writeHolder{identity: "bob", tenant: "other"}
	if err := e.writeBudget.tryAdmit(70000, other); err != nil {
		t.Fatal(err)
	}
	if err := e.writeBudget.tryAdmit(6000, acme); err != nil {
		t.Fatal(err)
	}
	e.writeBudget.noteShareRefusal(3000, acme)
	relief.noteShares(time.Now())

	got := relief.shares[writeHolder{tenant: "acme"}]
	if got == nil {
		t.Fatal("the refused tenant share was not taken")
	}
	if got.target != 4000 {
		t.Fatalf("target %d, want half of the tenant share", got.target)
	}
}

// A share can be full of quiet namespaces while the member has room. The
// relief must give that share its bytes back, and leave the others' small
// segments alone.
func TestReliefFreesAFullShare(t *testing.T) {
	for _, full := range []string{"identity", "tenant"} {
		t.Run(full, func(t *testing.T) {
			cfg := shareConfig(t.TempDir(), full)
			// The check below wants the member under 1<<19. The high mark of
			// the shareConfig budget sits above that.
			cfg.WriteBudgetBytes = 1 << 18
			e, relief := openManual(t, cfg)
			alice := WithWriteHolder(context.Background(), "alice", "acme")
			bob := WithWriteHolder(context.Background(), "bob", "other")
			if _, err := e.Append(bob, "bob", makeRecs(0, 20)); err != nil {
				t.Fatal(err)
			}

			quiet := fillShare(t, e, alice, "quiet")
			if held := budgetHeld(e); held > 1<<19 {
				t.Fatalf("held %d: the test needs a member with room", held)
			}
			refusedAt := time.Now()

			// The first look finds segments that can be too young. The second,
			// with no new refusal, takes them.
			relief.check(context.Background(), refusedAt)
			relief.check(context.Background(), refusedAt.Add(reliefCheckInterval))
			if _, err := e.Append(alice, "live", makeRecs(0, 20)); err != nil {
				t.Fatalf("alice is still refused: %v", err)
			}

			sealed := 0
			for i := range quiet {
				if sealedRows(t, e, fmt.Sprintf("quiet-%d", i)) > 0 {
					sealed++
				}
			}
			if sealed == 0 || sealed == quiet {
				t.Fatalf("%d of %d namespaces sealed, want some: the relief ends at half of the share", sealed, quiet)
			}
			if rows := sealedRows(t, e, "bob"); rows != 0 {
				t.Fatal("bob's small segment sealed for alice's share")
			}

			// The live append can take the share over the target again. One more
			// round frees that, and the look after it ends the relief.
			relief.check(context.Background(), refusedAt.Add(2*reliefCheckInterval))
			relief.check(context.Background(), refusedAt.Add(3*reliefCheckInterval))
			if len(relief.shares) != 0 {
				t.Fatalf("the relief still works for %d shares after the target", len(relief.shares))
			}
		})
	}
}

// A full share is not refused while the member is below its high mark.
// The relief then seals the quiet segments of that share.
func TestAFullShareBelowTheHighMarkSeals(t *testing.T) {
	for _, full := range []string{"identity", "tenant"} {
		t.Run(full, func(t *testing.T) {
			e, relief := openManual(t, shareConfig(t.TempDir(), full))
			alice := WithWriteHolder(context.Background(), "alice", "acme")
			const share = 8 << 10
			mark := int64(share - share/4)
			var quiet int
			for quiet < 1000 && shareHeld(e, full, "alice", "acme") < mark {
				if _, err := e.Append(alice, fmt.Sprintf("quiet-%d", quiet), makeRecs(0, 20)); err != nil {
					t.Fatalf("append %d: %v", quiet, err)
				}
				quiet++
			}
			if shareHeld(e, full, "alice", "acme") < mark {
				t.Fatal("the share never reached its high mark")
			}
			if budgetHeld(e) > 1<<20-1<<20/4 {
				t.Fatal("the member is already at its high mark")
			}
			if _, err := e.Append(alice, "live", makeRecs(0, 20)); err != nil {
				t.Fatalf("refused below the member high mark: %v", err)
			}
			if got := e.WriteBudgetStats().RefusedTotal; got != 0 {
				t.Fatalf("refused_total = %d, want 0", got)
			}

			ageSegments(e, time.Hour)
			relief.check(context.Background(), time.Now())
			sealed := 0
			for i := range quiet {
				if sealedRows(t, e, fmt.Sprintf("quiet-%d", i)) > 0 {
					sealed++
				}
			}
			if sealed == 0 {
				t.Fatal("no quiet segment sealed")
			}
		})
	}
}

// Many refused shares cost one pass and one round, and each one is served.
func TestReliefServesManySharesInOneRound(t *testing.T) {
	e, relief := openManual(t, shareConfig(t.TempDir(), "identity"))
	const holders = 6
	ctxs := make([]context.Context, holders)
	for i := range ctxs {
		name := fmt.Sprintf("holder-%d", i)
		ctxs[i] = WithWriteHolder(context.Background(), name, "acme")
		fillShare(t, e, ctxs[i], name)
	}

	relief.checkShares(context.Background(), time.Now().Add(reliefCheckInterval))
	for i, ctx := range ctxs {
		if _, err := e.Append(ctx, fmt.Sprintf("live-%d", i), makeRecs(0, 20)); err != nil {
			t.Fatalf("holder %d after one round: %v", i, err)
		}
	}
}

// A segment that opened after the refusal is not taken for it, and the share
// then leaves the relief.
func TestShareReliefTakesNoSegmentOpenedAfterTheRefusal(t *testing.T) {
	e, relief := openManual(t, shareConfig(t.TempDir(), "identity"))
	alice := WithWriteHolder(context.Background(), "alice", "acme")
	quiet := fillShare(t, e, alice, "quiet")

	before := time.Now().Add(-time.Minute)
	relief.checkShares(context.Background(), before)
	relief.checkShares(context.Background(), time.Now().Add(time.Minute))
	for i := range quiet {
		if sealedRows(t, e, fmt.Sprintf("quiet-%d", i)) > 0 {
			t.Fatalf("quiet-%d opened after the refusal and was sealed", i)
		}
	}
	if len(relief.shares) != 0 {
		t.Fatal("the relief still works for a share it can do nothing for")
	}
}

// Failed seals for a share pause the share part only.
func TestShareReliefHasItsOwnPause(t *testing.T) {
	e, relief := openManual(t, shareConfig(t.TempDir(), "identity"))
	alice := WithWriteHolder(context.Background(), "alice", "acme")
	fillShare(t, e, alice, "quiet")

	e.sealErr = func() error { return errors.New("injected seal failure") }
	relief.checkShares(context.Background(), time.Now().Add(reliefCheckInterval))
	if relief.sharePause.failedRounds != 1 || relief.sharePause.notBefore.IsZero() {
		t.Fatalf("share pause = %+v, want one failed round", relief.sharePause)
	}
	if relief.failedRounds != 0 || !relief.notBefore.IsZero() {
		t.Fatalf("the member's total waits for a share: %+v", relief.reliefPause)
	}

	// When the disk is back, the same namespaces serve the share.
	e.sealErr = nil
	relief.checkShares(context.Background(), time.Now().Add(2*reliefMaxWait))
	if _, err := e.Append(alice, "live", makeRecs(0, 20)); err != nil {
		t.Fatalf("alice after the disk came back: %v", err)
	}
}

// One segment keeps one total for each holder, however many appends it has.
func TestSegmentKeepsOneTotalForEachHolder(t *testing.T) {
	cfg := reliefConfig(t.TempDir(), 1<<20)
	e, _ := openManual(t, cfg)
	for i := range 50 {
		ctx := WithWriteHolder(context.Background(), fmt.Sprintf("identity-%d", i%2), "acme")
		if _, err := e.Append(ctx, "shared", makeRecs(i, 1)); err != nil {
			t.Fatal(err)
		}
	}

	segment := e.loadView("shared").active
	if got := len(segment.writeCharges); got != 2 {
		t.Fatalf("%d charges for 2 holders", got)
	}

	byShare := map[writeHolder]int64{}
	segment.eachShare(func(share writeHolder, n int64) { byShare[share] += n })
	if got := byShare[writeHolder{tenant: "acme"}]; got != segment.writeBudgetReserved() {
		t.Fatalf("the tenant holds %d of the %d bytes it wrote", got, segment.writeBudgetReserved())
	}
	if byShare[writeHolder{identity: "identity-0"}]+byShare[writeHolder{identity: "identity-1"}] != segment.writeBudgetReserved() {
		t.Fatalf("the identities hold %v, the segment %d", byShare, segment.writeBudgetReserved())
	}
}

// Writers, deletes and the relief run together, and in the end no share holds
// a byte that no segment has.
func TestSharesComeBackToZero(t *testing.T) {
	cfg := shareConfig(t.TempDir(), "identity")
	e := openEngine(t, cfg)
	defer e.Close()

	var wg sync.WaitGroup
	for w := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := WithWriteHolder(context.Background(), fmt.Sprintf("identity-%d", w%2), fmt.Sprintf("tenant-%d", w%3))
			for i := range 300 {
				ns := fmt.Sprintf("w%d-%d", w, i%40)
				if _, err := e.Append(ctx, ns, makeRecs(0, 5)); err != nil && !errors.Is(err, ErrOverWriteBudget) {
					t.Errorf("append: %v", err)
					return
				}
				if i%50 != 49 {
					continue
				}
				if err := e.DeleteNamespace(context.Background(), ns); err != nil {
					t.Errorf("delete: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	for w := range 4 {
		for i := range 40 {
			if err := e.DeleteNamespace(context.Background(), fmt.Sprintf("w%d-%d", w, i)); err != nil {
				t.Fatal(err)
			}
		}
	}
	waitForBudgetReleased(t, e)
	e.writeBudget.mu.Lock()
	defer e.writeBudget.mu.Unlock()
	if len(e.writeBudget.byIdentity) != 0 || len(e.writeBudget.byTenant) != 0 {
		t.Fatalf("shares left: %v %v", e.writeBudget.byIdentity, e.writeBudget.byTenant)
	}
}

// TestARefusalCountsOnce: refused_total counts answers to clients. An append
// that a share refuses, and then the member total, is one answer. So is one
// that a share refuses and that nothing helps. One that gets in is none.
func TestARefusalCountsOnce(t *testing.T) {
	ctx := WithWriteHolder(context.Background(), "alice", "acme")
	for name, tc := range map[string]struct {
		rowsOfABlock int
		fill         bool // the total fills up while the share is freed
		refused      int64
		shares       int
	}{
		"the share, then the total": {rowsOfABlock: 1, fill: true, refused: 1},
		"the share only":            {rowsOfABlock: 1000, refused: 1, shares: 1},
		"admitted after the seal":   {rowsOfABlock: 1},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := shareConfig(t.TempDir(), "identity")
			cfg.FlushThreshold = tc.rowsOfABlock
			e, _ := openManual(t, cfg)
			fillToHighMark(t, e)
			batch := makeRecs(0, 20)
			size := walEncodedSize(batch)
			var once sync.Once
			e.beforeSeal = func() {
				if tc.fill {
					once.Do(func() { e.writeBudget.admit(1 << 20) })
				}
			}

			var err error
			for e.writeBudget.byIdentity["alice"]+size <= e.writeBudget.identityShare {
				if _, err = e.Append(ctx, "ns", batch); err != nil {
					t.Fatal(err)
				}
			}
			_, err = e.Append(ctx, "ns", batch)
			if errors.Is(err, ErrOverWriteBudget) != (tc.refused > 0) {
				t.Fatalf("the append: %v", err)
			}
			if got := e.WriteBudgetStats().RefusedTotal; got != tc.refused {
				t.Errorf("refused_total = %d, want %d", got, tc.refused)
			}
			if got := e.writeBudget.takeShares(); len(got) != tc.shares {
				t.Errorf("refused shares = %v, want %d", got, tc.shares)
			}
		})
	}
}

// A tenant that holds nothing is not another tenant. A zero entry stays out
// of the tenant share.
func TestAShareIgnoresATenantWithNoBytes(t *testing.T) {
	held := map[string]int64{"other": 0, "acme": 10}
	if anotherTenantHolds(held, "acme") {
		t.Fatal("a tenant that holds nothing counts as another tenant")
	}
}

// Quiet segments that cannot bring a high share down to its target stay
// open. The member relief has the same rule.
func TestQuietReliefLeavesSegmentsThatCannotReachTheTarget(t *testing.T) {
	e, relief := openManual(t, shareConfig(t.TempDir(), "identity"))
	alice := WithWriteHolder(context.Background(), "alice", "acme")
	const share = int64(8 << 10)
	mark := share - share/4
	for i := 0; shareHeld(e, "identity", "alice", "acme") < mark; i++ {
		if _, err := e.Append(alice, fmt.Sprintf("busy-%d", i), makeRecs(0, 20)); err != nil {
			t.Fatalf("busy append %d: %v", i, err)
		}
		if i > 1000 {
			t.Fatal("the share never reached its high mark")
		}
	}

	const quiet = 5
	for i := 0; i < quiet; i++ {
		if _, err := e.Append(alice, fmt.Sprintf("quiet-%d", i), makeRecs(0, 1)); err != nil {
			t.Fatalf("quiet append %d: %v", i, err)
		}
	}
	e.segments.Range(func(k, v any) bool {
		name, ok := k.(string)
		if !ok || !strings.HasPrefix(name, "quiet-") {
			return true
		}
		if active := v.(*nsHandle).view.Load().activeOrNil(); active != nil {
			active.openedAt = active.openedAt.Add(-time.Hour)
		}
		return true
	})

	relief.check(context.Background(), time.Now())
	for i := 0; i < quiet; i++ {
		if rows := sealedRows(t, e, fmt.Sprintf("quiet-%d", i)); rows != 0 {
			t.Fatalf("quiet-%d sealed %d rows", i, rows)
		}
	}
}

// After a refusal, the relief seals quiet segments even when they cannot
// bring the share to its target.
func TestARefusalStillSealsSegmentsThatCannotReachTheTarget(t *testing.T) {
	e, relief := openManual(t, shareConfig(t.TempDir(), "identity"))
	fillToHighMark(t, e)
	alice := WithWriteHolder(context.Background(), "alice", "acme")

	const quiet = 5
	for i := 0; i < quiet; i++ {
		if _, err := e.Append(alice, fmt.Sprintf("quiet-%d", i), makeRecs(0, 1)); err != nil {
			t.Fatalf("quiet append %d: %v", i, err)
		}
	}
	refused := false
	for i := 0; i < 1000; i++ {
		_, err := e.Append(alice, fmt.Sprintf("busy-%d", i), makeRecs(0, 20))
		if errors.Is(err, ErrOverWriteBudget) {
			refused = true
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if !refused {
		t.Fatal("the share never refused")
	}

	e.segments.Range(func(k, v any) bool {
		name, ok := k.(string)
		if !ok || !strings.HasPrefix(name, "quiet-") {
			return true
		}
		if active := v.(*nsHandle).view.Load().activeOrNil(); active != nil {
			active.openedAt = active.openedAt.Add(-2 * reliefCheckInterval)
		}
		return true
	})

	relief.check(context.Background(), time.Now())
	sealed := 0
	for i := 0; i < quiet; i++ {
		if sealedRows(t, e, fmt.Sprintf("quiet-%d", i)) > 0 {
			sealed++
		}
	}
	if sealed == 0 {
		t.Fatal("a refusal left the quiet segments open")
	}
}

// A failed seal holds the namespace. The next share refusal does not try
// that seal again while the hold lasts.
func TestSealForShareObeysTheHold(t *testing.T) {
	e, _ := openManual(t, shareConfig(t.TempDir(), "identity"))
	alice := WithWriteHolder(context.Background(), "alice", "acme")
	if _, err := e.Append(alice, "ns", makeRecs(0, 1)); err != nil {
		t.Fatal(err)
	}
	h, ok := e.nsHandleFor("ns", false)
	if !ok {
		t.Fatal("the namespace has no tail")
	}
	h.holdRelief()
	_, err := e.sealForShare(context.Background(), "ns", h, 1, writeHolder{identity: "alice", tenant: "acme"})
	if !errors.Is(err, ErrOverWriteBudget) {
		t.Fatalf("seal during the hold = %v", err)
	}
}
