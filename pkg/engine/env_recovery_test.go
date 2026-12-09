package engine

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/quantumwake/statefs/pkg/types"
)

// TestApplyEnv_SetsWhatIsSetAndParses: every STATEFS_* variable lands on its
// field, in its own type.
func TestApplyEnv_SetsWhatIsSetAndParses(t *testing.T) {
	for k, v := range map[string]string{
		"STATEFS_LOCAL_PATH":               "/data/blocks",
		"STATEFS_MANIFEST_PATH":            "/data/statefs.db",
		"STATEFS_MAX_ROWS_PER_FILE":        "5000",
		"STATEFS_FLUSH_THRESHOLD":          "64",
		"STATEFS_WAL_ENABLED":              "on",
		"STATEFS_WAL_SYNC":                 "always",
		"STATEFS_WAL_SYNC_INTERVAL":        "250ms",
		"STATEFS_SEGMENT_MAX_BYTES":        "8589934592", // past int32
		"STATEFS_SEGMENT_MAX_AGE":          "45s",
		"STATEFS_MEMTABLE_MAX_BYTES":       "1048576",
		"STATEFS_MATERIALIZE_INCLUDE_TAIL": "yes",
	} {
		t.Setenv(k, v)
	}

	got := ApplyEnv(Config{})
	want := Config{
		LocalPath: "/data/blocks", ManifestPath: "/data/statefs.db",
		MaxRowsPerFile: 5000, FlushThreshold: 64,
		WALEnabled: true, WALSync: "always", WALSyncInterval: 250 * time.Millisecond,
		SegmentMaxBytes: 8 << 30, SegmentMaxAge: 45 * time.Second, MemtableMaxBytes: 1 << 20,
		MaterializeIncludeTail: true,
	}
	if got.LocalPath != want.LocalPath || got.ManifestPath != want.ManifestPath ||
		got.MaxRowsPerFile != want.MaxRowsPerFile || got.FlushThreshold != want.FlushThreshold ||
		got.WALEnabled != want.WALEnabled || got.WALSync != want.WALSync || got.WALSyncInterval != want.WALSyncInterval ||
		got.SegmentMaxBytes != want.SegmentMaxBytes || got.SegmentMaxAge != want.SegmentMaxAge ||
		got.MemtableMaxBytes != want.MemtableMaxBytes || got.MaterializeIncludeTail != want.MaterializeIncludeTail {
		t.Fatalf("ApplyEnv =\n%+v\nwant\n%+v", got, want)
	}

	// An explicit off turns the WAL off.
	t.Setenv("STATEFS_WAL_ENABLED", "0")
	if ApplyEnv(Config{WALEnabled: true}).WALEnabled {
		t.Fatal("STATEFS_WAL_ENABLED=0 left the WAL on")
	}
}

// TestApplyEnv_UnparsableLeavesTheDefault: a typo never changes the
// durability posture. A value that does not parse (a bool spelled "YES",
// a size with a unit, a duration without one) leaves the field as the
// config had it, the WAL on and its sync interval included.
func TestApplyEnv_UnparsableLeavesTheDefault(t *testing.T) {
	base := DefaultConfig()
	base.WALEnabled = true
	base.WALSyncInterval = time.Second
	base.MaterializeIncludeTail = true

	for k, v := range map[string]string{
		"STATEFS_WAL_ENABLED":              "YES",
		"STATEFS_MATERIALIZE_INCLUDE_TAIL": "maybe",
		"STATEFS_WAL_SYNC_INTERVAL":        "500",
		"STATEFS_SEGMENT_MAX_AGE":          "soon",
		"STATEFS_MAX_ROWS_PER_FILE":        "10k",
		"STATEFS_FLUSH_THRESHOLD":          "",
		"STATEFS_SEGMENT_MAX_BYTES":        "64MiB",
		"STATEFS_MEMTABLE_MAX_BYTES":       "1e6",
	} {
		t.Setenv(k, v)
	}

	got := ApplyEnv(base)
	if !got.WALEnabled || !got.MaterializeIncludeTail || got.WALSyncInterval != base.WALSyncInterval ||
		got.SegmentMaxAge != base.SegmentMaxAge || got.MaxRowsPerFile != base.MaxRowsPerFile ||
		got.FlushThreshold != base.FlushThreshold || got.SegmentMaxBytes != base.SegmentMaxBytes ||
		got.MemtableMaxBytes != base.MemtableMaxBytes {
		t.Fatalf("an unparsable value changed the config:\n%+v\nwas\n%+v", got, base)
	}
}

// TestRecoverDiskCache_SeedsOnlyTierCopies: on restart the disk cache is
// rebuilt from the files a prior run left. Only a local COPY of an S3-tier
// block is a cache entry; an authoritative LOCAL-tier block is never one,
// so the cache can never evict (delete) the only copy of a block. A tiered
// block with no local file is not an entry either.
func TestRecoverDiskCache_SeedsOnlyTierCopies(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg := DefaultConfig()
	cfg.LocalPath = filepath.Join(dir, "blocks")
	cfg.ManifestPath = filepath.Join(dir, "statefs.db")
	// A 1-byte free-space floor: the default floor (10% of the disk) makes
	// the disk cache evict on a host with little free space, and the
	// result then depends on the host, not on the code.
	cfg.DiskCacheMinFreeBytes = 1
	eng, err := NewEngine(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	const ns = "recover-ns"
	blocks := []struct {
		block *types.Block
		file  bool
	}{
		{&types.Block{ID: "local", Namespace: ns, Tier: types.TierLocal, Path: "ns/local.parquet", RowStart: 0, RowEnd: 9, RowCount: 10, Status: types.BlockStatusActive}, true},
		{&types.Block{ID: "copy", Namespace: ns, Tier: types.TierS3, Path: "ns/copy.parquet", RowStart: 10, RowEnd: 19, RowCount: 10, Status: types.BlockStatusActive}, true},
		{&types.Block{ID: "remote", Namespace: ns, Tier: types.TierS3, Path: "ns/remote.parquet", RowStart: 20, RowEnd: 29, RowCount: 10, Status: types.BlockStatusActive}, false},
	}
	for _, b := range blocks {
		if b.file {
			if _, err := eng.local.Write(ctx, b.block.Path, bytes.NewReader([]byte("PAR1-"+b.block.ID))); err != nil {
				t.Fatal(err)
			}
		}

		if err := eng.manifest.InsertBlock(ctx, b.block); err != nil {
			t.Fatal(err)
		}
	}

	eng.WithS3(newMemTier()) // brings the disk cache up and recovers it

	if !eng.diskCache.Has("ns/copy.parquet") {
		t.Fatal("the tier block's local copy was not recovered as a cache entry")
	}

	if eng.diskCache.Has("ns/local.parquet") {
		t.Fatal("an authoritative LOCAL block became an evictable cache entry")
	}

	if eng.diskCache.Has("ns/remote.parquet") {
		t.Fatal("a tier block with no local file became a cache entry")
	}

	// Dropping the local block's path through the cache must not delete it.
	eng.diskCache.Drop("ns/local.parquet")
	if _, err := os.Stat(filepath.Join(cfg.LocalPath, "ns/local.parquet")); err != nil {
		t.Fatalf("the LOCAL block's file is gone: %v", err)
	}
}
