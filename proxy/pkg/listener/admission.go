// admission.go — the gate in front of the ticket check (RFC-0027 stage 4).
// Verifying a ticket costs an
// Ed25519 signature check and a replay-cache insert, so without a gate an
// anonymous caller could make the proxy do that work for free at line
// rate — the proxy being the cheapest thing on the fleet to saturate. The
// gate is the member's own shape (pkg/admit, MEMBER_RATE_PER_IP): a flat
// per-forwarded-IP token bucket, X-Forwarded-For trusted only from the
// configured proxies, 429 with Retry-After over the rate, never queued.
// Probes and CORS preflights are never charged, so a health check cannot
// trip it.
package listener

import (
	"net/http"
	"sync/atomic"

	"github.com/quantumwake/statefs/pkg/admit"
)

// Admission is the per-IP gate. A zero rate disables it: Wrap then passes
// everything through, exactly as the member does with no rate set.
type Admission struct {
	ip      *admit.Limiter
	proxies *admit.TrustedProxies
	refused atomic.Uint64
}

// NewAdmission builds the gate: ratePerIP requests per second per
// forwarded client IP (0 = off), with X-Forwarded-For honoured only from
// trustedProxies (CIDRs or addresses). Unparseable proxies are skipped and
// reported through err; the gate is still built.
func NewAdmission(ratePerIP float64, trustedProxies []string) (*Admission, error) {
	proxies, err := admit.ParseTrustedProxies(trustedProxies)
	return &Admission{ip: admit.New(admit.Config{Rate: ratePerIP}), proxies: proxies}, err
}

// Wrap puts the gate in front of next. It runs before any ticket is
// looked at, which is the point.
func (a *Admission) Wrap(next http.Handler) http.Handler {
	if a == nil || !a.ip.Enabled() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := a.key(r)
		if key == "" {
			next.ServeHTTP(w, r)
			return
		}
		if ok, retryAfter := a.ip.Allow(key); !ok {
			a.refused.Add(1)
			admit.WriteTooManyRequests(w, retryAfter)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Refused answers how many requests the gate turned away.
func (a *Admission) Refused() uint64 {
	if a == nil {
		return 0
	}
	return a.refused.Load()
}

// key charges a request to its forwarded client IP, skipping the probes
// and the CORS preflight.
func (a *Admission) key(r *http.Request) string {
	switch {
	case r.Method == http.MethodOptions:
		return ""
	case r.URL.Path == "/health" || r.URL.Path == "/readyz" || r.URL.Path == "/status":
		return ""
	}
	return a.proxies.ForwardedIP(r)
}
