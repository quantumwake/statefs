package telemetry

import (
	"context"
	"log/slog"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/resources"
)

// resourceStaleIntervals mirrors the member's own staleness rule
// (RFC-0020 Q2): a block the member stamped more than three sample
// intervals ago charts nothing, for the same reason heartbeat_delay_ms
// refuses to re-emit a stale delay — one bad reading must not be smeared
// across the gap.
const resourceStaleIntervals = 3

// Roster lists the registered groups (the directory registry).
type Roster interface {
	ListActive(ctx context.Context) ([]cluster.Node, error)
}

// Members lists a group's replication members (the instance store). The
// sampler reads only each row's scalars — written_total, the read totals,
// last_heartbeat, resources — never the per-namespace maps, so it takes
// the LITE listing: the merged one is O(namespaces) and this runs every
// two seconds per group on every directory pod (PERF-2).
type Members interface {
	InstancesByGroupLite(ctx context.Context, nodeID string) ([]cluster.Instance, error)
}

// writtenMark is one member's previous written_total and the directory's
// own receive stamp for the heartbeat that carried it — ingest_rows_s
// divides by THAT gap, not by the sampler's tick-to-tick clock, for the
// same reason every resources delta divides by the member's SampledAt
// (RFC-0020 amendment §14, finding 4): the sampler and the heartbeat run
// on separate ~2s timers, so consecutive ticks routinely see the same
// heartbeat (a zero-width gap) and then one two heartbeats newer.
type writtenMark struct {
	total int64
	at    time.Time // the member's last_heartbeat as the directory stamped it
}

// Sampler observes the directory's group state on an interval and emits
// per-member samples (lag, heartbeat delay, ingest rate) to the Sink.
// Construct, then run once: go s.Run(ctx).
type Sampler struct {
	// Roster + Members are the directory's own stores (read-only here).
	Roster  Roster
	Members Members

	// Sink receives every tick's samples (the adapter seam).
	Sink Sink

	// Interval is the sample cadence; sample times are truncated to it so
	// every directory replica lands samples in the same bucket (default 2s).
	Interval time.Duration

	// Log reports sampler trouble (a failed tick skips, never stops).
	Log *slog.Logger

	// All four maps are keyed by the member's FULL instance id, never its
	// display short id: an instance id is "<k8s namespace>.<pod name>", so
	// the same release deployed into two namespaces registers two groups
	// whose members share a pod name, and keying on the short id would
	// cross-contaminate their deltas and merge their histories into one
	// series. Every one is rebuilt wholesale every tick from the members
	// observed THIS tick, so a member absent from one tick loses its
	// baseline and its next reappearance is treated as a first reading (no
	// rate, never a spurious spike).
	prevWritten       map[string]writtenMark
	prevReadRequests  map[string]writtenMark // ReadRequestsTotal's own baseline, ingest_rows_s's shape
	prevReadRows      map[string]writtenMark // ReadRowsTotal's own baseline
	prevResourceRates map[string]resourceRates
}

// defaultInterval is the sample cadence when Interval is unset — the
// member heartbeat's own interval, so a member's report and the series
// built from it share a cadence.
const defaultInterval = 2 * time.Second

// Run samples until the context ends.
func (s *Sampler) Run(ctx context.Context) {
	interval := s.interval()

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.tick(ctx, time.Now().UTC().Truncate(interval))
		}
	}
}

// tick reads every group's members and emits one bucket of samples.
func (s *Sampler) tick(ctx context.Context, at time.Time) {
	nodes, err := s.Roster.ListActive(ctx)
	if err != nil {
		s.Log.Warn("telemetry sample skipped: roster", "error", err)
		return
	}

	next := tickState{
		written:      map[string]writtenMark{},
		readRequests: map[string]writtenMark{},
		readRows:     map[string]writtenMark{},
		rates:        map[string]resourceRates{},
	}

	var samples []Sample
	for _, n := range nodes {
		members, err := s.Members.InstancesByGroupLite(ctx, n.ID)
		if err != nil {
			s.Log.Warn("telemetry sample skipped: members", "group", n.ID, "error", err)
			continue
		}

		samples = s.sampleGroup(samples, n.ID, members, at, &next)
	}

	s.prevWritten = next.written
	s.prevReadRequests = next.readRequests
	s.prevReadRows = next.readRows
	s.prevResourceRates = next.rates
	if len(samples) > 0 {
		s.Sink.Emit(samples)
	}
}

// tickState is the per-member baseline being accumulated for the NEXT tick.
type tickState struct {
	written      map[string]writtenMark
	readRequests map[string]writtenMark // read rate
	readRows     map[string]writtenMark // read rate
	rates        map[string]resourceRates
}

// sampleGroup emits every live member of one group.
func (s *Sampler) sampleGroup(samples []Sample, groupID string, members []cluster.Instance, at time.Time, next *tickState) []Sample {
	// Lag is measured against the group's most-advanced LIVE member.
	var groupMax int64
	for _, m := range members {
		if m.Status != cluster.InstanceDead && m.WrittenTotal > groupMax {
			groupMax = m.WrittenTotal
		}
	}

	for _, m := range members {
		if m.Status == cluster.InstanceDead {
			continue // dying is not leaving, but a dead member charts nothing
		}

		samples = append(samples, Sample{At: at, Group: groupID, Instance: m.ID, Metric: MetricLagRows, Value: float64(max64(0, groupMax-m.WrittenTotal))})
		samples = s.sampleHeartbeat(samples, groupID, m, at)
		samples = s.sampleIngest(samples, groupID, m, at, next)
		samples = s.sampleReads(samples, groupID, m, at, next)
		samples = s.sampleResources(samples, groupID, m.ID, m.Resources, at, next)
	}

	return samples
}

// sampleHeartbeat emits heartbeat_delay_ms for a FRESH heartbeat only: a
// member mid-outage keeps its last (possibly pathological) receive−send
// difference in the store, and re-emitting it every tick would smear one
// bad heartbeat across the whole gap.
func (s *Sampler) sampleHeartbeat(samples []Sample, groupID string, m cluster.Instance, at time.Time) []Sample {
	if m.HeartbeatSentAt == nil || at.Sub(m.LastHeartbeat) >= 10*time.Second {
		return samples
	}

	delay := m.LastHeartbeat.Sub(*m.HeartbeatSentAt)
	if delay < 0 || delay >= time.Minute {
		return samples
	}

	return append(samples, Sample{At: at, Group: groupID, Instance: m.ID, Metric: MetricHeartbeatDelay, Value: float64(delay.Milliseconds())})
}

// sampleIngest emits ingest_rows_s over the gap between the two heartbeats
// the two written_total readings arrived on — the member's own clock, as
// the directory stamped it — never the sampler's tick clock (finding 4).
func (s *Sampler) sampleIngest(samples []Sample, groupID string, m cluster.Instance, at time.Time, next *tickState) []Sample {
	prev, havePrev := s.prevWritten[m.ID]
	next.written[m.ID] = writtenMark{total: m.WrittenTotal, at: m.LastHeartbeat}

	gap, ok := gapSeconds(m.LastHeartbeat, prev.at, havePrev)
	if !ok {
		return samples
	}

	rate := float64(risen(prev.total, m.WrittenTotal)) / gap
	return append(samples, Sample{At: at, Group: groupID, Instance: m.ID, Metric: MetricIngestRate, Value: rate})
}

// sampleReads emits read_requests_s and read_rows_s over the same
// heartbeat-to-heartbeat gap sampleIngest uses (finding 4): the member's
// own clock between the two heartbeats that carried the two readings,
// never the sampler's own tick clock. Each counter tracks its OWN
// baseline/gap independently — a member freshly upgraded to report reads
// has no previous read baseline yet even though it already has a
// written_total one, and the two must not be confused. A counter that fell
// (a member restart resets both to zero) reads as zero via risen, exactly
// as ingest_rows_s's own restart clamp (S12).
func (s *Sampler) sampleReads(samples []Sample, groupID string, m cluster.Instance, at time.Time, next *tickState) []Sample {
	prevReq, haveReq := s.prevReadRequests[m.ID]
	next.readRequests[m.ID] = writtenMark{total: m.ReadRequestsTotal, at: m.LastHeartbeat}
	if gap, ok := gapSeconds(m.LastHeartbeat, prevReq.at, haveReq); ok {
		rate := float64(risen(prevReq.total, m.ReadRequestsTotal)) / gap
		samples = append(samples, Sample{At: at, Group: groupID, Instance: m.ID, Metric: MetricReadRequestRate, Value: rate})
	}

	prevRows, haveRows := s.prevReadRows[m.ID]
	next.readRows[m.ID] = writtenMark{total: m.ReadRowsTotal, at: m.LastHeartbeat}
	if gap, ok := gapSeconds(m.LastHeartbeat, prevRows.at, haveRows); ok {
		rate := float64(risen(prevRows.total, m.ReadRowsTotal)) / gap
		samples = append(samples, Sample{At: at, Group: groupID, Instance: m.ID, Metric: MetricReadRowsRate, Value: rate})
	}

	return samples
}

// sampleResources emits RFC-0020's block-derived series plus the
// amendment's (2026-09-14) from a member's last-reported resources block.
// A block older than three sample intervals emits nothing at all (one bad
// reading must not be smeared across the gap, matching heartbeat_delay_ms);
// every delta-based series divides by the member's OWN SampledAt gap, never
// the directory's tick clock (finding 4) — see resourceSeries, which owns
// that rule for all of them.
func (s *Sampler) sampleResources(samples []Sample, groupID, instanceID string, res *resources.Resources, at time.Time, next *tickState) []Sample {
	if res == nil || at.Sub(res.SampledAt) >= resourceStaleIntervals*s.interval() {
		return samples
	}

	prev, havePrev := s.prevResourceRates[instanceID]
	series := newResourceSeries(at, groupID, instanceID, res.SampledAt, prev, havePrev)

	samples, next.rates[instanceID] = series.sample(samples, res)
	return samples
}

// interval answers the sampler's own tick cadence, defaulted — Run's
// ticker and the resources staleness rule must agree on one number.
func (s *Sampler) interval() time.Duration {
	if s.Interval <= 0 {
		return defaultInterval
	}

	return s.Interval
}
