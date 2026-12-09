// Kubernetes: on-demand provisioning. On first request for a tenant, it
// applies a Deployment + Service (rendered from a template) via kubectl
// and waits for readiness, then routes to the in-cluster Service. The
// kubectl shell-out is the v1 mechanism; the Deployer interface lets a
// client-go or operator-based impl replace it without touching the
// router. Idempotent: an existing, ready Service short-circuits.
package queryroute

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Kubernetes provisions per-tenant query services as k8s workloads.
type Kubernetes struct {
	// Namespace is the k8s namespace to deploy into.
	Namespace string

	// Manifest renders a tenant's Deployment+Service YAML. It receives the
	// sanitized tenant and the service name; must be idempotent under
	// `kubectl apply`.
	Manifest func(tenant, name string) string

	// ServiceURL builds the in-cluster URL for a provisioned tenant.
	ServiceURL func(name string) string

	// ReadyTimeout bounds the wait for the new Deployment (default 60s).
	ReadyTimeout time.Duration

	mu    sync.Mutex
	ready map[string]bool // tenants already provisioned this process
}

// EnsureTenant implements Deployer.
func (k *Kubernetes) EnsureTenant(ctx context.Context, tenant string) (string, error) {
	name := "query-" + sanitize(tenant)

	k.mu.Lock()
	if k.ready == nil {
		k.ready = map[string]bool{}
	}

	already := k.ready[tenant]
	k.mu.Unlock()

	url := k.ServiceURL(name)
	if already {
		return url, nil
	}

	// Apply the manifest (idempotent) and wait for rollout.
	if err := k.apply(ctx, k.Manifest(sanitize(tenant), name)); err != nil {
		return "", fmt.Errorf("provision %s: %w", tenant, err)
	}

	timeout := k.ReadyTimeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := k.rolloutStatus(wctx, name); err != nil {
		return "", fmt.Errorf("wait %s: %w", tenant, err)
	}

	k.mu.Lock()
	k.ready[tenant] = true
	k.mu.Unlock()
	return url, nil
}

func (k *Kubernetes) apply(ctx context.Context, manifest string) error {
	cmd := exec.CommandContext(ctx, "kubectl", "apply", "-n", k.Namespace, "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("kubectl apply: %v: %s", err, out)
	}

	return nil
}

func (k *Kubernetes) rolloutStatus(ctx context.Context, name string) error {
	cmd := exec.CommandContext(ctx, "kubectl", "rollout", "status", "-n", k.Namespace, "deployment/"+name, "--timeout=55s")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("kubectl rollout: %v: %s", err, out)
	}

	return nil
}
