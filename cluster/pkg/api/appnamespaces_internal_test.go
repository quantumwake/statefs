package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestAppNamespaceRoutesFailClosedWithoutPattern is oracle 9 (RFC-0019
// §15.10's fail-closed property, applied to the amendment's four new
// clusterSeatRoutes rows): clusterScopeFor keys STRICTLY off r.Pattern,
// which the real ServeMux sets only when it dispatches a matched route.
// A request built directly (httptest.NewRequest, never sent through the
// mux) carries an empty Pattern — exactly what a handler invoked directly
// would see (clusterScopeFor's own doc comment: "a direct call proves
// nothing" is the reason every OTHER oracle in appnamespaces_test.go
// drives the real mux instead) — and must still be refused, never
// accidentally admitted because the method and path happen to match one
// of the rows.
func TestAppNamespaceRoutesFailClosedWithoutPattern(t *testing.T) {
	rows := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/tenant/namespaces"},
		{http.MethodGet, "/api/v1/tenant/namespaces"},
		{http.MethodPatch, "/api/v1/tenant/namespaces/some-ns"},
		{http.MethodDelete, "/api/v1/tenant/namespaces/some-ns"},
	}

	for _, row := range rows {
		r := httptest.NewRequest(row.method, row.path, nil)
		if r.Pattern != "" {
			t.Fatalf("httptest.NewRequest set a Pattern (%q) — this test's premise (Pattern empty outside the mux) no longer holds", r.Pattern)
		}

		if scope, ok := clusterScopeFor(r); ok {
			t.Fatalf("%s %s: clusterScopeFor answered ok=%v scope=%q with an empty r.Pattern, want fail-closed (false)",
				row.method, row.path, ok, scope)
		}
	}
}
