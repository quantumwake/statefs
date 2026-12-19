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

// Every team route under a direct row is replaced, however many teams there
// are; with no direct row none is. The flag is computed here, not in the store.
func TestFactRoutesMarkEveryTeamUnderADirectRowReplaced(t *testing.T) {
	teams := []postgres.AccessTeam{
		{Team: "readers", Access: "read"},
		{Team: "writers", Access: "write", Kinds: []string{"post.decision"}},
	}
	for _, c := range []struct {
		name   string
		direct *postgres.AccessDirect
		want   bool
	}{
		{"a direct read over two teams", &postgres.AccessDirect{Access: "read"}, true},
		{"a direct none over two teams", &postgres.AccessDirect{Access: "none"}, true},
		{"two teams and no direct row", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := postgres.AccessFact{MembershipID: "m", Namespace: "orders", Owner: ptr("o"), Direct: c.direct, Teams: teams}
			var seen int
			for _, r := range factRoutes(f) {
				if r.Type != "team" {
					continue
				}
				seen++
				if r.Replaced != c.want {
					t.Errorf("team %s: replaced %v, want %v", r.Team, r.Replaced, c.want)
				}
			}
			if seen != 2 {
				t.Fatalf("%d team routes, want 2", seen)
			}
		})
	}
}
