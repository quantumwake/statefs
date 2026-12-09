package parquet

// block_size_test.go — pins writerOptions' DataPageStatistics(false)
// (pkg/parquet/writer.go).
//
// Before it, a block of large string values was ~3x its payload on disk, and
// none of that was compression or dictionary overhead: goparquet's per-page
// header statistics carry the page's min and max value twice each
// (Statistics.Min/Max plus Statistics.MinValue/MaxValue), and at the 256 KiB
// default page size a page of 250 KiB values holds about two of them — four
// whole values of statistics per two values of data. Measured before the
// fix: 280 records of 250 KiB (68.4 MiB of payload) wrote a 205.6 MiB block.
// Measured after: 68.9 MiB.
//
// TestBlockSizeIsCloseToPayload is the regression: it FAILS on the old
// writer configuration (~3x) and passes at ~1x. It is deliberately small
// (10 MiB of payload) so it runs in well under a second.

import (
	"bytes"
	"math/rand"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// bigDistinctRecords builds n records whose "payload" strings are distinct
// and high-entropy, so neither dictionary encoding nor any accidental
// dedup can shrink them — the block's size then reflects the encoding
// overhead this test is about, nothing else.
func bigDistinctRecords(n, payloadBytes int) ([]types.Record, int) {
	rng := rand.New(rand.NewSource(1))
	letters := []byte("abcdefghijklmnopqrstuvwxyz0123456789")
	recs := make([]types.Record, 0, n)
	total := 0
	for i := 0; i < n; i++ {
		buf := make([]byte, payloadBytes)
		for j := range buf {
			buf[j] = letters[rng.Intn(len(letters))]
		}
		total += payloadBytes
		recs = append(recs, types.Record{"id": int64(i), "payload": string(buf)})
	}
	return recs, total
}

func TestBlockSizeIsCloseToPayload(t *testing.T) {
	records, payload := bigDistinctRecords(40, 256000)

	// 1.3x leaves room for the per-column-chunk statistics (which ARE still
	// written, one min + one max value per row group) and the footer, while
	// still failing loudly at the ~3x the page statistics cost.
	limit := payload * 13 / 10

	data, err := NewWriter().WriteBlock(records)
	if err != nil {
		t.Fatalf("write block: %v", err)
	}
	if len(data) > limit {
		t.Errorf("WriteBlock wrote %d bytes for %d bytes of payload (%.2fx); want under %d (1.30x)",
			len(data), payload, float64(len(data))/float64(payload), limit)
	}

	var buf bytes.Buffer
	sw, err := NewStreamingWriter(&buf, DiscoverColumns(records), 0, WithMaxRowGroupBytes(2<<20))
	if err != nil {
		t.Fatalf("new streaming writer: %v", err)
	}
	if err := sw.WriteRecords(records); err != nil {
		t.Fatalf("write records: %v", err)
	}
	if err := sw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if buf.Len() > limit {
		t.Errorf("StreamingWriter wrote %d bytes for %d bytes of payload (%.2fx); want under %d (1.30x)",
			buf.Len(), payload, float64(buf.Len())/float64(payload), limit)
	}

	// Both blocks must still read back byte-identical records — the size fix
	// drops statistics, never data.
	r := NewReader()
	for name, block := range map[string][]byte{"WriteBlock": data, "StreamingWriter": buf.Bytes()} {
		got, err := r.ReadBlock(block, 0, int64(len(records)))
		if err != nil {
			t.Fatalf("%s: read: %v", name, err)
		}
		if len(got) != len(records) {
			t.Fatalf("%s: read %d records, want %d", name, len(got), len(records))
		}
		for i := range got {
			if got[i]["payload"] != records[i]["payload"] {
				t.Fatalf("%s: record %d payload differs", name, i)
			}
		}
	}
}

// TestNullsAndVectorsSurvivePageStatisticsOff guards the one way dropping
// page statistics could have broken reading: a v1 data page's null count
// lives IN its statistics, so a writer emitting v1 pages would lose nulls.
// statefs writes v2 pages (goparquet's default), whose NumNulls is its own
// header field — this pins that, through both writers and across more than
// one row group, with sparse columns and a vector column present.
func TestNullsAndVectorsSurvivePageStatisticsOff(t *testing.T) {
	records := []types.Record{
		{"id": int64(0), "name": "a", "vec": []float32{1, 2}},
		{"id": int64(1), "vec": []float32{3, 4}},
		{"id": int64(2), "name": "c"},
		{"id": int64(3), "name": nil, "vec": []float32{5, 6}, "score": 1.5},
		{"id": int64(4)},
	}

	data, err := NewWriter().WriteBlock(records)
	if err != nil {
		t.Fatalf("write block: %v", err)
	}

	var buf bytes.Buffer
	// rowGroupSize 2 → three row groups over five records.
	sw, err := NewStreamingWriter(&buf, DiscoverColumns(records), 2)
	if err != nil {
		t.Fatalf("new streaming writer: %v", err)
	}
	if err := sw.WriteRecords(records); err != nil {
		t.Fatalf("write records: %v", err)
	}
	if err := sw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	r := NewReader()
	for name, block := range map[string][]byte{"WriteBlock": data, "StreamingWriter": buf.Bytes()} {
		got, err := r.ReadBlock(block, 0, int64(len(records)))
		if err != nil {
			t.Fatalf("%s: read: %v", name, err)
		}
		if len(got) != len(records) {
			t.Fatalf("%s: read %d records, want %d", name, len(got), len(records))
		}
		for i, want := range records {
			for key, wantVal := range want {
				if wantVal == nil {
					if _, present := got[i][key]; present {
						t.Errorf("%s: record %d key %q came back present, want absent (null)", name, i, key)
					}
					continue
				}
				gotVal, present := got[i][key]
				if !present {
					t.Errorf("%s: record %d key %q missing", name, i, key)
					continue
				}
				if vec, ok := wantVal.([]float32); ok {
					gotVec, ok := gotVal.([]float32)
					if !ok {
						t.Errorf("%s: record %d key %q came back %T (%v), want []float32", name, i, key, gotVal, gotVal)
						continue
					}
					if len(gotVec) != len(vec) {
						t.Errorf("%s: record %d key %q length %d, want %d", name, i, key, len(gotVec), len(vec))
						continue
					}
					for j := range vec {
						if gotVec[j] != vec[j] {
							t.Errorf("%s: record %d key %q element %d = %v, want %v", name, i, key, j, gotVec[j], vec[j])
						}
					}
					continue
				}
				if gotVal != wantVal {
					t.Errorf("%s: record %d key %q = %v (%T), want %v (%T)", name, i, key, gotVal, gotVal, wantVal, wantVal)
				}
			}
			// Keys the record never carried must stay absent.
			for key := range got[i] {
				if _, ok := want[key]; !ok {
					t.Errorf("%s: record %d gained key %q = %v", name, i, key, got[i][key])
				}
			}
		}
	}
}
