package telemetry

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/resources"
)

func at(sec int) time.Time { return time.Date(2026, 8, 9, 12, 0, sec, 0, time.UTC) }

// Window returns only points at/after `since`, never older ones.
func TestMemorySink_WindowReturnsOnlyRequestedRange(t *testing.T) {
	m := NewMemorySink(0)
	for i := 0; i < 10; i++ {
		m.Emit([]Sample{{At: at(i), Group: "g", Instance: "m-0", Metric: MetricLagRows, Value: float64(i)}})
	}

	got := m.Window(MetricLagRows, at(7), 0)
	if len(got) != 1 || len(got[0].Points) != 3 {
		t.Fatalf("want 1 series with 3 points (t7..t9), got %+v", got)
	}
	if got[0].Points[0].Value != 7 {
		t.Fatalf("window start: want value 7, got %v", got[0].Points[0].Value)
	}
}

// The ring keeps only the newest Retain points — the oldest fall off.
func TestMemorySink_RingEvictsOldest(t *testing.T) {
	m := NewMemorySink(3)
	for i := 0; i < 5; i++ {
		m.Emit([]Sample{{At: at(i), Group: "g", Instance: "m-0", Metric: MetricLagRows, Value: float64(i)}})
	}

	got := m.Window(MetricLagRows, at(0), 0)
	if len(got[0].Points) != 3 || got[0].Points[0].Value != 2 {
		t.Fatalf("want points 2..4 after eviction, got %+v", got[0].Points)
	}
}

// Downsampling caps the count and is TIME-ANCHORED: a sliding window must
// keep selecting the same timestamps — the surviving points of two
// overlapping windows agree exactly (history never rewrites on a poll).
func TestMemorySink_DownsampleIsTimeAnchoredAcrossWindows(t *testing.T) {
	m := NewMemorySink(0)
	m.IntervalSeconds = 1 // at() steps whole seconds
	for i := 0; i < 100; i++ {
		m.Emit([]Sample{{At: at(i), Group: "g", Instance: "m-0", Metric: MetricLagRows, Value: float64(i)}})
	}

	a := m.Window(MetricLagRows, at(0), 10)[0].Points
	b := m.Window(MetricLagRows, at(7), 10)[0].Points // the window slid
	if len(a) > 10 || len(a) < 8 {
		t.Fatalf("cap: want ~10 points, got %d", len(a))
	}

	inA := map[int64]float64{}
	for _, p := range a {
		inA[p.At.Unix()] = p.Value
	}
	for _, p := range b {
		v, ok := inA[p.At.Unix()]
		if p.At.Before(at(7)) || !ok && p.At.Unix() <= a[len(a)-1].At.Unix() {
			continue // outside the overlap
		}
		if ok && v != p.Value {
			t.Fatalf("slid window rewrote t=%v: %v != %v", p.At, p.Value, v)
		}
	}

	// Every overlap timestamp picked by b must have been picked by a too.
	for _, p := range b {
		if p.At.Unix() <= a[len(a)-1].At.Unix() {
			if _, ok := inA[p.At.Unix()]; !ok {
				t.Fatalf("slid window picked a NEW timestamp %v inside the old grid", p.At)
			}
		}
	}
}

// Series come back sorted by member id — the order palettes color by.
func TestMemorySink_SeriesSortedByMember(t *testing.T) {
	m := NewMemorySink(0)
	m.Emit([]Sample{
		{At: at(0), Group: "g", Instance: "m-2", Metric: MetricLagRows, Value: 1},
		{At: at(0), Group: "g", Instance: "m-0", Metric: MetricLagRows, Value: 1},
		{At: at(0), Group: "g", Instance: "m-1", Metric: MetricLagRows, Value: 1},
	})

	got := m.Window(MetricLagRows, at(0), 0)
	if got[0].ID != "m-0" || got[1].ID != "m-1" || got[2].ID != "m-2" {
		t.Fatalf("want m-0,m-1,m-2 order, got %s,%s,%s", got[0].ID, got[1].ID, got[2].ID)
	}
}

type fakeRoster struct{ nodes []cluster.Node }

func (f fakeRoster) ListActive(context.Context) ([]cluster.Node, error) { return f.nodes, nil }

type fakeMembers struct{ byGroup map[string][]cluster.Instance }

func (f fakeMembers) InstancesByGroup(_ context.Context, id string) ([]cluster.Instance, error) {
	return f.byGroup[id], nil
}

// InstancesByGroupLite is what the sampler calls (PERF-2); the fake's rows
// carry no per-namespace maps, so lite and full answer the same.
func (f fakeMembers) InstancesByGroupLite(ctx context.Context, id string) ([]cluster.Instance, error) {
	return f.InstancesByGroup(ctx, id)
}

// One tick emits lag for every live member and heartbeat delay where the
// member reported a send time; a second tick adds the ingest rate; DEAD
// members chart nothing.
func TestSampler_EmitsLagDelayAndRate(t *testing.T) {
	sent := at(0)
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1000, LastHeartbeat: at(1), HeartbeatSentAt: &sent},
		{ID: "default.g-1", Role: cluster.RoleReplica, Status: cluster.InstanceActive, WrittenTotal: 900},
		{ID: "default.g-2", Role: cluster.RoleReplica, Status: cluster.InstanceDead, WrittenTotal: 1},
	}
	sink := NewMemorySink(0)
	s := &Sampler{
		Roster:  fakeRoster{nodes: []cluster.Node{{ID: "default.g", Status: cluster.NodeActive}}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{"default.g": members}},
		Sink:    sink,
		Log:     slog.Default(),
	}

	s.tick(context.Background(), at(2))

	lag := sink.Window(MetricLagRows, at(0), 0)
	if len(lag) != 2 {
		t.Fatalf("dead member must not chart: want 2 lag series, got %d", len(lag))
	}
	if lag[0].ID != "default.g-0" || lag[0].Points[0].Value != 0 || lag[1].Points[0].Value != 100 {
		t.Fatalf("lag: want g-0=0 g-1=100, got %+v", lag)
	}
	if lag[0].Group != "default.g" {
		t.Fatalf("series must carry its group, got %q", lag[0].Group)
	}

	delay := sink.Window(MetricHeartbeatDelay, at(0), 0)
	if len(delay) != 1 || delay[0].Points[0].Value != 1000 {
		t.Fatalf("delay: want only g-0 at 1000ms, got %+v", delay)
	}

	// Second tick with +500 rows on the leader, reported on a heartbeat the
	// directory stamped 2s after the previous one → 250 rows/s. The gap is
	// the MEMBER's own (last_heartbeat to last_heartbeat), not the
	// directory's tick clock (finding 4).
	members[0].WrittenTotal = 1500
	members[0].LastHeartbeat = at(3)
	s.tick(context.Background(), at(4))

	rate := sink.Window(MetricIngestRate, at(0), 0)
	var leader *Series
	for i := range rate {
		if rate[i].ID == "default.g-0" {
			leader = &rate[i]
		}
	}
	if leader == nil || leader.Points[0].Value != 250 {
		t.Fatalf("rate: want default.g-0 at 250 rows/s, got %+v", rate)
	}

	// A third tick that sees the SAME heartbeat (last_heartbeat unchanged)
	// must emit nothing: a zero-width gap is not an ingest rate of zero.
	s.tick(context.Background(), at(6))

	after := sink.Window(MetricIngestRate, at(0), 0)
	for _, series := range after {
		if series.ID == "default.g-0" && len(series.Points) != 1 {
			t.Fatalf("ingest_rows_s: want no new point when the heartbeat did not advance, got %+v", series.Points)
		}
	}
}

// TestSampler_EmitsReadRates pins read_requests_s and read_rows_s
// follow ingest_rows_s's own rules exactly — derived over the gap between
// the two heartbeats that carried the readings (never the sampler's own
// tick clock), nothing on the first tick (no previous reading), and a
// counter that fell (a member restart) reads as zero via risen rather than
// a fabricated negative rate.
func TestSampler_EmitsReadRates(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive,
			WrittenTotal: 1, ReadRequestsTotal: 100, ReadRowsTotal: 500, LastHeartbeat: at(1)},
	}

	sink := NewMemorySink(0)
	s := &Sampler{
		Roster:  fakeRoster{nodes: []cluster.Node{{ID: "default.g", Status: cluster.NodeActive}}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{"default.g": members}},
		Sink:    sink,
		Log:     slog.Default(),
	}

	s.tick(context.Background(), at(2))

	for _, metric := range []string{MetricReadRequestRate, MetricReadRowsRate} {
		if series := sink.Window(metric, at(0), 0); len(series) != 0 {
			t.Fatalf("%s: want none on the first tick (no previous reading), got %+v", metric, series)
		}
	}

	// Second tick, 2s later on the member's OWN clock: +40 requests, +300
	// rows -> 20 requests/s, 150 rows/s.
	members[0].ReadRequestsTotal = 140
	members[0].ReadRowsTotal = 800
	members[0].LastHeartbeat = at(3)
	s.tick(context.Background(), at(4))

	if series := sink.Window(MetricReadRequestRate, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 20 {
		t.Fatalf("read_requests_s: want g-0 at 20/s, got %+v", series)
	}

	if series := sink.Window(MetricReadRowsRate, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 150 {
		t.Fatalf("read_rows_s: want g-0 at 150 rows/s, got %+v", series)
	}

	// Third tick: the member RESTARTS — both counters reset well below
	// their previous totals. risen()'s restart clamp must answer 0, never
	// a negative spike.
	members[0].ReadRequestsTotal = 3
	members[0].ReadRowsTotal = 9
	members[0].LastHeartbeat = at(5)
	s.tick(context.Background(), at(6))

	if series := sink.Window(MetricReadRequestRate, at(0), 0); len(series) != 1 {
		t.Fatalf("read_requests_s: want a new point after the restart tick, got %+v", series)
	} else if last := series[0].Points[len(series[0].Points)-1]; last.Value != 0 {
		t.Fatalf("read_requests_s after restart: want g-0 clamped to 0, got %v", last.Value)
	}

	if series := sink.Window(MetricReadRowsRate, at(0), 0); len(series) != 1 {
		t.Fatalf("read_rows_s: want a new point after the restart tick, got %+v", series)
	} else if last := series[0].Points[len(series[0].Points)-1]; last.Value != 0 {
		t.Fatalf("read_rows_s after restart: want g-0 clamped to 0, got %v", last.Value)
	}
}

// TestSampler_ReadRatesSkipZeroWidthGap proves a beat-to-beat SAME
// heartbeat (last_heartbeat unchanged — the directory's tick and the
// member's heartbeat run on separate clocks, so consecutive ticks can see
// the same beat) emits nothing, exactly as ingest_rows_s's own rule.
func TestSampler_ReadRatesSkipZeroWidthGap(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive,
			WrittenTotal: 1, ReadRequestsTotal: 10, ReadRowsTotal: 50, LastHeartbeat: at(1)},
	}

	sink := NewMemorySink(0)
	s := &Sampler{
		Roster:  fakeRoster{nodes: []cluster.Node{{ID: "default.g", Status: cluster.NodeActive}}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{"default.g": members}},
		Sink:    sink,
		Log:     slog.Default(),
	}

	s.tick(context.Background(), at(2))

	members[0].ReadRequestsTotal = 999 // moved, but LastHeartbeat did NOT
	s.tick(context.Background(), at(4))

	for _, metric := range []string{MetricReadRequestRate, MetricReadRowsRate} {
		if series := sink.Window(metric, at(0), 0); len(series) != 0 {
			t.Fatalf("%s: want none over a zero-width gap, got %+v", metric, series)
		}
	}
}

// TestSampler_SeriesAreKeyedByFullInstanceID proves a member's series
// identity is its FULL instance id. An instance id is
// "<k8s namespace>.<pod name>", so the same release deployed into two
// namespaces registers two groups whose members share a pod name: keying
// the sink (and the sampler's own per-member delta baselines) on the
// display short id merged them into ONE series attributed to one group,
// and crossed their counter deltas.
func TestSampler_SeriesAreKeyedByFullInstanceID(t *testing.T) {
	blue := &resources.Resources{SampledAt: at(2), Platform: "linux", CPUPercentCore: 11}
	green := &resources.Resources{SampledAt: at(2), Platform: "linux", CPUPercentCore: 77}

	sink := NewMemorySink(0)
	s := &Sampler{
		Roster: fakeRoster{nodes: []cluster.Node{
			{ID: "blue.g", Status: cluster.NodeActive},
			{ID: "green.g", Status: cluster.NodeActive},
		}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{
			// Same pod name, two k8s namespaces, two groups.
			"blue.g":  {{ID: "blue.statefs-0", Status: cluster.InstanceActive, WrittenTotal: 10, Resources: blue}},
			"green.g": {{ID: "green.statefs-0", Status: cluster.InstanceActive, WrittenTotal: 20, Resources: green}},
		}},
		Sink: sink,
		Log:  slog.Default(),
	}

	s.tick(context.Background(), at(2))

	cpu := sink.Window(MetricCPUPercent, at(0), 0)
	if len(cpu) != 2 {
		t.Fatalf("cpu_percent: want one series per instance across the two groups, got %d: %+v", len(cpu), cpu)
	}

	byID := map[string]Series{}
	for _, series := range cpu {
		byID[series.ID] = series
	}

	if got, ok := byID["blue.statefs-0"]; !ok || got.Group != "blue.g" || got.Points[0].Value != 11 {
		t.Fatalf("blue.statefs-0: want group blue.g at 11, got %+v", got)
	}

	if got, ok := byID["green.statefs-0"]; !ok || got.Group != "green.g" || got.Points[0].Value != 77 {
		t.Fatalf("green.statefs-0: want group green.g at 77, got %+v", got)
	}
}

// TestSampler_EmitsResourceMetrics proves S3 and RFC-0020 §6.4's emission
// rules: cpu_percent and disk_used_ratio emit for a member with a fresh
// block; memory_used_ratio is skipped without a reported limit;
// io_bytes_s never fires on the first tick and clamps a negative delta
// (a restart's counters resetting to zero) to zero rather than going
// negative; and a sample older than three sample intervals emits nothing.
func TestSampler_EmitsResourceMetrics(t *testing.T) {
	limit := int64(1000)
	usedFresh := int64(250)
	readBytes, writeBytes := int64(1000), int64(2000)

	members := []cluster.Instance{
		{
			ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: &resources.Resources{
				SampledAt: at(2), Platform: "linux", CPUPercentCore: 42,
				MemoryLimitBytes: &limit, MemoryUsedBytes: &usedFresh,
				DiskTotalBytes: 1000, DiskFreeBytes: 200,
				ReadBytes: &readBytes, WriteBytes: &writeBytes,
			},
		},
		{
			// No memory limit reported: memory_used_ratio must not emit.
			ID: "default.g-1", Role: cluster.RoleReplica, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: &resources.Resources{
				SampledAt: at(2), Platform: "linux", CPUPercentCore: 10,
				DiskTotalBytes: 1000, DiskFreeBytes: 900,
			},
		},
		{
			// Sampled long before this tick: the whole block is too stale.
			ID: "default.g-2", Role: cluster.RoleReplica, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: &resources.Resources{SampledAt: at(-100), Platform: "linux", CPUPercentCore: 99},
		},
	}

	sink := NewMemorySink(0)
	s := &Sampler{
		Roster:  fakeRoster{nodes: []cluster.Node{{ID: "default.g", Status: cluster.NodeActive}}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{"default.g": members}},
		Sink:    sink,
		Log:     slog.Default(),
	}

	s.tick(context.Background(), at(2))

	cpu := sink.Window(MetricCPUPercent, at(0), 0)
	if len(cpu) != 2 {
		t.Fatalf("cpu_percent: want 2 series (g-2's block is stale), got %d: %+v", len(cpu), cpu)
	}

	mem := sink.Window(MetricMemoryUsedRatio, at(0), 0)
	if len(mem) != 1 || mem[0].ID != "default.g-0" || mem[0].Points[0].Value != 0.25 {
		t.Fatalf("memory_used_ratio: want only g-0 at 0.25, got %+v", mem)
	}

	disk := sink.Window(MetricDiskUsedRatio, at(0), 0)
	if len(disk) != 2 {
		t.Fatalf("disk_used_ratio: want 2 series, got %d: %+v", len(disk), disk)
	}

	for _, series := range disk {
		want := 0.8
		if series.ID == "default.g-1" {
			want = 0.1
		}

		if series.Points[0].Value != want {
			t.Fatalf("disk_used_ratio %s = %v, want %v", series.ID, series.Points[0].Value, want)
		}
	}

	if io := sink.Window(MetricIOBytesRate, at(0), 0); len(io) != 0 {
		t.Fatalf("io_bytes_s: want none on the first tick, got %+v", io)
	}

	// Second tick, 2s later: g-0's counters RESTART (a crash/redeploy) to
	// well below the first tick's total — the derived rate must clamp to
	// zero, never go negative.
	restartedRead, restartedWrite := int64(10), int64(20)
	members[0].Resources = &resources.Resources{
		SampledAt: at(4), Platform: "linux", CPUPercentCore: 1,
		DiskTotalBytes: 1000, DiskFreeBytes: 200,
		ReadBytes: &restartedRead, WriteBytes: &restartedWrite,
	}

	s.tick(context.Background(), at(4))

	io := sink.Window(MetricIOBytesRate, at(0), 0)
	if len(io) != 1 || io[0].ID != "default.g-0" || io[0].Points[len(io[0].Points)-1].Value != 0 {
		t.Fatalf("io_bytes_s after restart: want g-0 clamped to 0, got %+v", io)
	}
}

// gcPauseP99NsPtr and stealPercentPtr are small pointer helpers for the
// amendment's pointer-typed fields, used across the tests below.
func gcPauseP99NsPtr(ns int64) *int64      { return &ns }
func stealPercentPtr(pct float64) *float64 { return &pct }

// amendmentResources builds one amendment resources block for the tests
// below: cpuPeriods/throttledPeriods back cpu_throttled_ratio (finding 1);
// pressureSomeTotalUs (cpu, memory, io, all microseconds) back the three
// pressure_*_some series (finding 5); rxBytes/txBytes back network_bytes_s;
// diskIOMs backs disk_io_busy_ratio; gcPauseNs is nil to prove finding 9's
// "no series when absent" — callers needing a GC point pass a non-nil one.
func amendmentResources(sampledAt time.Time, cpuPeriods, throttledPeriods, rxBytes, txBytes, diskIOMs int64, pressureCPUSomeTotalUs, pressureMemorySomeTotalUs, pressureIOSomeTotalUs int64, gcPauseNs *int64) *resources.Resources {
	return &resources.Resources{
		SampledAt:           sampledAt,
		Platform:            "linux",
		CPUPeriods:          &cpuPeriods,
		CPUThrottledPeriods: &throttledPeriods,
		CPUStealPercent:     stealPercentPtr(3.5),
		Pressure: &resources.Pressure{
			CPUSomeAvg10: 1.1, CPUSomeTotalUs: pressureCPUSomeTotalUs,
			MemorySomeAvg10: 2.2, MemorySomeTotalUs: pressureMemorySomeTotalUs,
			IOSomeAvg10: 3.3, IOSomeTotalUs: pressureIOSomeTotalUs,
		},
		NetworkRxBytes: &rxBytes,
		NetworkTxBytes: &txBytes,
		DiskIOTimeMs:   &diskIOMs,
		GCPauseP99Ns:   gcPauseNs,
	}
}

// TestSampler_EmitsAmendmentResourceMetrics proves the RFC-0020 amendment's
// series (2026-09-14) follow the same rules as the original four: the
// direct values (steal, the three pressure "some avg10"s for the block's
// own tiles, and GC pause p99 when present) appear on the FIRST tick that
// carries them; the delta-based series (throttled ratio — from the period
// counters, finding 1; the three pressure_*_some ratios — from the total_us
// counters, finding 5; network bytes/s; disk io busy ratio) need a previous
// tick, and a restarted counter (a crash/redeploy resetting it well below
// the last tick) clamps to zero rather than going negative.
func TestSampler_EmitsAmendmentResourceMetrics(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: amendmentResources(at(2), 100, 10, 1000, 2000, 500, 1_000_000, 2_000_000, 3_000_000, gcPauseP99NsPtr(2_500_000))},
	}

	sink := NewMemorySink(0)
	s := &Sampler{
		Roster:  fakeRoster{nodes: []cluster.Node{{ID: "default.g", Status: cluster.NodeActive}}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{"default.g": members}},
		Sink:    sink,
		Log:     slog.Default(),
	}

	s.tick(context.Background(), at(2))

	if series := sink.Window(MetricCPUStealPercent, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 3.5 {
		t.Fatalf("cpu_steal_percent: want g-0 at 3.5, got %+v", series)
	}

	if series := sink.Window(MetricGCPauseP99, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 2.5 {
		t.Fatalf("gc_pause_p99_ms: want g-0 at 2.5, got %+v", series)
	}

	for _, metric := range []string{MetricCPUThrottledRatio, MetricPressureCPUSome, MetricPressureMemorySome, MetricPressureIOSome, MetricNetworkBytesRate, MetricDiskIOBusyRatio} {
		if series := sink.Window(metric, at(0), 0); len(series) != 0 {
			t.Fatalf("%s: want none on the first tick (no previous tick to derive from), got %+v", metric, series)
		}
	}

	// Second tick 2s later: periods +40/+20 -> throttled ratio 20/40=0.5;
	// pressure totals +1,000,000/+500,000/+200,000us over a 2,000,000us gap
	// -> 0.5/0.25/0.1; network +1000+2000 bytes over 2s -> 1500 bytes/s;
	// disk io +500ms over 2000ms wall -> ratio 0.25.
	members[0].Resources = amendmentResources(at(4), 140, 30, 2000, 4000, 1000, 2_000_000, 2_500_000, 3_200_000, gcPauseP99NsPtr(2_500_000))
	s.tick(context.Background(), at(4))

	if series := sink.Window(MetricCPUThrottledRatio, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 0.5 {
		t.Fatalf("cpu_throttled_ratio: want g-0 at 0.5, got %+v", series)
	}

	if series := sink.Window(MetricPressureCPUSome, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 0.5 {
		t.Fatalf("pressure_cpu_some: want g-0 at 0.5 (from total_us deltas, not avg10), got %+v", series)
	}

	if series := sink.Window(MetricPressureMemorySome, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 0.25 {
		t.Fatalf("pressure_memory_some: want g-0 at 0.25, got %+v", series)
	}

	if series := sink.Window(MetricPressureIOSome, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 0.1 {
		t.Fatalf("pressure_io_some: want g-0 at 0.1, got %+v", series)
	}

	if series := sink.Window(MetricNetworkBytesRate, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 1500 {
		t.Fatalf("network_bytes_s: want g-0 at 1500, got %+v", series)
	}

	if series := sink.Window(MetricDiskIOBusyRatio, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 0.25 {
		t.Fatalf("disk_io_busy_ratio: want g-0 at 0.25, got %+v", series)
	}

	// Third tick 2s later: every counter RESTARTS (a crash/redeploy) to
	// well below the previous tick — the derived ratios/rate must clamp to
	// zero, never go negative.
	members[0].Resources = amendmentResources(at(6), 5, 1, 5, 5, 1, 10, 10, 10, gcPauseP99NsPtr(2_500_000))
	s.tick(context.Background(), at(6))

	series := sink.Window(MetricCPUThrottledRatio, at(0), 0)
	if len(series) != 1 {
		t.Fatalf("cpu_throttled_ratio: want 1 series after the restart tick, got %+v", series)
	}

	last := series[0].Points[len(series[0].Points)-1]
	if last.Value != 0 {
		t.Fatalf("cpu_throttled_ratio after restart: want g-0 clamped to 0, got %v", last.Value)
	}

	for _, metric := range []string{MetricPressureCPUSome, MetricPressureMemorySome, MetricPressureIOSome, MetricNetworkBytesRate, MetricDiskIOBusyRatio} {
		s := sink.Window(metric, at(0), 0)
		if len(s) != 1 {
			t.Fatalf("%s: want 1 series after the restart tick, got %+v", metric, s)
		}

		if last := s[0].Points[len(s[0].Points)-1]; last.Value != 0 {
			t.Fatalf("%s after restart: want g-0 clamped to 0, got %v", metric, last.Value)
		}
	}
}

// TestSampler_ResourceRatesUseMemberSampledAt proves finding 4's fix: every
// delta-based series divides by the member's OWN SampledAt gap, never the
// directory's tick-to-tick clock. The SAME block presented on two
// consecutive ticks (SampledAt unchanged — the collector and the heartbeat
// tick on their own clocks, so the directory's sampler can see one block
// more than once) emits NOTHING, not a rate of zero smeared over the
// directory's 2s tick; a block whose SampledAt is 4s newer emits a rate
// computed over that real 4s gap, not the directory's assumed 2s.
func TestSampler_ResourceRatesUseMemberSampledAt(t *testing.T) {
	res := amendmentResources(at(2), 100, 10, 1000, 2000, 500, 1_000_000, 2_000_000, 3_000_000, nil)
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1, Resources: res},
	}

	sink := NewMemorySink(0)
	s := &Sampler{
		Roster:  fakeRoster{nodes: []cluster.Node{{ID: "default.g", Status: cluster.NodeActive}}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{"default.g": members}},
		Sink:    sink,
		Log:     slog.Default(),
	}

	s.tick(context.Background(), at(2))

	// The directory ticks again 2s later, but the member's block is the
	// EXACT SAME reading (SampledAt unchanged) — no gap to derive a rate
	// over, so every delta-based series must emit nothing this tick.
	s.tick(context.Background(), at(4))

	for _, metric := range []string{MetricCPUThrottledRatio, MetricNetworkBytesRate, MetricDiskIOBusyRatio, MetricPressureCPUSome} {
		if series := sink.Window(metric, at(0), 0); len(series) != 0 {
			t.Fatalf("%s: want none when the member's block did not advance (same SampledAt), got %+v", metric, series)
		}
	}

	// The directory ticks a third time, another 2s later (6s total), but
	// the member's block is now 4s newer than the FIRST reading — not 2s,
	// which the directory's own tick clock would assume. periods +80/+40
	// over that 4s gap -> throttled ratio 0.5; network totals +3000+6000
	// bytes over 4s -> 2250 bytes/s.
	members[0].Resources = amendmentResources(at(6), 180, 50, 4000, 8000, 500, 1_000_000, 2_000_000, 3_000_000, nil)
	s.tick(context.Background(), at(6))

	if series := sink.Window(MetricCPUThrottledRatio, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 0.5 {
		t.Fatalf("cpu_throttled_ratio: want g-0 at 0.5 over the real 4s gap, got %+v", series)
	}

	if series := sink.Window(MetricNetworkBytesRate, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 2250 {
		t.Fatalf("network_bytes_s: want g-0 at 2250 over the real 4s gap (9000 bytes / 4s), got %+v", series)
	}
}

// TestSampler_GCSeriesAbsentWithoutGCFields proves finding 9's rollout
// rule: a block without the GC fields (an old member still on the
// pre-rollout build, which sends neither key at all) emits no GC series —
// never a false zero that would make an unupgraded member look like it has
// no GC pauses.
func TestSampler_GCSeriesAbsentWithoutGCFields(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: &resources.Resources{SampledAt: at(2), Platform: "linux", CPUPercentCore: 1}},
	}

	sink := NewMemorySink(0)
	s := &Sampler{
		Roster:  fakeRoster{nodes: []cluster.Node{{ID: "default.g", Status: cluster.NodeActive}}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{"default.g": members}},
		Sink:    sink,
		Log:     slog.Default(),
	}

	s.tick(context.Background(), at(2))

	if series := sink.Window(MetricGCPauseP99, at(0), 0); len(series) != 0 {
		t.Fatalf("gc_pause_p99_ms: want none for a block with no GC fields, got %+v", series)
	}
}

// networkBlock is the RFC-0020 §15 reading the tests below vary, named
// rather than positional -- a dozen int64 parameters in a row is a
// signature no reader can check a call against.
type networkBlock struct {
	outSegs, retransSegs         int64
	listenOverflows, listenDrops int64
	rxDropped, txDropped         int64
	softnetDropped               int64
	sendQueue, receiveQueue      int64
	established, closeWait       int64

	// tcpQueuesSampledAt is Resources.TcpQueuesSampledAt (added after a review,
	// 2026-09-14): left zero, resourcesAt defaults it to this call's own
	// sampledAt, so every EXISTING test below -- which never sets this
	// field and calls resourcesAt with a fresh time on every tick -- keeps
	// seeing tcp_send_queue_bytes/tcp_receive_queue_bytes/tcp_close_wait
	// move and emit exactly as before. A test that needs to pin the own-
	// socket pass's cadence separately from the tick clock (a cached
	// reading carried into a fresher block) sets this explicitly instead.
	tcpQueuesSampledAt time.Time
}

// resourcesAt renders the block as one member sample, every §15 field
// present and everything else nil, so a test that needs a MISSING field
// writes its own literal rather than reaching for a sentinel here.
func (b networkBlock) resourcesAt(sampledAt time.Time) *resources.Resources {
	tcpQueuesSampledAt := b.tcpQueuesSampledAt
	if tcpQueuesSampledAt.IsZero() {
		tcpQueuesSampledAt = sampledAt
	}

	return &resources.Resources{
		SampledAt:             sampledAt,
		Platform:              "linux",
		TcpOutSegs:            &b.outSegs,
		TcpRetransSegs:        &b.retransSegs,
		TcpListenOverflows:    &b.listenOverflows,
		TcpListenDrops:        &b.listenDrops,
		NetworkRxDropped:      &b.rxDropped,
		NetworkTxDropped:      &b.txDropped,
		SoftnetDropped:        &b.softnetDropped,
		TcpSendQueueBytes:     &b.sendQueue,
		TcpReceiveQueueBytes:  &b.receiveQueue,
		TcpCurrentEstablished: &b.established,
		TcpSocketsCloseWait:   &b.closeWait,
		TcpQueuesSampledAt:    &tcpQueuesSampledAt,
	}
}

// networkSampler is the one-member sampler every §15 test below drives.
func networkSampler(members []cluster.Instance, sink *MemorySink) *Sampler {
	return &Sampler{
		Roster:  fakeRoster{nodes: []cluster.Node{{ID: "default.g", Status: cluster.NodeActive}}},
		Members: fakeMembers{byGroup: map[string][]cluster.Instance{"default.g": members}},
		Sink:    sink,
		Log:     slog.Default(),
	}
}

// TestSampler_EmitsNetworkSeries proves the RFC-0020 §15 amendment's eight
// series (2026-09-14): the four gauges (tcp_send_queue_bytes,
// tcp_receive_queue_bytes, tcp_established, tcp_close_wait) appear on the
// FIRST tick, straight off the block, same as the amendment's other direct
// readings; the three rates (tcp_listen_overflows_s, network_drops_s,
// softnet_dropped_s) and the ratio (tcp_retransmit_ratio) need a previous
// tick, and a restarted counter clamps to zero rather than going negative;
// and tcp_retransmit_ratio emits NOTHING at all when Δout_segs is zero — a
// member sending no traffic in the gap has no denominator.
func TestSampler_EmitsNetworkSeries(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: networkBlock{
				outSegs: 1000, retransSegs: 10, listenOverflows: 5, listenDrops: 2,
				rxDropped: 3, txDropped: 4, softnetDropped: 6,
				sendQueue: 2048, receiveQueue: 4096, established: 12, closeWait: 1,
			}.resourcesAt(at(2))},
	}

	sink := NewMemorySink(0)
	s := networkSampler(members, sink)

	s.tick(context.Background(), at(2))

	for _, tc := range []struct {
		metric string
		want   float64
	}{
		{MetricTCPSendQueueBytes, 2048},
		{MetricTCPReceiveQueueBytes, 4096},
		{MetricTCPEstablished, 12},
		{MetricTCPCloseWait, 1},
	} {
		series := sink.Window(tc.metric, at(0), 0)
		if len(series) != 1 || series[0].Points[0].Value != tc.want {
			t.Fatalf("%s: want g-0 at %v on the first tick, got %+v", tc.metric, tc.want, series)
		}
	}

	for _, metric := range []string{MetricTCPRetransmitRatio, MetricTCPListenOverflowsRate, MetricNetworkDropsRate, MetricSoftnetDroppedRate} {
		if series := sink.Window(metric, at(0), 0); len(series) != 0 {
			t.Fatalf("%s: want none on the first tick (no previous tick to derive from), got %+v", metric, series)
		}
	}

	// Second tick 2s later: out_segs +200/retrans +20 -> ratio 20/200=0.1;
	// listen overflows +3, drops +1 -- ListenDrops ALONE drives the rate
	// (2026-09-14: the kernel bumps ListenDrops every
	// time it bumps ListenOverflows, so summing both double-counts), so
	// Δ1 over 2s -> 0.5/s, not the overflow delta and not the sum; network
	// drops +(2+3)=5 over 2s -> 2.5/s; softnet dropped +4 over 2s -> 2/s.
	members[0].Resources = networkBlock{
		outSegs: 1200, retransSegs: 30, listenOverflows: 8, listenDrops: 3,
		rxDropped: 5, txDropped: 7, softnetDropped: 10,
		sendQueue: 1024, receiveQueue: 512, established: 20, closeWait: 0,
	}.resourcesAt(at(4))
	s.tick(context.Background(), at(4))

	if series := sink.Window(MetricTCPRetransmitRatio, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 0.1 {
		t.Fatalf("tcp_retransmit_ratio: want g-0 at 0.1, got %+v", series)
	}

	if series := sink.Window(MetricTCPListenOverflowsRate, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 0.5 {
		t.Fatalf("tcp_listen_overflows_s: want g-0 at 0.5 (ListenDrops alone, Δ1 over 2s), got %+v", series)
	}

	if series := sink.Window(MetricNetworkDropsRate, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 2.5 {
		t.Fatalf("network_drops_s: want g-0 at 2.5, got %+v", series)
	}

	if series := sink.Window(MetricSoftnetDroppedRate, at(0), 0); len(series) != 1 || series[0].Points[0].Value != 2 {
		t.Fatalf("softnet_dropped_s: want g-0 at 2, got %+v", series)
	}

	if series := sink.Window(MetricTCPCloseWait, at(0), 0); len(series) != 1 {
		t.Fatalf("tcp_close_wait: want a second point, got %+v", series)
	} else if last := series[0].Points[len(series[0].Points)-1]; last.Value != 0 {
		t.Fatalf("tcp_close_wait: want g-0's second reading at 0, got %v", last.Value)
	}

	// Third tick 2s later: out_segs and retrans_segs RESTART (a
	// crash/redeploy) to well below the previous tick's totals. risen()
	// clamps a counter that moved backwards to a delta of ZERO (never a
	// negative spike from an unsigned wrap) -- and a Δout_segs of exactly
	// zero is the series' own "nothing to report" rule, so the restart
	// tick adds NO new point: the series stays at its pre-restart value,
	// not a fabricated 0.
	members[0].Resources = networkBlock{outSegs: 5, retransSegs: 1, listenOverflows: 1}.resourcesAt(at(6))
	s.tick(context.Background(), at(6))

	series := sink.Window(MetricTCPRetransmitRatio, at(0), 0)
	if len(series) != 1 || len(series[0].Points) != 1 {
		t.Fatalf("tcp_retransmit_ratio: want the single pre-restart point, no new one (Δout_segs clamped to 0), got %+v", series)
	}
	if last := series[0].Points[len(series[0].Points)-1]; last.Value != 0.1 {
		t.Fatalf("tcp_retransmit_ratio after restart: want the unchanged pre-restart value 0.1, got %v", last.Value)
	}

	// The three RATE series (not gated by a "denominator is zero" rule the
	// way the ratio is) DO get a new point on the restart tick — clamped to
	// zero by risen(), never a negative spike from the counters moving
	// backwards.
	for _, metric := range []string{MetricTCPListenOverflowsRate, MetricNetworkDropsRate, MetricSoftnetDroppedRate} {
		s := sink.Window(metric, at(0), 0)
		if len(s) != 1 {
			t.Fatalf("%s: want 1 series after the restart tick, got %+v", metric, s)
		}

		if last := s[0].Points[len(s[0].Points)-1]; last.Value != 0 {
			t.Fatalf("%s after restart: want g-0 clamped to 0, got %v", metric, last.Value)
		}
	}
}

// TestSampler_TCPQueueGaugesGatedOnSampledAtMovement pins the
// fix (2026-09-14): the own-socket pass behind tcp_send_queue_bytes,
// tcp_receive_queue_bytes and tcp_close_wait runs on its own cadence
// (pkg/resources/collector.go's tcpQueueSampleEvery), slower than the
// collector's own sample tick -- a tick in between passes copies the
// cached reading into a block stamped with the CURRENT SampledAt. Without
// a gate that copy would chart as a brand-new point every tick, showing a
// reading as current when it can be several ticks stale.
// Resources.TcpQueuesSampledAt is the pass's OWN last-success time; these
// three gauges must emit only when it has moved past the member's
// last-emitted value -- proven here by holding it fixed across a tick
// whose OTHER values change (a copied-forward cache, exactly the
// pre-fix shape) and then moving it on a later tick.
func TestSampler_TCPQueueGaugesGatedOnSampledAtMovement(t *testing.T) {
	scanAt := at(2)
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: networkBlock{
				sendQueue: 100, receiveQueue: 200, closeWait: 1,
				tcpQueuesSampledAt: scanAt,
			}.resourcesAt(at(2))},
	}

	sink := NewMemorySink(0)
	s := networkSampler(members, sink)

	s.tick(context.Background(), at(2))

	for _, tc := range []struct {
		metric string
		want   float64
	}{
		{MetricTCPSendQueueBytes, 100},
		{MetricTCPReceiveQueueBytes, 200},
		{MetricTCPCloseWait, 1},
	} {
		series := sink.Window(tc.metric, at(0), 0)
		if len(series) != 1 || series[0].Points[0].Value != tc.want {
			t.Fatalf("%s: want g-0 at %v on the first tick, got %+v", tc.metric, tc.want, series)
		}
	}

	// Second tick, 2s later: the block's own SampledAt advances (a new
	// collector sample ran) and the values even change, but
	// TcpQueuesSampledAt is UNCHANGED -- the own-socket pass itself did
	// not run this tick, so the block is a cached reading copied forward.
	// No new point may appear.
	members[0].Resources = networkBlock{
		sendQueue: 999, receiveQueue: 999, closeWait: 9,
		tcpQueuesSampledAt: scanAt,
	}.resourcesAt(at(4))
	s.tick(context.Background(), at(4))

	for _, metric := range []string{MetricTCPSendQueueBytes, MetricTCPReceiveQueueBytes, MetricTCPCloseWait} {
		series := sink.Window(metric, at(0), 0)
		if len(series) != 1 || len(series[0].Points) != 1 {
			t.Fatalf("%s: want still exactly 1 point (tcp_queues_sampled_at did not move), got %+v", metric, series)
		}
	}

	// Third tick: the own-socket pass actually ran again -- TcpQueuesSampledAt
	// moves -- so a fresh point appears with the fresh values.
	movedScanAt := at(6)
	members[0].Resources = networkBlock{
		sendQueue: 300, receiveQueue: 400, closeWait: 2,
		tcpQueuesSampledAt: movedScanAt,
	}.resourcesAt(at(6))
	s.tick(context.Background(), at(6))

	for _, tc := range []struct {
		metric string
		want   float64
	}{
		{MetricTCPSendQueueBytes, 300},
		{MetricTCPReceiveQueueBytes, 400},
		{MetricTCPCloseWait, 2},
	} {
		series := sink.Window(tc.metric, at(0), 0)
		if len(series) != 1 || len(series[0].Points) != 2 {
			t.Fatalf("%s: want a second point after tcp_queues_sampled_at moved, got %+v", tc.metric, series)
		}

		if last := series[0].Points[len(series[0].Points)-1]; last.Value != tc.want {
			t.Fatalf("%s: want the fresh value %v, got %v", tc.metric, tc.want, last.Value)
		}
	}
}

// TestSampler_TCPRetransmitRatioSkipsZeroOutSegsDelta proves the Δout_segs
// = 0 rule in isolation: a member with no outbound traffic in the gap
// emits NOTHING for tcp_retransmit_ratio, not a ratio of zero.
func TestSampler_TCPRetransmitRatioSkipsZeroOutSegsDelta(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: networkBlock{outSegs: 1000, retransSegs: 10}.resourcesAt(at(2))},
	}

	sink := NewMemorySink(0)
	s := networkSampler(members, sink)

	s.tick(context.Background(), at(2))

	// Second tick: out_segs UNCHANGED (Δ=0) — no traffic in the gap.
	members[0].Resources = networkBlock{outSegs: 1000, retransSegs: 10}.resourcesAt(at(4))
	s.tick(context.Background(), at(4))

	if series := sink.Window(MetricTCPRetransmitRatio, at(0), 0); len(series) != 0 {
		t.Fatalf("tcp_retransmit_ratio: want none when Δout_segs is 0, got %+v", series)
	}
}

// listenOverflowsOnlyResources is a block from a kernel whose TcpExt header
// carries ListenOverflows but NOT ListenDrops (I-8: the missing NAME costs
// that field, not the source).
func listenOverflowsOnlyResources(sampledAt time.Time, overflows int64) *resources.Resources {
	return &resources.Resources{SampledAt: sampledAt, Platform: "linux", TcpListenOverflows: &overflows}
}

// TestSampler_ListenOverflowsRateWithOneCounterPresent pins RFC-0020
// §15.6's "emitted when EITHER counter is present, with the absent one
// contributing nothing". A kernel that prints ListenOverflows and not
// ListenDrops is still overflowing, and charting nothing for it would hide
// the failure the series exists to show.
func TestSampler_ListenOverflowsRateWithOneCounterPresent(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: listenOverflowsOnlyResources(at(2), 10)},
	}

	sink := NewMemorySink(0)
	s := networkSampler(members, sink)

	s.tick(context.Background(), at(2))

	members[0].Resources = listenOverflowsOnlyResources(at(4), 18)
	s.tick(context.Background(), at(4))

	series := sink.Window(MetricTCPListenOverflowsRate, at(0), 0)
	if len(series) != 1 || series[0].Points[0].Value != 4 {
		t.Fatalf("tcp_listen_overflows_s: want g-0 at 4/s (Δ8 over 2s, ListenDrops absent), got %+v", series)
	}
}

// TestSampler_ListenOverflowsRateDoesNotDoubleCount pins the
// fix (2026-09-14, verified on a 6.12 kernel): the kernel bumps
// ListenDrops every time it bumps ListenOverflows -- ListenDrops is a
// SUPERSET, not an independent event -- so a tick where BOTH counters rise
// by exactly 1 must emit a rate of 1 per second (over a 1s gap), never 2:
// summing them double-counts the same overflow.
func TestSampler_ListenOverflowsRateDoesNotDoubleCount(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: networkBlock{listenOverflows: 5, listenDrops: 5}.resourcesAt(at(2))},
	}

	sink := NewMemorySink(0)
	s := networkSampler(members, sink)

	s.tick(context.Background(), at(2))

	// Both counters rise by exactly 1 over a 1s gap.
	members[0].Resources = networkBlock{listenOverflows: 6, listenDrops: 6}.resourcesAt(at(3))
	s.tick(context.Background(), at(3))

	series := sink.Window(MetricTCPListenOverflowsRate, at(0), 0)
	if len(series) != 1 || series[0].Points[0].Value != 1 {
		t.Fatalf("tcp_listen_overflows_s: want g-0 at 1/s (ListenDrops Δ1 over 1s, not summed with ListenOverflows' own Δ1), got %+v", series)
	}
}

// TestSampler_NetworkGaugesAbsentWithoutFields pins I-3 at the series
// layer: a member whose /proc/net/tcp or /proc/net/snmp could not be read
// charts NO queue and NO connection series — never a queue of zero, which
// is exactly what a healthy member reports.
func TestSampler_NetworkGaugesAbsentWithoutFields(t *testing.T) {
	members := []cluster.Instance{
		{ID: "default.g-0", Role: cluster.RolePrimary, Status: cluster.InstanceActive, WrittenTotal: 1,
			Resources: &resources.Resources{
				SampledAt: at(2), Platform: "linux",
				Absent: []string{resources.SourceProcNetTCP, resources.SourceProcNetSnmp},
			}},
	}

	sink := NewMemorySink(0)
	s := networkSampler(members, sink)

	s.tick(context.Background(), at(2))
	members[0].Resources.SampledAt = at(4)
	s.tick(context.Background(), at(4))

	for _, metric := range []string{MetricTCPSendQueueBytes, MetricTCPReceiveQueueBytes, MetricTCPEstablished, MetricTCPCloseWait} {
		if series := sink.Window(metric, at(0), 0); len(series) != 0 {
			t.Fatalf("%s: want no series at all for a block that omits the field, got %+v", metric, series)
		}
	}
}

// An empty window serializes as "points":[] — never null (a member whose
// data aged out of the window must not crash chart clients).
func TestMemorySink_EmptyWindowSerializesAsEmptyArray(t *testing.T) {
	m := NewMemorySink(0)
	m.Emit([]Sample{{At: at(0), Group: "g", Instance: "m-0", Metric: MetricLagRows, Value: 1}})

	got := m.Window(MetricLagRows, at(50), 150) // window starts after every point
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "null") {
		t.Fatalf("empty window must marshal as [], got %s", b)
	}
}
