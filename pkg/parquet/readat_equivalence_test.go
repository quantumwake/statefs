package parquet

// readat_equivalence_test.go — ReadBlockAt over an *os.File must answer
// EXACTLY what ReadBlock over the same file's bytes answers, for every
// offset and limit, and the records it answers must OWN their bytes.
//
// Both properties are load-bearing for the 2026-09-18 incident fix
// (RFC-0022 D-M6), which swapped every sealed-block read from the byte
// path to the file path:
//
//   - Equivalence, because nothing else in the engine re-checks it: a
//     divergence at a row-group boundary, on a null, or on a vector column
//     would be silent data corruption on the read path, not an error.
//   - Ownership, because pkg/engine/read.go closes the file the moment
//     ReadBlockAt returns (readBlockFileRecords's deferred f.Close) and the
//     records outlive it by a whole HTTP response. If goparquet handed back
//     values aliasing a page buffer, or a string aliasing the mapped file,
//     the answer would be correct in a test that never closed anything and
//     garbage in production. The test below reads, closes, DELETES the file
//     and overwrites the freed space, then compares.

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// equivalenceRows builds records that exercise every shape rowToRecord
// branches on: strings, int64, float64, bool, a null (an omitted key), a
// vector column, and a nested value — which the writer encodes as JSON
// text, so it arrives back as a string and must survive byte-for-byte.
//
// rowCount deliberately spans SEVERAL row groups: streaming_writer.go cuts
// one every 5,000 rows, and a row-group boundary is exactly where a
// seek-then-read implementation is most likely to diverge.
func equivalenceRows(rowCount int) []types.Record {
	random := rand.New(rand.NewSource(20260918))
	records := make([]types.Record, rowCount)
	for i := range records {
		nested, _ := json.Marshal(map[string]any{"i": i, "tag": "nested"})
		record := types.Record{
			"i":      int64(i),
			"text":   string(randomLetters(random, 40)),
			"score":  float64(i) * 1.5,
			"flag":   i%2 == 0,
			"nested": string(nested),
			"vec":    []float32{float32(i), float32(i) + 0.5, -float32(i)},
		}
		// Every seventh row leaves "text" out entirely: a null in the
		// column, which rowToRecord must omit on BOTH paths.
		if i%7 == 0 {
			delete(record, "text")
		}
		records[i] = record
	}

	return records
}

func randomLetters(random *rand.Rand, n int) []byte {
	const alphabet = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	out := make([]byte, n)
	for i := range out {
		out[i] = alphabet[random.Intn(len(alphabet))]
	}

	return out
}

// writeEquivalenceBlock writes rowCount records the way the ENGINE seals a
// block (Writer.WriteBlock — pkg/engine/append.go, wal_view.go,
// materialize.go), which is the only writer that carries vector columns,
// and answers the file's path and size.
func writeEquivalenceBlock(t *testing.T, rowCount int) (string, int64) {
	t.Helper()

	data, err := NewWriter().WriteBlock(equivalenceRows(rowCount))
	if err != nil {
		t.Fatalf("write block: %v", err)
	}

	return writeToTemp(t, data)
}

// writeStreamingBlock writes rowCount records the way COMPACTION writes a
// merged block (StreamingWriter at defaultRowGroupSize, 5,000 rows per row
// group — pkg/compaction/compactor.go), so the equivalence matrix covers
// offsets that cross a real row-group boundary. The streaming writer has no
// vector encoding, so these rows carry none.
func writeStreamingBlock(t *testing.T, rowCount int) (string, int64) {
	t.Helper()

	records := equivalenceRows(rowCount)
	for _, record := range records {
		delete(record, "vec")
	}

	var buf bytes.Buffer
	writer, err := NewStreamingWriter(&buf, DiscoverColumns(records), 0)
	if err != nil {
		t.Fatalf("new streaming writer: %v", err)
	}
	if err := writer.WriteRecords(records); err != nil {
		t.Fatalf("write records: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close streaming writer: %v", err)
	}

	return writeToTemp(t, buf.Bytes())
}

// writeToTemp puts data in a temp file and answers its path and size.
func writeToTemp(t *testing.T, data []byte) (string, int64) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "block.parquet")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}

	return path, int64(len(data))
}

// TestReadBlockAtMatchesReadBlockAcrossRowGroups is the equivalence oracle:
// for a block of several row groups, every (offset, limit) pair below must
// answer identically through the file and through the bytes — including the
// pairs that start inside one row group and end inside the next.
func TestReadBlockAtMatchesReadBlockAcrossRowGroups(t *testing.T) {
	const rowCount = 12_001 // three row groups (5,000 each) plus a partial one

	for _, shape := range []struct {
		name  string
		write func(*testing.T, int) (string, int64)
	}{
		{"engine-sealed", writeEquivalenceBlock},
		{"compaction-merged", writeStreamingBlock},
	} {
		t.Run(shape.name, func(t *testing.T) {
			assertReadBlockAtMatches(t, shape.write, rowCount)
		})
	}
}

// assertReadBlockAtMatches runs the whole offset/limit matrix against one
// block shape.
func assertReadBlockAtMatches(t *testing.T, write func(*testing.T, int) (string, int64), rowCountInt int) {
	t.Helper()

	path, size := write(t, rowCountInt)
	rowCount := int64(rowCountInt)
	want := expectedRecords(rowCountInt, write)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	reader := NewReader()
	cases := []struct{ offset, limit int64 }{
		{0, 1},
		{0, 10},
		{4999, 1},          // last row of row group 0
		{4999, 2},          // straddles the 0/1 boundary
		{4998, 5},          // straddles it with rows either side
		{5000, 1},          // first row of row group 1
		{9999, 3},          // straddles the 1/2 boundary
		{rowCount - 1, 1},  // the final row
		{rowCount - 1, 50}, // a limit past the end
		{rowCount, 10},     // an offset past the end
		{6, 1},             // a row whose "text" is null (6 is not %7, 7 is)
		{7, 1},             // a row whose "text" IS null
		{0, rowCount},      // the whole block
	}

	for _, tc := range cases {
		fromBytes, err := reader.ReadBlock(data, tc.offset, tc.limit)
		if err != nil {
			t.Fatalf("ReadBlock(%d,%d): %v", tc.offset, tc.limit, err)
		}

		file, err := os.Open(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		fromFile, err := reader.ReadBlockAt(file, size, tc.offset, tc.limit)
		file.Close()
		if err != nil {
			t.Fatalf("ReadBlockAt(%d,%d): %v", tc.offset, tc.limit, err)
		}

		if len(fromFile) != len(fromBytes) {
			t.Fatalf("offset=%d limit=%d: file answered %d records, bytes answered %d",
				tc.offset, tc.limit, len(fromFile), len(fromBytes))
		}
		if !reflect.DeepEqual(fromFile, fromBytes) {
			for i := range fromBytes {
				if !reflect.DeepEqual(fromFile[i], fromBytes[i]) {
					t.Fatalf("offset=%d limit=%d: record %d diverges\n file:  %#v\n bytes: %#v",
						tc.offset, tc.limit, i, fromFile[i], fromBytes[i])
				}
			}
			t.Fatalf("offset=%d limit=%d: records diverge but no single record did", tc.offset, tc.limit)
		}

		// Path-against-path alone proves little now that ReadBlock IS
		// ReadBlockAt over a bytes.Reader: a seek or decode bug would be
		// present in both and cancel out. The rows the block was WRITTEN
		// from are the real oracle.
		assertRowsAre(t, fromFile, want, tc.offset, tc.limit)
	}
}

// expectedRecords answers the records a block written by `write` should
// read back as: the same rows equivalenceRows produced, minus "vec" when
// the streaming writer (which has no vector encoding) wrote them.
func expectedRecords(rowCount int, write func(*testing.T, int) (string, int64)) []types.Record {
	records := equivalenceRows(rowCount)
	if reflect.ValueOf(write).Pointer() == reflect.ValueOf(writeStreamingBlock).Pointer() {
		for _, record := range records {
			delete(record, "vec")
		}
	}

	return records
}

// assertRowsAre checks that got holds exactly the rows of want starting at
// offset — the positional oracle an equivalence comparison cannot give.
func assertRowsAre(t *testing.T, got, want []types.Record, offset, limit int64) {
	t.Helper()

	first := offset
	last := offset + limit
	if last > int64(len(want)) {
		last = int64(len(want))
	}
	if first > last {
		first = last
	}

	expected := want[first:last]
	if len(got) != len(expected) {
		t.Fatalf("offset=%d limit=%d: answered %d rows, want %d", offset, limit, len(got), len(expected))
	}

	for i := range expected {
		if !reflect.DeepEqual(got[i], expected[i]) {
			t.Fatalf("offset=%d limit=%d: row %d (absolute %d) is wrong\n got:  %#v\n want: %#v",
				offset, limit, i, first+int64(i), got[i], expected[i])
		}
	}
}

// TestReadBlockAtSchemaMatchesReadSchema is the same equivalence for the
// footer-only read Engine.Schema takes.
func TestReadBlockAtSchemaMatchesReadSchema(t *testing.T) {
	path, size := writeEquivalenceBlock(t, 6_000)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	reader := NewReader()
	fromBytes, err := reader.ReadSchema(data)
	if err != nil {
		t.Fatalf("ReadSchema: %v", err)
	}

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	fromFile, err := reader.ReadSchemaAt(file, size)
	file.Close()
	if err != nil {
		t.Fatalf("ReadSchemaAt: %v", err)
	}

	if !reflect.DeepEqual(fromFile, fromBytes) {
		t.Fatalf("schema diverges\n file:  %#v\n bytes: %#v", fromFile, fromBytes)
	}
}

// TestReadBlockAtRecordsOwnTheirBytes proves the returned records do not
// alias anything belonging to the file or to goparquet's page buffers:
// the file is closed and DELETED, its disk space is then churned with
// unrelated writes, and the records must still compare equal to what the
// byte path answers for the same rows.
//
// What this does NOT prove, stated so the next reader does not over-trust
// it: goparquet decodes pages into ITS OWN heap buffers, which are neither
// the file nor the byte slice, and those buffers are pooled
// (internal/memory/pool.go). No black-box test can disturb them on demand,
// so a value aliasing a POOLED page buffer would survive this test —
// verified by mutation, 2026-09-18: replacing VectorFromBytes with an
// unsafe view over val.ByteArray() still passes. What closes that hole is
// reading the two conversions: VectorFromBytes copies into a fresh
// []float32 (writer.go), and goparquet's Value.String() is
// string(v.byteArray()), a copy (parquet-go v0.28.0, value.go:778) — which
// is why valueToGo returning val.String() for every byte-array column is
// safe. A change to either is what a reviewer must look at; this test
// cannot see it.
func TestReadBlockAtRecordsOwnTheirBytes(t *testing.T) {
	const rowCount = 6_000
	path, size := writeEquivalenceBlock(t, rowCount)

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read file: %v", err)
	}

	want := equivalenceRows(rowCount)[4_995 : 4_995+12] // across the 5,000-row boundary

	reader := NewReader()
	fromBytes, err := reader.ReadBlock(data, 4_995, 12)
	if err != nil {
		t.Fatalf("ReadBlock: %v", err)
	}

	// The byte path's own ownership check: scribble over every byte the
	// reader was handed. A value aliasing that slice (an unsafe string or
	// an unsafe []float32 over a page buffer that happened to point into
	// it) turns to noise here.
	for i := range data {
		data[i] = 0xA5
	}
	if !reflect.DeepEqual(fromBytes, want) {
		t.Fatalf("ReadBlock's records changed when their source bytes were overwritten\n got:  %#v\n want: %#v",
			fromBytes, want)
	}

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	got, err := reader.ReadBlockAt(file, size, 4_995, 12)
	if err != nil {
		file.Close()
		t.Fatalf("ReadBlockAt: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove: %v", err)
	}

	// Churn the freed space: if any value aliased the file's contents
	// through a buffer the reader still holds, this is what corrupts it.
	churn := bytes.Repeat([]byte{0xA5}, 1<<20)
	for i := 0; i < 8; i++ {
		churnPath := filepath.Join(filepath.Dir(path), "churn")
		if err := os.WriteFile(churnPath, churn, 0o600); err != nil {
			t.Fatalf("churn write: %v", err)
		}
		if err := os.Remove(churnPath); err != nil {
			t.Fatalf("churn remove: %v", err)
		}
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("records changed after the file was closed and deleted\n got:  %#v\n want: %#v", got, want)
	}
}
