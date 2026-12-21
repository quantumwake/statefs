// read.go — the read path: Engine.Read over sealed blocks + the unsealed tail,
// schema/profile introspection, and the block-resolution helpers (readBlockData,
// ensureLocal, fetchBlockToDisk, localBlockPath) that stage S3-tier blocks onto
// local disk. Those helpers are shared with materialize.go (MaterializeLocal)
// and engine.go (recoverDiskCache) — sharing noted per helper.

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/quantumwake/statefs/pkg/index"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/quantumwake/statefs/pkg/profile"
	"github.com/quantumwake/statefs/pkg/types"
)

// Read returns up to limit records starting at global row index offset, plus
// the namespace's total row count and pagination fields (HasMore/NextOffset).
// Rows below the unsealed watermark are served from immutable Parquet blocks;
// rows at/above it from the pending + active memtables (WAL mode). The RCU view
// is re-resolved on each step, so it is lock-free with respect to appenders and
// a concurrent seal can never skip or duplicate rows (see the loop comment). An
// offset at/past the end returns an empty result, never an error.
//
//	namespace the log to read.
//	offset    absolute position of the first row wanted (0 = the start);
//	          at/past the end returns empty, never an error.
//	limit     maximum rows returned (the read may span blocks + memtable).
func (e *Engine) Read(
	ctx context.Context,
	namespace string,
	offset, limit int64) (*types.ReadResult, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	done, err := e.enter()
	if err != nil {
		return nil, err
	}

	defer done()
	return e.readRows(ctx, namespace, offset, limit)
}

// ErrRowsUnavailable is ReadWithOptions refusing to answer an empty page
// that still has more: the namespace counts rows at this offset that nothing
// will serve right now. The member answers it 503 with code
// "rows_unavailable" (RFC-0022 §6.3: never an empty page with has_more).
var ErrRowsUnavailable = errors.New("statefs: rows counted at this offset cannot be served")

// ReadOptions bounds a Read beyond offset/limit.
type ReadOptions struct {
	// MaxBytes bounds one page's ESTIMATED size (estimateRecordBytes, not
	// a JSON encoding — see that function on what it undercounts): rows are
	// taken in order until the next one would not fit, and the page ends
	// there with HasMore/NextOffset carrying the rest. This is the
	// READ_MAX_BYTES response cap (2026-09-18 incident, RFC-0022 §6.3).
	// Whole rows only, never a split one; and at least one row is always
	// returned when one was asked for and available, even if that row alone
	// exceeds MaxBytes — otherwise a namespace with an oversized row would
	// page forever. 0 = unbounded (identical to Read).
	MaxBytes int64
}

// ReadWithOptions is Read with an additional response-byte budget (see
// ReadOptions). Read(ctx, ns, offset, limit) keeps working unchanged for
// every existing caller; this is the opt-in variant a route that wants the
// byte cap takes instead.
func (e *Engine) ReadWithOptions(
	ctx context.Context,
	namespace string,
	offset, limit int64,
	opts ReadOptions) (*types.ReadResult, error) {
	done, err := e.enter()
	if err != nil {
		return nil, err
	}

	defer done()
	result, err := e.readRowsBounded(ctx, namespace, offset, limit, opts.MaxBytes)
	if err != nil {
		return nil, err
	}

	// A page with no rows that still says HasMore is the one answer a paging
	// client cannot act on: `while has_more: offset = next_offset` spins
	// forever on it, and a Scan that reads an empty page as "past the head"
	// silently drops every row after it. readRowsBounded can produce it when
	// the manifest counts rows that no block or segment will serve at this
	// offset: for a moment while a seal is in flight, or for good when a
	// namespace is damaged (seen on the kind rig 2026-09-19 after a fork
	// truncation: total_rows 92,000, no row readable). Either way the honest
	// answer is a refusal, so the caller retries or surfaces it. Only this
	// client-facing entry point refuses; readRows keeps its old answer for
	// the engine's own callers (index replay, Profile).
	if len(result.Records) == 0 && result.HasMore {
		return nil, fmt.Errorf("%w: namespace %s offset %d of %d", ErrRowsUnavailable, namespace, offset, result.TotalRows)
	}

	return result, nil
}

// readRows is Read without the closed-gate, for callers that already hold
// it: the index replay runs inside an append or an open and must not take
// the gate a second time while Close may be waiting on it. Unbounded by
// bytes — see readRowsBounded.
func (e *Engine) readRows(
	ctx context.Context,
	namespace string,
	offset, limit int64) (*types.ReadResult, error) {
	return e.readRowsBounded(ctx, namespace, offset, limit, 0)
}

// readRowsBounded is readRows plus an optional response-byte budget
// (maxBytes <= 0 = unbounded, exactly readRows's original behavior).
//
// The budget is applied to each batch of records as it arrives (takeBounded)
// rather than to whole batches: a block read or a tail read answers up to
// `remaining` rows in ONE call, so a budget that only decided whether to ask
// for a NEXT batch would let the first batch alone be as large as the row
// clamp allows — 4,096 rows of whatever size they happen to be, which is not
// a byte budget at all. takeBounded instead stops at the last row that fits
// (always keeping at least one, RFC-0022 §6.3) and `remaining = 0` then
// reuses the loop's existing exit path, so HasMore/NextOffset are computed
// from `cur` exactly as they are for any other short page.
func (e *Engine) readRowsBounded(
	ctx context.Context,
	namespace string,
	offset, limit, maxBytes int64) (*types.ReadResult, error) {
	totalRows, err := e.logicalRowCount(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("get row count: %w", err)
	}
	if offset >= totalRows || limit <= 0 {
		return &types.ReadResult{TotalRows: totalRows, HasMore: false, NextOffset: totalRows}, nil
	}

	// Rows below the watermark live in immutable Parquet blocks; rows at/above it
	// live in the unsealed tail (pending + active memtables). We re-resolve the view
	// on each step so a concurrent seal — which moves rows from a memtable into a
	// committed block between iterations — cannot make us skip or duplicate rows:
	// whatever was just sealed is read from blocks on the next pass (the block is
	// committed before the segment leaves the view). Blocks are immutable and only
	// appended, so a read-forward loop is always contiguous from `cur`.
	var result []types.Record
	remaining := limit
	cur := offset
	tailRetry := 0           // bounded re-resolves when a segment is retired out from under us
	var estimatedBytes int64 // running estimate of result's size; only tracked when maxBytes > 0
	for remaining > 0 && cur < totalRows {
		view := e.loadView(namespace)
		seg := view.segmentFor(cur)

		if seg == nil {
			// History: read sealed blocks, bounded by the first unsealed row so a single
			// block listing never crosses into a memtable's range.
			rangeEnd := cur + remaining - 1
			if wm := view.watermark(); rangeEnd > wm-1 {
				rangeEnd = wm - 1
			}
			if rangeEnd < cur {
				break // cur is at/above the watermark but no segment owns it (transient)
			}
			blocks, err := e.manifest.ListBlocksInRange(ctx, namespace, cur, rangeEnd)
			if err != nil {
				return nil, fmt.Errorf("list blocks in range: %w", err)
			}
			if len(blocks) == 0 {
				break // no block covers cur
			}
			progressed := false
			for _, block := range blocks {
				if remaining <= 0 {
					break
				}
				blockOffset := int64(0)
				if cur > block.RowStart {
					blockOffset = cur - block.RowStart
				}
				blockLimit := remaining
				if available := int64(block.RowCount) - blockOffset; blockLimit > available {
					blockLimit = available
				}
				// Under a byte budget, decode a block in batches: takeBounded
				// trims AFTER rows are decoded, so asking a block for all of
				// `remaining` would decode up to the row clamp's worth of rows
				// (4,096 rows of 256 KiB is a gigabyte) to keep a few of them.
				// A short batch ends this listing and the outer loop re-lists
				// from cur, so the next batch resumes inside the same block.
				batchCapped := maxBytes > 0 && blockLimit > boundedReadBatchRows
				if batchCapped {
					blockLimit = boundedReadBatchRows
				}
				// readBlockRecords prefers reading THROUGH the block's open
				// file (no full-block byte load, no budget involved) and
				// only falls back to readBlockData's byte-loading path —
				// which the budget guards — when no local file is
				// available. See readBlockRecords's doc comment.
				records, err := e.readBlockRecords(ctx, block, blockOffset, blockLimit)
				if err != nil {
					return nil, fmt.Errorf("read block %s: %w", block.ID, err)
				}
				if len(records) == 0 {
					break
				}
				taken, bytesTaken := takeBounded(records, len(result) == 0, estimatedBytes, maxBytes)
				estimatedBytes += bytesTaken
				result = append(result, records[:taken]...)
				remaining -= int64(taken)
				cur = block.RowStart + blockOffset + int64(taken)
				progressed = true
				if taken < len(records) {
					remaining = 0 // the byte budget ended this page — see readRowsBounded's doc comment
				}
				if batchCapped {
					break // this block has more rows: re-list from cur rather than step to the next block
				}
			}
			if !progressed {
				break
			}
			continue
		}

		// Unsealed tail: serve from the owning segment — resident memtable, or pread
		// from the WAL if it has been evicted under the WAL-floor (§6.13).
		tailRecords, err := seg.readRange(cur, remaining)
		if err != nil {
			return nil, fmt.Errorf("read unsealed tail: %w", err)
		}
		if len(tailRecords) == 0 {
			// segmentFor said this segment owns `cur`, but it returned no rows — the
			// segment was retired (sealed) under us between the view load and the read;
			// its rows are now a committed block. Re-resolve against the fresh
			// view/manifest. Bound the retries so a genuine empty can't spin forever.
			if tailRetry < 8 {
				tailRetry++
				continue
			}
			break
		}
		tailRetry = 0
		taken, bytesTaken := takeBounded(tailRecords, len(result) == 0, estimatedBytes, maxBytes)
		estimatedBytes += bytesTaken
		result = append(result, tailRecords[:taken]...)
		remaining -= int64(taken)
		cur += int64(taken)
		if taken < len(tailRecords) {
			remaining = 0 // the byte budget ended this page — see readRowsBounded's doc comment
		}
	}

	total, err := e.logicalRowCount(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("get row count: %w", err)
	}
	hasMore := cur < total
	nextOffset := cur
	if !hasMore {
		nextOffset = total
	}
	return &types.ReadResult{
		Records:    result,
		TotalRows:  total,
		HasMore:    hasMore,
		NextOffset: nextOffset,
	}, nil
}

// Schema returns the namespace's column schema, read from its most recent
// sealed block. A namespace with no sealed blocks — including one whose rows
// are all still in the unsealed WAL tail — returns an empty schema, not an
// error.
func (e *Engine) Schema(ctx context.Context, namespace string) (*types.Schema, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	blocks, err := e.manifest.ListBlocks(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("list blocks: %w", err)
	}

	if len(blocks) == 0 {
		return &types.Schema{Namespace: namespace}, nil
	}

	// Read schema from the most recent block (likely has the most complete
	// schema). A schema read only ever touches the parquet FOOTER, so it
	// takes the same file-backed path as a sealed-block read: readSchemaAt
	// costs a handful of bytes at the end of the file when a local one is
	// available, never the block's full size.
	lastBlock := blocks[len(blocks)-1]
	columns, err := e.readSchemaColumns(ctx, lastBlock)
	if err != nil {
		return nil, fmt.Errorf("read schema: %w", err)
	}

	return &types.Schema{
		Namespace: namespace,
		Columns:   columns,
	}, nil
}

// readBlockRecords answers up to limit records at offset within block. It
// prefers reading THROUGH the block's OPEN FILE on local disk (
// readBlockFileRecords) over loading the block's bytes into one slice
// first — see readBlockFileRecords's doc comment for why that, not the
// byte-loading efficiency of readBlockData, is what actually fixed the
// 2026-09-18 OOM incident. Falls back to readBlockData's byte-loading path
// — under the block-load memory budget — only when no local file is
// available: an in-memory cache hit, or a direct tier read that never gets
// staged to disk (S3 with the disk cache disabled, or a mid-flight
// eviction race).
func (e *Engine) readBlockRecords(ctx context.Context, block *types.Block, offset, limit int64) ([]types.Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if records, handled, err := e.readBlockFileRecords(ctx, block, offset, limit); handled {
		return records, err
	}

	// A canceled context is not a reason to try the byte path: ensureLocal
	// answers ctx.Err() for an S3 block whose fetch the caller abandoned, and
	// openLocalBlockFile cannot tell that apart from "no local file", so
	// without this check a client that hung up would be answered by loading
	// the block's bytes whole — the very allocation this path exists to
	// avoid.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, release, err := e.readBlockData(ctx, block)
	if err != nil {
		return nil, err
	}
	defer release()

	return e.reader.ReadBlock(data, offset, limit)
}

// readBlockFileRecords is readBlockRecords' file-backed path: when
// ensureLocal resolves a path that can actually be opened, it reads
// offset/limit rows straight off that OPEN FILE (parquet.Reader.
// ReadBlockAt) — goparquet only reads the footer and the specific pages a
// row's columns live in, so peak memory is bounded by what the read
// actually touches, never the block's full size. Measured: opening
// goparquet over the WHOLE block loaded into memory first keeps each
// read's buffer reachable past the read, so the heap ratchets upward under
// a steady poll — reading through the file instead avoids the load
// altogether (see ReadBlockAt's doc comment for the numbers). handled=false
// means no usable local file existed (a cache
// hit is checked separately, by readBlockRecords calling readBlockData
// next) and the caller must fall back to the byte-loading path; handled is
// true for every other outcome, success or error, because a failure past
// this point (a corrupt file, a parse error) is not "try the byte path
// instead", it is a real error to surface.
//
// An S3-tier block's local copy is PINNED for the read's whole duration
// (e.diskCache.Pin/Unpin — the same protection MaterializeLocal already
// uses while streaming blocks to a query engine, materialize.go): pinning
// stops the disk cache from evicting the file out from under an in-progress
// read. The pin is taken BEFORE ensureLocal runs (Pin on a not-yet-cached
// path is valid and still protects it), closing the race between
// ensureLocal returning a path and this function's os.Open of it. Once
// os.Open has succeeded, the race for the REST of the read is closed by an
// ordinary POSIX guarantee instead: an unlink (which is what eviction
// does, os.Remove) does not invalidate an already-open file descriptor on
// Linux — the inode and its data stay reachable through that fd until it
// is closed, even though the directory entry is gone. This function relies
// on that guarantee for every read, not just the S3/pinned one — a
// LOCAL-tier block is never in the disk cache and so is never evicted this
// way, but the running compactor CAN replace/tombstone a local block's
// file while a read holds it open, and the same fd-survives-unlink
// property is what keeps that read safe too.
func (e *Engine) readBlockFileRecords(ctx context.Context, block *types.Block, offset, limit int64) (records []types.Record, handled bool, err error) {
	if block.Tier == types.TierS3 && e.diskCache != nil {
		e.diskCache.Pin(block.Path)
		defer e.diskCache.Unpin(block.Path)
	}

	f, size, handled, err := e.openLocalBlockFile(ctx, block)
	if !handled {
		return nil, false, nil
	}
	defer f.Close()

	records, err = e.reader.ReadBlockAt(f, size, offset, limit)
	return records, true, err
}

// openLocalBlockFile resolves a block's local file via ensureLocal and
// opens it, answering its size. handled=false means no usable local file
// existed (ensureLocal failed, or the resolved path could not be opened or
// stat'd) and the caller must fall back to the byte-loading path — the
// piece readBlockFileRecords and readSchemaFileColumns share of the
// pin/open/handled contract readBlockFileRecords's doc comment describes
// in full (the pin lives in each caller, not here, because it must stay
// held for the WHOLE read, past this function's return).
func (e *Engine) openLocalBlockFile(ctx context.Context, block *types.Block) (f *os.File, size int64, handled bool, err error) {
	path, err := e.ensureLocal(ctx, block)
	if err != nil {
		return nil, 0, false, nil // ensureLocal itself failed — let the byte path try
	}

	f, err = os.Open(path)
	if err != nil {
		return nil, 0, false, nil // not staged/present locally — fall back
	}

	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, false, nil
	}

	return f, info.Size(), true, nil
}

// readSchemaColumns is readBlockRecords for Schema: reads a block's column
// layout through its open file when one is available (readSchemaFileColumns)
// — a schema read only ever touches the parquet footer, so this costs a
// handful of bytes at the end of the file — falling back to readBlockData's
// byte-loading path on the same terms readBlockRecords does.
func (e *Engine) readSchemaColumns(ctx context.Context, block *types.Block) ([]types.ColumnInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if columns, handled, err := e.readSchemaFileColumns(ctx, block); handled {
		return columns, err
	}

	// See readBlockRecords: a canceled context must not fall through to the
	// byte-loading path.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	data, release, err := e.readBlockData(ctx, block)
	if err != nil {
		return nil, err
	}
	defer release()

	return e.reader.ReadSchema(data)
}

// readSchemaFileColumns is readBlockFileRecords for a schema read — see
// its doc comment for the pin/open/handled contract, which this mirrors
// exactly.
func (e *Engine) readSchemaFileColumns(ctx context.Context, block *types.Block) (columns []types.ColumnInfo, handled bool, err error) {
	if block.Tier == types.TierS3 && e.diskCache != nil {
		e.diskCache.Pin(block.Path)
		defer e.diskCache.Unpin(block.Path)
	}

	f, size, handled, err := e.openLocalBlockFile(ctx, block)
	if !handled {
		return nil, false, nil
	}
	defer f.Close()

	columns, err = e.reader.ReadSchemaAt(f, size)
	return columns, true, err
}

// decodeProfile decodes a stored profile with its sample rows' numbers
// exact: UseNumber, then types.ReadNumbers, so an integer beyond 2^53 in a
// sample row is not rounded. It is a read of stored data, so it never
// refuses a number (a whole float64 of 1e19 is stored as
// 10000000000000000000 and reads back as that float64).
func decodeProfile(profileJSON string) (*types.NamespaceProfile, error) {
	decoder := json.NewDecoder(strings.NewReader(profileJSON))
	decoder.UseNumber()

	var p types.NamespaceProfile
	if err := decoder.Decode(&p); err != nil {
		return nil, fmt.Errorf("unmarshal profile: %w", err)
	}

	for _, row := range p.SampleRows {
		types.ReadNumbers(row)
	}

	return &p, nil
}

// Profile returns column statistics and a data sample for a namespace.
// It first checks for a pre-computed profile (generated during compaction).
// If none exists, it computes one on-demand from the first 1000 rows.
func (e *Engine) Profile(ctx context.Context, namespace string) (*types.NamespaceProfile, error) {
	if err := ValidateNamespace(namespace); err != nil {
		return nil, err
	}

	// Try pre-computed profile first.
	profileJSON, _, err := e.manifest.GetProfile(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("get profile: %w", err)
	}
	if profileJSON != "" {
		return decodeProfile(profileJSON)
	}

	// No pre-computed profile — compute on-demand from the first 1000 rows.
	result, err := e.Read(ctx, namespace, 0, 1000)
	if err != nil {
		return nil, fmt.Errorf("read for profile: %w", err)
	}

	schema, err := e.Schema(ctx, namespace)
	if err != nil {
		return nil, fmt.Errorf("schema for profile: %w", err)
	}

	computer := profile.NewComputer()
	p := computer.Compute(result.Records, schema.Columns)
	p.Namespace = namespace
	p.TotalRows = result.TotalRows
	p.UpdatedAt = time.Now().UTC()

	return p, nil
}

// readBlockData reads the raw parquet bytes for a block WHOLE, admitted
// under the engine's block-load memory budget (budget.go), and returns a
// release func the caller must call once it is DONE with the bytes (after
// ReadBlock or ReadSchema has produced its output from them) — not when
// readBlockData itself returns, because releasing early would let a
// concurrent load's TryAcquire succeed as though these bytes had already
// left memory. A disabled budget (Config.BlockLoadBudgetBytes == 0) or a
// cache hit answers a no-op release, so every caller must call it
// unconditionally rather than checking whether it matters.
//
// This is the FALLBACK path: readBlockRecords and readSchemaColumns
// (below) prefer reading a block THROUGH ITS OPEN FILE, never loading its
// bytes into one slice at all, and only call readBlockData when no local
// file is available — an in-memory cache hit, or a direct tier read that
// never gets staged to disk (S3 with the disk cache disabled, or a
// mid-flight eviction race). Wherever the byte size is knowable ahead of
// the read (os.Stat for a local file, TierStorage.Size for a direct tier
// read) the bytes are loaded with one right-sized allocation (readSized)
// instead of io.ReadAll's geometrically-growing buffer, which — ending at
// N bytes — has allocated some MULTIPLE of N along the way.
func (e *Engine) readBlockData(ctx context.Context, block *types.Block) ([]byte, func(), error) {
	return e.loadBlockData(ctx, block, true)
}

// readBlockDataUnbudgeted is readBlockData without the block-load memory
// budget — used only by ReadBlockFile (bootstrap.go): the bootstrap
// transfer a joining cluster member uses to fetch another's sealed blocks
// (P10). Refusing it would stall a cluster join rather than protect the
// member — the same reasoning pkg/compaction's own unbudgeted reader uses
// for compaction (compactor.go), and RFC-0022 Q4 leaves both open.
//
// This load is not budgeted. It relies on the feed port being reachable
// only by the group's members and the query service (SECURITY.md,
// Deployment requirements).
func (e *Engine) readBlockDataUnbudgeted(ctx context.Context, block *types.Block) ([]byte, error) {
	data, _, err := e.loadBlockData(ctx, block, false)
	return data, err
}

// loadBlockData is readBlockData's and readBlockDataUnbudgeted's shared
// implementation. It prefers the in-memory hot tier (if enabled — a cache
// hit is already bounded by MemCacheMaxSize and allocates nothing new, so
// it bypasses the budget regardless of budgeted), then the local disk
// cache (for S3 blocks), and finally a direct tier read.
//
// ACCOUNTING HOLE, stated rather than fixed: when the in-memory tier is
// enabled, a load that misses it Puts its bytes into the cache and then
// releases the budget. Those bytes stay resident with nothing charged for
// them, so the member's real block-byte residency is the budget PLUS the
// cache. The cache's own ceiling is a BLOCK COUNT, not bytes
// (MemCacheMaxSize, 100 by default), so that sum is not a number an
// operator can compute from the budget alone. What keeps this safe today is
// that the tier is OFF unless Config.MemCacheEnabled is set, which nothing
// under deploy/ sets and no member enables: on the member the cache is nil
// and this branch never runs. Turning it on is the thing that would need
// the budget to own the cache's eviction — a larger change than this one,
// and a prerequisite for enabling the hot tier on a member.
func (e *Engine) loadBlockData(ctx context.Context, block *types.Block, budgeted bool) ([]byte, func(), error) {
	if e.cache != nil {
		if data := e.cache.Get(block.Path); data != nil {
			return data, noopRelease, nil
		}
	}

	// Serve from local disk: an authoritative LOCAL block, or an S3 block staged
	// into the disk cache (fetched from S3 once on a miss).
	if path, err := e.ensureLocal(ctx, block); err == nil {
		data, release, rerr := e.readLocalBlockFile(block, path, budgeted)
		if rerr == nil {
			if e.cache != nil {
				e.cache.Put(block.Path, data)
			}
			return data, release, nil
		}
		if isLoadBudgetError(rerr) {
			// This block can never (or not right now) be admitted — retrying
			// via a direct tier read below would just repeat the same
			// refusal (or, worse, spend an S3 round trip first).
			return nil, nil, rerr
		}
		// Local read failed for some other reason (e.g. evicted between
		// staging and read) — fall through to a direct tier read below.
	}

	tierStorage := e.local
	if block.Tier == types.TierS3 && e.s3 != nil {
		tierStorage = e.s3
	}

	return e.readBlockFromTier(ctx, block, tierStorage, budgeted)
}

// acquireLoadBudget consults the block-load memory budget when budgeted is
// true, or always admits with a no-op release when it is false — see
// readBlockDataUnbudgeted for the one caller that passes false and why.
func (e *Engine) acquireLoadBudget(blockID string, size int64, budgeted bool) (func(), error) {
	if !budgeted {
		return noopRelease, nil
	}

	return e.loadBudget.acquire(blockID, size, ReadHolder{})
}

// AcquireReadBytes charges size bytes that a read is about to hold in
// memory — not block data, but what rides the same budget: an index
// range's posting list, for one (PERF-5). label names the holder in the
// refusal. Refused with the block-load budget's own errors
// (ErrOverMemoryBudget, ErrBlockExceedsBudget), which every read route
// already maps; the release must be called once the bytes are gone.
func (e *Engine) AcquireReadBytes(label string, size int64) (func(), error) {
	return e.loadBudget.acquire(label, size, ReadHolder{})
}

// AcquireTailBytes charges a live-tail batch to the block-load budget and
// to the identity and tenant shares. An empty identity or tenant is not
// counted against that share. The release must be called once the batch
// is flushed or the reader is gone. The errors are the block-load budget's
// own errors.
func (e *Engine) AcquireTailBytes(size int64, identity, tenant string) (func(), error) {
	return e.loadBudget.acquire("events", size, ReadHolder{Identity: identity, Tenant: tenant})
}

// TailShareAllows reports whether a tail charge of size would pass the
// identity share and the tenant share. It does not take the charge and it
// does not look at the member semaphore. An empty identity or tenant is
// not in that share. A disabled budget allows the charge.
func (e *Engine) TailShareAllows(size int64, identity, tenant string) bool {
	if e == nil || e.loadBudget == nil {
		return true
	}

	return e.loadBudget.shareAllows(size, ReadHolder{Identity: identity, Tenant: tenant})
}

// IndexRangeCap is the effective Config.IndexMaxRangePostings: what a
// route charges the budget for before an index range runs.
func (e *Engine) IndexRangeCap() int {
	if e.config.IndexMaxRangePostings > 0 {
		return e.config.IndexMaxRangePostings
	}

	return index.DefaultMaxRangePostings
}

// readLocalBlockFile reads a block already staged at path on local disk — an
// authoritative LOCAL-tier block, or an S3-tier block ensureLocal has
// fetched into the disk cache. os.Stat gives the exact byte size before the
// read, so the load budget is charged the real weight and readSized
// allocates exactly once, right-sized.
func (e *Engine) readLocalBlockFile(block *types.Block, path string, budgeted bool) ([]byte, func(), error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}

	release, err := e.acquireLoadBudget(block.ID, info.Size(), budgeted)
	if err != nil {
		return nil, nil, err
	}

	f, err := os.Open(path)
	if err != nil {
		release()
		return nil, nil, err
	}
	defer f.Close()

	data, err := readSized(f, info.Size())
	if err != nil {
		release()
		return nil, nil, err
	}

	return data, release, nil
}

// readBlockFromTier reads a block's bytes directly from tierStorage — the
// path taken for a LOCAL-tier block (ensureLocal always resolves those to a
// local path, so this exists mainly for an S3 block that could not be
// staged) and for an S3-tier block when ensureLocal's staged copy could not
// be read. TierStorage.Size gives the byte count up front so the load is
// budgeted BEFORE opening the read stream (a refused load never pays for
// the S3 GET) and readSized reads it in one right-sized allocation. When
// Size itself fails — a transient tier error, not a client-driven pattern —
// the load proceeds UNBUDGETED via io.ReadAll regardless of the budgeted
// flag: the budget cannot weigh what it cannot measure, and refusing
// outright over a tier hiccup would be worse than the rare unbounded read.
func (e *Engine) readBlockFromTier(ctx context.Context, block *types.Block, tierStorage types.TierStorage, budgeted bool) ([]byte, func(), error) {
	size, sizeErr := tierStorage.Size(ctx, block.Path)
	if sizeErr != nil {
		return e.readBlockFromTierUnbudgeted(ctx, block, tierStorage)
	}

	release, err := e.acquireLoadBudget(block.ID, size, budgeted)
	if err != nil {
		return nil, nil, err
	}

	rc, err := tierStorage.Read(ctx, block.Path)
	if err != nil {
		release()
		return nil, nil, fmt.Errorf("read from %s: %w", block.Tier, err)
	}
	defer rc.Close()

	data, err := readSized(rc, size)
	if err != nil {
		release()
		return nil, nil, fmt.Errorf("read data: %w", err)
	}

	if e.cache != nil {
		e.cache.Put(block.Path, data)
	}
	return data, release, nil
}

// readBlockFromTierUnbudgeted is readBlockFromTier's fallback when the
// tier could not report the block's size up front — see its doc comment.
func (e *Engine) readBlockFromTierUnbudgeted(ctx context.Context, block *types.Block, tierStorage types.TierStorage) ([]byte, func(), error) {
	rc, err := tierStorage.Read(ctx, block.Path)
	if err != nil {
		return nil, nil, fmt.Errorf("read from %s: %w", block.Tier, err)
	}
	defer rc.Close()

	data, err := io.ReadAll(rc)
	if err != nil {
		return nil, nil, fmt.Errorf("read data: %w", err)
	}

	if e.cache != nil {
		e.cache.Put(block.Path, data)
	}
	return data, noopRelease, nil
}

// readSized reads exactly size bytes from r via io.ReadFull, one
// allocation. io.ReadAll instead grows its buffer geometrically as it
// reads, so — even ending at the same N bytes — it has allocated some
// multiple of N along the way; for a large block that overshoot is exactly
// the extra memory the 2026-09-18 incident had no bound on.
func readSized(r io.Reader, size int64) ([]byte, error) {
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, err
	}

	return data, nil
}

// takeBounded answers how many of records fit under a response-byte budget
// of maxBytes given alreadyBytes already gathered on this page, plus the
// estimated bytes those taken rows add. maxBytes <= 0 takes them all, which
// is Read's unbounded contract unchanged.
//
// pageEmpty says no row has been taken for this page yet, and when it is
// true the FIRST record is taken whatever it costs: RFC-0022 §6.3 requires
// a read with a row to answer at least one whole row even when that row
// alone exceeds the budget, because otherwise a namespace holding a row
// larger than the budget would page forever and no client loop reading
// has_more would ever terminate. Rows are never split; the caller stops the
// page when fewer than all of them were taken.
// boundedReadBatchRows is how many rows a byte-budgeted read decodes from a
// sealed block at a time (see readRowsBounded). A var so a test can shrink it.
var boundedReadBatchRows int64 = 256

func takeBounded(records []types.Record, pageEmpty bool, alreadyBytes, maxBytes int64) (taken int, bytesTaken int64) {
	if maxBytes <= 0 {
		return len(records), 0
	}

	for index, record := range records {
		size := estimateRecordBytes(record)
		mustTake := pageEmpty && index == 0
		if !mustTake && alreadyBytes+bytesTaken+size > maxBytes {
			return index, bytesTaken
		}

		bytesTaken += size
	}

	return len(records), bytesTaken
}

// estimateRecordBytes cheaply and deterministically approximates one
// record's size: each key's length, plus each value's (recursing into
// nested maps and slices; 8 bytes stands in for every number or bool, the
// same as a float64/int64 word). This UNDERCOUNTS the record's actual JSON
// encoding — it does not count quotes, colons, commas, braces, or escaping
// — which is fine for a response-size budget meant to bound growth, not
// measure it exactly; the alternative, json.Marshal-ing every record to
// measure it, would cost more than sending the response.
func estimateRecordBytes(record types.Record) int64 {
	var total int64
	for key, value := range record {
		total += int64(len(key))
		total += estimateValueBytes(value)
	}

	return total
}

// estimateValueBytes is estimateRecordBytes for one value.
func estimateValueBytes(value any) int64 {
	switch v := value.(type) {
	case nil:
		return 0
	case string:
		return int64(len(v))
	case []byte:
		return int64(len(v))
	case []float32:
		// A vector column: each element is a number in the JSON response,
		// not one 8-byte word for the whole slice.
		return int64(len(v)) * 8
	case []float64:
		return int64(len(v)) * 8
	case map[string]any:
		var total int64
		for key, element := range v {
			total += int64(len(key))
			total += estimateValueBytes(element)
		}
		return total
	case []any:
		var total int64
		for _, element := range v {
			total += estimateValueBytes(element)
		}
		return total
	default:
		// Every number and bool kind (float64/float32/int*/uint*/bool) —
		// there is no cheaper-than-a-type-switch way to enumerate them all,
		// and anything else unrecognized is charged the same 8-byte word
		// rather than 0, so an unknown shape cannot be undercounted to zero.
		return 8
	}
}

// ensureLocal makes a block's parquet available as a local file and returns its
// path. LOCAL-tier blocks resolve directly to their authoritative on-disk path.
// S3-tier blocks are served from the disk cache, fetching from S3 exactly once
// on a miss. Shared by readBlockData (read path) and MaterializeLocal
// (materialize.go).
//
// The S3->disk fetch runs under a DETACHED context (not the caller's), so a
// client or gateway timeout on the requesting query cannot abort and discard an
// in-flight download — the cache must converge even for a state whose full
// download exceeds the request deadline. Concurrent fetches of the same block
// are collapsed via singleflight; DoChan lets each caller abandon on its OWN
// context while the shared download keeps running in the background and still
// populates the cache (so a retry hits a warm cache).
func (e *Engine) ensureLocal(ctx context.Context, block *types.Block) (string, error) {
	full := e.localBlockPath(block)
	if block.Tier != types.TierS3 || e.s3 == nil || e.diskCache == nil {
		return full, nil
	}

	if e.diskCache.Has(block.Path) {
		e.diskCache.Touch(block.Path)
		return full, nil
	}

	ch := e.inflight.DoChan(block.ID, func() (interface{}, error) {
		fetchCtx, cancel := context.WithTimeout(context.Background(), e.diskCacheFetchTimeout())
		defer cancel()
		return e.fetchBlockToDisk(fetchCtx, block)
	})

	select {
	case <-ctx.Done():
		// This requester gave up (e.g. its HTTP request was canceled). The
		// background download continues and will still populate the cache.
		return "", ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return "", res.Err
		}
		e.diskCache.Touch(block.Path)
		return full, nil
	}
}

// fetchBlockToDisk streams one S3 block to its local cache path and records it
// in the disk cache. Runs under a detached context (see ensureLocal). Logs
// progress so a long cold materialize is observable in the logs.
//
// RFC-0029 C3 step 9: a fill runs on the read path, without the namespace
// lock, for as long as the download takes. A DeleteNamespace that runs
// meanwhile removes <LocalPath>/<ns>, and the fill would then write the
// block back under it and register it in the disk cache, so a deleted
// namespace reappears on disk. The fill takes a delete token at the start,
// stages the download beside the block path, and renames it into place and
// registers it only if no delete began since (deletegen.go); otherwise it
// removes the staged file and fails with ErrNamespaceDeleted.
func (e *Engine) fetchBlockToDisk(ctx context.Context, block *types.Block) (interface{}, error) {
	token := e.DeleteToken(block.Namespace)
	full := e.localBlockPath(block)
	// A racing fetch may have populated it between the caller's Has() check and
	// entering the singleflight.
	if e.diskCache.Has(block.Path) {
		return full, nil
	}

	start := time.Now()
	e.logger.Info("disk cache: staging S3 block",
		"namespace", block.Namespace, "block_id", block.ID, "rows", block.RowCount)

	rc, err := e.s3.Read(ctx, block.Path)
	if err != nil {
		return nil, fmt.Errorf("read from s3: %w", err)
	}
	tmp, n, werr := e.stageLocalFile(ctx, block.Path, rc) // a partial file is removed there
	rc.Close()
	if werr != nil {
		e.logger.Warn("disk cache: staging S3 block failed",
			"block_id", block.ID, "elapsed_ms", time.Since(start).Milliseconds(), "error", werr)
		return nil, fmt.Errorf("cache block to disk: %w", werr)
	}
	if e.beforeCommit != nil {
		e.beforeCommit("fill")
	}

	err = e.commitIfUnchanged(block.Namespace, token, func() error {
		if err := e.renameIntoPlace(tmp, block.Path); err != nil {
			return fmt.Errorf("cache block to disk: %w", err)
		}

		e.diskCache.Add(block.Path, n)
		return nil
	})
	if err != nil {
		e.discardLocalFile(tmp)
		return nil, err
	}

	e.logger.Info("disk cache: staged S3 block",
		"block_id", block.ID, "bytes", n, "elapsed_ms", time.Since(start).Milliseconds())
	return full, nil
}

// diskCacheFetchTimeout caps how long a single detached S3->disk block fetch may
// run. Falls back to 10m when unset.
func (e *Engine) diskCacheFetchTimeout() time.Duration {
	if e.config.DiskCacheFetchTimeout > 0 {
		return e.config.DiskCacheFetchTimeout
	}
	return 10 * time.Minute
}

// localBlockPath returns the on-disk path where a block's parquet lives (for a
// LOCAL-tier block) or would be cached (for an S3-tier block). Shared by the
// read path here, MaterializeLocal (materialize.go), and recoverDiskCache
// (engine.go).
func (e *Engine) localBlockPath(block *types.Block) string {
	return filepath.Join(e.config.LocalPath, block.Path)
}
