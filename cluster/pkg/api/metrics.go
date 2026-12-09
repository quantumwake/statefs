package api

import (
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// Metrics is a lightweight, dependency-free in-memory telemetry sink for the
// cluster's HTTP layer: global request counts + a per-node breakdown (the node a
// request was proxied to), each with a bounded latency sample for percentiles.
// Enough to drive an admin dashboard without a metrics stack (Prometheus is the
// usual path).
type Metrics struct {
	mu            sync.Mutex
	start         time.Time
	reqTotal      int64
	byStatus      map[string]int64 // 2xx|4xx|5xx|other
	byClass       map[string]int64 // state|control
	registrations int64
	heartbeats    int64

	global  *latSink
	perNode map[string]*nodeStat
}

type nodeStat struct {
	requests int64
	byStatus map[string]int64
	lat      *latSink
}

// latSink is a ring of recent latencies (ms) with a running sum, for percentiles.
type latSink struct {
	ring  []float64
	idx   int
	fill  int
	sum   float64
	count int64
}

const latRing = 2048
const nodeLatRing = 512

func newLatSink(n int) *latSink { return &latSink{ring: make([]float64, n)} }

func (l *latSink) add(ms float64) {
	l.ring[l.idx] = ms
	l.idx = (l.idx + 1) % len(l.ring)
	if l.fill < len(l.ring) {
		l.fill++
	}
	l.sum += ms
	l.count++
}

func (l *latSink) snapshot() map[string]any {
	s := make([]float64, l.fill)
	copy(s, l.ring[:l.fill])
	sort.Float64s(s)
	pct := func(p float64) float64 {
		if len(s) == 0 {
			return 0
		}
		return round1(s[int(p*float64(len(s)-1))])
	}
	avg := 0.0
	if l.count > 0 {
		avg = round1(l.sum / float64(l.count))
	}
	return map[string]any{"p50": pct(0.50), "p95": pct(0.95), "p99": pct(0.99), "avg": avg, "samples": len(s), "count": l.count}
}

func NewMetrics(now time.Time) *Metrics {
	return &Metrics{
		start:    now,
		byStatus: map[string]int64{},
		byClass:  map[string]int64{},
		global:   newLatSink(latRing),
		perNode:  map[string]*nodeStat{},
	}
}

func statusBucket(code int) string {
	switch {
	case code == 0 || (code >= 200 && code < 300):
		return "2xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500:
		return "5xx"
	default:
		return "other"
	}
}

// record logs one request at the global level (all requests).
func (m *Metrics) record(class string, status int, latMs float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reqTotal++
	m.byStatus[statusBucket(status)]++
	m.byClass[class]++
	m.global.add(latMs)
}

// prune drops a node's per-node metrics (called on eviction to bound the map).
func (m *Metrics) prune(nodeID string) {
	m.mu.Lock()
	delete(m.perNode, nodeID)
	m.mu.Unlock()
}

func (m *Metrics) incRegistration() { m.mu.Lock(); m.registrations++; m.mu.Unlock() }
func (m *Metrics) incHeartbeat()    { m.mu.Lock(); m.heartbeats++; m.mu.Unlock() }

// Snapshot returns a JSON-serializable view with computed percentiles, including
// a per-node breakdown.
func (m *Metrics) Snapshot(now time.Time) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()

	perNode := make(map[string]any, len(m.perNode))
	for id, ns := range m.perNode {
		errs := ns.byStatus["4xx"] + ns.byStatus["5xx"]
		perNode[id] = map[string]any{
			"requests_total": ns.requests,
			"errors":         errs,
			"by_status":      copyMap(ns.byStatus),
			"latency_ms":     ns.lat.snapshot(),
		}
	}

	return map[string]any{
		"uptime_seconds":     int64(now.Sub(m.start).Seconds()),
		"requests_total":     m.reqTotal,
		"by_status":          copyMap(m.byStatus),
		"by_class":           copyMap(m.byClass),
		"registrations":      m.registrations,
		"heartbeats":         m.heartbeats,
		"request_latency_ms": m.global.snapshot(),
		"per_node":           perNode,
	}
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

func copyMap(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// instrument wraps the mux to record latency/status per request at the
// GLOBAL level (per-node stats come from node self-reported telemetry).
// /health and the metrics/events endpoints are skipped to keep the signal clean.
func (s *Server) instrument(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if p == "/health" || strings.HasSuffix(p, "/cluster/metrics") || strings.HasSuffix(p, "/cluster/events") {
			next.ServeHTTP(w, r)
			return
		}
		rec := &statusRecorder{ResponseWriter: w}
		start := time.Now()
		next.ServeHTTP(rec, r)
		latMs := float64(time.Since(start).Microseconds()) / 1000.0

		// Classify: lookups (route/resolve) vs everything else (control).
		class := "control"
		if strings.Contains(p, "/cluster/route/") || strings.Contains(p, "/cluster/resolve/") {
			class = "route"
		}
		s.metrics.record(class, rec.status, latMs)
		if s.AccessLog {
			s.log.Info("access", "method", r.Method, "path", p, "status", rec.status,
				"latency_ms", latMs, "request_id", r.Header.Get("X-Request-ID"))
		}
	})
}
