package api_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// writeToken mints the seat's acting token with read, write and own: the
// create route needs write.
func (r *classRig) writeToken(s seat) string {
	r.t.Helper()
	id := auth.Identity{
		Username: s.username, IdentityID: s.identityID, Kind: "person",
		TenantSlug: s.tenant.Slug, TenantID: s.tenant.ID, MembershipID: s.membershipID,
		IsAdmin: s.isAdmin, Caps: []string{auth.CapRead, auth.CapWrite, auth.CapOwn},
	}
	tok, err := r.mint.Mint(id.Claims(), time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}

	return tok
}

// TestOperatorTenantPinWithNoScopePG is TestOperatorTenantPinWithNoScope
// on Postgres: a pin stamped with tenant A and no scope (what the
// operator's ?tenant= create with no scope leaves), and a pin with no
// tenant. The ticket, the record and the create of the existing name
// agree for every actor.
func TestOperatorTenantPinWithNoScopePG(t *testing.T) {
	r := newClassRig(t)
	ctx := context.Background()
	noScope, noTenant := "opnoscope-"+r.run, "opnotenant-"+r.run
	for _, ns := range []string{noScope, noTenant} {
		if _, err := r.store.Pin(ctx, ns, r.group); err != nil {
			t.Fatal(err)
		}
	}

	if ok, err := r.store.ClaimNamespace(ctx, noScope, r.a.ID, nil, nil); err != nil || !ok {
		t.Fatalf("claim %s: %v %v", noScope, ok, err)
	}

	for _, tc := range []struct {
		name string
		who  seat
		ns   string
		want bool
	}{
		{"admin", r.admin, noScope, true},
		{"member (bob)", r.bob, noScope, true},
		{"peer (alice)", r.alice, noScope, true},
		{"foreign admin", r.bAdmin, noScope, false},
		{"admin", r.admin, noTenant, false},
		{"member (bob)", r.bob, noTenant, false},
		{"foreign admin", r.bAdmin, noTenant, false},
	} {
		tok := r.writeToken(tc.who)
		tk := call(t, r.ts, http.MethodGet, "/auth/ticket?ns="+tc.ns+"&verbs=read", tok, "").StatusCode
		rec := call(t, r.ts, http.MethodGet, "/api/v1/cluster/namespaces/"+tc.ns, tok, "").StatusCode
		resp := call(t, r.ts, http.MethodPost, "/api/v1/cluster/namespaces", tok, `{"namespace":"`+tc.ns+`"}`)
		created, body := resp.StatusCode, bodyOf(t, resp)
		got := []bool{tk == http.StatusOK, rec == http.StatusOK, created == http.StatusOK}
		for i, what := range []string{"ticket", "record", "create"} {
			if got[i] != tc.want {
				t.Errorf("%s on %s: ticket %d, record %d, create %d %s — %s should be 200=%v", tc.name, tc.ns, tk, rec, created, body, what, tc.want)
			}
		}
	}
}
