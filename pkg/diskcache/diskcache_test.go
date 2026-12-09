package diskcache

import (
	"os"
	"path/filepath"
	"testing"
)

const capacity = 1000 // pretend filesystem capacity for the test statfs

// newTestCache returns a cache whose "free space" is capacity minus the bytes
// actually on disk under root, so deleting files during eviction frees space
// just like a real filesystem.
func newTestCache(t *testing.T, minFree uint64) (*DiskCache, string) {
	t.Helper()
	root := t.TempDir()
	dc := New(Config{Root: root, MinFreeBytes: minFree})
	dc.statfs = func(string) (uint64, uint64, error) {
		var used int64
		filepath.Walk(root, func(_ string, fi os.FileInfo, err error) error {
			if err == nil && !fi.IsDir() {
				used += fi.Size()
			}
			return nil
		})
		return capacity - uint64(used), capacity, nil
	}
	return dc, root
}

// add writes a real 200-byte file and registers it.
func add(t *testing.T, dc *DiskCache, root, rel string) {
	t.Helper()
	full := filepath.Join(root, rel)
	if err := os.WriteFile(full, make([]byte, 200), 0o644); err != nil {
		t.Fatal(err)
	}
	dc.Add(rel, 200)
}

func has(root, rel string) bool {
	_, err := os.Stat(filepath.Join(root, rel))
	return err == nil
}

func TestEvictsLRUWhenBelowWatermark(t *testing.T) {
	dc, root := newTestCache(t, 500) // keep 500 free; capacity 1000 => room for ~2 blocks
	add(t, dc, root, "a")
	add(t, dc, root, "b")
	add(t, dc, root, "c") // free would drop to 400 < 500 => evict LRU (a)

	if has(root, "a") || dc.Has("a") {
		t.Error("LRU block a should be evicted")
	}
	if !dc.Has("c") {
		t.Error("most-recently-added c should be retained")
	}
}

func TestTouchUpdatesRecency(t *testing.T) {
	dc, root := newTestCache(t, 500)
	add(t, dc, root, "a")
	add(t, dc, root, "b")
	dc.Touch("a") // a is now most-recently-used, so b is the victim
	add(t, dc, root, "c")

	if !dc.Has("a") {
		t.Error("recently touched a should survive")
	}
	if dc.Has("b") {
		t.Error("untouched b should be evicted")
	}
}

func TestPinnedBlocksAreNeverEvicted(t *testing.T) {
	dc, root := newTestCache(t, 500)
	add(t, dc, root, "pinned")
	dc.Pin("pinned")
	add(t, dc, root, "a")
	add(t, dc, root, "b") // pressure: eviction must skip the pinned block

	if !has(root, "pinned") || !dc.Has("pinned") {
		t.Fatal("pinned block must never be evicted")
	}

	dc.Unpin("pinned")
	add(t, dc, root, "c") // now eligible
	if dc.Has("pinned") {
		t.Error("after unpin the block should be evictable")
	}
}

func TestDropIgnoresUntrackedFiles(t *testing.T) {
	dc, root := newTestCache(t, 0)

	// A file never Add()ed represents an authoritative LOCAL block: Drop must
	// leave it alone.
	if err := os.WriteFile(filepath.Join(root, "local"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	dc.Drop("local")
	if !has(root, "local") {
		t.Fatal("Drop must not delete an untracked block file")
	}

	// A tracked entry is removed file-and-index.
	add(t, dc, root, "cached")
	dc.Drop("cached")
	if has(root, "cached") || dc.Has("cached") {
		t.Error("Drop should delete a tracked cache entry")
	}
}

func TestLoadSeedsOldestFirst(t *testing.T) {
	dc, root := newTestCache(t, 500)
	for _, p := range []string{"old", "mid", "new"} {
		if err := os.WriteFile(filepath.Join(root, p), make([]byte, 200), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 600 bytes used => below the 500 watermark, so Load evicts the oldest first.
	dc.Load([]string{"old", "mid", "new"}, []int64{200, 200, 200})

	if dc.Has("old") {
		t.Error("oldest seeded entry should evict first")
	}
	if !dc.Has("new") {
		t.Error("newest seeded entry should survive")
	}
}

// TestHeadroom: free space above the watermark, and 0 at or below it.
func TestHeadroom(t *testing.T) {
	d := New(Config{Root: t.TempDir(), MinFreeBytes: 100})
	for _, c := range []struct{ free, want uint64 }{{1000, 900}, {100, 0}, {50, 0}} {
		free := c.free
		d.statfs = func(string) (uint64, uint64, error) { return free, 10000, nil }
		got, err := d.Headroom()
		if err != nil || got != c.want {
			t.Fatalf("free %d: headroom %d %v, want %d", c.free, got, err, c.want)
		}
	}
}
