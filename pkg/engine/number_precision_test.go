package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
	"github.com/quantumwake/statefs/pkg/wal"
)

// precisionJSON is one record of every number shape the engine must keep,
// as the member's append route receives it.
const precisionJSON = `{"id":1234567890123456789,"big":9007199254740993,"neg":-9007199254740993,` +
	`"max":9223372036854775807,"min":-9223372036854775808,"small":42,"zero":0,` +
	`"dec":1.5,"exp":1e3,"frac":-2.5e-7,"vec":[0.5,1,2],` +
	`"nested":{"id":1234567890123456789}}`

// precisionInts are the fields that must read back as these exact int64s.
var precisionInts = map[string]int64{
	"id":    1234567890123456789,
	"big":   9007199254740993,
	"neg":   -9007199254740993,
	"max":   math.MaxInt64,
	"min":   math.MinInt64,
	"small": 42,
	"zero":  0,
}

// precisionFloats are the fields that must read back as these float64s.
var precisionFloats = map[string]float64{"dec": 1.5, "exp": 1000, "frac": -2.5e-7}

// decodePrecision decodes precisionJSON the way the append route does.
func decodePrecision(t *testing.T) types.Record {
	t.Helper()

	record, err := types.DecodeRecord([]byte(precisionJSON))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	return record
}

// assertPrecise checks one read-back record: every integer an exact int64,
// every decimal its float64, and the nested integer's digits kept.
func assertPrecise(t *testing.T, stage string, rec types.Record) {
	t.Helper()

	for field, want := range precisionInts {
		got, ok := rec[field].(int64)
		if !ok || got != want {
			t.Errorf("%s: %s = %v (%T), want int64 %d", stage, field, rec[field], rec[field], want)
		}
	}

	for field, want := range precisionFloats {
		got, ok := rec[field].(float64)
		if !ok || got != want {
			t.Errorf("%s: %s = %v (%T), want float64 %v", stage, field, rec[field], rec[field], want)
		}
	}

	nested, err := json.Marshal(rec["nested"])
	if s, ok := rec["nested"].(string); ok {
		nested, err = []byte(s), nil
	}

	if err != nil || string(nested) != `{"id":1234567890123456789}` {
		t.Errorf("%s: nested = %s (%v), want its integer exact", stage, nested, err)
	}
}

// The WAL leg of the defect report: a record decoded by the append route's
// decoder is appended, the process crashes before a seal, the WAL is
// replayed on restart, the replayed memtable seals to parquet, and every
// stage reads the integers back exactly. A point index and a range over
// the integer column find the row at each stage.
func TestBigIntegersSurviveWALReplayAndSeal(t *testing.T) {
	cfg := walConfig(t.TempDir())
	e := openEngine(t, cfg)
	ctx := context.Background()
	definitions := []index.Definition{
		{Name: "by_id", Type: "btree", Column: "id"},
		{Name: "by_vec", Type: "vector", Column: "vec", Dimensions: 3, Metric: index.MetricL2, Model: "m"},
	}
	if err := e.SetIndexes(ctx, "ns", definitions); err != nil {
		t.Fatal(err)
	}

	if _, err := e.Append(ctx, "ns", []types.Record{decodePrecision(t)}); err != nil {
		t.Fatalf("append: %v", err)
	}

	assertPrecise(t, "memtable", readAll(t, e, "ns", 1)[0])
	e.closeIndexes("ns") // the index store's lock; the WAL is left unsealed
	crash(e)

	e2 := openEngine(t, cfg)
	defer e2.Close()
	if sealed, _ := e2.SealedBlocks(ctx, "ns"); len(sealed) != 0 {
		t.Fatalf("%d sealed blocks before the seal: the row must come from the WAL replay", len(sealed))
	}

	assertPrecise(t, "WAL replay", readAll(t, e2, "ns", 1)[0])
	assertIndexed(t, e2, "after replay")

	if err := e2.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	blocks, err := e2.SealedBlocks(ctx, "ns")
	if err != nil || len(blocks) != 1 {
		t.Fatalf("sealed blocks = %d (%v), want 1", len(blocks), err)
	}

	assertPrecise(t, "parquet", readAll(t, e2, "ns", 1)[0])
	assertIndexed(t, e2, "after seal")

	rows, err := e2.Rows(ctx, "ns", []int64{0})
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows: %v (%v)", rows, err)
	}

	assertPrecise(t, "rows by position", rows[0].Record)
}

// assertIndexed finds row 0 through the integer index, by lookup and by a
// range bounded on both sides by the exact value.
func assertIndexed(t *testing.T, e *Engine, stage string) {
	t.Helper()

	ctx := context.Background()
	found, release, err := e.IndexOf(ctx, "ns", "by_id")
	if err != nil {
		t.Fatalf("%s: index: %v", stage, err)
	}
	defer release()

	positions, err := found.(index.PointIndex).Lookup(ctx, int64(1234567890123456789))
	if err != nil || !slices.Equal(positions, []int64{0}) {
		t.Errorf("%s: lookup = %v (%v), want [0]", stage, positions, err)
	}

	bound := float64(1234567890123456789)
	positions, err = found.(index.RangeIndex).Range(ctx, bound, bound)
	if err != nil || !slices.Equal(positions, []int64{0}) {
		t.Errorf("%s: range = %v (%v), want [0]", stage, positions, err)
	}
}

// An old row (stored as a float64, the way every JSON number was before
// the fix) and a new row (an int64) with the same small value share one
// index key, so an index built over both needs no rebuild. Two integers
// beyond 2^53 that round to one float64 share a key too: the lookup
// answers both, and misses neither (the documented limit in
// pkg/index/encoding.go).
func TestIndexKeysStayCompatibleAcrossOldAndNewRows(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	ctx := context.Background()
	if err := e.SetIndexes(ctx, "ns", []index.Definition{{Name: "by_id", Type: "btree", Column: "id"}}); err != nil {
		t.Fatal(err)
	}

	rows := []types.Record{
		{"id": float64(42)},               // 0: old row
		{"id": int64(42)},                 // 1: new row
		{"id": int64(9007199254740992)},   // 2
		{"id": int64(9007199254740993)},   // 3: rounds to the key of 2
		{"id": int64(9007199254740994)},   // 4
		{"id": float64(9007199254740992)}, // 5: old row, rounded at write
	}
	if _, err := e.Append(ctx, "ns", rows); err != nil {
		t.Fatal(err)
	}

	found, release, err := e.IndexOf(ctx, "ns", "by_id")
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	point := found.(index.PointIndex)
	for _, tc := range []struct {
		key  any
		want []int64
	}{
		{int64(42), []int64{0, 1}},
		{float64(42), []int64{0, 1}},
		{int64(9007199254740993), []int64{2, 3, 5}},
		{int64(9007199254740994), []int64{4}},
	} {
		got, err := point.Lookup(ctx, tc.key)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("lookup %v = %v (%v), want %v", tc.key, got, err, tc.want)
		}
	}

	ranger := found.(index.RangeIndex)
	above, err := ranger.Range(ctx, int64(9007199254740994), nil)
	if err != nil || !slices.Equal(above, []int64{4}) {
		t.Errorf("range from 2^53+2 = %v (%v), want [4]", above, err)
	}

	below, err := ranger.Range(ctx, nil, int64(9007199254740992))
	if err != nil || !slices.Equal(below, []int64{0, 1, 2, 3, 5}) {
		t.Errorf("range up to 2^53 = %v (%v), want [0 1 2 3 5]: 2^53+1 shares the key of 2^53", below, err)
	}
}

// An embedder that decodes with UseNumber hands the engine json.Number
// values: the engine turns them into int64/float64 at its ingress, so the
// WAL and parquet store numbers, not strings. A number with no exact home
// is refused, and so is a uint64 above the int64 range, which the WAL
// codec would otherwise wrap to a negative int64.
func TestEngineIngressNormalizesNumbers(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	ctx := context.Background()

	rec := types.Record{"n": json.Number("9007199254740993"), "f": json.Number("2.5"), "u": uint64(7)}
	if _, err := e.Append(ctx, "ns", []types.Record{rec}); err != nil {
		t.Fatal(err)
	}

	if err := e.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	got := readAll(t, e, "ns", 1)[0]
	if got["n"] != int64(9007199254740993) || got["f"] != 2.5 || got["u"] != int64(7) {
		t.Fatalf("read back %#v, want n int64 exact, f float64, u int64", got)
	}

	for _, bad := range []types.Record{
		{"n": json.Number("9223372036854775809")},
		{"n": json.Number("1e400")},
		{"n": uint64(math.MaxInt64) + 1},
	} {
		if _, err := e.Append(ctx, "ns", []types.Record{bad}); !errors.Is(err, types.ErrNumberOutOfRange) {
			t.Errorf("append %v: err = %v, want ErrNumberOutOfRange", bad, err)
		}
	}
}

// Compaction merges a block sealed before the fix (the column as float64)
// with one sealed after (int64). Whole old values: the merged column is
// int64 and the new integers stay exact. An old fraction: the merged column
// is float64, and the new integer beyond 2^53 rounds (counted).
func TestCompactionResolvesOldFloatAndNewIntColumns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		old     any
		wantOld any
		wantNew any
	}{
		{"old safe whole number", float64(5), int64(5), int64(9007199254740993)},
		// The old row was rounded at write time to 1.2345678901234568e18;
		// the merged column is int64 (numbers stay numbers), and the old
		// row keeps its numeric value, printed as an int64.
		{"old big whole number", float64(1234567890123456789), int64(1234567890123456768), int64(9007199254740993)},
		// A fraction beside an integer with no exact float64: the merged
		// column is float64 and that integer rounds, the one value change
		// the rule allows (counted in mixed_columns).
		{"old fraction", 2.5, 2.5, float64(9007199254740992)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := walConfig(t.TempDir())
			cfg.Compaction.MinBlocksToCompact = 2
			e := openEngine(t, cfg)
			defer e.Close()
			ctx := context.Background()

			if _, err := e.Append(ctx, "ns", []types.Record{{"v": tc.old}}); err != nil {
				t.Fatal(err)
			}

			if err := e.forceRotate(ctx, "ns"); err != nil {
				t.Fatal(err)
			}

			newRow, err := types.DecodeRecord([]byte(`{"v":9007199254740993}`))
			if err != nil {
				t.Fatal(err)
			}

			if _, err := e.Append(ctx, "ns", []types.Record{newRow}); err != nil {
				t.Fatal(err)
			}

			if err := e.forceRotate(ctx, "ns"); err != nil {
				t.Fatal(err)
			}

			if err := e.Compact(ctx, "ns"); err != nil {
				t.Fatal(err)
			}

			if blocks, _ := e.SealedBlocks(ctx, "ns"); len(blocks) != 1 {
				t.Fatalf("blocks after compaction = %d, want 1", len(blocks))
			}

			rows := readAll(t, e, "ns", 2)
			if rows[0]["v"] != tc.wantOld || rows[1]["v"] != tc.wantNew {
				t.Fatalf("after compaction = %v (%T), %v (%T); want %v (%T), %v (%T)",
					rows[0]["v"], rows[0]["v"], rows[1]["v"], rows[1]["v"], tc.wantOld, tc.wantOld, tc.wantNew, tc.wantNew)
			}

			// Only the rounding merge is counted.
			_, rounds := tc.wantNew.(float64)
			if counted := e.CompactionStats().MixedColumns; (counted == 1) != rounds {
				t.Fatalf("mixed_columns = %d after the merge, want 1 only when it rounds", counted)
			}
		})
	}
}

// A stored profile's sample rows keep their integers exact when the
// profile is read back (compaction stores it as JSON in the manifest).
func TestStoredProfileKeepsSampleIntegersExact(t *testing.T) {
	profile, err := decodeProfile(`{"namespace":"ns","columns":[{"name":"id","type":"int64","min":1}],` +
		`"sample_rows":[{"id":1234567890123456789,"f":2.5,"o":{"n":9007199254740993}}],"total_rows":1}`)
	if err != nil {
		t.Fatal(err)
	}

	row := profile.SampleRows[0]
	if row["id"] != int64(1234567890123456789) || row["f"] != 2.5 || profile.Columns[0].Min != 1 {
		t.Fatalf("profile = %+v, want the sample's id exact", profile)
	}

	nested, _ := json.Marshal(row["o"])
	if string(nested) != `{"n":9007199254740993}` {
		t.Fatalf("nested sample = %s, want its digits", nested)
	}
}

// The replica leg: the feed ships each record as its WAL payload
// (replication/server.go wal.EncodeRecord, client.go wal.DecodeRecord) and
// the replica applies it with AppendAt. The integers arrive exact, in the
// replica's memtable and after its seal.
func TestBigIntegersSurviveTheReplicaFeed(t *testing.T) {
	primary := openEngine(t, walConfig(t.TempDir()))
	defer primary.Close()
	replica := openEngine(t, walConfig(t.TempDir()))
	defer replica.Close()
	ctx := context.Background()

	primary.SetReplicationFloor("ns", 0)
	if _, err := primary.Append(ctx, "ns", []types.Record{decodePrecision(t)}); err != nil {
		t.Fatal(err)
	}

	cursor := primary.OpenReplicaCursor("ns", 0)
	shipped, err := cursor.Next(10)
	if err != nil || len(shipped) != 1 {
		t.Fatalf("cursor: %d records (%v)", len(shipped), err)
	}

	wire := make([]types.Record, len(shipped))
	for i, rec := range shipped {
		if wire[i], err = wal.DecodeRecord(wal.EncodeRecord(rec)); err != nil {
			t.Fatal(err)
		}
	}

	if _, err := replica.AppendAt(ctx, "ns", wire, 0); err != nil {
		t.Fatal(err)
	}

	assertPrecise(t, "replica memtable", readAll(t, replica, "ns", 1)[0])
	if err := replica.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	assertPrecise(t, "replica parquet", readAll(t, replica, "ns", 1)[0])
}

// oldRoute decodes body the way the append route decodes it before step 2
// (json.Unmarshal: every number a float64), and newRoute the way it does
// from step 2 (types.DecodeRecord).
func oldRoute(t *testing.T, body string) types.Record {
	t.Helper()

	var record types.Record
	if err := json.Unmarshal([]byte(body), &record); err != nil {
		t.Fatal(err)
	}

	return record
}

func newRoute(t *testing.T, body string) types.Record {
	t.Helper()

	record, err := types.DecodeRecord([]byte(body))
	if err != nil {
		t.Fatal(err)
	}

	return record
}

// sameNumber reports whether got is want as a number: an exact int64, or
// a float64 of the same value.
func sameNumber(got, want any) bool {
	switch w := want.(type) {
	case int64:
		g, ok := got.(int64)
		return ok && g == w
	case float64:
		switch g := got.(type) {
		case float64:
			return g == w
		case int64:
			return float64(g) == w && int64(w) == g
		}
	}

	return got == want
}

// P1, at the seal and at compaction: a string or a bool in a number column
// is kept, never stored as 0: a string column holds each other value as its
// JSON text, and a number beside a bool is a JSON column. The rows come through the pre-step-2 route
// (every number a float64), which is how they reach the engine at main.
func TestMixedKindsKeepEveryValueAtSealAndCompaction(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.Compaction.MinBlocksToCompact = 2
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	segments := [][]string{
		{`{"p":10}`, `{"p":"x"}`, `{"p":true}`, `{"q":"007"}`},
		{`{"p":2.5}`, `{"q":7}`, `{"r":true}`},
		{`{"r":7}`},
	}
	// Any string makes a string column, each other value its JSON text; a
	// number beside a bool is a JSON column. Nothing is 0.
	sealed := []any{"10", "x", "true", "007", 2.5, float64(7), true, float64(7)}
	compacted := []any{"10", "x", "true", "007", "2.5", "7", true, float64(7)}
	field := []string{"p", "p", "p", "q", "p", "q", "r", "r"}

	for _, segment := range segments {
		records := make([]types.Record, len(segment))
		for i, body := range segment {
			records[i] = oldRoute(t, body)
		}

		if _, err := e.Append(ctx, "ns", records); err != nil {
			t.Fatal(err)
		}

		if err := e.forceRotate(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
	}

	check := func(stage string, want []any) {
		t.Helper()
		rows := readAll(t, e, "ns", len(want))
		for i, w := range want {
			if !sameNumber(rows[i][field[i]], w) {
				t.Errorf("%s: row %d %s = %v (%T), want %v (%T)", stage, i, field[i], rows[i][field[i]], rows[i][field[i]], w, w)
			}
		}
	}

	check("sealed", sealed)
	if err := e.Compact(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	if blocks, _ := e.SealedBlocks(ctx, "ns"); len(blocks) != 1 {
		t.Fatalf("blocks after compaction = %d, want 1", len(blocks))
	}

	check("compacted", compacted)
	if e.Metrics().MixedColumns == 0 || e.CompactionStats().MixedColumns == 0 {
		t.Errorf("mixed columns not counted: seal %d, compaction %d", e.Metrics().MixedColumns, e.CompactionStats().MixedColumns)
	}
}

// The rollout, step 1 (the tolerant writer, the route unchanged) before
// step 2 (the route keeps integers). A step-1 member receives the rows a
// step-2 primary wrote (int64 values, through the replica feed's WAL
// payload) beside the rows its own route wrote (float64 values), in one
// segment and across blocks, and seals and compacts them with every value
// kept: the price column of 10 and 10.5 (float64), and the id column of
// integers beyond 2^53 beside the old route's whole float64 7 (int64). A
// v0.7.4 member truncated 10.5 to 10 and rounded the ids (the reason for
// step 1).
func TestStepOneMemberStoresStepTwoRows(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.Compaction.MinBlocksToCompact = 2
	replica := openEngine(t, cfg)
	defer replica.Close()
	ctx := context.Background()

	fromStepTwo := []types.Record{newRoute(t, `{"price":10,"id":1152921504606846977}`), newRoute(t, `{"price":11,"id":9007199254740993}`)}
	fromStepOne := []types.Record{oldRoute(t, `{"price":10.5,"id":7}`)}
	want := []map[string]any{
		{"price": float64(10), "id": int64(1152921504606846977)},
		{"price": float64(11), "id": int64(9007199254740993)},
		{"price": 10.5, "id": int64(7)},
		{"price": float64(12), "id": int64(1152921504606846979)},
	}

	wire := func(records []types.Record) []types.Record {
		out := make([]types.Record, len(records))
		for i, rec := range records {
			decoded, err := wal.DecodeRecord(wal.EncodeRecord(rec))
			if err != nil {
				t.Fatal(err)
			}
			out[i] = decoded
		}
		return out
	}

	if _, err := replica.AppendAt(ctx, "ns", wire(fromStepTwo), 0); err != nil {
		t.Fatal(err)
	}

	if _, err := replica.AppendAt(ctx, "ns", wire(fromStepOne), 2); err != nil {
		t.Fatal(err)
	}

	if err := replica.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	if _, err := replica.AppendAt(ctx, "ns", wire([]types.Record{newRoute(t, `{"price":12,"id":1152921504606846979}`)}), 3); err != nil {
		t.Fatal(err)
	}

	if err := replica.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	check := func(stage string) {
		t.Helper()
		for i, row := range readAll(t, replica, "ns", len(want)) {
			for field, w := range want[i] {
				if !sameNumber(row[field], w) {
					t.Errorf("%s: row %d %s = %v (%T), want %v", stage, i, field, row[field], row[field], w)
				}
			}
		}
	}

	check("sealed")
	if err := replica.Compact(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	check("compacted")
}

// Rolling back from step 2 to step 1 is safe: step 2 changes only the
// append route, so a step-1 binary opens the same WAL with the same engine
// code. The step-2 rows are still unsealed in the WAL at the rollback; the
// step-1 member replays them, takes its own route's rows beside them, and
// seals and compacts with every value kept.
func TestRollbackFromStepTwoToStepOneKeepsTheWAL(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.Compaction.MinBlocksToCompact = 2
	stepTwo := openEngine(t, cfg)
	ctx := context.Background()
	if _, err := stepTwo.Append(ctx, "ns", []types.Record{newRoute(t, `{"n":1152921504606846977,"p":3}`)}); err != nil {
		t.Fatal(err)
	}

	stepTwo.closeIndexes("ns")
	crash(stepTwo) // the rollback: the WAL holds the step-2 row, unsealed

	stepOne := openEngine(t, cfg)
	defer stepOne.Close()
	if _, err := stepOne.Append(ctx, "ns", []types.Record{oldRoute(t, `{"n":5,"p":3.25}`)}); err != nil {
		t.Fatal(err)
	}

	if err := stepOne.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	if _, err := stepOne.Append(ctx, "ns", []types.Record{oldRoute(t, `{"n":7,"p":4}`)}); err != nil {
		t.Fatal(err)
	}

	if err := stepOne.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	if err := stepOne.Compact(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	rows := readAll(t, stepOne, "ns", 3)
	for i, w := range []map[string]any{
		{"n": int64(1152921504606846977), "p": float64(3)},
		{"n": int64(5), "p": 3.25},
		{"n": float64(7), "p": float64(4)},
	} {
		for field, value := range w {
			if !sameNumber(rows[i][field], value) {
				t.Errorf("row %d %s = %v (%T), want %v", i, field, rows[i][field], rows[i][field], value)
			}
		}
	}
}

// B1 in the stored profile: compaction stores the profile with
// json.Marshal, which writes the float64 1e19 as 10000000000000000000.
// Reading the profile back answers that float64 and never fails.
func TestProfileAfterCompactionReadsHugeWholeFloats(t *testing.T) {
	cfg := walConfig(t.TempDir())
	cfg.Compaction.MinBlocksToCompact = 2
	e := openEngine(t, cfg)
	defer e.Close()
	ctx := context.Background()

	for _, rec := range []types.Record{{"x": 1e19, "h": 18446744073709551615.0}, {"x": 2e19, "h": 1.0}} {
		if _, err := e.Append(ctx, "ns", []types.Record{rec}); err != nil {
			t.Fatal(err)
		}

		if err := e.forceRotate(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
	}

	if err := e.Compact(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	profile, err := e.Profile(ctx, "ns")
	if err != nil {
		t.Fatalf("profile after compaction: %v", err)
	}

	if len(profile.SampleRows) != 2 || profile.SampleRows[0]["x"] != 1e19 {
		t.Fatalf("profile sample = %v, want x = 1e19 as a float64", profile.SampleRows)
	}
}

// The one value change the rule allows is counted at the seal: a fraction
// beside an integer with no exact float64 makes a float64 column that
// rounds that integer.
func TestSealCountsARoundingColumn(t *testing.T) {
	e := openEngine(t, walConfig(t.TempDir()))
	defer e.Close()
	ctx := context.Background()
	if _, err := e.Append(ctx, "ns", []types.Record{{"v": 0.5}, {"v": int64(1<<60 + 1)}, {"w": int64(1<<60 + 1)}}); err != nil {
		t.Fatal(err)
	}

	if err := e.forceRotate(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	if got := e.Metrics().MixedColumns; got != 1 {
		t.Fatalf("MixedColumns = %d, want 1 (v rounds; w is a plain int64 column)", got)
	}

	rows := readAll(t, e, "ns", 3)
	if rows[1]["v"] != float64(1<<60) || rows[2]["w"] != int64(1<<60+1) {
		t.Fatalf("rows = %v, want v rounded to 2^60 and w exact", rows)
	}
}

// Q-N5: a mixed column is logged once per process, though each seal of
// such a block counts it.
func TestSealLogsAMixedColumnOnce(t *testing.T) {
	var logged bytes.Buffer
	e, err := NewEngine(walConfig(t.TempDir()), slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, err := e.Append(ctx, "ns", []types.Record{{"v": "x"}, {"v": int64(i)}}); err != nil {
			t.Fatal(err)
		}

		if err := e.forceRotate(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
	}

	if got := strings.Count(logged.String(), "a column holds values of different kinds"); got != 1 {
		t.Fatalf("logged %d times, want once", got)
	}

	if e.Metrics().MixedColumns != 3 {
		t.Fatalf("MixedColumns = %d, want 3 (each seal counts)", e.Metrics().MixedColumns)
	}
}

// W15: two mixed columns of one namespace are each logged once (the log
// key holds the column).
func TestSealLogsEachMixedColumnOnce(t *testing.T) {
	var logged bytes.Buffer
	e, err := NewEngine(walConfig(t.TempDir()), slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := e.Append(ctx, "ns", []types.Record{{"a": "x", "b": "y"}, {"a": int64(i), "b": true}}); err != nil {
			t.Fatal(err)
		}

		if err := e.forceRotate(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
	}

	text := logged.String()
	if strings.Count(text, "seal: a column holds values of different kinds") != 2 ||
		!strings.Contains(text, "column=a") || !strings.Contains(text, "column=b") {
		t.Fatalf("log = %q, want one line for a and one for b", text)
	}
}

// W17, W18: compaction logs a column it makes mixed once per process,
// though every such merge counts it; a namespace deleted and made again
// under the same name logs again (its keys are dropped with it).
func TestCompactionLogsAMixedColumnOnce(t *testing.T) {
	var logged bytes.Buffer
	cfg := walConfig(t.TempDir())
	cfg.Compaction.MinBlocksToCompact = 2
	e, err := NewEngine(cfg, slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	ctx := context.Background()

	// Each merge joins a string block and a number block: a string column
	// that takes a number block (no source held it mixed).
	merge := func(n int64) {
		t.Helper()
		for _, rec := range []types.Record{{"v": "x"}, {"v": n}} {
			if _, err := e.Append(ctx, "ns", []types.Record{rec}); err != nil {
				t.Fatal(err)
			}

			if err := e.forceRotate(ctx, "ns"); err != nil {
				t.Fatal(err)
			}
		}

		if err := e.Compact(ctx, "ns"); err != nil {
			t.Fatal(err)
		}
	}

	merge(1)
	merge(2) // merges the first merged block, a string block and a number block
	lines := func() int {
		return strings.Count(logged.String(), "compaction: a column holds values of different kinds")
	}

	if lines() != 1 {
		t.Fatalf("logged %d times after two merges, want once:\n%s", lines(), logged.String())
	}

	if counted := e.CompactionStats().MixedColumns; counted < 2 {
		t.Fatalf("mixed_columns = %d, want each merge counted", counted)
	}

	if err := e.DeleteNamespace(ctx, "ns"); err != nil {
		t.Fatal(err)
	}

	merge(3)
	if lines() != 2 {
		t.Fatalf("logged %d times after the namespace was made again, want 2", lines())
	}
}
