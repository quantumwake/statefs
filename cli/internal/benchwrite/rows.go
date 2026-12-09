package benchwrite

import (
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"sync/atomic"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// RowMaker builds rows shaped like an application's events: mixed scalar
// types, a list, a nested object, and a text payload that pads each row's
// JSON to about RowBytes. The payload is random text from a fixed pool, so
// it does not compress to nothing. Safe for concurrent use.
type RowMaker struct {
	RowBytes int    // target JSON size of one row; rows are never smaller than their fixed fields
	RunID    string // stamped on every row, so a run's rows can be found later

	seq  atomic.Int64
	pool []string // padding text, len(pool[i]) >= RowBytes
}

// NewRowMaker builds a RowMaker for rows of about rowBytes each.
func NewRowMaker(runID string, rowBytes int) *RowMaker {
	m := &RowMaker{RowBytes: rowBytes, RunID: runID}
	const variants = 32
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789 "
	r := rand.New(rand.NewPCG(1, 2)) // fixed seed: the same padding on every run
	for range variants {
		b := make([]byte, max(rowBytes, 1))
		for i := range b {
			b[i] = alphabet[r.IntN(len(alphabet))]
		}

		m.pool = append(m.pool, string(b))
	}

	return m
}

var (
	benchEvents  = []string{"login", "view", "click", "purchase", "refund", "logout", "error"}
	benchRegions = []string{"us-east", "us-west", "eu-central", "ap-south"}
	benchDevices = []string{"ios", "android", "web", "cli"}
	benchTags    = []string{"beta", "vip", "trial", "internal", "ab-test", "mobile", "retry"}
)

// Batch answers n fresh rows.
func (m *RowMaker) Batch(n int) []types.Record {
	rows := make([]types.Record, n)
	for i := range rows {
		rows[i] = m.Row()
	}

	return rows
}

// Row answers one row.
func (m *RowMaker) Row() types.Record {
	seq := m.seq.Add(1)
	rec := types.Record{
		"run":     m.RunID,
		"seq":     seq,
		"ts":      time.Now().UnixMilli(),
		"event":   benchEvents[rand.IntN(len(benchEvents))],
		"region":  benchRegions[rand.IntN(len(benchRegions))],
		"user_id": fmt.Sprintf("user-%05d", rand.IntN(50000)),
		"success": rand.IntN(10) > 0,
		"amount":  math.Round(rand.Float64()*50000) / 100,
		"tags":    []string{benchTags[rand.IntN(len(benchTags))], benchTags[rand.IntN(len(benchTags))]},
		"meta": map[string]any{
			"device":  benchDevices[rand.IntN(len(benchDevices))],
			"os_ver":  fmt.Sprintf("%d.%d", 10+rand.IntN(8), rand.IntN(10)),
			"session": rand.Int64N(1 << 40),
		},
	}

	m.pad(rec, seq)
	return rec
}

// payloadOverhead is the JSON a "payload" field adds besides its text:
// `,"payload":""`.
const payloadOverhead = len(`,"payload":""`)

// pad adds the payload that brings the row's JSON to about RowBytes.
func (m *RowMaker) pad(rec types.Record, seq int64) {
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}

	n := m.RowBytes - len(b) - payloadOverhead
	if n <= 0 || len(m.pool) == 0 {
		return
	}

	rec["payload"] = m.pool[seq%int64(len(m.pool))][:n]
}
