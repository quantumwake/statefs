package api_test

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/telemetry"
)

// fakeTelemetryHistory answers one point per metric, so the test can prove
// every metric key the route promises actually comes back.
type fakeTelemetryHistory struct{}

func (fakeTelemetryHistory) Window(metric string, _ time.Time, _ int) []telemetry.Series {
	return []telemetry.Series{{ID: "g-0", Group: "default.g", Points: []telemetry.Point{{At: time.Now(), Value: 1}}}}
}

// TestTelemetryHistoryServesResourceMetrics proves RFC-0020 §10 step 3:
// the history response carries the four resource metric keys alongside
// the three that already existed.
func TestTelemetryHistoryServesResourceMetrics(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	placement := cluster.NewConsistentHash(0)
	router := cluster.NewRouter(dir, reg, placement, discard())

	srv := api.New(router, reg, dir, "", discard())
	srv.WithTelemetryHistory(fakeTelemetryHistory{})
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := ts.Client().Get(ts.URL + "/api/v1/cluster/telemetry/history?window=5m")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	defer resp.Body.Close()

	var out struct {
		Metrics map[string][]telemetry.Series `json:"metrics"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}

	want := []string{
		telemetry.MetricLagRows, telemetry.MetricHeartbeatDelay, telemetry.MetricIngestRate,
		// the read rate (reads per second): two more (twenty-three -> twenty-five).
		telemetry.MetricReadRequestRate, telemetry.MetricReadRowsRate,
		telemetry.MetricCPUPercent, telemetry.MetricMemoryUsedRatio, telemetry.MetricDiskUsedRatio, telemetry.MetricIOBytesRate,
		// RFC-0020 amendment (2026-09-14).
		telemetry.MetricCPUThrottledRatio, telemetry.MetricCPUStealPercent,
		telemetry.MetricPressureCPUSome, telemetry.MetricPressureMemorySome, telemetry.MetricPressureIOSome,
		telemetry.MetricNetworkBytesRate, telemetry.MetricDiskIOBusyRatio, telemetry.MetricGCPauseP99,
		// RFC-0020 §15 amendment (2026-09-14): network queues, drops,
		// retransmits, connections -- eight more (fifteen -> twenty-three).
		telemetry.MetricTCPRetransmitRatio, telemetry.MetricTCPListenOverflowsRate, telemetry.MetricNetworkDropsRate,
		telemetry.MetricTCPSendQueueBytes, telemetry.MetricTCPReceiveQueueBytes,
		telemetry.MetricTCPEstablished, telemetry.MetricTCPCloseWait,
		telemetry.MetricSoftnetDroppedRate,
	}

	for _, metric := range want {
		series, ok := out.Metrics[metric]
		if !ok || len(series) == 0 {
			t.Fatalf("metrics[%q] missing or empty; got keys %v", metric, keysOf(out.Metrics))
		}
	}

	if len(out.Metrics) != len(want) {
		t.Fatalf("metrics carries %d keys, want exactly %d: %v", len(out.Metrics), len(want), keysOf(out.Metrics))
	}
}

// TestTelemetryHistoryServesScopes proves finding 8: the response names a
// scope for every metric key it carries, so a caption or a console tile
// can label a host-wide reading correctly without re-deriving the list
// itself — steal and disk busyness are host-wide, every other cgroup-
// derived ratio/rate is per container, cpu percent and gc are per process,
// and lag/heartbeat/ingest describe the member as the directory sees it.
func TestTelemetryHistoryServesScopes(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	placement := cluster.NewConsistentHash(0)
	router := cluster.NewRouter(dir, reg, placement, discard())

	srv := api.New(router, reg, dir, "", discard())
	srv.WithTelemetryHistory(fakeTelemetryHistory{})
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	resp, err := ts.Client().Get(ts.URL + "/api/v1/cluster/telemetry/history?window=5m")
	if err != nil {
		t.Fatalf("get: %v", err)
	}

	defer resp.Body.Close()

	var out struct {
		Metrics map[string][]telemetry.Series `json:"metrics"`
		Scopes  map[string]string             `json:"scopes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}

	wantScope := map[string]string{
		telemetry.MetricCPUStealPercent:   "host",
		telemetry.MetricDiskIOBusyRatio:   "host",
		telemetry.MetricCPUThrottledRatio: "container",
		telemetry.MetricPressureCPUSome:   "container",
		telemetry.MetricMemoryUsedRatio:   "container",
		telemetry.MetricCPUPercent:        "process",
		telemetry.MetricGCPauseP99:        "process",
		telemetry.MetricLagRows:           "member",
		telemetry.MetricHeartbeatDelay:    "member",
		telemetry.MetricIngestRate:        "member",
		telemetry.MetricReadRequestRate:   "member", // read rate
		telemetry.MetricReadRowsRate:      "member", // read rate

		// RFC-0020 §15 amendment (2026-09-14): network_bytes_s moves from
		// "container" to "pod" -- it was always a network-namespace
		// reading, not a cgroup one -- and every new §15 series joins it at
		// "pod" except softnet (host-wide) and the own-socket join's three
		// readings, which are "process" (a review finding, verified on a
		// 6.12 kernel: the join excludes a sidecar's sockets, so these are
		// narrower than the pod's network namespace).
		telemetry.MetricNetworkBytesRate:       "pod",
		telemetry.MetricTCPRetransmitRatio:     "pod",
		telemetry.MetricTCPListenOverflowsRate: "pod",
		telemetry.MetricNetworkDropsRate:       "pod",
		telemetry.MetricTCPEstablished:         "pod",
		telemetry.MetricTCPSendQueueBytes:      "process",
		telemetry.MetricTCPReceiveQueueBytes:   "process",
		telemetry.MetricTCPCloseWait:           "process",
		telemetry.MetricSoftnetDroppedRate:     "host",
	}

	for metric, want := range wantScope {
		got, ok := out.Scopes[metric]
		if !ok {
			t.Fatalf("scopes missing %q", metric)
		}
		if got != want {
			t.Fatalf("scopes[%q] = %q, want %q", metric, got, want)
		}
	}

	// Every metric the response carries must also carry a scope -- a
	// caption reading one without the other is exactly the drift finding
	// 8 exists to prevent.
	for metric := range out.Metrics {
		if _, ok := out.Scopes[metric]; !ok {
			t.Fatalf("metrics[%q] has no matching scopes entry", metric)
		}
	}
}

func keysOf(m map[string][]telemetry.Series) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}

	return out
}
