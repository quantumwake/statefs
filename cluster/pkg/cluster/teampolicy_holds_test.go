package cluster

import (
	"errors"
	"testing"
)

// TestOwnerGrantOfAnUnknownAccessIsRefused is the cap check for an
// access the owner path does not know. read and write are the only
// accesses a team grant stores.
func TestOwnerGrantOfAnUnknownAccessIsRefused(t *testing.T) {
	err := (AdminOnly{}).May(
		TeamCaller{MembershipID: "own", Read: true, Write: true, Own: true},
		TeamSubject{NamespaceOwner: true, GrantAccess: "none"},
		TeamSetGrant,
	)
	if !errors.Is(err, TeamGrantCapError{Access: "none"}) {
		t.Fatalf("May() = %v", err)
	}
}
