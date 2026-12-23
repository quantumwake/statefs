package manifest

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestReplaceBlocksAtomicSwap verifies the compaction commit point: after
// ReplaceBlocks, the merged block is the only ACTIVE block and its sources are
// tombstoned — no window in which both are ACTIVE.
func TestReplaceBlocksAtomicSwap(t *testing.T) {
	m := newTestManifest(t)
	ctx := context.Background()

	mustInsert(t, m,
		testBlock("s1", "ns", 0, 49),
		testBlock("s2", "ns", 50, 99),
	)

	merged := testBlock("m1", "ns", 0, 99)
	if err := m.ReplaceBlocks(ctx, merged, []string{"s1", "s2"}); err != nil {
		t.Fatalf("ReplaceBlocks: %v", err)
	}

	active, err := m.ListBlocks(ctx, "ns")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(active) != 1 || active[0].ID != "m1" {
		t.Fatalf("expected only merged block active, got %d: %+v", len(active), active)
	}
	// Row count must reflect the merged block exactly (no double-count, no loss).
	n, err := m.GetNamespaceRowCount(ctx, "ns")
	if err != nil {
		t.Fatalf("row count: %v", err)
	}
	if n != 100 {
		t.Fatalf("row count = %d, want 100", n)
	}
}

// TestReplaceBlocksRollsBackOnError verifies the swap is all-or-nothing: if the
// insert fails (duplicate id collides with an existing ACTIVE block), nothing is
// committed — the sources stay ACTIVE and no partial merged block appears.
func TestReplaceBlocksRollsBackOnError(t *testing.T) {
	m := newTestManifest(t)
	ctx := context.Background()

	mustInsert(t, m,
		testBlock("s1", "ns", 0, 49),
		testBlock("s2", "ns", 50, 99),
	)

	// Reuse an existing primary key so the INSERT inside the txn fails.
	dup := testBlock("s1", "ns", 0, 99)
	if err := m.ReplaceBlocks(ctx, dup, []string{"s1", "s2"}); err == nil {
		t.Fatalf("expected ReplaceBlocks to fail on duplicate id")
	}

	// Both sources must still be ACTIVE — the failed swap left the manifest untouched.
	active, err := m.ListBlocks(ctx, "ns")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(active) != 2 {
		t.Fatalf("expected 2 sources still active after rollback, got %d: %+v", len(active), active)
	}
	for _, b := range active {
		if b.Status != types.BlockStatusActive {
			t.Fatalf("block %s not ACTIVE after rollback: %s", b.ID, b.Status)
		}
	}
}

// TestReplaceBlocksRefusesWhenASourceIsGone pins the commit's condition
// (STAB-ENG-5): a compaction planned against s1+s2 must not land its merged
// block once a source is no longer ACTIVE — a truncate tombstoned s2, or a
// delete removed the namespace — because that would put the removed rows
// back. Nothing is written, and the error is the typed one the compactor
// keys on.
func TestReplaceBlocksRefusesWhenASourceIsGone(t *testing.T) {
	ctx := context.Background()

	t.Run("a source tombstoned meanwhile", func(t *testing.T) {
		m := newTestManifest(t)
		mustInsert(t, m, testBlock("s1", "ns", 0, 49), testBlock("s2", "ns", 50, 99))
		if err := m.TombstoneBlocks(ctx, []string{"s2"}); err != nil {
			t.Fatal(err)
		}

		err := m.ReplaceBlocks(ctx, testBlock("m1", "ns", 0, 99), []string{"s1", "s2"})
		if !errors.Is(err, types.ErrCompactionSourcesGone) {
			t.Fatalf("ReplaceBlocks with a tombstoned source: err = %v, want ErrCompactionSourcesGone", err)
		}

		active, _ := m.ListBlocks(ctx, "ns")
		if len(active) != 1 || active[0].ID != "s1" {
			t.Fatalf("after the refused swap only s1 stays ACTIVE (s2 stays tombstoned, m1 never lands), got %+v", active)
		}
	})

	t.Run("the namespace deleted meanwhile", func(t *testing.T) {
		m := newTestManifest(t)
		mustInsert(t, m, testBlock("s1", "ns", 0, 49), testBlock("s2", "ns", 50, 99))
		if _, err := m.DeleteNamespace(ctx, "ns"); err != nil {
			t.Fatal(err)
		}

		err := m.ReplaceBlocks(ctx, testBlock("m1", "ns", 0, 99), []string{"s1", "s2"})
		if !errors.Is(err, types.ErrCompactionSourcesGone) {
			t.Fatalf("ReplaceBlocks into a deleted namespace: err = %v, want ErrCompactionSourcesGone", err)
		}

		if active, _ := m.ListBlocks(ctx, "ns"); len(active) != 0 {
			t.Fatalf("a deleted namespace must stay empty; the merged block resurrected it: %+v", active)
		}
		if n, _ := m.GetNamespaceRowCount(ctx, "ns"); n != 0 {
			t.Fatalf("row count of a deleted namespace = %d, want 0", n)
		}
	})
}

// TestNamespaceHeadsIsTheBatchOfRowCounts: one query answers what
// GetNamespaceRowCount answers per namespace, for every namespace with an
// ACTIVE block — and nothing for one whose blocks are all tombstoned.
func TestNamespaceHeadsIsTheBatchOfRowCounts(t *testing.T) {
	m := newTestManifest(t)
	ctx := context.Background()
	mustInsert(t, m,
		testBlock("a1", "alpha", 0, 49), testBlock("a2", "alpha", 50, 99),
		testBlock("b1", "beta", 0, 9),
		testBlock("g1", "gone", 0, 4),
	)
	if err := m.TombstoneBlocks(ctx, []string{"g1"}); err != nil {
		t.Fatal(err)
	}

	heads, err := m.NamespaceHeads(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range []string{"alpha", "beta"} {
		want, _ := m.GetNamespaceRowCount(ctx, ns)
		if heads[ns] != want {
			t.Fatalf("heads[%s] = %d, want the row count %d", ns, heads[ns], want)
		}
	}
	if heads["alpha"] != 100 || heads["beta"] != 10 {
		t.Fatalf("heads = %v, want alpha 100, beta 10", heads)
	}
	if _, listed := heads["gone"]; listed {
		t.Fatalf("a namespace with only tombstoned blocks has no head: %v", heads)
	}
}

// TestNamespacesOutOfRow: a gap, a gap at row 0, an overlap, two blocks for the
// same rows and a wrong row count are found; blocks that are not ACTIVE and
// namespaces that are whole are not.
func TestNamespacesOutOfRow(t *testing.T) {
	ctx := context.Background()
	m := newTestManifest(t)
	moreRows, gone := testBlock("r1", "rows", 0, 9), testBlock("w4", "whole", 5, 14)
	moreRows.RowCount++
	gone.Status = types.BlockStatusTombstoned
	mustInsert(t, m,
		testBlock("w1", "whole", 0, 9), testBlock("w2", "whole", 10, 19), testBlock("w3", "whole", 20, 20), gone,
		testBlock("o1", "one", 0, 9),
		testBlock("g1", "gap", 0, 9), testBlock("g2", "gap", 11, 19),
		testBlock("s1", "start", 5, 9),
		testBlock("v1", "overlap", 0, 9), testBlock("v2", "overlap", 9, 19),
		testBlock("t1", "twice", 0, 9), testBlock("t2", "twice", 0, 9),
		moreRows, testBlock("r2", "rows", 10, 19),
	)

	got, err := m.NamespacesOutOfRow(ctx)
	if want := []string{"gap", "overlap", "rows", "start", "twice"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("%v, %v, want %v", got, err, want)
	}
}
