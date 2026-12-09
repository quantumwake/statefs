package admit

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// KeyFunc names the caller a request is charged to. It returns "" to skip
// admission control for that request — an unauthenticated health probe, say,
// or a route the deployment chooses not to meter. A key of "" is never rate
// limited.
type KeyFunc func(*http.Request) string

// Middleware wraps h so that each request is charged to KeyFunc(r)'s bucket
// and answered 429 when the bucket is empty. A disabled limiter, a nil
// KeyFunc, or an empty key passes straight through, so wiring this in is
// safe before any rate is configured.
func Middleware(l *Limiter, key KeyFunc, next http.Handler) http.Handler {
	if !l.Enabled() || key == nil {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller := key(r)
		if caller == "" {
			next.ServeHTTP(w, r)
			return
		}

		if ok, retryAfter := l.Allow(caller); !ok {
			WriteTooManyRequests(w, retryAfter)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// WriteTooManyRequests answers 429 with a Retry-After (whole seconds) and
// the fixed-sentence + code body the member's other refusals use, so a
// client sees one shape for every "slow down" answer. Exported so a gate
// that runs the limiter itself, not through Middleware, shares the contract.
func WriteTooManyRequests(w http.ResponseWriter, retryAfter time.Duration) {
	seconds := int(retryAfter.Round(time.Second) / time.Second)
	if seconds < 1 {
		seconds = 1
	}

	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusTooManyRequests)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error": "too many requests from this caller; retry shortly",
		"code":  "rate_limited",
	})
}

// TrustedProxies decides whether a request's X-Forwarded-For may be
// believed. It holds the CIDR blocks of the proxies in front of this server
// (the ingress). Empty means trust nothing: ForwardedIP then always answers
// the socket address, because a forwarded header from an untrusted peer is
// attacker-controlled — believing it blindly lets a flood rotate the header
// and get a fresh bucket per request, which defeats the limiter.
type TrustedProxies struct {
	nets []*net.IPNet
}

// ParseTrustedProxies builds a TrustedProxies from CIDR strings (e.g.
// "10.244.0.0/16"). An unparseable entry is skipped and named in the error;
// the valid entries are still returned, so one typo does not disable the
// whole set.
func ParseTrustedProxies(cidrs []string) (*TrustedProxies, error) {
	tp := &TrustedProxies{}
	var bad []string
	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		if c == "" {
			continue
		}

		_, n, err := net.ParseCIDR(c)
		if err != nil {
			bad = append(bad, c)
			continue
		}

		tp.nets = append(tp.nets, n)
	}

	if len(bad) > 0 {
		return tp, fmt.Errorf("admit: unparseable trusted-proxy CIDRs skipped: %s", strings.Join(bad, ", "))
	}

	return tp, nil
}

func (tp *TrustedProxies) trusts(ip net.IP) bool {
	if tp == nil || ip == nil {
		return false
	}

	for _, n := range tp.nets {
		if n.Contains(ip) {
			return true
		}
	}

	return false
}

// ForwardedIP is the caller's source address. When the immediate peer
// (RemoteAddr) is a trusted proxy, it takes the RIGHTMOST hop of
// X-Forwarded-For that is NOT itself a trusted proxy — the address the trust
// boundary observed, which a client cannot forge past a proxy that appends.
// Otherwise, and whenever the header is absent, it is the socket address.
//
// Use it for routes with no better caller identity (a pre-auth login). For a
// route behind the ticket or a bearer, key by the identity instead: behind
// the ingress every socket is the ingress, so IP keying there would put the
// whole fleet in one bucket.
func (tp *TrustedProxies) ForwardedIP(r *http.Request) string {
	socket := socketHost(r.RemoteAddr)
	if !tp.trusts(net.ParseIP(socket)) {
		return socket // the peer is not a trusted proxy: its header means nothing
	}

	xff := r.Header.Get("X-Forwarded-For")
	if xff == "" {
		return socket
	}

	// Walk right-to-left past our own trusted proxies to the first hop we do
	// not trust: that is the closest address a client could not have forged.
	hops := strings.Split(xff, ",")
	for i := len(hops) - 1; i >= 0; i-- {
		hop := strings.TrimSpace(hops[i])
		if hop == "" {
			continue
		}

		if !tp.trusts(net.ParseIP(hop)) {
			return hop
		}
	}

	return socket
}

func socketHost(remoteAddr string) string {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return remoteAddr
	}

	return host
}
