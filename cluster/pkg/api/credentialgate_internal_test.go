package api

import (
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TestCredentialActsIn walks the whole rule for a password and a key: the
// home tenant and no other, and nowhere when the home is not known.
func TestCredentialActsIn(t *testing.T) {
	cases := []struct {
		name, home, tenant string
		want               bool
	}{
		{"the tenant where it was made", "t-a", "t-a", true},
		{"another tenant", "t-a", "t-b", false},
		{"home not known", "", "t-a", false},
		{"home not known, seat with no tenant ID", "", "", false},
	}

	for _, c := range cases {
		if got := credentialActsIn(c.home, c.tenant); got != c.want {
			t.Errorf("%s: credentialActsIn(%q, %q) = %v, want %v", c.name, c.home, c.tenant, got, c.want)
		}
	}
}

// TestBindingActsIn walks the rule for an identity provider binding: one
// made in a tenant acts there, an account's acts in each seat but _cluster.
func TestBindingActsIn(t *testing.T) {
	a, cluster := "t-a", "t-cluster"
	seatA := postgres.Membership{TenantID: a, TenantSlug: "a"}
	seatB := postgres.Membership{TenantID: "t-b", TenantSlug: "b"}
	clusterSeat := postgres.Membership{TenantID: cluster, TenantSlug: postgres.ClusterTenantSlug}

	cases := []struct {
		name     string
		mintedIn *string
		seat     postgres.Membership
		want     bool
	}{
		{"the tenant where it was made", &a, seatA, true},
		{"another tenant", &a, seatB, false},
		{"made in a tenant, into _cluster", &a, clusterSeat, false},
		{"made in _cluster, into _cluster", &cluster, clusterSeat, true},
		{"made in _cluster, into a tenant", &cluster, seatA, false},
		{"an account's binding", nil, seatA, true},
		{"an account's binding, second seat", nil, seatB, true},
		{"an account's binding, into _cluster", nil, clusterSeat, false},
	}

	for _, c := range cases {
		if got := bindingActsIn(c.mintedIn, c.seat); got != c.want {
			t.Errorf("%s = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestSeatsAtHome: the exchange sees the home seat alone, and none when
// the home is not known or is not a tenant the identity is seated in.
func TestSeatsAtHome(t *testing.T) {
	seats := []postgres.Membership{{ID: "m1", TenantID: "t-a", TenantSlug: "a"}, {ID: "m2", TenantID: "t-b", TenantSlug: "b"}}

	if got := seatSlugs(seatsAtHome(seats, "t-b")); len(got) != 1 || got[0] != "b" {
		t.Fatalf("home b shows %v, want [b]", got)
	}

	for _, home := range []string{"", "t-c"} {
		if got := seatsAtHome(seats, home); len(got) != 0 {
			t.Fatalf("home %q shows %v, want none", home, got)
		}
	}
}

// TestApplicationTenantAcceptsCredential walks the whole table of the
// application-tenant exchange rule: only a password or an API key, and
// only into a tenant an application created, is refused.
func TestApplicationTenantAcceptsCredential(t *testing.T) {
	app := "membership-app"
	appSeat := postgres.Membership{TenantSlug: "app-made", TenantCreatedByMembershipID: &app}
	opSeat := postgres.Membership{TenantSlug: "op-made"}
	selfServiceSeat := postgres.Membership{TenantSlug: "mine", TenantSelfService: true}
	clusterSeat := postgres.Membership{TenantSlug: postgres.ClusterTenantSlug}

	cases := []struct {
		kind string
		seat postgres.Membership
		want bool
	}{
		{KindPassword, appSeat, false},
		{KindAPIKey, appSeat, false},
		{KindPublicKey, appSeat, true},
		{KindJWTClaims, appSeat, true},
		{KindPassword, opSeat, true},
		{KindAPIKey, opSeat, true},
		{KindPassword, selfServiceSeat, true},
		{KindAPIKey, selfServiceSeat, true},
		{KindPassword, clusterSeat, true},
		{KindAPIKey, clusterSeat, true},
	}

	for _, c := range cases {
		if got := applicationTenantAcceptsCredential(c.kind, c.seat); got != c.want {
			t.Errorf("%s into %s = %v, want %v", c.kind, c.seat.TenantSlug, got, c.want)
		}
	}
}
