package api

// The one access rule (access.go), as a table: what the ticket and the
// access views both answer.

import (
	"errors"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

func TestSeatAccessRule(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name         string
		gated, admin bool
		sponsor      string
		granted      string
		grantErr     error
		want         string
		wantErr      bool
		readsGrant   bool
	}{
		{"open to the seat", false, false, "", "", nil, "write", false, false},
		{"administrator", true, true, "", "", nil, "write", false, false},
		{"sponsor with own", true, false, "write", "read", nil, "write", false, false},
		{"sponsor with read, no grant", true, false, "read", "", nil, "read", false, true},
		{"sponsor with read, a write grant gives more", true, false, "read", "write", nil, "write", false, true},
		{"sponsor with read, a read grant", true, false, "read", "read", nil, "read", false, true},
		{"no sponsor, a read grant", true, false, "", "read", nil, "read", false, true},
		{"no sponsor, no grant", true, false, "", "", nil, "", false, true},
		{"a failed grant read", true, false, "", "", boom, "", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			read := false
			got, err := seatAccess(c.gated, c.admin, func() string { return c.sponsor },
				func() (string, error) { read = true; return c.granted, c.grantErr })
			if got != c.want || (err != nil) != c.wantErr || read != c.readsGrant {
				t.Fatalf("got %q %v (grant read %v), want %q err %v (grant read %v)", got, err, read, c.want, c.wantErr, c.readsGrant)
			}
		})
	}
}

func TestNeedsGrantAndSponsorFor(t *testing.T) {
	me, other := "m1", "m2"
	if needsGrant(&me, false, me) || !needsGrant(&other, false, me) || needsGrant(nil, false, me) || !needsGrant(nil, true, me) {
		t.Fatal("needsGrant: owner, other owner, open pin, application pin")
	}

	cases := []struct {
		owner         *string
		seat, sp, acc string
		want          string
	}{
		{&other, me, me, "own", "own"},
		{&other, me, me, "read", "read"},
		{&other, me, me, "write", ""}, // not a sponsorship word
		{&other, me, "m3", "own", ""}, // another seat sponsors the owner
		{&me, me, me, "own", ""},      // the owner is not its own sponsor
		{nil, me, me, "own", ""},      // no owner, no sponsor
		{&other, "", "", "own", ""},   // the operator has no seat
	}
	for _, c := range cases {
		if got := sponsorFor(c.owner, c.seat, c.sp, c.acc); got != c.want {
			t.Fatalf("sponsorFor(%v, %s, %s, %s) = %q, want %q", c.owner, c.seat, c.sp, c.acc, got, c.want)
		}
	}
}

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
