// Package index builds and reads the secondary indexes a namespace declares
// (P15, RFC-0016 §7). Three rules hold the design together:
//
//   - An index is a cache of the rows. It is fed by a tap on the append
//     path and rebuilt, whenever it is behind, by replaying the rows through
//     the same tap. Nothing about it travels between members: each member
//     builds its own from the WAL it already receives, and the only parity
//     that matters is the WAL's.
//   - Postings are row POSITIONS, never block identifiers. A position is the
//     global row number and never changes; compaction rewrites blocks.
//   - The index never runs ahead of the WAL. The tap is called after the WAL
//     append is durable, so a crash can only leave the index behind, and
//     behind is repaired by replay.
//
// # Storage
//
// One namespace has one store, a Pebble key-value store under the namespace
// directory, opened with the namespace and closed when it unloads. Pebble's
// own write-ahead log is switched off: our WAL is the source of truth, and
// what Pebble loses in a crash is exactly what replay puts back. Its
// memtable and background compaction are what make a lookup cheap as a
// value keeps gaining rows, which is the reason for using it at all.
//
// The store is one part of the layout; the other is a directory per index
// for types that keep files of their own:
//
//	<namespace>/index/_store/            the Pebble store (postings, markers)
//	<namespace>/index/_definitions.json  what the namespace declares
//	<namespace>/index/<name>/            a file-backed index's own files
//
// Every store-backed posting is one entry, keyed by index name, then the
// value in an order-preserving encoding, then the position. Nothing is ever updated: a
// new row with an old value is one more insert, a lookup is a bounded
// iteration, a range is the same iteration over wider bounds. That is why
// hash and btree are one structure here; the declared type records intent.
//
// A marker entry per index holds the position the index is built through.
// It rides in the same batch as the rows it describes, so whatever Pebble
// last flushed carries a marker that is exactly right for the rows beside
// it, and recovery replays from the next position. A file-backed type
// (vector, RFC-0016 §6) uses the same marker but advances it only when a
// block seals and its file for that block is written; its unsealed rows
// live in memory and are refilled by the same replay. See builtIndex in
// maintainer.go for the seam each type implements.
package index

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/quantumwake/statefs/pkg/types"
)

// Definition is one index as it is declared on the namespace record,
// alongside its scope and durability (P15 §1):
//
//	{"indexes": [{"name": "by_id", "type": "hash", "column": "id"}]}
//
// Name identifies the index within its namespace. Type is hash or btree,
// both served by the same store, or vector (RFC-0016 §6); bitmap is
// declared in P15 and refused here until it lands. Column is the
// top-level field of each record whose value is indexed.
//
// Generation is the rebuild counter. The definition is compared as a
// whole (reconcileDefinitions), so a declaration that only raises the
// generation drops the index and builds it again from position zero.
// That is the rebuild operation: the directory raises it, and the push
// and the settings pull carry it like any other change. Zero is left off
// the wire, so a definition declared before the field existed encodes
// byte for byte as it did then and is not rebuilt.
type Definition struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Column string `json:"column"`

	// Vector only (RFC-0016 §6.1).
	Dimensions int    `json:"dimensions,omitempty"`
	Metric     string `json:"metric,omitempty"`
	Model      string `json:"model,omitempty"`

	Generation int `json:"generation,omitempty"`
}

// State is what the heartbeat reports for one index (P15 §1). Epoch is the
// definition's Generation plus one, so a report names the declaration it
// was built under. Error is the last failure of a background build, kept
// until a step succeeds; an index that is not building never carries one.
type State struct {
	State        string `json:"state"`
	BuiltThrough int64  `json:"built_through"`
	Epoch        int    `json:"epoch"`
	Error        string `json:"error,omitempty"`
}

// StateReady means every row at or below BuiltThrough is indexed and the
// index answers.
const StateReady = "ready"

// StateBuilding means a background build is filling the index over rows
// that existed before it was declared (build.go). BuiltThrough is how far
// it has got. The index refuses reads until it is ready, because an
// answer from a part-built index would silently miss rows.
const StateBuilding = "building"

// Hit is one answer from a vector index: a position and how close it is,
// higher being closer.
type Hit struct {
	Position int64   `json:"position"`
	Score    float32 `json:"score"`
}

// ErrUnsupportedType is returned by Open for a declared type this package
// does not build yet.
var ErrUnsupportedType = errors.New("index: unsupported index type")

// RowScanner is the one thing an index needs from the engine: rows from a
// position onward, in order, across the archived blocks and the WAL tail,
// stopping at the head. It is the sole source for recovery, backfill, and
// rebuild after a truncate, which makes those one mechanism.
type RowScanner interface {
	ScanFrom(ctx context.Context, position int64, visit func(position int64, record types.Record) error) error
}

// ExtentScanner is a RowScanner that can also say how far the namespace
// reaches: head is the row count, sealed how many of those rows are in
// committed blocks. Open uses head to decide whether an index is close
// enough to build on the spot or must be built in the background; a
// background build of a file-backed index uses sealed so that it writes
// files only for sealed rows. A scanner without it gets the old
// behaviour: every index is built before Open returns.
type ExtentScanner interface {
	RowScanner
	Extent(ctx context.Context) (head, sealed int64, err error)
}

// PageScanner is a RowScanner that can stop after limit rows and read no
// more than that from the engine. A background build reads through it in
// small steps, so one step never holds more than a step's rows in memory.
type PageScanner interface {
	RowScanner
	ScanPage(ctx context.Context, position int64, limit int, visit func(position int64, record types.Record) error) error
}

// Maintainer owns every index of one namespace. The engine holds one per
// loaded namespace and calls it at four seams, all under the namespace
// write lock: before the WAL append (Validate), after the WAL append is
// durable (OnAppend), after a block is committed (OnSeal), and after a
// truncate has cut the data (OnTruncate).
type Maintainer interface {
	// Validate is the only place an index may refuse a write. It runs
	// before the WAL append, so a refused batch is never durable.
	Validate(records []types.Record) error

	// OnAppend is the tap. firstPosition is the position of records[0].
	// Positions an index is already built through are ignored, so a replay
	// that overshoots is harmless.
	OnAppend(firstPosition int64, records []types.Record) error

	// OnSeal is called after the block covering [rowStart, rowEnd] is
	// committed. The Pebble-backed types have nothing to do; a vector
	// index writes its sidecar for that range.
	OnSeal(ctx context.Context, rowStart, rowEnd int64) error

	// OnTruncate drops every posting at or above fork, after the engine
	// has cut the data, and moves each index's mark back below it.
	OnTruncate(ctx context.Context, fork int64) error

	// Index answers the read port for one declared index.
	Index(name string) (Index, bool)

	// States is what the heartbeat reports, keyed by index name.
	States() map[string]State

	// Building reports whether any index is still filled by a background
	// build (build.go).
	Building() bool

	// StoreMetrics is what the namespace's store reports about the work
	// behind the tap: stalls, flushes, compactions. It walks the store's
	// levels, so it belongs in a report, not on the append path.
	StoreMetrics() StoreMetrics

	// Close releases the store. Called on namespace unload. It flushes
	// what is in memory first, so a clean unload loses nothing and the
	// next Open has nothing to replay.
	Close() error
}

// Index is what every index type answers.
type Index interface {
	Definition() Definition
	State() State
}

// PointIndex answers equality. key takes the same Go value the record
// carried: a string, a number, or a bool.
type PointIndex interface {
	Index
	// Lookup answers EVERY position carrying key. It holds the whole
	// posting list; a route that pages must use LookupPage.
	Lookup(ctx context.Context, key any) ([]int64, error)

	// LookupPage answers at most limit positions carrying key that are
	// greater than after (all of them when after is nil), ascending —
	// paged inside the store's iterator, so it holds one page whatever
	// the list's length (PERF-5).
	LookupPage(ctx context.Context, key any, after *int64, limit int) ([]int64, error)
}

// RangeIndex answers an inclusive range over the value order. A nil bound
// is open on that side.
type RangeIndex interface {
	Index
	Range(ctx context.Context, low, high any) ([]int64, error)
}

// VectorIndex answers nearest neighbours (RFC-0016 §7.3).
type VectorIndex interface {
	Index
	Nearest(ctx context.Context, model string, query []float32, k int, filter []int64) ([]Hit, error)
}

// validateDefinition checks what Open needs to be true of a declaration.
// A name is a directory name on disk (a file-backed type keeps its files
// under <namespace>/index/<name>/), so it may not contain a separator or a
// zero byte, and may not start with an underscore, which the engine
// reserves for its own entries beside the indexes.
func validateDefinition(definition Definition) error {
	if definition.Name == "" {
		return fmt.Errorf("index: a definition has no name")
	}

	if strings.ContainsAny(definition.Name, "\x00/\\") || definition.Name[0] == '_' || definition.Name[0] == '.' {
		return fmt.Errorf("index %q: a name may not contain a separator or a zero byte, or start with _ or .", definition.Name)
	}

	if definition.Column == "" {
		return fmt.Errorf("index %q: no column to index", definition.Name)
	}

	if definition.Generation < 0 {
		return fmt.Errorf("index %q: generation may not be negative", definition.Name)
	}

	switch definition.Type {
	case "hash", "btree":
		return nil
	case "vector":
		return validateVectorDefinition(definition)
	}

	return fmt.Errorf("index %q: type %q: %w", definition.Name, definition.Type, ErrUnsupportedType)
}

// validateVectorDefinition checks the vector fields (RFC-0016 §6.1) so a
// declaration is refused at the directory and at Open for the same
// reasons.
func validateVectorDefinition(definition Definition) error {
	if definition.Dimensions <= 0 {
		return fmt.Errorf("index %q: a vector index needs positive dimensions", definition.Name)
	}

	switch definition.Metric {
	case MetricCosine, MetricDot, MetricL2:
	default:
		return fmt.Errorf("index %q: metric %q is not cosine, dot, or l2", definition.Name, definition.Metric)
	}

	if definition.Model == "" {
		return fmt.Errorf("index %q: a vector index names the model that produced its vectors", definition.Name)
	}

	return nil
}
