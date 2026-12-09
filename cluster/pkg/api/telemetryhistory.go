package api

import (
	"net/http"
	"strconv"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/telemetry"
)

// TelemetryHistory serves windowed metric series (the in-memory telemetry
// adapter; see cluster/pkg/telemetry — P13 keeps richer sinks behind the
// same port).
type TelemetryHistory interface {
	Window(metric string, since time.Time, maxPoints int) []telemetry.Series
}

// WithTelemetryHistory enables GET /api/v1/cluster/telemetry/history.
func (s *Server) WithTelemetryHistory(h TelemetryHistory) { s.telHistory = h }

// telemetryMetricScopes maps every metric name this endpoint answers to
// what it describes (RFC-0020 amendment §14, finding 8; §15 amendment,
// 2026-09-14): "container" is per-member, this member's own cgroup; "pod"
// is per-member too, but scoped to the member's NETWORK NAMESPACE rather
// than its cgroup -- every container sharing that pod's namespace shares
// the reading (added §15, since /proc/net/dev and friends are namespace-
// scoped, not cgroup-scoped, and "container" would misstate that); "host"
// is shared by every member scheduled onto the same node (steal, disk
// busyness, softnet — I-7's labelling requirement, carried into the wire
// contract rather than left to each caption to restate correctly);
// "process" is this member's own Go process, narrower than the container
// (cpu percent, GC); "member" is the directory's own view of the member
// (lag, heartbeat delay, ingest), which is neither a cgroup nor a host
// reading at all.
var telemetryMetricScopes = map[string]string{
	telemetry.MetricLagRows:         "member",
	telemetry.MetricHeartbeatDelay:  "member",
	telemetry.MetricIngestRate:      "member",
	telemetry.MetricReadRequestRate: "member", // read rate
	telemetry.MetricReadRowsRate:    "member", // read rate

	telemetry.MetricCPUPercent: "process",
	telemetry.MetricGCPauseP99: "process",

	telemetry.MetricMemoryUsedRatio:    "container",
	telemetry.MetricDiskUsedRatio:      "container",
	telemetry.MetricIOBytesRate:        "container",
	telemetry.MetricCPUThrottledRatio:  "container",
	telemetry.MetricPressureCPUSome:    "container",
	telemetry.MetricPressureMemorySome: "container",
	telemetry.MetricPressureIOSome:     "container",

	// §15 amendment: network_bytes_s moves here from "container" -- it was
	// always a network-namespace (pod) reading, not a cgroup one; the
	// original label predates the §15 vocabulary that names that
	// distinction.
	telemetry.MetricNetworkBytesRate:       "pod",
	telemetry.MetricTCPRetransmitRatio:     "pod",
	telemetry.MetricTCPListenOverflowsRate: "pod",
	telemetry.MetricNetworkDropsRate:       "pod",
	telemetry.MetricTCPEstablished:         "pod",

	// Review finding (verified on a 6.12 kernel): these three
	// readings are the own-socket join's own-process sum (D-R13), not a
	// pod-wide (network-namespace) reading like the rest of this block --
	// a sidecar's queues and CLOSE_WAIT sockets are excluded by
	// construction, so "pod" overstates what they cover.
	telemetry.MetricTCPSendQueueBytes:    "process",
	telemetry.MetricTCPReceiveQueueBytes: "process",
	telemetry.MetricTCPCloseWait:         "process",

	telemetry.MetricCPUStealPercent:    "host",
	telemetry.MetricDiskIOBusyRatio:    "host",
	telemetry.MetricSoftnetDroppedRate: "host",
}

// handleTelemetryHistory: GET /api/v1/cluster/telemetry/history?window=15m&max=150
// → {"window_s": …, "metrics": {metric: [{id, group, points:[{t,v}]}]},
//
//	"scopes": {metric: "container"|"host"|"process"|"member"}}.
//
// One response carries every charted metric — the console polls this once.
// scopes rides the same response so a caption or a tile can label a
// host-wide reading correctly without hard-coding the metric list itself
// (finding 8) — never omitted, so a client cannot silently drift out of
// sync with a scope this endpoint reassigns later.
func (s *Server) handleTelemetryHistory(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeOperatorRead(w, r) {
		return
	}
	if s.telHistory == nil {
		writeError(w, http.StatusNotFound, "telemetry history disabled")
		return
	}

	window := 15 * time.Minute
	if q := r.URL.Query().Get("window"); q != "" {
		d, err := time.ParseDuration(q)
		if err != nil || d <= 0 {
			writeError(w, http.StatusBadRequest, "bad window")
			return
		}
		window = min(d, time.Hour)
	}

	maxPoints := 150
	if q := r.URL.Query().Get("max"); q != "" {
		n, err := strconv.Atoi(q)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "bad max")
			return
		}
		maxPoints = min(n, 1000)
	}

	since := time.Now().UTC().Add(-window)
	metrics := map[string][]telemetry.Series{}
	for _, m := range []string{
		telemetry.MetricLagRows, telemetry.MetricHeartbeatDelay, telemetry.MetricIngestRate,
		telemetry.MetricReadRequestRate, telemetry.MetricReadRowsRate,
		telemetry.MetricCPUPercent, telemetry.MetricMemoryUsedRatio, telemetry.MetricDiskUsedRatio, telemetry.MetricIOBytesRate,
		// RFC-0020 amendment (2026-09-14): pressure, throttling, steal,
		// network, GC, disk in-flight busyness.
		telemetry.MetricCPUThrottledRatio, telemetry.MetricCPUStealPercent,
		telemetry.MetricPressureCPUSome, telemetry.MetricPressureMemorySome, telemetry.MetricPressureIOSome,
		telemetry.MetricNetworkBytesRate, telemetry.MetricDiskIOBusyRatio, telemetry.MetricGCPauseP99,
		// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
		// retransmits, connections.
		telemetry.MetricTCPRetransmitRatio, telemetry.MetricTCPListenOverflowsRate, telemetry.MetricNetworkDropsRate,
		telemetry.MetricTCPSendQueueBytes, telemetry.MetricTCPReceiveQueueBytes,
		telemetry.MetricTCPEstablished, telemetry.MetricTCPCloseWait,
		telemetry.MetricSoftnetDroppedRate,
	} {
		metrics[m] = s.telHistory.Window(m, since, maxPoints)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"window_s": int(window.Seconds()),
		"metrics":  metrics,
		"scopes":   telemetryMetricScopes,
	})
}
