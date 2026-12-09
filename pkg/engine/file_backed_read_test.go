package engine

// file_backed_read_test.go pins the actual fix for the 2026-09-18 OOM
// incident: a sealed-block read goes through the block's OPEN FILE
// (readBlockRecords/readBlockFileRecords, read.go), never loading its
// bytes into one slice, so a one-row read costs the footer plus the pages
// that row's columns live in — not the block's full size. See pkg/parquet's
// ReadBlockAt doc comment for the heap measurement that found this: loading
// the whole block into memory first keeps each read's buffer reachable
// past the read, so the heap ratchets upward under a steady poll; reading
// through the file avoids the load altogether.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"runtime"
	"testing"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestSealedBlockOneRowReadDoesNotLoadWholeFile builds one sealed block of
// several tens of megabytes (WAL disabled, so one Append call seals as one
// LOCAL block — see TestCompactionNoDuplicateRowsUnderConcurrentReads's own
// doc comment for that contract), then reads ONE row from it, repeatedly,
// and asserts the bytes allocated per read stay far under the block's own
// size. The byte-loading path (readBlockData) would cost at least the
// whole block on every single read; the file-backed path costs a
// near-constant, small amount regardless of the block's size.
func TestSealedBlockOneRowReadDoesNotLoadWholeFile(t *testing.T) {
	eng := newTestEngine(t)
	ctx := context.Background()
	ns := "heap-proof"

	// Unique-per-row payloads: parquet's dictionary encoding would collapse
	// a repeated value to almost nothing, defeating the point of building a
	// large file to read one row out of.
	const rowCount = 8000
	records := make([]types.Record, rowCount)
	for i := range records {
		buf := make([]byte, 1000)
		if _, err := rand.Read(buf); err != nil {
			t.Fatalf("rand: %v", err)
		}
		records[i] = types.Record{"i": int64(i), "payload": hex.EncodeToString(buf)}
	}
	if _, err := eng.Append(ctx, ns, records); err != nil {
		t.Fatalf("append: %v", err)
	}

	blocks, err := eng.manifest.ListBlocks(ctx, ns)
	if err != nil || len(blocks) != 1 {
		t.Fatalf("list blocks: %v (blocks=%d)", err, len(blocks))
	}

	info, err := os.Stat(eng.localBlockPath(blocks[0]))
	if err != nil {
		t.Fatalf("stat block file: %v", err)
	}
	blockBytes := info.Size()
	if blockBytes < 8<<20 {
		t.Fatalf("block is only %d bytes — too small to prove anything here; enlarge the fixture", blockBytes)
	}

	const reads = 12
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	for i := 0; i < reads; i++ {
		res, err := eng.Read(ctx, ns, int64(i), 1)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if len(res.Records) != 1 {
			t.Fatalf("read %d: got %d records, want 1", i, len(res.Records))
		}
	}

	runtime.ReadMemStats(&after)
	perRead := (after.TotalAlloc - before.TotalAlloc) / reads

	// An ABSOLUTE ceiling, not a fraction of the block: a fraction would
	// slacken every time someone enlarged the fixture, and would still pass
	// a half-regression that read a whole row group instead of a whole file.
	// Measured for this fixture on 2026-09-18: ~375 KiB per read against a
	// ~16.6 MB block (and 0.7 MiB per read against the incident's real
	// 164 MiB block — the cost tracks the ROW, not the block, which is the
	// whole point). 2 MiB leaves 5x headroom for parquet-go's buffer sizes
	// to move under us while staying ~8x below this block and ~80x below the
	// incident's, so the byte path can never sneak back in under it.
	const perReadCeiling = 2 << 20
	if uint64(blockBytes) <= perReadCeiling {
		t.Fatalf("the fixture block is only %d bytes — at or under the %d-byte ceiling, "+
			"so this test could pass with the whole block loaded per read", blockBytes, perReadCeiling)
	}
	if perRead > perReadCeiling {
		t.Fatalf("allocated ~%d bytes/read (block is %d bytes) — want under %d; "+
			"looks like the file-backed path is not being used", perRead, blockBytes, perReadCeiling)
	}
}
