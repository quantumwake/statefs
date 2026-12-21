// credentialhome.go: where a credential acts.
//
// The rule: a password, an API key or a public key acts in the tenant
// where it was made, its HOME, and in no other tenant its identity is
// seated in. The kind of the two tenants does not matter: operator-made,
// self-service, made by an application, or _cluster.
//
// The rule does not ask who made the credential. created_by names the
// identity of the session that made the row. It does not say which tenant
// the row is for, so it takes no part in the decision.
//
// An identity provider sign-in is different: the provider vouches for the
// person at each sign-in, and no administrator holds it. It spans the
// person's own seats (idtoken.go). An application's act_as is its own
// grant and has its own gates (exchangeActAs).
package api

import (
	"net/http"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// credentialActsIn answers whether a credential with this home acts in
// tenantID. A home that is not known ("") matches no tenant.
func credentialActsIn(homeTenantID, tenantID string) bool {
	return homeTenantID != "" && homeTenantID == tenantID
}

// bindingActsIn is the same question for an identity provider binding. A
// binding made in a tenant acts there. An account's binding is made in no
// tenant and acts in each seat the account holds, but never in _cluster.
func bindingActsIn(mintedInTenantID *string, seat postgres.Membership) bool {
	if mintedInTenantID != nil {
		return *mintedInTenantID == seat.TenantID
	}

	return seat.TenantSlug != postgres.ClusterTenantSlug
}

// seatsAtHome narrows an identity's seats to those a credential with this
// home may use. The exchange picks from this list only, and shows only
// this list, so a seat in another tenant looks exactly like no seat there.
func seatsAtHome(seats []postgres.Membership, homeTenantID string) []postgres.Membership {
	var out []postgres.Membership
	for _, m := range seats {
		if credentialActsIn(homeTenantID, m.TenantID) {
			out = append(out, m)
		}
	}

	return out
}

// refuseNoSeat answers an exchange that found no seat to act in. It is one
// answer for an identity with no seat at all, for one whose seats are all
// in other tenants, and for a credential whose home is not known.
func refuseNoSeat(w http.ResponseWriter) {
	writeErrorCode(w, http.StatusForbidden, "no_tenant",
		"this credential signs in to no tenant: a credential signs in only to the tenant where it was made, "+
			"and only while its identity has a seat there; ask an administrator of your tenant for a new one")
}

// refuseOtherTenant answers an exchange that names no tenant this sign-in
// may act in. seats is what it may act in. The hint is there each time, so
// it says nothing about the tenant asked for.
func refuseOtherTenant(w http.ResponseWriter, seats []postgres.Membership) {
	writeJSON(w, http.StatusBadRequest, map[string]any{"error": "choose a tenant", "memberships": seatSlugs(seats),
		"hint": "a password or a key signs in only to the tenant where it was made"})
}

// seatSlugs is the tenants of seats, for the answers that list them.
func seatSlugs(seats []postgres.Membership) []string {
	out := make([]string, 0, len(seats))
	for _, m := range seats {
		out = append(out, m.TenantSlug)
	}

	return out
}
