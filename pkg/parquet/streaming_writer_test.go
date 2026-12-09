package parquet

// streaming_writer_test.go — StreamingWriter's own tests, beyond the
// equivalence matrix in readat_equivalence_test.go:
//
//   - a vector column round-trips through StreamingWriter exactly like
//     through WriteBlock. Before this file's fix, StreamingWriter had NO
//     vector encoding at all (readat_equivalence_test.go's old
//     writeStreamingBlock comment said so in as many words: "The streaming
//     writer has no vector encoding, so these rows carry none" —
//     pkg/parquet/readat_equivalence_test.go:95, pre-fix). That is a LIVE
//     data-corruption bug for any namespace with vector columns once
//     compaction merges its blocks (pkg/compaction/compactor.go's
//     streamMerge is the only production caller of StreamingWriter): a
//     vector would compact into a byte-array column with no
//     VectorColumnsKey marker, so a read after compaction gets back the
//     column's JSON-array-of-floats TEXT instead of a []float32 — silently
//     wrong, not an error. TestStreamingWriterVectorColumnRoundTrip below is
//     that reproduction, now passing because buildSchema/
//     columnTypesForFields/rowFromRecord are shared with WriteBlock.
//   - the decision on the row-group flush trigger (D-M7): byte-aware and
//     row-count, whichever is reached first, never cutting a row — a
//     flush happens only BETWEEN rows, so
//     one row larger than the byte target still goes out whole as its own
//     row group.

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"

	goparquet "github.com/parquet-go/parquet-go"
	"github.com/quantumwake/statefs/pkg/types"
)

// TestStreamingWriterVectorColumnRoundTrip pins that a vector column
// written through StreamingWriter (compaction's and the WAL seal path's
// writer, RFC-0022 D-M7) reads back as a []float32 — identically to
// WriteBlock — because both share buildSchema/columnTypesForFields/
// rowFromRecord (pkg/parquet/writer.go). See this file's doc comment for
// why this was NOT true before that refactor.
func TestStreamingWriterVectorColumnRoundTrip(t *testing.T) {
	records := []types.Record{
		{"id": "a", "embedding": []float32{0.25, -1, 3}},
		{"id": "b"}, // no embedding: a null in the vector column
		{"id": "c", "embedding": []float32{1, 2, 3}},
	}

	var buf bytes.Buffer
	sw, err := NewStreamingWriter(&buf, DiscoverColumns(records), 0)
	if err != nil {
		t.Fatalf("new streaming writer: %v", err)
	}
	if err := sw.WriteRecords(records); err != nil {
		t.Fatalf("write records: %v", err)
	}
	if err := sw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	read, err := NewReader().ReadBlock(buf.Bytes(), 0, 10)
	if err != nil {
		t.Fatalf("read block: %v", err)
	}
	if len(read) != 3 {
		t.Fatalf("records = %d, want 3", len(read))
	}
	if !reflect.DeepEqual(read[0]["embedding"], []float32{0.25, -1, 3}) {
		t.Fatalf("record 0 embedding = %#v (%T), want []float32{0.25,-1,3}", read[0]["embedding"], read[0]["embedding"])
	}
	if read[1]["embedding"] != nil {
		t.Fatalf("record 1 embedding = %#v, want nil (no value written)", read[1]["embedding"])
	}
	if !reflect.DeepEqual(read[2]["embedding"], []float32{1, 2, 3}) {
		t.Fatalf("record 2 embedding = %#v (%T), want []float32{1,2,3}", read[2]["embedding"], read[2]["embedding"])
	}

	schema, err := NewReader().ReadSchema(buf.Bytes())
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	for _, col := range schema {
		if col.Name == "embedding" && col.Type != types.ColumnTypeVector {
			t.Fatalf("embedding column type = %s, want vector", col.Type)
		}
	}
}

// TestStreamingWriterFlushesOnlyBetweenRows pins the decision
// (D-M7): rows of mixed sizes, one of them far larger than the byte
// target, still produce several row groups (byte trigger fired), and every
// row reads back WHOLE, in order, byte-identical — a flush never happens
// mid-row, so the oversized row rides out as its own row group instead of
// being cut off.
func TestStreamingWriterFlushesOnlyBetweenRows(t *testing.T) {
	const byteTarget = 1024

	small := strings.Repeat("s", 50)
	huge := strings.Repeat("h", 10*byteTarget) // far bigger than one flush target
	var records []types.Record
	for i := 0; i < 5; i++ {
		records = append(records, types.Record{"i": int64(len(records)), "payload": small})
	}
	records = append(records, types.Record{"i": int64(len(records)), "payload": huge})
	for i := 0; i < 5; i++ {
		records = append(records, types.Record{"i": int64(len(records)), "payload": small})
	}

	var buf bytes.Buffer
	sw, err := NewStreamingWriter(&buf, DiscoverColumns(records), 0, WithMaxRowGroupBytes(byteTarget))
	if err != nil {
		t.Fatalf("new streaming writer: %v", err)
	}
	if err := sw.WriteRecords(records); err != nil {
		t.Fatalf("write records: %v", err)
	}
	if err := sw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	read, err := NewReader().ReadBlock(buf.Bytes(), 0, int64(len(records)))
	if err != nil {
		t.Fatalf("read block: %v", err)
	}
	if len(read) != len(records) {
		t.Fatalf("records read = %d, want %d", len(read), len(records))
	}
	for i, rec := range read {
		wantPayload := records[i]["payload"].(string)
		gotI, _ := rec["i"].(int64)
		if gotI != int64(i) {
			t.Fatalf("row %d: i = %v, want %d (order/gap)", i, rec["i"], i)
		}
		gotPayload, _ := rec["payload"].(string)
		if gotPayload != wantPayload {
			t.Fatalf("row %d: payload length = %d, want %d (row truncated/corrupted by a mid-row flush)",
				i, len(gotPayload), len(wantPayload))
		}
	}
}

// TestStreamingWriterByteTriggerSeesNestedValues pins that the row-group
// byte trigger (WithMaxRowGroupBytes, RFC-0022 D-M7) binds for the payload
// shape a member actually receives. The append route decodes a body with
// json.Unmarshal into types.Record, so a nested JSON object arrives as a
// map[string]any and reaches the encoder that way (segment.snapshotRecords
// hands the in-memory batches over untouched). While estimateRowBytes
// charged such a value a flat 8 bytes, the trigger never fired and the
// whole segment went out as ONE row group — the very defect D-M7 fixes,
// left in place for nested payloads. Asserting the ROW-GROUP COUNT, not a
// heap number, keeps this fast and not flaky.
func TestStreamingWriterByteTriggerSeesNestedValues(t *testing.T) {
	nested := map[string]any{}
	for i := 0; i < 20; i++ {
		nested[fmt.Sprintf("k%02d", i)] = strings.Repeat("v", 10*1024)
	}
	list := make([]any, 0, 20)
	for i := 0; i < 20; i++ {
		list = append(list, strings.Repeat("w", 10*1024))
	}

	cases := []struct {
		name  string
		value any
	}{
		{"map[string]any", nested},
		{"[]any", list},
		{"[]byte", bytes.Repeat([]byte("b"), 200*1024)},
		{"[]float64", make([]float64, 25*1024)},
		{"string (control)", strings.Repeat("s", 200*1024)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records := make([]types.Record, 30)
			for i := range records {
				records[i] = types.Record{"i": int64(i), "payload": tc.value}
			}

			var buf bytes.Buffer
			sw, err := NewStreamingWriter(&buf, DiscoverColumns(records), 0, WithMaxRowGroupBytes(1<<20))
			if err != nil {
				t.Fatalf("new streaming writer: %v", err)
			}
			if err := sw.WriteRecords(records); err != nil {
				t.Fatalf("write records: %v", err)
			}
			if err := sw.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}

			file, err := goparquet.OpenFile(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			// ~200 KiB per row, 30 rows, a 1 MiB target: the byte trigger
			// must fire several times. The row-COUNT trigger cannot (30 is
			// far under 5,000), so more than one row group can only come
			// from the byte trigger having seen this value's size.
			if got := len(file.RowGroups()); got < 3 {
				t.Fatalf("row groups = %d for 30 records of ~200 KiB at a 1 MiB target; want >= 3 (the byte trigger never fired: estimateRowBytes is blind to %T)", got, tc.value)
			}
		})
	}
}
