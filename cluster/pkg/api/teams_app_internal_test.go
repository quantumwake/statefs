package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TestListTeamsRefusesAnApplication calls the list directly. An
// application never reaches this handler through the router, so the
// policy refusal is the branch a route test cannot enter.
func TestListTeamsRefusesAnApplication(t *testing.T) {
	s := &Server{identity: &postgres.Store{}}
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/tenant/teams", nil)
	a := actor{
		Identity: auth.Identity{
			IdentityID:   "app",
			Username:     "signup",
			TenantSlug:   auth.ClusterTenantSlug,
			MembershipID: "m-app",
			TenantID:     "t1",
		},
		tenant: postgres.Tenant{ID: "t1", Slug: "acme"},
	}
	s.listTeams(rec, r, a)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "an application cannot act on a team") {
		t.Fatalf("application list: %d %s", rec.Code, rec.Body.String())
	}
}
