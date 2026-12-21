package engine

import (
	"errors"
	"path/filepath"
	"testing"
)

func newShareEngine(t *testing.T, budget, identityShare, tenantShare int64) *Engine {
	t.Helper()
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	cfg.BlockLoadBudgetBytes = budget
	cfg.BlockLoadIdentityShareBytes = identityShare
	cfg.BlockLoadTenantShareBytes = tenantShare
	eng, err := NewEngine(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	return eng
}

// One identity fills its tail share. Another tenant still charges. An index
// range charges the member semaphore and not the share. The member budget
// still has room when the second tail is refused, so the refusal is the share.
func TestTailShareStopsOneIdentity(t *testing.T) {
	eng := newShareEngine(t, 1000, 100, 200)

	first, err := eng.AcquireTailBytes(80, "alice", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.AcquireTailBytes(80, "alice", "acme"); !errors.Is(err, ErrOverMemoryBudget) {
		t.Fatalf("alice's second charge: %v, want ErrOverMemoryBudget", err)
	}

	other, err := eng.AcquireTailBytes(80, "bob", "other")
	if err != nil {
		t.Fatalf("another tenant: %v", err)
	}

	index, err := eng.AcquireReadBytes("index", 400)
	if err != nil {
		t.Fatalf("an index range must not use the tail share: %v", err)
	}

	first()
	again, err := eng.AcquireTailBytes(80, "alice", "acme")
	if err != nil {
		t.Fatalf("alice after release: %v", err)
	}
	again()
	other()
	index()
}

// The first charge may be larger than the share, so one oversized row can
// move. The next charge waits.
func TestOneOversizedTailChargeIsAdmitted(t *testing.T) {
	eng := newShareEngine(t, 1000, 100, 1000)

	first, err := eng.AcquireTailBytes(500, "alice", "acme")
	if err != nil {
		t.Fatalf("first charge over the share: %v", err)
	}
	if _, err := eng.AcquireTailBytes(1, "alice", "acme"); !errors.Is(err, ErrOverMemoryBudget) {
		t.Fatalf("second charge: %v, want ErrOverMemoryBudget", err)
	}
	if _, err := eng.AcquireTailBytes(1001, "alice", "acme"); !errors.Is(err, ErrBlockExceedsBudget) {
		t.Fatalf("over the whole budget: %v, want ErrBlockExceedsBudget", err)
	}
	first()
}

// A tenant share stops two identities of one tenant. Another tenant still charges.
func TestTailShareStopsOneTenant(t *testing.T) {
	eng := newShareEngine(t, 1000, 1000, 100)

	a, err := eng.AcquireTailBytes(80, "alice", "acme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.AcquireTailBytes(80, "carol", "acme"); !errors.Is(err, ErrOverMemoryBudget) {
		t.Fatalf("same tenant: %v, want ErrOverMemoryBudget", err)
	}
	if _, err := eng.AcquireTailBytes(80, "bob", "other"); err != nil {
		t.Fatalf("another tenant: %v", err)
	}
	a()
	if _, err := eng.AcquireTailBytes(80, "carol", "acme"); err != nil {
		t.Fatalf("same tenant after the release: %v", err)
	}
}
