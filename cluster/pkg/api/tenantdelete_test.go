package api_test

import (
	"net/http"
	"strings"
	"testing"
)

// TestTenantDeleteWithNamespacesIs409: SR-46 at the route. The store's
// refusal (the tenant still holds namespaces) is the caller's to fix by
// deleting or moving them, so it answers 409 with the store's sentence,
// never a 500, and the tenant survives.
func TestTenantDeleteWithNamespacesIs409(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"held-46","display_name":"H","admin":{"username":"held-admin-46","password":"pw"}}`)
	ids.owners["ns-held"] = [2]string{ids.tenants["held-46"].ID, ""}

	resp := opCall(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/held-46", "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete a tenant holding a namespace: %d, want 409", resp.StatusCode)
	}

	if body := bodyOf(t, resp); !strings.Contains(body, "still holds namespaces") {
		t.Fatalf("409 body %q should say why", body)
	}

	if _, ok := ids.tenants["held-46"]; !ok {
		t.Fatal("a refused delete removed the tenant")
	}

	delete(ids.owners, "ns-held")
	if resp := opCall(t, ts, http.MethodDelete, "/api/v1/cluster/tenants/held-46", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("delete the emptied tenant: %d, want 200", resp.StatusCode)
	}
}
