package parquet

// batch_reader_test.go — BlockBatchReader (RFC-0022 D-M10) must answer
// EXACTLY what ReadBlock answers for the same file, in the same row order,
// regardless of how the caller chooses to slice it into batches, and it
// must actually honor its row/byte batch bounds. This is compaction's
// equivalence oracle, the same shape as readat_equivalence_test.go's for
// ReadBlockAt (D-M6) — a divergence here would be silent corruption of a
// compacted block, not an error.

import (
	"os"
	"reflect"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestBlockBatchReaderMatchesReadBlock reads a multi-row-group block in
// small batches via BlockBatchReader and checks the concatenation of every
// batch is byte-for-byte (field-for-field) identical to, and in the same
// order as, ReadBlock's whole-block answer — across scalar, null/sparse,
// nested-JSON and vector columns, for both an engine-sealed block (which
// carries vectors) and a compaction-streamed one (which today does not —
// see readat_equivalence_test.go's writeStreamingBlock doc comment).
func TestBlockBatchReaderMatchesReadBlock(t *testing.T) {
	const rowCount = 12_001 // three row groups (5,000 each) plus a partial one

	for _, shape := range []struct {
		name  string
		write func(*testing.T, int) (string, int64)
	}{
		{"engine-sealed", writeEquivalenceBlock},
		{"compaction-merged", writeStreamingBlock},
	} {
		t.Run(shape.name, func(t *testing.T) {
			path, size := shape.write(t, rowCount)
			want := expectedRecords(rowCount, shape.write)

			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read file: %v", err)
			}
			reader := NewReader()
			whole, err := reader.ReadBlock(data, 0, int64(rowCount))
			if err != nil {
				t.Fatalf("ReadBlock: %v", err)
			}
			if !reflect.DeepEqual(whole, want) {
				t.Fatalf("ReadBlock itself diverges from the source rows — batch reader oracle is invalid")
			}

			for _, batchShape := range []struct {
				name     string
				maxRows  int
				maxBytes int64
			}{
				{"tiny-rows-no-byte-bound", 1, 0},
				{"odd-batch-size", 37, 0},
				{"byte-bounded-small", 256, 4096}, // ~40 bytes/row here -> a handful of rows per batch
				{"byte-bounded-large", 256, 1 << 20},
				{"whole-block-one-batch", rowCount, 0},
			} {
				t.Run(batchShape.name, func(t *testing.T) {
					f, err := os.Open(path)
					if err != nil {
						t.Fatalf("open: %v", err)
					}
					defer f.Close()

					br, err := NewBlockBatchReader(f, size)
					if err != nil {
						t.Fatalf("new batch reader: %v", err)
					}
					defer br.Close()

					if br.NumRows() != int64(rowCount) {
						t.Fatalf("NumRows() = %d, want %d", br.NumRows(), rowCount)
					}

					var got []types.Record
					for {
						batch, err := br.Next(batchShape.maxRows, batchShape.maxBytes)
						if err != nil {
							t.Fatalf("Next: %v", err)
						}
						if len(batch) == 0 {
							break
						}
						if len(batch) > batchShape.maxRows {
							t.Fatalf("batch of %d rows exceeds maxRows %d", len(batch), batchShape.maxRows)
						}
						got = append(got, batch...)
					}

					if !reflect.DeepEqual(got, want) {
						if len(got) != len(want) {
							t.Fatalf("batched read answered %d records, want %d", len(got), len(want))
						}
						for i := range want {
							if !reflect.DeepEqual(got[i], want[i]) {
								t.Fatalf("record %d diverges\n got:  %#v\n want: %#v", i, got[i], want[i])
							}
						}
					}
				})
			}
		})
	}
}

// TestBlockBatchReaderByteBoundNeverSplitsARow: a batch that crosses the
// byte bound mid-row still includes that row WHOLE (the byte check runs
// AFTER a row is appended, mirroring StreamingWriter.WriteRecords' "never
// cut off rows" flush rule) — asserted here by using rows far bigger than
// the byte bound, so every batch would be empty if a row could be split.
func TestBlockBatchReaderByteBoundNeverSplitsARow(t *testing.T) {
	payload := string(make([]byte, 10_000)) // 10 KB rows
	records := make([]types.Record, 5)
	for i := range records {
		records[i] = types.Record{"i": int64(i), "payload": payload}
	}

	data, err := NewWriter().WriteBlock(records)
	if err != nil {
		t.Fatalf("write block: %v", err)
	}
	path, size := writeToTemp(t, data)

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	br, err := NewBlockBatchReader(f, size)
	if err != nil {
		t.Fatalf("new batch reader: %v", err)
	}
	defer br.Close()

	total := 0
	batches := 0
	for {
		// maxBytes (1 KB) is far smaller than one row (10 KB): every
		// non-empty batch must still hold exactly one whole row.
		batch, err := br.Next(100, 1024)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if len(batch) == 0 {
			break
		}
		if len(batch) != 1 {
			t.Fatalf("batch %d: got %d rows under a byte bound smaller than one row, want exactly 1", batches, len(batch))
		}
		total += len(batch)
		batches++
	}

	if total != len(records) {
		t.Fatalf("read %d rows total, want %d", total, len(records))
	}
	if batches != len(records) {
		t.Fatalf("got %d batches, want %d (one row each)", batches, len(records))
	}
}

// TestBlockBatchReaderExhaustionIsStable: calling Next again after the
// block is exhausted keeps answering an empty, non-error batch rather than
// erroring or panicking — callers loop on "len(batch) == 0" to stop.
func TestBlockBatchReaderExhaustionIsStable(t *testing.T) {
	data, err := NewWriter().WriteBlock([]types.Record{{"i": int64(1)}, {"i": int64(2)}})
	if err != nil {
		t.Fatalf("write block: %v", err)
	}
	path, size := writeToTemp(t, data)

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	br, err := NewBlockBatchReader(f, size)
	if err != nil {
		t.Fatalf("new batch reader: %v", err)
	}
	defer br.Close()

	total := 0
	for i := 0; i < 5; i++ { // more calls than rows exist
		batch, err := br.Next(1, 0)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		total += len(batch)
	}
	if total != 2 {
		t.Fatalf("read %d rows across repeated Next calls, want 2", total)
	}
}
