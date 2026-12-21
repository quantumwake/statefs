package cluster

// The one access rule (access.go), as a table: what the ticket and the
// access views both answer.

import (
	"errors"
	"testing"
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
			got, err := SeatAccess(c.gated, c.admin, func() string { return c.sponsor },
				func() (string, error) { read = true; return c.granted, c.grantErr })
			if got != c.want || (err != nil) != c.wantErr || read != c.readsGrant {
				t.Fatalf("got %q %v (grant read %v), want %q err %v (grant read %v)", got, err, read, c.want, c.wantErr, c.readsGrant)
			}
		})
	}
}

func TestNeedsGrantAndSponsorFor(t *testing.T) {
	me, other := "m1", "m2"
	if NeedsGrant(&me, false, me) || !NeedsGrant(&other, false, me) || NeedsGrant(nil, false, me) || !NeedsGrant(nil, true, me) {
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
		if got := SponsorFor(c.owner, c.seat, c.sp, c.acc); got != c.want {
			t.Fatalf("SponsorFor(%v, %s, %s, %s) = %q, want %q", c.owner, c.seat, c.sp, c.acc, got, c.want)
		}
	}
}

func TestSponsorGrant(t *testing.T) {
	for in, want := range map[string]string{"own": GrantWrite, "read": GrantRead, "write": "", "": ""} {
		if got := SponsorGrant(in); got != want {
			t.Fatalf("SponsorGrant(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAccessCovers(t *testing.T) {
	for _, c := range []struct {
		access, verb string
		want         bool
	}{
		{GrantWrite, GrantWrite, true}, {GrantWrite, GrantRead, true},
		{GrantRead, GrantRead, true}, {GrantRead, GrantWrite, false},
		{"", GrantRead, false}, {"", GrantWrite, false},
		{GrantNone, GrantRead, false}, {GrantNone, GrantWrite, false},
		{GrantWrite, "", false}, {GrantWrite, "own", false}, {"", "", false},
	} {
		if got := AccessCovers(c.access, c.verb); got != c.want {
			t.Errorf("AccessCovers(%q, %q) = %v, want %v", c.access, c.verb, got, c.want)
		}
	}
}
