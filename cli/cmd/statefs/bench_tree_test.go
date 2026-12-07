package main

import "testing"

// bench write is a tenant verb: it writes through the caller's own seat.
func TestBenchWriteRegistered(t *testing.T) {
	cmd, _, err := newRoot().Find([]string{"bench", "write"})
	if err != nil || cmd.Name() != "write" || cmd.Parent().Name() != "bench" {
		t.Fatalf("bench write missing (%v)", err)
	}

	for _, flag := range []string{"namespace", "create", "rates", "step", "batch", "concurrency", "row-bytes", "sync-pct",
		"closed-loop", "max-error-pct", "max-p99", "max-rows", "max-duration", "json", "yes"} {
		if cmd.Flags().Lookup(flag) == nil {
			t.Errorf("bench write lacks --%s", flag)
		}
	}
}
