// Package queryroute fronts the per-tenant query services: it reads the
// caller's tenant claim, ensures that tenant's query service exists
// (provisioning on first request through a pluggable Deployer), and
// proxies the query to it. This keeps ONE stable ingress endpoint while
// the backends are per-tenant (RFC-0008 isolation) and lazily created.
package queryroute

import "context"

// Deployer provisions and locates a tenant's query service. Impls are
// pluggable: Static (pre-provisioned, e.g. by Helm), Kubernetes
// (on-demand Deployment+Service), or anything else (Nomad, Docker, a
// serverless spawner). EnsureTenant MUST be idempotent and return only
// once the backend is reachable.
type Deployer interface {
	// EnsureTenant returns the base URL of the tenant's query service,
	// provisioning it if absent. Called on the request path — it must be
	// fast when the service already exists (cache/readiness check) and
	// safe under concurrency.
	EnsureTenant(ctx context.Context, tenant string) (baseURL string, err error)
}
