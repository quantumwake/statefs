// tenantrename_test.go — PATCH /api/v1/cluster/tenants/{slug}: the
// operator renames any tenant; an application renames only one it
// created; the slug never moves; _cluster is refused to everyone.
//
// Driven through the real mux, never a handler call: the route table is
// half of what is being tested.
package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// TestTenantRenameByOperator: the operator renames any tenant, the record
// comes back, and only the display name moved.
func TestTenantRenameByOperator(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"rename-op-t","display_name":"before","admin":{"username":"rename-op-admin","password":"p"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-op-t", `{"display_name":"  After  "}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("rename: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out postgres.Tenant
	decode(t, resp, &out)
	if out.DisplayName != "After" {
		t.Fatalf("display_name = %q, want the trimmed %q", out.DisplayName, "After")
	}

	if out.Slug != "rename-op-t" {
		t.Fatalf("slug = %q, want it unchanged", out.Slug)
	}

	// Renaming to the value it already holds is a 200, not an error:
	// clients retry.
	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-op-t", `{"display_name":"After"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("idempotent rename: %d %s", resp.StatusCode, bodyOf(t, resp))
	}
}

// TestTenantRenameByTheApplicationThatCreatedIt: D-A3 on this route — an
// application renames what it provisioned, under tenant.create, and is
// refused on a tenant the operator made.
func TestTenantRenameByTheApplicationThatCreatedIt(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "rename-app", []string{"tenant.create"})
	_, tok, _ := exchangeApplication(t, ts, "rename-app", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"rename-app-t","display_name":"mine","admin":{"username":"rename-app-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates its tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-app-t", tok, `{"display_name":"mine, renamed"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application renames its own tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"rename-operator-t","display_name":"not yours","admin":{"username":"rename-operator-admin","password":"p"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("operator tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	foreign := call(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-operator-t", tok, `{"display_name":"mine now"}`)
	missing := call(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-no-such-t", tok, `{"display_name":"mine now"}`)
	if foreign.StatusCode != http.StatusNotFound || missing.StatusCode != http.StatusNotFound || bodyOf(t, foreign) != bodyOf(t, missing) {
		t.Fatalf("a tenant this application did not create = %d %s, unknown tenant = %d %s",
			foreign.StatusCode, bodyOf(t, foreign), missing.StatusCode, bodyOf(t, missing))
	}

	// And the operator's tenant kept its name.
	resp := opCall(t, ts, http.MethodGet, "/api/v1/cluster/tenants", "")
	var listed struct {
		Tenants []postgres.Tenant `json:"tenants"`
	}
	decode(t, resp, &listed)
	for _, tenant := range listed.Tenants {
		if tenant.Slug == "rename-operator-t" && tenant.DisplayName != "not yours" {
			t.Fatalf("the refused rename landed anyway: %+v", tenant)
		}
	}
}

// TestTenantRenameRefusals: the body rules and the reserved seat, plus a
// key without the scope.
func TestTenantRenameRefusals(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"rename-ref-t","display_name":"keep","admin":{"username":"rename-ref-admin","password":"p"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	for _, probe := range []struct {
		body string
		want int
		why  string
	}{
		{`{"display_name":""}`, http.StatusBadRequest, "empty"},
		{`{"display_name":"   "}`, http.StatusBadRequest, "whitespace only"},
		{fmt.Sprintf(`{"display_name":%q}`, strings.Repeat("x", 201)), http.StatusBadRequest, "too long"},
		{`{}`, http.StatusBadRequest, "no display_name at all"},
	} {
		if resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-ref-t", probe.body); resp.StatusCode != probe.want {
			t.Fatalf("%s = %d, want %d", probe.why, resp.StatusCode, probe.want)
		}
	}

	// _cluster is refused to the operator too: its name is structural.
	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/_cluster", `{"display_name":"nope"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("_cluster rename by the operator: %d, want 403", resp.StatusCode)
	}

	// An unknown slug is a 404 for the operator (an application holding the
	// scope gets the same 404 through confinedTenantSlug, covered by every
	// other confined route's tests).
	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-no-such-t", `{"display_name":"x"}`); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown slug: %d, want 404", resp.StatusCode)
	}

	// An application key without tenant.create cannot rename at all.
	priv, _ := seatApplication(t, ts, "rename-noscope-app", []string{"tenant.read"})
	_, tok, _ := exchangeApplication(t, ts, "rename-noscope-app", priv, http.StatusOK)
	resp := call(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-ref-t", tok, `{"display_name":"x"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("an application without tenant.create renamed a tenant: %d", resp.StatusCode)
	}

	// The refusal must be the SCOPE's, not D-A3's: this tenant is the
	// operator's, so confinement alone would answer 404, and a test
	// that only checked the status would pass with the scope check gone.
	if body := bodyOf(t, resp); !strings.Contains(body, "tenant.create") {
		t.Fatalf("refusal came from the wrong check: %s", body)
	}

	// The scope check comes BEFORE anything about the tenant, so a
	// scope-less key meets the same refusal on a slug that does not
	// exist — it learns nothing either way.
	if resp := call(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-no-such-t", tok, `{"display_name":"x"}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("a scope-less key on an unknown slug: %d, want the same 403", resp.StatusCode)
	}
}

// TestTenantRenameOperatorOnAnApplicationsTenant: the operator's reach
// covers tenants an application created too, and the answer carries the
// `application` field the other tenant responses carry (review finding 4:
// the UPDATE's RETURNING could not join it).
func TestTenantRenameOperatorOnAnApplicationsTenant(t *testing.T) {
	ts, _, _ := identityHarness(t)
	priv, _ := seatApplication(t, ts, "rename-op-app", []string{"tenant.create"})
	_, tok, _ := exchangeApplication(t, ts, "rename-op-app", priv, http.StatusOK)

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/tenants", tok,
		`{"slug":"rename-op-app-t","display_name":"theirs","admin":{"username":"rename-op-app-admin","password":""}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("application creates its tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-op-app-t", `{"display_name":"renamed by the operator"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator renames an application's tenant: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	var out postgres.Tenant
	decode(t, resp, &out)
	if out.Application != "rename-op-app" {
		t.Fatalf("application = %q in the rename answer, want the creating application", out.Application)
	}
}

// TestTenantRenameCountsCharactersNotBytes: review finding 5 — the limit
// is stated in characters, so a name in a multi-byte script must not be
// refused at a third of the stated length.
func TestTenantRenameCountsCharactersNotBytes(t *testing.T) {
	ts, _, _ := identityHarness(t)
	if resp := opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants",
		`{"slug":"rename-utf8-t","display_name":"x","admin":{"username":"rename-utf8-admin","password":"p"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("create: %d %s", resp.StatusCode, bodyOf(t, resp))
	}

	// 150 characters, 450 bytes: inside the limit.
	name := strings.Repeat("組", 150)
	if resp := opCall(t, ts, http.MethodPatch, "/api/v1/cluster/tenants/rename-utf8-t", fmt.Sprintf(`{"display_name":%q}`, name)); resp.StatusCode != http.StatusOK {
		t.Fatalf("150 three-byte characters = %d %s, want 200", resp.StatusCode, bodyOf(t, resp))
	}
}
