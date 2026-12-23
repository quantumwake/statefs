package api_test

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// ── the fake store's half of the credential home ────────────────────────

// homeOf mirrors postgres/credentialhome.go: the stamp, else the tenant of
// the identity's first seat when the seats prove it, else "".
func (f *fakeIdentity) homeOf(a postgres.Authenticator) string {
	if a.MintedInTenantID != nil {
		return *a.MintedInTenantID
	}

	var first postgres.Membership
	for _, m := range f.memberships {
		if m.IdentityID == a.IdentityID && (first.ID == "" || m.CreatedAt.Before(first.CreatedAt)) {
			first = m
		}
	}

	i, _ := f.identityByID(a.IdentityID)
	if first.ID == "" || first.CreatedAt.After(i.CreatedAt.Add(time.Minute)) {
		return ""
	}

	if a.Kind != "password" && first.TenantSlug == postgres.ClusterTenantSlug {
		return ""
	}

	for _, m := range f.memberships {
		if m.IdentityID != a.IdentityID || m.ID == first.ID {
			continue
		}

		if a.Kind == "password" || !m.CreatedAt.After(a.CreatedAt) {
			return ""
		}
	}

	return first.TenantID
}

// keepPasswordHome mirrors the store: before a new seat, an unstamped
// password that has a home is stamped with it.
func (f *fakeIdentity) keepPasswordHome(identityID string) {
	for id, a := range f.auths {
		if a.IdentityID != identityID || a.Kind != "password" {
			continue
		}

		if home := f.homeOf(a.Authenticator); home != "" {
			a.MintedInTenantID = &home
			f.auths[id] = a
		}
	}
}

// settleUnstamped mirrors the store: before a seat goes, each unstamped
// credential is stamped with its home, or deleted when it has none.
func (f *fakeIdentity) settleUnstamped(identityID string) {
	for id, a := range f.auths {
		if a.IdentityID != identityID || a.MintedInTenantID != nil || a.Kind == auth.KindJWTClaims {
			continue
		}

		home := f.homeOf(a.Authenticator)
		if home == "" {
			delete(f.auths, id)
			continue
		}

		a.MintedInTenantID = &home
		f.auths[id] = a
	}
}

// TestPasswordStoreFailureIsNoAnswer: when the store cannot say where a
// password belongs, nobody signs in, and a reset reports the failure.
func TestPasswordStoreFailureIsNoAnswer(t *testing.T) {
	r := newIDTokenRig(t)
	boss := r.admin(t, "demo")
	r.ids.passwordErr = errors.New("store down")

	exchange(t, r.ts, `{"username":"boss-demo","password":"pw"}`, http.StatusInternalServerError)
	resp := call(t, r.ts, http.MethodPost, "/api/v1/tenant/members/boss-demo/password", boss, `{"password":"next"}`)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a reset the store refused: %d, want 500", resp.StatusCode)
	}

	r.ids.passwordErr = nil
	exchange(t, r.ts, `{"username":"boss-demo","password":"pw"}`, http.StatusOK)
}
