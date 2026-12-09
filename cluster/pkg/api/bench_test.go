package api_test

import (
	"fmt"
	"testing"
)

func BenchmarkResolveNewStates(b *testing.B) {
	t := &testing.T{}
	h := newHarness(t, "n0", "n1", "n2")
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, _ := h.resolve(fmt.Sprintf("state-%d", i))
		if resp.StatusCode != 200 {
			b.Fatalf("status %d", resp.StatusCode)
		}
	}
}

func BenchmarkRouteHotPin(b *testing.B) {
	t := &testing.T{}
	h := newHarness(t, "n0", "n1", "n2")
	h.resolve("hot") // pin once
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, _ := h.route("hot")
		if resp.StatusCode != 200 {
			b.Fatalf("status %d", resp.StatusCode)
		}
	}
}
