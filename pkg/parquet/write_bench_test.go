package parquet

import (
	"fmt"
	"io"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// BenchmarkSealWrite measures the seal's encode of a 50,000-row segment
// (the default segment size) of 8 typical fields: column discovery
// (DiscoverColumns) plus the streaming writer. The column rule looks at
// every value, where the writer before it looked at the first value of
// each column.
func BenchmarkSealWrite(b *testing.B) {
	records := make([]types.Record, 50000)
	for i := range records {
		records[i] = types.Record{
			"id": int64(1234567890123456789 + i), "seq": int64(i), "amount": float64(i%1000) + 0.25,
			"user": fmt.Sprintf("user-%d", i%97), "event": "click", "ok": i%2 == 0,
			"ts": int64(1785086675490691000 + i), "meta": `{"page":3}`,
		}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sw, err := NewStreamingWriter(io.Discard, DiscoverColumns(records), 0)
		if err != nil {
			b.Fatal(err)
		}

		if err := sw.WriteRecords(records); err != nil {
			b.Fatal(err)
		}

		if err := sw.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
