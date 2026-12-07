package replication

import (
	"context"
	"sort"
	"time"

	"github.com/quantumwake/statefs/pkg/engine"
)

// Zone is the gate's current posture for a namespace.
type Zone int

const (
	// ZoneOpen: pressure below every slowdown threshold — admit immediately.
	ZoneOpen Zone = iota

	// ZoneSlowdown: between slowdown and stop — admit after an injected
	// delay that scales with the overshoot (clients feel latency, not
	// rejection, and the pressure signal propagates upstream).
	ZoneSlowdown

	// ZoneStop: at/over a stop threshold — hold admissions until pressure
	// drops (the write stall; bounded only by the caller's context).
	ZoneStop
)

func (z Zone) String() string {
	switch z {
	case ZoneSlowdown:
		return "SLOWDOWN"
	case ZoneStop:
		return "STOP"
	default:
		return "OPEN"
	}
}

// GateConfig sets the primary's admission thresholds. Two independent
// pressure signals, each with a slowdown/stop pair (zero disables that pair):
//
//   - Replica delay (rows): how far behind the Quorum-th most caught-up
//     replica is. This is the failover-RPO guarantee. Row-count thresholds
//     for now — time-based thresholds arrive when entries carry timestamps.
//   - WAL resident bytes: the engine's unsealed memtable footprint — the
//     memory-pressure bound that dominates when WALSync is off/interval.
//
// The worst zone across signals wins (RocksDB-style slowdown/stop triggers).
type GateConfig struct {
	// Quorum: how many replicas must be within the lag thresholds
	// (the M in "at least M replicas within N rows"). Default 1.
	Quorum int

	// SlowdownRows/StopRows: replica-delay thresholds. Zero disables.
	SlowdownRows int64
	StopRows     int64

	// SlowdownResident/StopResident: engine resident-bytes thresholds
	// (memory pressure). Zero disables.
	SlowdownResident int64
	StopResident     int64

	// MaxDelay is the injected delay at the TOP of the slowdown zone; the
	// delay scales linearly from 0 at the slowdown threshold up to this at
	// the stop threshold. Default 50ms.
	MaxDelay time.Duration

	// Poll is the stop-zone recheck interval. Default 5ms.
	Poll time.Duration
}

func (c GateConfig) withDefaults() GateConfig {
	// Fill each unset knob with its default.
	if c.Quorum < 1 {
		c.Quorum = 1
	}

	if c.MaxDelay <= 0 {
		c.MaxDelay = 50 * time.Millisecond
	}

	if c.Poll <= 0 {
		c.Poll = 5 * time.Millisecond
	}

	return c
}

// GateState is one observation of the gate, for dashboards and endpoints.
type GateState struct {
	Zone     Zone
	LagRows  int64 // delay of the Quorum-th best replica, in rows
	Resident int64 // engine resident (unsealed memtable) bytes
}

// Gate is the primary's write-admission valve: the host calls Admit before
// (or around) each client append. It converts sustained overload into
// upstream backpressure — first as scaled latency, then as a stall — instead
// of letting replica delay and memtable pressure grow without bound.
//
// The signals are things the primary already owns: the feed server's Board
// (believed replica marks) and the engine's own WALMetrics. The gate holds
// no state of record and can be reconfigured by rebuilding it.
type Gate struct {
	feed   *FeedServer
	engine *engine.Engine
	cfg    GateConfig
}

// NewGate wires a gate to the primary's feed server + engine.
func NewGate(feed *FeedServer, engine *engine.Engine, cfg GateConfig) *Gate {
	return &Gate{feed: feed, engine: engine, cfg: cfg.withDefaults()}
}

// Admit applies the gate for one append: returns immediately in OPEN, sleeps
// the scaled delay in SLOWDOWN, and blocks until pressure drops in STOP.
// Returns the caller's context error if it ends while stalled.
func (g *Gate) Admit(ctx context.Context, namespace string) error {
	for {
		st := g.State(ctx, namespace)

		// Open: no pressure, no cost.
		if st.Zone == ZoneOpen {
			return nil
		}

		// Slowdown: pay the scaled delay once, then admit.
		if st.Zone == ZoneSlowdown {
			delay := time.Duration(g.pressure(st) * float64(g.cfg.MaxDelay))

			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
				return nil
			}
		}

		// Stop: hold and re-measure until the zone clears.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(g.cfg.Poll):
		}
	}
}

// State measures both pressure signals and reports the worst zone.
func (g *Gate) State(ctx context.Context, namespace string) GateState {
	st := GateState{LagRows: g.quorumLag(ctx, namespace), Resident: g.engine.Metrics().ResidentBytes}
	st.Zone = maxZone(
		zoneOf(st.LagRows, g.cfg.SlowdownRows, g.cfg.StopRows),
		zoneOf(st.Resident, g.cfg.SlowdownResident, g.cfg.StopResident),
	)

	return st
}

// pressure returns how deep into the slowdown zone the worst signal is, as a
// 0..1 fraction (0 at the slowdown threshold, 1 at the stop threshold).
func (g *Gate) pressure(st GateState) float64 {
	return max(
		fracOf(st.LagRows, g.cfg.SlowdownRows, g.cfg.StopRows),
		fracOf(st.Resident, g.cfg.SlowdownResident, g.cfg.StopResident),
	)
}

// quorumLag is the delay (rows) of the Quorum-th most caught-up replica.
// With fewer members reporting than the quorum, the gate stays disengaged
// (returns 0): a primary with no replicas yet must not stall its writers —
// the gate constrains a working fleet, it does not require one.
func (g *Gate) quorumLag(ctx context.Context, namespace string) int64 {
	board := g.feed.board(namespace)
	members := board.Members()
	if len(members) < g.cfg.Quorum {
		return 0
	}

	head, err := g.engine.Head(ctx, namespace)
	if err != nil {
		return 0
	}

	marks := make([]int64, 0, len(members))
	for _, m := range members {
		mark, _ := board.Mark(m)
		marks = append(marks, mark)
	}

	sort.Slice(marks, func(i, j int) bool { return marks[i] > marks[j] })

	return max(head-marks[g.cfg.Quorum-1], 0)
}

// zoneOf places one signal against its slowdown/stop pair (0 pair = disabled).
func zoneOf(v, slowdown, stop int64) Zone {
	if stop > 0 && v >= stop {
		return ZoneStop
	}

	if slowdown > 0 && v >= slowdown {
		return ZoneSlowdown
	}

	return ZoneOpen
}

// fracOf is the 0..1 depth of v inside [slowdown, stop].
func fracOf(v, slowdown, stop int64) float64 {
	if slowdown <= 0 || stop <= slowdown || v <= slowdown {
		return 0
	}

	return min(float64(v-slowdown)/float64(stop-slowdown), 1)
}

// maxZone returns the more severe of two zones.
func maxZone(a, b Zone) Zone {
	if b > a {
		return b
	}

	return a
}
