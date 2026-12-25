package main

import (
	"fmt"
	"io"
	"log/slog"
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

// The tenant default follows the member cap that was configured. 100 and
// 1000 are not the standard cap. An explicit tenant cap wins. A member
// cap of 0 does not invent a tenant cap.
func TestTheTenantCapFollowsTheMemberCap(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, member := range []int{100, 1000} {
		t.Run(fmt.Sprintf("member-%d", member), func(t *testing.T) {
			t.Setenv("MEMBER_EVENTS_MAX_STREAMS", fmt.Sprintf("%d", member))
			t.Setenv("MEMBER_EVENTS_MAX_PER_TENANT", "")
			caps := eventsTailCaps(logger)
			want := member - member/4
			if caps.MaxStreams != member {
				t.Fatalf("member cap %d", caps.MaxStreams)
			}
			if caps.MaxPerTenant != want {
				t.Fatalf("tenant cap %d, want three quarters of %d", caps.MaxPerTenant, member)
			}
		})
	}

	t.Setenv("MEMBER_EVENTS_MAX_STREAMS", "0")
	t.Setenv("MEMBER_EVENTS_MAX_PER_TENANT", "")
	if got := eventsTailCaps(logger).MaxPerTenant; got != 0 {
		t.Fatalf("member 0: tenant cap %d", got)
	}

	t.Setenv("MEMBER_EVENTS_MAX_STREAMS", "100")
	t.Setenv("MEMBER_EVENTS_MAX_PER_TENANT", "40")
	if got := eventsTailCaps(logger).MaxPerTenant; got != 40 {
		t.Fatalf("explicit tenant cap %d, want 40", got)
	}
}
