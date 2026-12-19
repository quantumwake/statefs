package api

// The one access rule (access.go), as a table: what the ticket and the
// access views both answer.

import (
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

func TestFactItemSkipsWhatTheSeatDoesNotReach(t *testing.T) {
	other := "m2"
	f := postgres.AccessFact{MembershipID: "m1", Owner: &other, Effective: cluster.EffectiveGrant{Access: "", Source: []string{"direct"}}, Direct: &postgres.AccessDirect{Access: "none"}}
	if _, ok := factItem(f); ok {
		t.Fatal("a direct none on another seat's namespace is listed")
	}

	reached := postgres.AccessFact{MembershipID: "m1", Namespace: "mine", Owner: &f.MembershipID}
	items := pageItems([]postgres.AccessFact{f, reached}, func(it *accessItem, f postgres.AccessFact) { it.Namespace = f.Namespace })
	if len(items) != 1 || items[0].Namespace != "mine" {
		t.Fatalf("page items %+v, want only mine", items)
	}

	if empty := pageItems(nil, nil); empty == nil || len(empty) != 0 {
		t.Fatalf("an empty page is %#v, want []", empty)
	}
}
