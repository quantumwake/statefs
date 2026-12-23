package main

import (
	"fmt"
	"testing"
)

// Three identities of one tenant, fifty tails each, all open. The tenant
// default is three quarters of the member cap, and 150 tails stay under it.
func TestThreeIdentitiesOfOneTenantOpen(t *testing.T) {
	caps := defaultEventsCaps()
	want := caps.MaxStreams - caps.MaxStreams/4
	if caps.MaxPerTenant != want {
		t.Fatalf("tenant cap %d, want three quarters of the member cap %d", caps.MaxPerTenant, caps.MaxStreams)
	}

	slots := newStreamSlots(caps)
	for id := 0; id < 3; id++ {
		for i := 0; i < 50; i++ {
			_, refusal := slots.acquire(fmt.Sprintf("ns-%d-%d", id, i), fmt.Sprintf("who-%d", id), "one-tenant")
			if refusal != "" {
				t.Fatalf("tail %d of identity %d refused: %s", i, id, refusal)
			}
		}
	}
	if got := slots.open(); got != 150 {
		t.Fatalf("open %d, want 150", got)
	}
}

// One hundred and fifty tails of one tenant open. Once that tenant is at
// its cap, a tail for another tenant still opens.
func TestOneTenantAtItsCapLeavesATailForAnother(t *testing.T) {
	caps := defaultEventsCaps()
	if caps.MaxPerTenant <= 0 || caps.MaxPerTenant >= caps.MaxStreams {
		t.Fatalf("tenant cap %d, member cap %d", caps.MaxPerTenant, caps.MaxStreams)
	}
	// Enough identities that the identity cap is not what fills first.
	nWho := 1
	if caps.MaxPerIdentity > 0 {
		nWho = caps.MaxPerTenant/caps.MaxPerIdentity + 1
	}

	slots := newStreamSlots(caps)
	opened := 0
	for opened < 150 {
		_, refusal := slots.acquire(fmt.Sprintf("a-%d", opened), fmt.Sprintf("who-%d", opened%nWho), "acme")
		if refusal != "" {
			t.Fatalf("tail %d refused: %s", opened, refusal)
		}
		opened++
	}
	for opened < caps.MaxStreams {
		_, refusal := slots.acquire(fmt.Sprintf("a-%d", opened), fmt.Sprintf("who-%d", opened%nWho), "acme")
		if refusal == "tenant" {
			break
		}
		if refusal != "" {
			t.Fatalf("tail %d refused: %s", opened, refusal)
		}
		opened++
	}
	if opened != caps.MaxPerTenant {
		t.Fatalf("stopped at %d, tenant cap %d", opened, caps.MaxPerTenant)
	}
	if _, refusal := slots.acquire("b-0", "other-who", "other"); refusal != "" {
		t.Fatalf("the other tenant: %s", refusal)
	}
}
