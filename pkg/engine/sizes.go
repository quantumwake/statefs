// sizes.go — per-namespace size accounting: how many rows a namespace
// holds and how many bytes it occupies on disk, split by component. This is
// the metering surface (billing/quota start here): the node reports these
// numbers on every heartbeat, the directory stores them, the console shows
// them.
//
// The accounting is INCREMENTAL, never per-write and never per-read scans
// (user requirement, 2026-07-25): sealing ADDS the new block's bytes to a
// running counter (the seal already holds the bytes it just wrote);
// compaction invalidates the counter so the next read re-seeds it from the
// manifest (compactions are rare — reseeding is the simple correct answer
// to blocks being merged/tombstoned). Reading a namespace's size is O(1)
// on the block side plus a stat of the handful of unsealed WAL files.

package engine

import (
	"context"
	"os"
	"sync"

	"github.com/quantumwake/statefs/pkg/types"
)

// NamespaceSize is one namespace's footprint.
//
// Bytes are split by component because they mean different things: block
// bytes are the sealed, compressed history (what long-term storage costs);
// WAL bytes are the unsealed tail plus retained replication segments (what
// recovery and replication cost right now).
type NamespaceSize struct {
	Rows        int64 `json:"rows"`          // logical row count (== Head)
	Blocks      int64 `json:"blocks"`        // sealed block count (local tier)
	BlockBytes  int64 `json:"block_bytes"`   // sealed Parquet blocks (local tier)
	WALBytes    int64 `json:"wal_bytes"`     // unsealed + retained WAL segments
	TotalBytes  int64 `json:"total_bytes"`   // BlockBytes + WALBytes
	AvgRowBytes int64 `json:"avg_row_bytes"` // TotalBytes / Rows (0 when empty)
}

// nsSizeCounter is one namespace's running sealed-bytes ledger.
//
// countedThrough (the highest sealed RowEnd already added) is what makes
// the seed and the seal-time add race-proof: sealed blocks advance RowEnd
// monotonically, so an add whose rows the seed already counted is detected
// and skipped — never double-counted, never lost.
type nsSizeCounter struct {
	mu             sync.Mutex
	seeded         bool
	blocks         int64
	blockBytes     int64
	countedThrough int64

	// head is the namespace's SEALED head — the row past its last ACTIVE
	// block, exactly what the manifest's GetNamespaceRowCount answers — and
	// headSeeded says it is known. Kept apart from seeded/blocks/blockBytes
	// because it is cheap to know for EVERY namespace at once (one
	// NamespaceHeads query at startup) while the byte counts need a stat
	// per block and stay lazy. A namespace with no unsealed tail has no WAL
	// view, so without this its Head was a SQLite query on the single
	// manifest connection the whole engine shares — after every rolling
	// update every idle namespace is cold, and the heartbeat and the feed
	// digest each cost one such query per namespace (PERF-3, code review
	// 2026-09-21: ~140 ms each at 10k). 0 with headSeeded means "no sealed
	// block", never "unknown".
	head       int64
	headSeeded bool
}

// sizeCounterFor returns (creating if needed) a namespace's counter.
func (e *Engine) sizeCounterFor(namespace string) *nsSizeCounter {
	if v, ok := e.nsSizes.Load(namespace); ok {
		return v.(*nsSizeCounter)
	}

	v, _ := e.nsSizes.LoadOrStore(namespace, &nsSizeCounter{})
	return v.(*nsSizeCounter)
}

// addSealedBlock is the seal-time increment: the sealer just wrote a block
// of `bytes` bytes covering rows up to rowEnd. Called AFTER the manifest
// commit. If the counter was never seeded, the bytes are not recorded here
// — the eventual seed reads them from the manifest anyway.
func (e *Engine) addSealedBlock(namespace string, rowEnd, bytes int64) {
	c := e.sizeCounterFor(namespace)
	c.mu.Lock()
	defer c.mu.Unlock()
	// The head advances whether or not the byte counts are seeded: it is
	// seeded separately (seedHeads at startup, or on this namespace's first
	// manifest read), and a seal or install past it is the new head.
	if c.headSeeded && rowEnd+1 > c.head {
		c.head = rowEnd + 1
	}

	if !c.seeded || rowEnd <= c.countedThrough {
		return
	}
	c.blocks++
	c.blockBytes += bytes
	c.countedThrough = rowEnd
}

// invalidateSizes drops a namespace's seeded state (compaction merged or
// tombstoned blocks — the running total no longer matches the manifest;
// namespace deletion drops the counter entirely elsewhere).
func (e *Engine) invalidateSizes(namespace string) {
	if v, ok := e.nsSizes.Load(namespace); ok {
		c := v.(*nsSizeCounter)
		c.mu.Lock()
		c.seeded = false
		c.blocks = 0
		c.blockBytes = 0
		c.countedThrough = 0
		// A truncate or an adopt changes the sealed head; a compaction does
		// not, but re-reading it once is cheaper than proving that here.
		// The next Head re-seeds from the manifest, once.
		c.head = 0
		c.headSeeded = false
		c.mu.Unlock()
	}
}

// seedHeads learns every namespace's sealed head in ONE manifest query —
// NewEngine calls it after WAL recovery so a restarted member answers
// Head, the feed digest and the heartbeat's row counts from memory for
// every cold namespace, instead of one manifest query per namespace on
// the first pass (PERF-3). Best effort: a failure leaves every head
// unseeded, and each is then read once on first touch, exactly as before.
func (e *Engine) seedHeads(ctx context.Context) error {
	heads, err := e.manifest.NamespaceHeads(ctx)
	if err != nil {
		return err
	}

	for namespace, head := range heads {
		c := e.sizeCounterFor(namespace)
		c.mu.Lock()
		if !c.headSeeded {
			c.head = head
			c.headSeeded = true
		}
		c.mu.Unlock()
	}

	return nil
}

// sealedHead answers the namespace's sealed head from memory, seeding it
// from the manifest on the first miss (one query, then never again until
// an invalidate). It is what logicalRowCount consults for a namespace with
// no live WAL view.
func (e *Engine) sealedHead(ctx context.Context, namespace string) (int64, error) {
	c := e.sizeCounterFor(namespace)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.headSeeded {
		return c.head, nil
	}

	e.manifestHeadReads.Add(1)
	head, err := e.manifest.GetNamespaceRowCount(ctx, namespace)
	if err != nil {
		return 0, err
	}

	c.head = head
	c.headSeeded = true
	return head, nil
}

// seedLocked walks the manifest ONCE and prices every existing local block
// (one stat per block file, only at seed time). Caller holds c.mu.
func (e *Engine) seedLocked(ctx context.Context, namespace string, c *nsSizeCounter) error {
	blocks, err := e.manifest.ListBlocks(ctx, namespace)
	if err != nil {
		return err
	}

	c.blocks = 0
	c.blockBytes = 0
	c.countedThrough = 0
	for _, block := range blocks {
		if block.Tier == types.TierLocal {
			c.blocks++
			c.blockBytes += statSize(e.localBlockPath(block))
		}

		if block.RowEnd > c.countedThrough {
			c.countedThrough = block.RowEnd
		}
	}

	c.seeded = true
	// The block list just read is the head too: no separate query.
	c.head = 0
	if len(blocks) > 0 {
		c.head = c.countedThrough + 1
	}
	c.headSeeded = true
	return nil
}

// NamespaceSize reports one namespace's rows and on-disk bytes.
//
//	namespace the namespace to measure; one that does not exist reports
//	          all zeros, never an error.
func (e *Engine) NamespaceSize(ctx context.Context, namespace string) (NamespaceSize, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return NamespaceSize{}, err
	}

	var size NamespaceSize

	// Rows: the logical count (sealed + unsealed), same number Head reports.
	rows, err := e.logicalRowCount(ctx, namespace)
	if err != nil {
		return size, err
	}

	size.Rows = rows

	// Sealed blocks: the running counter (seeded once, then seal-fed).
	c := e.sizeCounterFor(namespace)
	c.mu.Lock()
	if !c.seeded {
		if err := e.seedLocked(ctx, namespace, c); err != nil {
			c.mu.Unlock()
			return size, err
		}
	}

	size.Blocks = c.blocks
	size.BlockBytes = c.blockBytes
	c.mu.Unlock()

	// WAL: the handful of unsealed segment files, plus replication-retained
	// ones. Stat-at-read is fine here — it is a few files, not the history.
	if view := e.loadView(namespace); view != nil {
		for _, seg := range view.allSegments() {
			size.WALBytes += statSize(seg.path())
		}
	}

	if handle, ok := e.nsHandleFor(namespace, false); ok {
		size.WALBytes += handle.retainedBytes()
	}

	size.TotalBytes = size.BlockBytes + size.WALBytes
	if size.Rows > 0 {
		size.AvgRowBytes = size.TotalBytes / size.Rows
	}

	return size, nil
}

// NamespaceSizes measures every namespace (the heartbeat's one call).
func (e *Engine) NamespaceSizes(ctx context.Context) (map[string]NamespaceSize, error) {
	names, err := e.ListNamespaces(ctx)
	if err != nil {
		return nil, err
	}

	out := make(map[string]NamespaceSize, len(names))
	for _, namespace := range names {
		size, err := e.NamespaceSize(ctx, namespace)
		if err != nil {
			continue // one broken namespace never hides the others
		}

		out[namespace] = size
	}

	return out, nil
}

// statSize is a tolerant file-size probe (0 when unreadable).
func statSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}

	return info.Size()
}
