// Static: a fixed tenant -> URL map (the pre-provisioned model — Helm
// templates one query service per tenant, and this just routes to them).
// The default naming derives the URL from a pattern when the map has no
// explicit entry, so a Helm-provisioned `<release>-query-<tenant>` is
// reachable without listing every tenant.
package queryroute

import (
	"context"
	"fmt"
	"strings"
)

// Static routes by an explicit map, falling back to a URL pattern.
type Static struct {
	// URLs is tenant -> base URL (optional explicit overrides).
	URLs map[string]string

	// Pattern derives a URL from the tenant when URLs has no entry, e.g.
	// "http://directory-query-%s:8091". Empty + no map entry = error.
	Pattern string
}

// EnsureTenant implements Deployer (pure lookup — nothing to provision).
func (s Static) EnsureTenant(_ context.Context, tenant string) (string, error) {
	if u, ok := s.URLs[tenant]; ok {
		return u, nil
	}

	if s.Pattern != "" {
		// No %s verb = ONE shared service for every tenant (the query
		// service itself still scope-gates each namespace; per-tenant
		// isolation is the pattern-with-verb deployment).
		if !strings.Contains(s.Pattern, "%s") {
			return s.Pattern, nil
		}

		return fmt.Sprintf(s.Pattern, sanitize(tenant)), nil
	}

	return "", fmt.Errorf("no query service configured for tenant %q", tenant)
}

// sanitize keeps a tenant safe for a DNS label.
func sanitize(tenant string) string {
	return strings.ToLower(strings.NewReplacer(" ", "-", "_", "-", ".", "-").Replace(tenant))
}
