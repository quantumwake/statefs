package index

import (
	"bufio"
	"bytes"
	"container/heap"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/cockroachdb/pebble/v2"
	"github.com/quantumwake/statefs/pkg/types"
)

// vectorIndex is RFC-0016 §6, the exact store: one immutable sidecar of
// raw float32 vectors per sealed block, and a tail in memory for the rows
// appended since the last seal. A search scans every sidecar through the
// page cache and then the tail into a top-k heap. Recall is one, a filter
// costs nothing, and nothing is resident but the tail.
//
// It is file-backed under the Maintainer's seam: its rows ride in no
// store batch, and its mark advances only at seal, when the sidecar for
// that block is on disk. The sidecars themselves are the record of how
// far it is built; the store's marker for it is a copy. Sidecars are
// written in seal order, which is row order, so the set on disk is always
// a contiguous prefix of the namespace, and the last one's rowEnd is the
// mark.
//
// Vectors are stored exactly as the client wrote them, with the norm of
// each beside it, so no write normalises and cosine costs one multiply
// per candidate at query time.
type vectorIndex struct {
	definition Definition
	directory  string

	// mark is the position the sidecars cover, or -1 with none.
	mark atomic.Int64

	// tailMutex guards the tail: the tap appends under it, a search reads
	// under it, and a seal moves rows out of it.
	tailMutex sync.RWMutex
	tail      vectorRows

	// offeredThrough is the highest position the tap has offered, vector
	// or not. A seal for rows beyond it means the tap failed for them and
	// the index is behind; that seal writes nothing and the mark waits for
	// replay.
	offeredThrough int64

	// settle is the Maintainer's: applied before every search.
	settle func() error

	// buildStatus says whether a background build still owns this index.
	buildStatus
}

// vectorRows is a set of indexed rows: positions ascending, a vector and
// its norm per position, the vectors flat so a scan is one pass over
// contiguous memory.
type vectorRows struct {
	dimensions int
	positions  []int64
	norms      []float32
	vectors    []float32
}

func (rows *vectorRows) add(position int64, vector []float32) {
	rows.positions = append(rows.positions, position)
	rows.norms = append(rows.norms, norm(vector))
	rows.vectors = append(rows.vectors, vector...)
}

func (rows *vectorRows) vector(index int) []float32 {
	return rows.vectors[index*rows.dimensions : (index+1)*rows.dimensions]
}

func (rows *vectorRows) count() int {
	return len(rows.positions)
}

// clone copies the rows, for a reader that must not hold the tail's lock
// while it works.
func (rows *vectorRows) clone() vectorRows {
	return vectorRows{
		dimensions: rows.dimensions,
		positions:  append([]int64(nil), rows.positions...),
		norms:      append([]float32(nil), rows.norms...),
		vectors:    append([]float32(nil), rows.vectors...),
	}
}

func norm(vector []float32) float32 {
	var squares float64
	for _, element := range vector {
		squares += float64(element) * float64(element)
	}

	return float32(math.Sqrt(squares))
}

func newVectorIndex(definition Definition, directory string) (*vectorIndex, error) {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return nil, err
	}

	index := &vectorIndex{definition: definition, directory: directory, offeredThrough: -1}
	index.tail.dimensions = definition.Dimensions

	mark, err := index.adoptSidecars()
	if err != nil {
		return nil, err
	}

	index.mark.Store(mark)
	index.offeredThrough = mark
	return index, nil
}

// adoptSidecars checks every sidecar on disk in order and answers the
// position the sound ones cover. The first sidecar that is torn, from a
// crash between its write and its sync, ends the covered prefix: it and
// everything after it are deleted, and replay rebuilds from there. A
// leftover temporary file is deleted too.
func (index *vectorIndex) adoptSidecars() (int64, error) {
	entries, err := os.ReadDir(index.directory)
	if err != nil {
		return 0, err
	}

	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "writing-") {
			os.Remove(filepath.Join(index.directory, entry.Name()))
		}
	}

	names, err := index.sidecarNames()
	if err != nil {
		return 0, err
	}

	mark := int64(-1)
	for at, name := range names {
		rowStart, rowEnd, err := sidecarRange(name)
		if err == nil && rowStart == mark+1 {
			err = index.checkSidecar(name)
		} else if err == nil {
			err = fmt.Errorf("%s: starts at %d, the sidecars before it end at %d", name, rowStart, mark)
		}

		if err == nil {
			mark = rowEnd
			continue
		}

		for _, doomed := range names[at:] {
			if removeErr := os.Remove(filepath.Join(index.directory, doomed)); removeErr != nil {
				return 0, removeErr
			}
		}

		break
	}

	return mark, nil
}

// checkSidecar decides whether a sidecar is whole. The file must be
// exactly as long as its header describes, and a version 2 sidecar must
// sum to the checksum in that header, which means reading it once,
// streaming, at every open. That read is the price of writing sidecars
// without an fsync, and it is paid where there is time for it: an open
// already replays the rows above the covered prefix.
//
// A version 1 sidecar has no checksum and is taken on its length alone,
// as the build that wrote it did.
func (index *vectorIndex) checkSidecar(name string) error {
	file, err := os.Open(filepath.Join(index.directory, name))
	if err != nil {
		return err
	}

	defer file.Close()
	reader := bufio.NewReaderSize(file, 1<<20)
	header, err := index.readSidecarHeader(reader, name)
	if err != nil {
		return err
	}

	info, err := file.Stat()
	if err != nil {
		return err
	}

	if expected := header.bytes + header.bodyBytes(index.definition.Dimensions); info.Size() != expected {
		return fmt.Errorf("%s: %d bytes, the header describes %d", name, info.Size(), expected)
	}

	if !header.checked {
		return nil
	}

	return checkSidecarBody(reader, name, header.checksum)
}

// checkSidecarBody sums the rest of the file and refuses a sidecar whose
// body is not the one its header was written for: a crash can leave a file
// of exactly the right length whose last blocks were never written, or
// were written from a stale page, and no length check sees that.
func checkSidecarBody(reader io.Reader, name string, checksum uint32) error {
	summed := crc32.New(sidecarChecksumTable)
	if _, err := io.Copy(summed, reader); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	if summed.Sum32() != checksum {
		return fmt.Errorf("%s: the body does not match the checksum in its header", name)
	}

	return nil
}

func (index *vectorIndex) Definition() Definition {
	return index.definition
}

func (index *vectorIndex) State() State {
	return index.buildStatus.state(index.definition, index.mark.Load())
}

// validate canonicalises the declared column to []float32 in place, once,
// or refuses the record (§6.2). This is where a vector is translated.
func (index *vectorIndex) validate(record types.Record) error {
	_, err := canonicaliseVector(record, index.definition.Column, index.definition.Dimensions)
	return err
}

// onRow appends the row's vector to the tail. It only READS the record:
// on the tap the record is already in the memtable and the feed may be
// encoding it on another goroutine, so nothing may write to it here.
// Validate canonicalised the column before the WAL append; on replay a
// legacy row may still carry text, which is converted without being
// written back. A vector of the wrong shape on replay is skipped, not an
// error: it was never accepted through Validate and cannot be indexed.
func (index *vectorIndex) onRow(batch *pebble.Batch, position int64, record types.Record) error {
	index.tailMutex.Lock()
	defer index.tailMutex.Unlock()

	index.offeredThrough = position
	vector, err := asFloat32s(record[index.definition.Column])
	if err != nil || vector == nil || len(vector) != index.definition.Dimensions {
		return nil
	}

	index.tail.add(position, vector)
	return nil
}

// expectsNext is one past the last row the tap offered, sealed or not.
func (index *vectorIndex) expectsNext() int64 {
	index.tailMutex.RLock()
	defer index.tailMutex.RUnlock()

	return index.offeredThrough + 1
}

// markAfterRows is the mark unchanged: the tail is not durable.
func (index *vectorIndex) markAfterRows(lastPosition int64) int64 {
	return index.mark.Load()
}

// drop deletes the sidecars.
func (index *vectorIndex) drop() error {
	return os.RemoveAll(index.directory)
}

func (index *vectorIndex) setSettle(settle func() error) {
	index.settle = settle
}

// onSeal writes the sidecar for the block [rowStart, rowEnd] from the tail
// rows in that range, drops them from the tail, and advances the mark to
// rowEnd. A block already covered is ignored; a block beyond what the tap
// has offered is left for replay.
func (index *vectorIndex) onSeal(ctx context.Context, rowStart, rowEnd int64) (int64, error) {
	index.tailMutex.Lock()
	defer index.tailMutex.Unlock()

	mark := index.mark.Load()
	if rowEnd <= mark || rowEnd > index.offeredThrough {
		return mark, nil
	}

	var sealed, kept vectorRows
	sealed.dimensions, kept.dimensions = index.tail.dimensions, index.tail.dimensions
	for offset, position := range index.tail.positions {
		if position <= rowEnd {
			sealed.add(position, index.tail.vector(offset))
			continue
		}

		kept.add(position, index.tail.vector(offset))
	}

	if err := index.writeSidecar(sidecarName(rowStart, rowEnd), &sealed); err != nil {
		return mark, err
	}

	index.tail = kept
	index.mark.Store(rowEnd)
	return rowEnd, nil
}

// onTruncate deletes every sidecar at or above fork, rewrites the one that
// straddles it keeping only the rows below, drops the tail from fork on,
// and stands built through fork-1 or the last sidecar's end, whichever is
// lower.
func (index *vectorIndex) onTruncate(ctx context.Context, batch *pebble.Batch, fork int64) (int64, error) {
	index.tailMutex.Lock()
	defer index.tailMutex.Unlock()

	names, err := index.sidecarNames()
	if err != nil {
		return 0, err
	}

	mark := int64(-1)
	for _, name := range names {
		rowStart, rowEnd, err := sidecarRange(name)
		if err != nil {
			return 0, err
		}

		if rowEnd < fork {
			mark = rowEnd
			continue
		}

		if rowStart >= fork {
			if err := os.Remove(filepath.Join(index.directory, name)); err != nil {
				return 0, err
			}

			continue
		}

		rows, err := index.readSidecar(name)
		if err != nil {
			return 0, err
		}

		var kept vectorRows
		kept.dimensions = rows.dimensions
		for offset, position := range rows.positions {
			if position < fork {
				kept.add(position, rows.vector(offset))
			}
		}

		if err := os.Remove(filepath.Join(index.directory, name)); err != nil {
			return 0, err
		}

		if err := index.writeSidecar(sidecarName(rowStart, fork-1), &kept); err != nil {
			return 0, err
		}

		mark = fork - 1
	}

	var kept vectorRows
	kept.dimensions = index.tail.dimensions
	for offset, position := range index.tail.positions {
		if position < fork {
			kept.add(position, index.tail.vector(offset))
		}
	}

	index.tail = kept
	index.mark.Store(mark)
	if index.offeredThrough >= fork {
		index.offeredThrough = fork - 1
	}

	return mark, nil
}

func (index *vectorIndex) builtThrough() int64 {
	return index.mark.Load()
}

func (index *vectorIndex) setBuiltThrough(position int64) {
	index.mark.Store(position)
}

func (index *vectorIndex) close() error {
	index.tailMutex.Lock()
	defer index.tailMutex.Unlock()

	index.tail = vectorRows{dimensions: index.tail.dimensions}
	return nil
}

// Nearest answers the k rows closest to query under the declared metric,
// best first, with Score the metric's similarity (higher is closer). It
// refuses a query from another model or of another length. filter, when
// not nil, is a sorted set of positions and the only rows considered.
func (index *vectorIndex) Nearest(ctx context.Context, model string, query []float32, k int, filter []int64) ([]Hit, error) {
	if model != index.definition.Model {
		return nil, fmt.Errorf("index %q: query is from model %q, the index holds %q", index.definition.Name, model, index.definition.Model)
	}

	if len(query) != index.definition.Dimensions {
		return nil, fmt.Errorf("index %q: query has %d dimensions, the index has %d", index.definition.Name, len(query), index.definition.Dimensions)
	}

	if k <= 0 {
		return nil, fmt.Errorf("index %q: k must be positive", index.definition.Name)
	}

	for at, element := range query {
		if math.IsNaN(float64(element)) || math.IsInf(float64(element), 0) {
			return nil, fmt.Errorf("index %q: query element %d is not a finite number", index.definition.Name, at)
		}
	}

	if index.settle != nil {
		if err := index.settle(); err != nil {
			return nil, err
		}
	}

	// The tail is copied first, then the sidecars are listed. A seal
	// between the two moves rows from the tail into a new sidecar, so a
	// row may then appear in both; the copy decides, and the sidecar's
	// copy of it is skipped. The other order could miss a row entirely.
	index.tailMutex.RLock()
	tail := index.tail.clone()
	index.tailMutex.RUnlock()

	inTail := make(map[int64]struct{}, tail.count())
	for _, position := range tail.positions {
		inTail[position] = struct{}{}
	}

	scorer := newScorer(index.definition.Metric, query)
	best := &hitHeap{limit: k}
	consider := func(rows *vectorRows, skipTail bool) {
		for offset, position := range rows.positions {
			if filter != nil && !contains(filter, position) {
				continue
			}

			if skipTail {
				if _, duplicate := inTail[position]; duplicate {
					continue
				}
			}

			best.offer(Hit{Position: position, Score: scorer.score(rows.vector(offset), rows.norms[offset])})
		}
	}

	names, err := index.sidecarNames()
	if err != nil {
		return nil, err
	}

	for _, name := range names {
		if err := index.scanSidecar(name, func(rows *vectorRows) { consider(rows, true) }); err != nil {
			return nil, err
		}
	}

	consider(&tail, false)
	return best.sorted(), nil
}

// scanChunkVectors is how many vectors one streamed read of a sidecar
// hands to the scorer at a time. The chunk is the only allocation a scan
// makes per sidecar, whatever the sidecar's size.
const scanChunkVectors = 2048

// scanSidecar streams one sidecar through consider in chunks, so a search
// over a large namespace never holds a whole sidecar in memory.
func (index *vectorIndex) scanSidecar(name string, consider func(*vectorRows)) error {
	file, err := os.Open(filepath.Join(index.directory, name))
	if err != nil {
		return err
	}

	defer file.Close()
	reader := bufio.NewReaderSize(file, 1<<20)
	header, err := index.readSidecarHeader(reader, name)
	if err != nil {
		return err
	}

	count := header.count
	positions, norms, err := readPositionsAndNorms(reader, count)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	dimensions := index.definition.Dimensions
	raw := make([]byte, scanChunkVectors*dimensions*4)
	chunk := vectorRows{dimensions: dimensions, vectors: make([]float32, scanChunkVectors*dimensions)}
	for first := 0; first < count; first += scanChunkVectors {
		width := min(scanChunkVectors, count-first)
		if _, err := io.ReadFull(reader, raw[:width*dimensions*4]); err != nil {
			return fmt.Errorf("%s: vectors: %w", name, err)
		}

		decodeFloat32s(raw[:width*dimensions*4], chunk.vectors[:width*dimensions])
		chunk.positions = positions[first : first+width]
		chunk.norms = norms[first : first+width]
		consider(&chunk)
	}

	return nil
}

// sidecarHeader is what a sidecar's header says about the body after it:
// how many vectors follow, how long the header itself was, and, from
// version 2, the checksum the body must sum to.
type sidecarHeader struct {
	count    int
	bytes    int64
	checksum uint32
	checked  bool
}

// bodyBytes is how long the body a header describes must be.
func (header sidecarHeader) bodyBytes(dimensions int) int64 {
	return int64(header.count) * int64(8+4+4*dimensions)
}

// readSidecarHeader reads and checks a sidecar's header, leaving reader
// positioned at the first byte of the body.
func (index *vectorIndex) readSidecarHeader(reader io.Reader, name string) (sidecarHeader, error) {
	fixed := make([]byte, sidecarFixedBytes)
	if _, err := io.ReadFull(reader, fixed); err != nil || string(fixed[:len(sidecarMagic)]) != sidecarMagic {
		return sidecarHeader{}, fmt.Errorf("%s: not a sidecar", name)
	}

	at := len(sidecarMagic)
	version := fixed[at]
	if version != 1 && version != sidecarVersion {
		return sidecarHeader{}, fmt.Errorf("%s: sidecar version %d, this build reads 1 and %d", name, version, sidecarVersion)
	}

	at++
	dimensions := binary.LittleEndian.Uint32(fixed[at:])
	if int(dimensions) != index.definition.Dimensions {
		return sidecarHeader{}, fmt.Errorf("%s: %d dimensions, the index has %d", name, dimensions, index.definition.Dimensions)
	}

	modelLength := int64(binary.LittleEndian.Uint16(fixed[at+9:]))
	header := sidecarHeader{count: int(binary.LittleEndian.Uint32(fixed[at+4:])), bytes: int64(sidecarFixedBytes) + modelLength}
	if _, err := io.CopyN(io.Discard, reader, modelLength); err != nil {
		return sidecarHeader{}, fmt.Errorf("%s: %w", name, err)
	}

	if version == 1 {
		return header, nil
	}

	return readSidecarChecksum(reader, name, header)
}

// readSidecarChecksum reads the checksum field that closes a version 2
// header.
func readSidecarChecksum(reader io.Reader, name string, header sidecarHeader) (sidecarHeader, error) {
	field := make([]byte, sidecarChecksumBytes)
	if _, err := io.ReadFull(reader, field); err != nil {
		return sidecarHeader{}, fmt.Errorf("%s: checksum: %w", name, err)
	}

	header.checksum = binary.LittleEndian.Uint32(field)
	header.checked = true
	header.bytes += sidecarChecksumBytes
	return header, nil
}

func readPositionsAndNorms(reader io.Reader, count int) ([]int64, []float32, error) {
	raw := make([]byte, count*8)
	if _, err := io.ReadFull(reader, raw); err != nil {
		return nil, nil, err
	}

	positions := make([]int64, count)
	for at := range positions {
		positions[at] = int64(binary.LittleEndian.Uint64(raw[at*8:]))
	}

	raw = raw[:count*4]
	if _, err := io.ReadFull(reader, raw); err != nil {
		return nil, nil, err
	}

	norms := make([]float32, count)
	decodeFloat32s(raw, norms)
	return positions, norms, nil
}

// decodeFloat32s turns little-endian bytes into floats, a plain loop
// rather than binary.Read, which is several times slower on a slice.
func decodeFloat32s(raw []byte, into []float32) {
	for at := range into {
		into[at] = math.Float32frombits(binary.LittleEndian.Uint32(raw[at*4:]))
	}
}

// contains reports whether a sorted set of positions holds position.
func contains(sorted []int64, position int64) bool {
	at := sort.Search(len(sorted), func(index int) bool { return sorted[index] >= position })
	return at < len(sorted) && sorted[at] == position
}

// scorer turns the declared metric into a similarity where higher is
// closer, doing the query-side work once.
type scorer struct {
	metric    string
	query     []float32
	queryNorm float32
}

func newScorer(metric string, query []float32) scorer {
	return scorer{metric: metric, query: query, queryNorm: norm(query)}
}

func (scorer scorer) score(vector []float32, vectorNorm float32) float32 {
	var dot float32
	for index, element := range scorer.query {
		dot += element * vector[index]
	}

	switch scorer.metric {
	case MetricCosine:
		if scorer.queryNorm == 0 || vectorNorm == 0 {
			return 0
		}

		return dot / (scorer.queryNorm * vectorNorm)
	case MetricL2:
		// Negated squared distance: higher is closer, and the square root
		// would not change the order.
		return -(scorer.queryNorm*scorer.queryNorm + vectorNorm*vectorNorm - 2*dot)
	}

	return dot
}

// hitHeap keeps the best limit hits seen so far: a min-heap on score, so
// the worst kept hit is at the top and is the one a better hit replaces.
type hitHeap struct {
	limit int
	hits  []Hit
}

func (best *hitHeap) Len() int           { return len(best.hits) }
func (best *hitHeap) Less(i, j int) bool { return best.hits[i].Score < best.hits[j].Score }
func (best *hitHeap) Swap(i, j int)      { best.hits[i], best.hits[j] = best.hits[j], best.hits[i] }
func (best *hitHeap) Push(item any)      { best.hits = append(best.hits, item.(Hit)) }
func (best *hitHeap) Pop() any {
	last := best.hits[len(best.hits)-1]
	best.hits = best.hits[:len(best.hits)-1]
	return last
}

func (best *hitHeap) offer(hit Hit) {
	if len(best.hits) < best.limit {
		heap.Push(best, hit)
		return
	}

	if hit.Score <= best.hits[0].Score {
		return
	}

	best.hits[0] = hit
	heap.Fix(best, 0)
}

// sorted answers the kept hits best first, ties by position.
func (best *hitHeap) sorted() []Hit {
	hits := append([]Hit(nil), best.hits...)
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].Score != hits[j].Score {
			return hits[i].Score > hits[j].Score
		}

		return hits[i].Position < hits[j].Position
	})

	return hits
}

// The sidecar format (RFC-0016 §6.3), little-endian throughout:
//
//	magic "SFVEC" version u8=2 | dimensions u32 | count u32 | metric u8 |
//	model u16 length + bytes | crc32c u32 | positions int64[count] |
//	norms float32[count] | vectors float32[count*dimensions]
//
// Named seg-<rowStart>-<rowEnd>.vec with zero-padded positions so the file
// names sort by position. Written under a temporary name outside the
// sidecar prefix and renamed into place.
//
// The checksum covers the body — positions, norms, vectors — and is the
// last field of the header, immediately before what it sums. It is what
// lets a sidecar be written without an fsync: a sidecar is a cache of rows
// the WAL has already made durable, so losing one after a crash costs a
// replay rather than data, and all that has to hold is that a sidecar
// which passes adoptSidecars is whole. The file's length alone does not
// establish that, because delayed allocation can leave a file of exactly
// the right length whose blocks were never written.
//
// Version 1 sidecars have no checksum field and are still read: a store
// written by an older build opens, and its sidecars are validated by
// length as they were then.

const sidecarMagic = "SFVEC"
const sidecarVersion = 2

// sidecarChecksumTable is CRC-32C, which every architecture this runs on
// computes in hardware, so summing a sidecar costs about what reading it
// costs.
var sidecarChecksumTable = crc32.MakeTable(crc32.Castagnoli)

// sidecarFixedBytes is the header up to and including the model length:
// magic, version, dimensions, count, metric, model length.
const sidecarFixedBytes = len(sidecarMagic) + 1 + 4 + 4 + 1 + 2

// sidecarChecksumBytes is the checksum field that follows the model name
// in a version 2 header.
const sidecarChecksumBytes = 4

func sidecarName(rowStart, rowEnd int64) string {
	return fmt.Sprintf("seg-%016d-%016d.vec", rowStart, rowEnd)
}

func sidecarRange(name string) (rowStart, rowEnd int64, err error) {
	if !strings.HasPrefix(name, "seg-") || !strings.HasSuffix(name, ".vec") {
		return 0, 0, fmt.Errorf("not a sidecar name: %s", name)
	}

	parts := strings.Split(strings.TrimSuffix(strings.TrimPrefix(name, "seg-"), ".vec"), "-")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("not a sidecar name: %s", name)
	}

	if _, err := fmt.Sscanf(parts[0], "%d", &rowStart); err != nil {
		return 0, 0, err
	}

	_, err = fmt.Sscanf(parts[1], "%d", &rowEnd)
	return rowStart, rowEnd, err
}

// sidecarNames lists the sidecars in position order.
func (index *vectorIndex) sidecarNames() ([]string, error) {
	entries, err := os.ReadDir(index.directory)
	if err != nil {
		return nil, err
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasPrefix(entry.Name(), "seg-") || !strings.HasSuffix(entry.Name(), ".vec") {
			continue
		}

		names = append(names, entry.Name())
	}

	sort.Strings(names)
	return names, nil
}

// writeSidecar writes rows as the sidecar named name: a temporary file
// under the writing- prefix, renamed into place, so the sidecar directory
// never holds a half-written file under a name a search would read.
//
// Nothing is synced. This runs at every block seal, under the namespace's
// write lock, with every index's apply worker waiting behind it, and an
// fsync of the file and another of the directory cost more there than
// everything else the seal does. They bought durability the sidecars do
// not need: what a crash loses here, replay puts back, and what a crash
// must not do — leave a damaged sidecar that reads as sound — is the
// checksum's job. A crash before the rename leaves a temporary that
// adoptSidecars deletes; a crash that loses the rename or part of the
// body ends the covered prefix and is replayed.
func (index *vectorIndex) writeSidecar(name string, rows *vectorRows) error {
	temporary := filepath.Join(index.directory, "writing-"+name)
	if err := os.WriteFile(temporary, index.encodeSidecar(rows), 0o644); err != nil {
		return err
	}

	return os.Rename(temporary, filepath.Join(index.directory, name))
}

// encodeSidecar lays out one sidecar: the header, its checksum field left
// empty, then the body, and finally the checksum of that body patched into
// the field, which is why the field sits last in the header.
func (index *vectorIndex) encodeSidecar(rows *vectorRows) []byte {
	var contents bytes.Buffer
	contents.WriteString(sidecarMagic)
	contents.WriteByte(sidecarVersion)
	binary.Write(&contents, binary.LittleEndian, uint32(rows.dimensions))
	binary.Write(&contents, binary.LittleEndian, uint32(rows.count()))
	contents.WriteByte(metricByte(index.definition.Metric))
	binary.Write(&contents, binary.LittleEndian, uint16(len(index.definition.Model)))
	contents.WriteString(index.definition.Model)
	binary.Write(&contents, binary.LittleEndian, uint32(0))

	body := contents.Len()
	binary.Write(&contents, binary.LittleEndian, rows.positions)
	binary.Write(&contents, binary.LittleEndian, rows.norms)
	binary.Write(&contents, binary.LittleEndian, rows.vectors)

	encoded := contents.Bytes()
	checksum := crc32.Checksum(encoded[body:], sidecarChecksumTable)
	binary.LittleEndian.PutUint32(encoded[body-sidecarChecksumBytes:body], checksum)
	return encoded
}

// readSidecar reads a whole sidecar into memory. Truncate uses it to
// rewrite the one sidecar that straddles a fork; a search streams instead.
func (index *vectorIndex) readSidecar(name string) (*vectorRows, error) {
	file, err := os.Open(filepath.Join(index.directory, name))
	if err != nil {
		return nil, err
	}

	defer file.Close()
	reader := bufio.NewReaderSize(file, 1<<20)
	header, err := index.readSidecarHeader(reader, name)
	if err != nil {
		return nil, err
	}

	count := header.count
	positions, norms, err := readPositionsAndNorms(reader, count)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	dimensions := index.definition.Dimensions
	raw := make([]byte, count*dimensions*4)
	if _, err := io.ReadFull(reader, raw); err != nil {
		return nil, fmt.Errorf("%s: vectors: %w", name, err)
	}

	rows := &vectorRows{dimensions: dimensions, positions: positions, norms: norms, vectors: make([]float32, count*dimensions)}
	decodeFloat32s(raw, rows.vectors)
	return rows, nil
}

func metricByte(metric string) byte {
	switch metric {
	case MetricCosine:
		return 1
	case MetricDot:
		return 2
	}

	return 3
}
