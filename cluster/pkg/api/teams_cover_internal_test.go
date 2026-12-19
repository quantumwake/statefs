package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TestTeamDoorWithoutIdentity is the door when the deployment has no
// identity store. Each team handler answers 503 before it reads a token.
func TestTeamDoorWithoutIdentity(t *testing.T) {
	s := &Server{}
	cases := []struct {
		method string
		path   string
		fn     func(http.ResponseWriter, *http.Request)
	}{
		{http.MethodGet, "/api/v1/tenant/teams", s.handleTeams},
		{http.MethodPatch, "/api/v1/tenant/teams/reviewers", s.handleTeam},
		{http.MethodPut, "/api/v1/tenant/teams/reviewers/members/dave", s.handleTeamMember},
		{http.MethodPut, "/api/v1/tenant/teams/reviewers/grants", s.handleTeamGrant},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, nil)
		tc.fn(rec, req)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "identity not enabled") {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

// TestTeamViewOfNilSlices is the list shape when a record has no seats,
// no grants, or a grant with no kinds. The JSON arrays are empty.
func TestTeamViewOfNilSlices(t *testing.T) {
	empty := teamViewOf(postgres.TeamRecord{Name: "reviewers"})
	if empty.Seats == nil || empty.Grants == nil || len(empty.Seats) != 0 || len(empty.Grants) != 0 {
		t.Fatalf("empty record: %+v", empty)
	}

	one := teamViewOf(postgres.TeamRecord{
		Name:   "reviewers",
		Seats:  []string{"dave"},
		Grants: []postgres.TeamGrantRecord{{Namespace: "orders", Access: "read"}},
	})
	if one.Grants[0].Kinds == nil || len(one.Grants[0].Kinds) != 0 {
		t.Fatalf("nil kinds: %+v", one.Grants[0])
	}
}

// TestWriteTeamStoreNamesAForeignSeat is the store answer for a seat
// that is not in the team's organization. The route says so. It does
// not show the wrapped store text.
func TestWriteTeamStoreNamesAForeignSeat(t *testing.T) {
	s := &Server{}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/tenant/teams/reviewers/members/out", nil)
	if !s.writeTeamStore(rec, req, postgres.ErrSeatNotInTenant) {
		t.Fatal("expected a response")
	}

	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "seat is not in this organization") {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
}
