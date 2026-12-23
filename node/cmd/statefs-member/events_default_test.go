package main

import (
	"fmt"
	"testing"
)

// Three identities of one tenant, fifty tails each, all open. The tenant
// default is the member-wide cap, so it does not refuse them.
func TestThreeIdentitiesOfOneTenantOpen(t *testing.T) {
	caps := defaultEventsCaps()
	if caps.MaxPerTenant != caps.MaxStreams {
		t.Fatalf("tenant cap %d, member cap %d", caps.MaxPerTenant, caps.MaxStreams)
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
