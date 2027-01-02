package engine

import (
	"fmt"
	"strings"
	"testing"
)

// A feed request names its namespace before anything checks the name. Names
// that no namespace can have must not each leave a gate behind.
func TestAnInvalidNameLeavesNoGate(t *testing.T) {
	e := &Engine{}
	for i := range 1000 {
		e.PauseCompactionOf(fmt.Sprintf("%d/%s", i, strings.Repeat("x", 1024)))()
	}

	gates := 0
	e.fetchGates.Range(func(any, any) bool { gates++; return true })
	if gates != 1 {
		t.Fatalf("1000 invalid names left %d gates, want the one that they share", gates)
	}

	if e.fetchGate("a") == e.fetchGate("b") {
		t.Fatal("two valid names share a gate")
	}
}
