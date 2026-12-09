// Package access is the P14 query ACCESS LAYER: the seam between the SQL
// executor (DuckDB today) and the storage substrate. It assembles, per
// query, the list of LOCAL Parquet block files (cached once, LRU-evicted)
// plus the WAL-tail JSONL — and answers the as_of head/term the view
// represents.
//
// Every seam is a PORT (P14 §3b): improving the design later means
// swapping an implementation, never reshaping the layer.
package access

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/quantumwake/statefs/pkg/diskcache"
)

// Member is the access layer's view of one replication-group member —
// enough for read placement and fetching (deliberately not the cluster
// package's type: the layer stays dependency-light).
type Member struct {
	ID       string
	Role     string // "PRIMARY" | "REPLICA"
	Status   string // "ACTIVE" | ...
	Lag      int64  // rows behind the group head
	GRPCAddr string // feed address (manifest + block fetch)
	ScanURL  string // HTTP control URL (tail scan)
}

// BlockRef identifies one sealed, immutable block of a namespace.
type BlockRef struct {
	ID       string
	RowStart int64
	RowEnd   int64
	Bytes    int64
}

// Manifest is a namespace's sealed-block state at a moment: blocks cover
// [0, Watermark); the WAL tail is [Watermark, Head). The TERM is not the
// member's to answer — it arrives from the directory (the authority) via
// OpenView.
type Manifest struct {
	Blocks    []BlockRef
	Watermark int64
}

// ReadPlacement picks the member that serves a namespace's reads
// (manifest, tail scan, block fetch). Swappable per deployment — and,
// via a future directory hint, per namespace.
type ReadPlacement interface {
	Pick(ns string, members []Member) (Member, error)
}

// BlockSource fetches manifest + block bytes from wherever blocks live
// (v1: the pinned member's feed; futures: S3 tier, gated socket, peer
// query member).
type BlockSource interface {
	Manifest(ctx context.Context, m Member, ns string) (Manifest, error)
	// FetchBlock writes the block VERBATIM to destPath (temp+rename —
	// a present file is a complete file).
	FetchBlock(ctx context.Context, m Member, ns string, ref BlockRef, destPath string) error
}

// TailSource materializes the WAL tail [from, head) as JSONL at destPath
// and reports the head it reached (v1: a bounded positional scan through
// the pinned member's HTTP API).
//
// Head answers the same head WITHOUT materializing anything. It exists for
// the one view that skips the tail (OpenViewForPositions, when no resolved
// position reaches the watermark): the as_of contract must still name the
// namespace's TRUE head, and the snapshot manifest does not carry one —
// it reports only the watermark, the first row the blocks do not cover.
// Answering the watermark there would under-report the head on every
// filtered query, which is the number RFC-0018 §4 has readers compare
// filtered_by.built_through against.
type TailSource interface {
	WriteTail(ctx context.Context, m Member, ns string, from int64, destPath string) (head int64, err error)
	Head(ctx context.Context, m Member, ns string) (int64, error)
}

// View is what a query binds: local files + the honesty contract.
type View struct {
	BlockFiles []string // cached Parquet paths, position order

	// Blocks are the manifest entries BEHIND BlockFiles — one for one, in
	// the same order. A filtered query prunes by [RowStart, RowEnd] and
	// derives each file's row offset from RowStart (RFC-0018 §4) without a
	// second manifest round trip.
	Blocks []BlockRef

	// SealedBlocks is how many sealed blocks the namespace's manifest
	// holds. A view that binds fewer (a filtered view, a schema view)
	// says so by len(Blocks) < SealedBlocks.
	SealedBlocks int

	// TailFile is the WAL-tail JSONL ("" when the tail is empty), and
	// TailStart the position its FIRST LINE holds.
	TailFile  string
	TailStart int64

	// AsOfHead is the namespace's head as the serving member reported it —
	// the honesty contract's number, NOT a function of what this view
	// happens to have fetched. A view that skipped the tail still carries
	// the true head (see viewWithoutTail). AsOfTerm is the directory's
	// term for the group, which the member is not the authority on.
	AsOfHead int64
	AsOfTerm uint64

	release func()
}

// TailWatermark is the first position the WAL tail could hold — the
// manifest watermark the tail was written from, which is the last sealed
// block's RowEnd + 1 while the block list reaches it and 0 when nothing
// is sealed. A filtered query uses it both to decide whether the tail can
// hold any of its resolved positions and to number the tail's lines
// (RFC-0018 §4).
//
// It is RECORDED by OpenView rather than re-derived from Blocks, because
// the numbering must stay right even if the block list ever stops
// reaching the watermark (a tiered-away prefix, say): the tail file's
// first line is at the watermark the tail was fetched from, and nothing
// else.
func (v *View) TailWatermark() int64 { return v.TailStart }

// Close unpins the view's blocks (eviction may proceed).
func (v *View) Close() {
	if v.release != nil {
		v.release()
	}
}

// Layer wires the ports around the shared disk LRU.
type Layer struct {
	// Root is the cache directory (wall 2's allowed_directories).
	Root string

	Placement ReadPlacement
	Blocks    BlockSource
	Tail      TailSource

	// RefreshDebounce bounds manifest re-checks (default 2s).
	RefreshDebounce time.Duration

	// FetchConcurrency bounds how many blocks of ONE namespace are fetched
	// at once (default 4). FillTimeout caps one background fill of a
	// namespace, however many queries wait on it (default 30 minutes).
	// See fill.go.
	FetchConcurrency int
	FillTimeout      time.Duration

	cache *diskcache.DiskCache

	mu   sync.Mutex
	seen map[string]*nsState // namespace → last manifest state

	fillMu  sync.Mutex
	fills   map[string]*nsFill      // namespace → its running background fill
	flights map[string]*blockFlight // cache key → the one in-flight fetch of that block
}

type nsState struct {
	manifest  Manifest
	term      uint64
	checkedAt time.Time
}

// New builds a Layer over a disk cache rooted at root. Cache keys are
// paths RELATIVE to root (diskcache semantics); capacity is the
// free-space watermark model.
//
//	root         -- cache directory (created if absent)
//	minFreeBytes -- absolute free-space floor (0 ⇒ diskcache's default)
func New(root string, minFreeBytes uint64, placement ReadPlacement, blocks BlockSource, tail TailSource) (*Layer, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}

	return &Layer{
		Root:             root,
		Placement:        placement,
		Blocks:           blocks,
		Tail:             tail,
		RefreshDebounce:  2 * time.Second,
		FetchConcurrency: defaultFetchConcurrency,
		FillTimeout:      defaultFillTimeout,
		cache:            diskcache.New(diskcache.Config{Root: root, MinFreeBytes: minFreeBytes}),
		seen:             map[string]*nsState{},
		fills:            map[string]*nsFill{},
		flights:          map[string]*blockFlight{},
	}, nil
}

// Headroom answers the bytes that may still be written beside the cache
// before its free-space watermark is reached (diskcache.Headroom). An
// export checks it before it starts and stops at it.
func (l *Layer) Headroom() (uint64, error) {
	return l.cache.Headroom()
}

// OpenView assembles the namespace's queryable file set at the current
// head: ensure every sealed block is cached locally (fetch misses), write
// the tail, pin the blocks for the view's lifetime.
//
//	members -- the namespace's group view (placement input)
//	term    -- the directory's current term for the group (fork rule input)
func (l *Layer) OpenView(ctx context.Context, ns string, members []Member, term uint64) (*View, error) {
	m, manifest, nsDir, err := l.resolveManifest(ctx, ns, members, term)
	if err != nil {
		return nil, err
	}

	return l.assemble(ctx, viewRequest{
		member:    m,
		ns:        ns,
		nsDir:     nsDir,
		blocks:    manifest.Blocks,
		sealed:    len(manifest.Blocks),
		watermark: manifest.Watermark,
		term:      term,
		withTail:  true,
	})
}

// OpenViewForPositions is OpenView narrowed to a filtered query's already
// resolved positions (RFC-0018 §4, P1): only the blocks whose
// [RowStart, RowEnd] can hold one of sortedPositions are fetched and
// pinned, and the tail is fetched only when a position reaches the
// watermark. A block or tail this leaves out is NEVER downloaded — this is
// what turns a selective filter's cold-cache cost into O(matching blocks)
// instead of O(namespace blocks); pruning what DuckDB scans afterward
// (query.survivingSources) is not enough on its own, because by then
// OpenView had already fetched and pinned everything.
//
// Narrowing what is FETCHED never narrows what is REPORTED: the view's
// AsOfHead is the namespace's true head either way (see viewWithoutTail).
//
//	sortedPositions -- ascending, deduplicated (query.sortedUnique's
//	                   contract; this method does no ordering of its own)
func (l *Layer) OpenViewForPositions(ctx context.Context, ns string, members []Member, term uint64, sortedPositions []int64) (*View, error) {
	m, manifest, nsDir, err := l.resolveManifest(ctx, ns, members, term)
	if err != nil {
		return nil, err
	}

	return l.assemble(ctx, viewRequest{
		member:    m,
		ns:        ns,
		nsDir:     nsDir,
		blocks:    survivingBlockRefs(manifest.Blocks, sortedPositions),
		sealed:    len(manifest.Blocks),
		watermark: manifest.Watermark,
		term:      term,
		withTail:  tailCouldHold(sortedPositions, manifest.Watermark),
	})
}

// OpenSchemaView is OpenView narrowed to what a column list needs, without
// fetching the namespace: the NEWEST sealed block (the highest RowEnd,
// fetched when it is not cached), every OTHER block that is already in the
// cache (never fetched for this), and the WAL tail. It answers DESCRIBE
// rows on a cold namespace with one fetch instead of all of them.
//
// DESCRIBE binds the view's read_parquet(..., union_by_name=true): DuckDB
// reads each bound block's FOOTER, never its data pages, and joins the
// columns by name. The column list is therefore the union of every bound
// block's schema plus the tail's. When every sealed block is bound (a warm
// namespace) it is the same list a query over all of rows sees. When some
// are not (a cold one), a column that ONLY those blocks carry is missing,
// and View.SealedBlocks against len(View.Blocks) tells the caller so. The
// member's own Schema reads the newest block alone, so this is never
// narrower than that.
func (l *Layer) OpenSchemaView(ctx context.Context, ns string, members []Member, term uint64) (*View, error) {
	m, manifest, nsDir, err := l.resolveManifest(ctx, ns, members, term)
	if err != nil {
		return nil, err
	}

	return l.assemble(ctx, viewRequest{
		member:    m,
		ns:        ns,
		nsDir:     nsDir,
		blocks:    l.schemaBlocks(ns, manifest.Blocks),
		sealed:    len(manifest.Blocks),
		watermark: manifest.Watermark,
		term:      term,
		withTail:  true,
	})
}

// schemaBlocks answers the blocks a schema view binds, in manifest order:
// the newest one, and every other one the cache holds now.
func (l *Layer) schemaBlocks(ns string, blocks []BlockRef) []BlockRef {
	newest := newestBlock(blocks)
	out := make([]BlockRef, 0, len(blocks))
	for _, block := range blocks {
		if block.ID == newest || l.cache.Has(blockKey(ns, block.ID)) {
			out = append(out, block)
		}
	}

	return out
}

// newestBlock answers the ID of the block with the highest RowEnd, or ""
// when nothing is sealed.
func newestBlock(blocks []BlockRef) string {
	if len(blocks) == 0 {
		return ""
	}

	newest := blocks[0]
	for _, block := range blocks[1:] {
		if block.RowEnd > newest.RowEnd {
			newest = block
		}
	}

	return newest.ID
}

// resolveManifest picks the read member, answers its current manifest
// (freshManifest's debounce + fork rule), and ensures the namespace's
// local cache directory exists — the setup OpenView and
// OpenViewForPositions share before they diverge on which blocks to fetch.
func (l *Layer) resolveManifest(ctx context.Context, ns string, members []Member, term uint64) (Member, Manifest, string, error) {
	m, err := l.Placement.Pick(ns, members)
	if err != nil {
		return Member{}, Manifest{}, "", fmt.Errorf("read placement: %w", err)
	}

	manifest, err := l.freshManifest(ctx, m, ns, term)
	if err != nil {
		return Member{}, Manifest{}, "", fmt.Errorf("manifest: %w", err)
	}

	nsDir := filepath.Join(l.Root, safeName(ns))
	if err := os.MkdirAll(nsDir, 0o755); err != nil {
		return Member{}, Manifest{}, "", fmt.Errorf("namespace cache directory: %w", err)
	}

	return m, manifest, nsDir, nil
}

// viewRequest is one assembled view's inputs: which member serves it,
// which blocks belong in it (already narrowed, for a filtered query), the
// manifest watermark its tail would start at, the directory's term, and
// whether the tail is worth materializing at all.
type viewRequest struct {
	member    Member
	ns        string
	nsDir     string
	blocks    []BlockRef
	sealed    int // blocks in the manifest (blocks may be fewer)
	watermark int64
	term      uint64
	withTail  bool
}

// assemble is OpenView and OpenViewForPositions's shared tail: cache and
// pin exactly the request's blocks, then hand off to the with-tail or
// without-tail half. watermark is always the manifest's own, whether or
// not a tail is written, so TailStart's semantics (see its doc comment)
// hold either way.
func (l *Layer) assemble(ctx context.Context, req viewRequest) (*View, error) {
	files, release, err := l.cacheBlocks(ctx, req.member, req.ns, req.blocks)
	if err != nil {
		return nil, err
	}

	if !req.withTail {
		return l.viewWithoutTail(ctx, req, files, release)
	}

	return l.viewWithTail(ctx, req, files, release)
}

// viewWithoutTail assembles the view a filtered query gets when none of
// its positions reaches the watermark: the tail is not fetched, not
// written, and not bound.
//
// The head is still ASKED FOR. Skipping the tail is an I/O decision and
// must not become an honesty one: the manifest names only the watermark
// (the first row its blocks do not cover), so reporting that as AsOfHead
// would tell every such caller the namespace is shorter than it is, and
// RFC-0018 §4 has readers compare filtered_by.built_through against
// exactly this number. TailSource.Head answers it without materializing
// anything. A member that cannot answer fails the query rather than
// answering a head this layer made up — it is the same member, over the
// same connection, that the tail scan would have used.
func (l *Layer) viewWithoutTail(ctx context.Context, req viewRequest, files []string, release func()) (*View, error) {
	head, err := l.Tail.Head(ctx, req.member, req.ns)
	if err != nil {
		release()
		return nil, fmt.Errorf("head: %w", err)
	}

	// Bad server data: a head behind the member's own watermark contradicts
	// the manifest it just served. The watermark is the defensible floor —
	// those rows are sealed in blocks this view holds.
	if head < req.watermark {
		head = req.watermark
	}

	return &View{
		BlockFiles:   files,
		Blocks:       keptRefs(req.blocks),
		SealedBlocks: req.sealed,
		TailStart:    req.watermark,
		AsOfHead:     head,
		AsOfTerm:     req.term,
		release:      release,
	}, nil
}

// viewWithTail assembles the view that binds the unsealed segment too. The
// tail file is UNIQUE TO THIS VIEW (I1 — two views on one namespace must
// never share a tail path, or a seal landing between them shifts the
// watermark under a tail whose lines are numbered from the OLDER view's
// watermark) and is removed on every exit: a failed write removes it
// before answering, an empty tail removes it here, and a bound one is
// removed by the view's release.
func (l *Layer) viewWithTail(ctx context.Context, req viewRequest, files []string, release func()) (*View, error) {
	tailPath, err := reserveTailPath(req.nsDir)
	if err != nil {
		release()
		return nil, fmt.Errorf("reserve tail file: %w", err)
	}

	head, err := l.Tail.WriteTail(ctx, req.member, req.ns, req.watermark, tailPath)
	if err != nil {
		release()
		os.Remove(tailPath)
		return nil, fmt.Errorf("tail: %w", err)
	}

	if head <= req.watermark {
		os.Remove(tailPath) // empty tail: the blocks are the whole namespace
		tailPath = ""
	}

	return &View{
		BlockFiles:   files,
		Blocks:       keptRefs(req.blocks),
		SealedBlocks: req.sealed,
		TailFile:     tailPath,
		TailStart:    req.watermark,
		AsOfHead:     head,
		AsOfTerm:     req.term,
		release: func() {
			release()
			if tailPath != "" {
				os.Remove(tailPath)
			}
		},
	}, nil
}

// keptRefs copies the block refs the view answers, so a later mutation of
// the manifest slice cannot move a bound file's row offset. The refs
// travel WITH the files, one for one: a filtered query needs each file's
// [RowStart, RowEnd] to position its rows (RFC-0018 §4).
func keptRefs(blocks []BlockRef) []BlockRef { return append([]BlockRef(nil), blocks...) }

// reserveTailPath atomically claims a unique tail-file name under nsDir
// (I1): os.CreateTemp's exclusive-create guarantees two OpenView calls
// racing on the same namespace never receive the same path, even though
// WriteTail (below) reopens it with a plain os.Create that truncates.
func reserveTailPath(nsDir string) (string, error) {
	f, err := os.CreateTemp(nsDir, "tail-*.jsonl")
	if err != nil {
		return "", err
	}

	path := f.Name()
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}

	return path, nil
}

// survivingBlockRefs answers the blocks whose [RowStart, RowEnd] can hold
// one of sorted's positions (P1) — the pre-fetch half of the same test
// query.survivingSources applies after the fact to decide which cached
// block belongs in a filtered view's union.
func survivingBlockRefs(blocks []BlockRef, sorted []int64) []BlockRef {
	surviving := make([]BlockRef, 0, len(blocks))
	for _, block := range blocks {
		if blockHoldsAny(sorted, block.RowStart, block.RowEnd) {
			surviving = append(surviving, block)
		}
	}

	return surviving
}

// blockHoldsAny reports whether sorted (ascending, deduped) holds a value
// in the INCLUSIVE range [low, high].
func blockHoldsAny(sorted []int64, low, high int64) bool {
	i := sort.Search(len(sorted), func(i int) bool { return sorted[i] >= low })
	return i < len(sorted) && sorted[i] <= high
}

// tailCouldHold reports whether sorted (ascending, deduped) holds a value
// at or past watermark — i.e. whether the tail is worth fetching at all.
func tailCouldHold(sorted []int64, watermark int64) bool {
	return sort.Search(len(sorted), func(i int) bool { return sorted[i] >= watermark }) < len(sorted)
}

// cacheBlocks makes every block in refs present locally and PINS what
// the view will read, so eviction cannot pull a file out from under a
// running query. It answers the absolute paths DuckDB binds (diskcache keys
// are ROOT-RELATIVE; DuckDB gets absolute) plus the release that unpins
// them, which the caller must run once the view is closed.
//
// The blocks a namespace does not have yet are fetched by a BACKGROUND
// FILL (fill.go) that the request only waits on: when ctx ends first, the
// query is answered with a *WarmingError and the fill goes on, so the next
// query finds the blocks cached. A query never pins a block it has not
// bound — nothing is pinned until every block is present — so a query
// that gave up holds nothing.
//
// A block that was present earlier in this call and is gone again means
// the cache cannot hold the view's blocks together: fetching it back would
// only evict another (each fill's own budget check sees only the blocks
// THAT fill landed). The call then answers ErrCacheTooSmall instead of
// re-fetching until its deadline.
func (l *Layer) cacheBlocks(ctx context.Context, m Member, ns string, refs []BlockRef) ([]string, func(), error) {
	keys := blockKeys(ns, refs)
	seen := make(map[string]bool, len(keys))
	for {
		if release, ok := l.pinAll(keys); ok {
			return l.absPaths(keys), release, nil
		}

		if err := l.notEvictedAgain(keys, seen); err != nil {
			return nil, nil, err
		}

		if err := l.awaitFill(ctx, m, ns, refs, keys); err != nil {
			return nil, nil, err
		}
	}
}

// notEvictedAgain records which keys are cached now in seen, and answers
// ErrCacheTooSmall when a key seen cached before is not cached any more.
func (l *Layer) notEvictedAgain(keys []string, seen map[string]bool) error {
	for _, key := range keys {
		if l.cache.Has(key) {
			seen[key] = true
			continue
		}

		if seen[key] {
			return fmt.Errorf("%w: block %s was evicted while the view's other blocks were being cached", ErrCacheTooSmall, filepath.Base(key))
		}
	}

	return nil
}

// blockKeys answers each block's cache key (ROOT-RELATIVE, diskcache
// semantics), in refs order.
func blockKeys(ns string, refs []BlockRef) []string {
	keys := make([]string, 0, len(refs))
	for _, ref := range refs {
		keys = append(keys, blockKey(ns, ref.ID))
	}

	return keys
}

// blockKey answers one block's cache key.
func blockKey(ns, blockID string) string {
	return filepath.Join(safeName(ns), blockID+".parquet")
}

// absPaths answers the absolute paths DuckDB binds for keys.
func (l *Layer) absPaths(keys []string) []string {
	files := make([]string, 0, len(keys))
	for _, key := range keys {
		files = append(files, filepath.Join(l.Root, key))
	}

	return files
}

// pinAll pins every key and answers the release, or unpins them all and
// answers false when one is not cached. The pin comes BEFORE the presence
// check: a block evicted between the two would otherwise be bound while
// gone. A present block is touched, so the LRU sees it as used.
func (l *Layer) pinAll(keys []string) (func(), bool) {
	pinned := make([]string, 0, len(keys))
	release := func() {
		for _, key := range pinned {
			l.cache.Unpin(key)
		}
	}

	for _, key := range keys {
		l.cache.Pin(key)
		pinned = append(pinned, key)
		if !l.cache.Has(key) {
			release()
			return nil, false
		}

		l.cache.Touch(key)
	}

	return release, true
}

// readyCount answers how many of keys are cached now.
func (l *Layer) readyCount(keys []string) int {
	ready := 0
	for _, key := range keys {
		if l.cache.Has(key) {
			ready++
		}
	}

	return ready
}

// freshManifest serves the cached manifest inside the debounce window,
// re-fetching (and applying the FORK RULE) outside it: a term change or a
// shrunken block set invalidates the namespace's cached blocks wholesale
// (the P10 bootstrap rule — blocks re-verify by identity on next fetch).
func (l *Layer) freshManifest(ctx context.Context, m Member, ns string, term uint64) (Manifest, error) {
	l.mu.Lock()
	st := l.seen[ns]
	if st != nil && st.term == term && time.Since(st.checkedAt) < l.RefreshDebounce {
		mf := st.manifest
		l.mu.Unlock()
		return mf, nil
	}
	l.mu.Unlock()

	mf, err := l.Blocks.Manifest(ctx, m, ns)
	if err != nil {
		return Manifest{}, err
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if st = l.seen[ns]; st != nil {
		if term != st.term || mf.Watermark < st.manifest.Watermark {
			// Fork or truncation: stop the namespace's background fill (it
			// fetches the OLD manifest's blocks) and drop every cached
			// block of this namespace.
			l.cancelFill(ns)
			for _, ref := range st.manifest.Blocks {
				l.cache.Drop(blockKey(ns, ref.ID))
			}
		}
	}

	l.seen[ns] = &nsState{manifest: mf, term: term, checkedAt: time.Now()}
	return mf, nil
}

// safeName keeps a namespace usable as a directory name.
func safeName(ns string) string {
	out := make([]rune, 0, len(ns))
	for _, r := range ns {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			out = append(out, r)
		default:
			out = append(out, '_')
		}
	}

	return string(out)
}
