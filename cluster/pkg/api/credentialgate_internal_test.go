package api

import (
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TestCredentialEntersSeat walks the WHOLE truth table of F2's exchange
// gate as R2 widened it (RFC-0019 §14 review, D-A7): the credential's
// kind, the picked seat's tenant (slug, creator) and the tenant the
// credential was minted in (slug, creator). The rule is pure, so every
// row is asserted directly rather than through an exchange that would
// have to stage a database to reach it — the HTTP behavior of each
// refusal (one 401, one wording) is clusterCredentialBound's job and is
// covered by the handler tests.
//
// "creator" throughout is a MEMBERSHIP id off statefs_tenant.created_by_-
// membership_id — nil means operator-created. Both sides of every family
// comparison read that same column, so they compare on equal terms.
func TestCredentialEntersSeat(t *testing.T) {
	appA, appB := "membership-app-a", "membership-app-b"

	cases := []struct {
		name string

		kind            string
		seatSlug        string
		seatCreatedBy   *string
		mintedSlug      string
		mintedCreatedBy *string

		want bool
	}{
		// ── into _cluster: only a credential minted through _cluster ────
		{"cluster seat, cluster-minted key", KindPublicKey, postgres.ClusterTenantSlug, nil, postgres.ClusterTenantSlug, nil, true},
		{"cluster seat, cluster-minted api key", KindAPIKey, postgres.ClusterTenantSlug, nil, postgres.ClusterTenantSlug, nil, true},
		{"cluster seat, tenant-minted key", KindPublicKey, postgres.ClusterTenantSlug, nil, "acme", nil, false},
		{"cluster seat, key minted in an application tenant", KindPublicKey, postgres.ClusterTenantSlug, nil, "by-app", &appA, false},
		{"cluster seat, unstamped key", KindPublicKey, postgres.ClusterTenantSlug, nil, "", nil, false},
		{"cluster seat, unstamped api key", KindAPIKey, postgres.ClusterTenantSlug, nil, "", nil, false},

		// A password carries no mint tenant by construction, so it is
		// exempt INBOUND; exchangeCaps narrows it to read on a non-admin
		// cluster seat instead.
		{"cluster seat, password", KindPassword, postgres.ClusterTenantSlug, nil, "", nil, true},

		// ── out of _cluster: never into an ordinary tenant seat ─────────
		{"operator tenant seat, cluster-minted key", KindPublicKey, "acme", nil, postgres.ClusterTenantSlug, nil, false},
		{"application tenant seat, cluster-minted key", KindPublicKey, "by-app", &appA, postgres.ClusterTenantSlug, nil, false},
		// Unreachable in practice (a password is never stamped), but it
		// pins that the password exemption is INBOUND only: the outbound
		// half does not look at the kind at all.
		{"operator tenant seat, cluster-minted password", KindPassword, "acme", nil, postgres.ClusterTenantSlug, nil, false},

		// ── the family rule on an ordinary tenant seat ──────────────────
		{"operator tenant seat, operator-minted key", KindPublicKey, "acme", nil, "beta", nil, true},
		{"operator tenant seat, same operator tenant", KindPublicKey, "acme", nil, "acme", nil, true},
		{"operator tenant seat, application-minted key", KindPublicKey, "acme", nil, "by-app", &appA, false},
		{"application tenant seat, same application's key", KindPublicKey, "by-app", &appA, "by-app-2", &appA, true},
		{"application tenant seat, other application's key", KindPublicKey, "by-app", &appA, "by-app-b", &appB, false},
		{"application tenant seat, operator-minted key", KindPublicKey, "by-app", &appA, "acme", nil, false},

		// ── an unstamped credential keeps its OLD reach outbound ────────
		{"operator tenant seat, unstamped key", KindPublicKey, "acme", nil, "", nil, true},
		{"application tenant seat, unstamped key", KindPublicKey, "by-app", &appA, "", nil, true},
		{"operator tenant seat, password", KindPassword, "acme", nil, "", nil, true},
		{"application tenant seat, password", KindPassword, "by-app", &appA, "", nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := credentialEntersSeat(tc.kind, tc.seatSlug, tc.seatCreatedBy, tc.mintedSlug, tc.mintedCreatedBy)
			if got != tc.want {
				t.Fatalf("credentialEntersSeat(%q, seat %q/%v, minted %q/%v) = %v, want %v",
					tc.kind, tc.seatSlug, deref(tc.seatCreatedBy), tc.mintedSlug, deref(tc.mintedCreatedBy), got, tc.want)
			}
		})
	}
}

// TestSameTenantFamily pins the nil handling the truth table rests on:
// nil is "operator-created", a family of its own, never a wildcard that
// matches an application's tenants.
func TestSameTenantFamily(t *testing.T) {
	appA, appACopy, appB := "m-a", "m-a", "m-b"

	if !sameTenantFamily(nil, nil) {
		t.Fatal("two operator-created tenants are not one family")
	}

	if sameTenantFamily(&appA, nil) || sameTenantFamily(nil, &appA) {
		t.Fatal("nil matched an application-created tenant")
	}

	if !sameTenantFamily(&appA, &appACopy) {
		t.Fatal("the same creator is not one family")
	}

	if sameTenantFamily(&appA, &appB) {
		t.Fatal("two different creators are one family")
	}
}

// deref renders a creator for a failure message.
func deref(s *string) string {
	if s == nil {
		return "<operator>"
	}

	return *s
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
