// The tenant query RESOLVER — the directory is the routing CONTROL PLANE
// (not a data proxy): it reads the caller's tenant claim, ensures that
// tenant's query service exists (Deployer, provisioning on first
// request), and returns its URL. The client then queries that service
// DIRECTLY — the SQL and results never flow through the directory
// (mirrors namespace resolve→direct-to-member; RFC-0008).
package queryroute

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Resolver answers "where is my tenant's query service?" (provisioning
// it if absent).
type Resolver struct {
	// Deployer locates/provisions a tenant's query service.
	Deployer Deployer

	// TenantOf extracts the tenant from a validated request (the directory
	// supplies this from the bearer's claims). Empty = refuse.
	TenantOf func(r *http.Request) string

	// EnsureTimeout bounds provisioning on the request path (default 70s).
	EnsureTimeout time.Duration
}

// Handle is the resolve endpoint: → {"tenant", "url"}.
func (rt *Resolver) Handle(w http.ResponseWriter, r *http.Request) {
	tenant := rt.TenantOf(r)
	if tenant == "" {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "no tenant claim"})
		return
	}

	timeout := rt.EnsureTimeout
	if timeout <= 0 {
		timeout = 70 * time.Second
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	url, err := rt.Deployer.EnsureTenant(ctx, tenant)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "provision tenant: " + err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"tenant": tenant, "url": url})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
