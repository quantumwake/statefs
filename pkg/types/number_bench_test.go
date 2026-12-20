package types

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// benchRecords builds a JSON array of rows records, each with fields
// top-level fields: three integers (two beyond 2^53), a decimal, strings,
// a bool, a nested object, then extra strings.
func benchRecords(rows, fields int) []byte {
	var b strings.Builder
	b.WriteByte('[')
	for i := 0; i < rows; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":%d,"seq":%d,"ts":%d,"amount":%d.25,"user":"user-%d","event":"click","ok":true,"meta":{"page":%d,"ref":"home"}`,
			1234567890123456789+i, i, 1785086675490691000+i, i%1000, i%97, i%13)
		for extra := 8; extra < fields; extra++ {
			fmt.Fprintf(&b, `,"tag%d":"value-%d"`, extra, i%7)
		}
		b.WriteByte('}')
	}
	b.WriteByte(']')
	return []byte(b.String())
}

// BenchmarkDecodeRecords compares the append route's record decode before
// the fix (split into raw records, json.Unmarshal each: every number a
// float64) with after (split, then DecodeRecords: UseNumber and the int64
// conversion). Both run in one binary, interleaved, so machine noise hits
// both alike. The split into raw records is in both: the route needs it
// for its per-row byte cap.
func BenchmarkDecodeRecords(b *testing.B) {
	for _, fields := range []int{6, 8, 12, 24} {
		body := benchRecords(1000, fields)
		b.Run(fmt.Sprintf("fields=%d/before", fields), func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var raw []json.RawMessage
				if err := json.Unmarshal(body, &raw); err != nil {
					b.Fatal(err)
				}

				records := make([]Record, len(raw))
				for j, r := range raw {
					if err := json.Unmarshal(r, &records[j]); err != nil {
						b.Fatal(err)
					}
				}
			}
		})
		b.Run(fmt.Sprintf("fields=%d/after", fields), func(b *testing.B) {
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var raw []json.RawMessage
				if err := json.Unmarshal(body, &raw); err != nil {
					b.Fatal(err)
				}

				if _, _, err := DecodeRecords(body, len(raw)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
