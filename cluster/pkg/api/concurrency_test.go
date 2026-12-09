package api_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// TestConcurrency_DistinctStatesPlacement: concurrent first-sight resolves
// across many distinct namespaces must each produce exactly one stable pin
// (no cross-talk, no lost placements).
func TestConcurrency_DistinctStatesPlacement(t *testing.T) {
	h := newHarness(t, "n0", "n1", "n2")
	const n = 200

	var wg sync.WaitGroup
	errs := make(chan string, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			state := fmt.Sprintf("state-%d", i)
			resp, out := h.resolve(state)
			if resp.StatusCode != 200 {
				errs <- fmt.Sprintf("%s resolve %d", state, resp.StatusCode)
				return
			}

			// The pin must match the answer, immediately and stably.
			nid, ok, _ := h.dir.Lookup(context.Background(), state)
			if !ok || nid != out["node_id"] {
				errs <- fmt.Sprintf("%s pin (%s,%v) != answer %v", state, nid, ok, out["node_id"])
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatal(e)
	}
}

// TestStress_ManyStatesPlacement places a large number of namespaces and
// verifies the directory holds exactly one pin per namespace, spread over
// the fleet. Skipped under -short.
func TestStress_ManyStatesPlacement(t *testing.T) {
	if testing.Short() {
		t.Skip("stress test skipped under -short")
	}
	h := newHarness(t, "n0", "n1", "n2", "n3")
	const states = 1000

	for i := 0; i < states; i++ {
		state := fmt.Sprintf("ss-%d", i)
		if resp, _ := h.resolve(state); resp.StatusCode != 200 {
			t.Fatalf("resolve %s: %d", state, resp.StatusCode)
		}
	}

	// Exactly `states` pins, spread over the nodes.
	total := 0
	spread := 0
	for _, id := range []string{"n0", "n1", "n2", "n3"} {
		s, _ := h.dir.NamespacesByNode(context.Background(), id)
		total += len(s)
		if len(s) > 0 {
			spread++
		}
	}
	if total != states {
		t.Fatalf("directory has %d pins, want %d", total, states)
	}
	if spread < 2 {
		t.Fatalf("placement used %d nodes, want >1", spread)
	}
}
