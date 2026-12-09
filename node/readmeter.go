// readmeter.go — read-rate visibility. Members already report an
// ingest rate off written_total (node/loops.go's buildHeartbeat,
// cluster/pkg/telemetry's sampleIngest); ReadMeter is the read-side mirror
// of that same counter, wired into the member's own client HTTP routes.
package node

import "sync/atomic"

// ReadMeter counts the client HTTP reads this member has served since
// process start: requests answered and rows actually returned. Only the
// client-facing read routes (state_routes.go's readHandler, index_routes.go's
// rowsHandler/postingsHandler/rangeHandler) call Record — an INTERNAL engine
// read (an index scan feeding a write, replication catch-up) never does, so
// this counts what a caller asked for, not what the engine did to answer it.
//
// A nil *ReadMeter is a member that is not counting reads at all: Record is
// then a no-op and Totals answers (0, 0), which is Config.Reads' own zero
// value — wiring this in is opt-in, and forgetting to costs nothing but the
// visibility.
type ReadMeter struct {
	requests atomic.Int64
	rows     atomic.Int64
}

// Record counts one SUCCESSFUL client read: one request, plus the rows it
// actually returned. A limit=0 head probe still counts as one request, with
// zero rows — it reached the engine and got an honest answer, just not any
// rows. A refused or errored read must never reach this call; the caller
// decides success before recording, never Record itself.
func (m *ReadMeter) Record(rows int) {
	if m == nil {
		return
	}

	m.requests.Add(1)
	m.rows.Add(int64(rows))
}

// Totals answers the running counts, cumulative for this process's life —
// a member restart resets both to zero (buildHeartbeat.go's own doc comment,
// and cluster/pkg/telemetry's sampler, explain why that is fine: a reset
// reads as a dip the sampler's restart clamp already knows how to ignore,
// exactly like written_total's own ingest rate).
func (m *ReadMeter) Totals() (requests, rows int64) {
	if m == nil {
		return 0, 0
	}

	return m.requests.Load(), m.rows.Load()
}
