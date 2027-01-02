package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
)

// TestMayReuseNamespace: a bearer may take back a namespace of its own
// tenant. A foreign tenant and an empty tenant stay closed.
func TestMayReuseNamespace(t *testing.T) {
	s := &Server{
		log: quietLog(),
		authn: auth.NewStatic([]auth.StaticUser{{
			Username: "ada",
			Password: "pw",
			Claims: auth.Claims{
				"sub":        "ada",
				"identity":   "i-ada",
				"tenant":     "home",
				"tenant_id":  "tenant-home",
				"membership": "m-ada",
			},
		}}),
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cluster/namespaces", nil)
	req.Header.Set("Authorization", "Bearer ada:pw")
	claims := auth.Claims{"sub": "ada"}
	if !s.mayReuseNamespace(req, claims, "tenant-home") {
		t.Fatal("an own tenant is closed")
	}

	if s.mayReuseNamespace(req, claims, "tenant-away") {
		t.Fatal("a foreign tenant is open")
	}

	if s.mayReuseNamespace(req, claims, "") {
		t.Fatal("an empty tenant is open")
	}
}
