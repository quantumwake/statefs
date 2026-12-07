// namespacemember_test.go — unit tests for the pure parts of
// namespacemember.go (RFC-0024): mergeNamespaceMemberState,
// sortedDedupedUpdates and splitUpdatesAndTombstones need no database, and
// the empty-batch return of UpsertNamespaceMemberState is proven by giving
// it a Store that has no database at all. The scenario tests that do talk to
// Postgres are in namespacemember_pg_test.go.
//
// Deliberately NOT pinned: the paragraph of mergeNamespaceMemberState's doc
// comment saying a namespace in the blob's marks but not its sizes "keeps
// those marks and takes nothing else from a row". The code treats Sizes as
// the only membership test, so such a namespace takes its marks, sizes and
// indexes from the row. Which of the two is intended is undecided;
// a tests-only change should not bless either reading.
package postgres

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// ── mergeNamespaceMemberState ────────────────────────────────────────

// mergeTestMarks is the position a member's blob or row reports for a
// namespace at head n — Heard and Written are the same number in both
// sources (node/loops.go), so the helper says so once.
func mergeTestMarks(n int64) cluster.Marks {
	return cluster.Marks{Heard: n, Written: n}
}

// TestMergeNamespaceMemberState pins the rules the function enforces (see
// the file header for the one documented rule it leaves out), on the pure
// function — no database needed.
// The instance slice is merged in place, so every case owns its inputs.
func TestMergeNamespaceMemberState(t *testing.T) {
	ready := map[string]cluster.IndexState{"by_user": {State: "ready", BuiltThrough: 5, Epoch: 1}}
	building := map[string]cluster.IndexState{"by_user": {State: "building", BuiltThrough: 900, Epoch: 2}, "by_day": {State: "ready"}}

	tests := []struct {
		name       string
		instances  []cluster.Instance
		byInstance map[string]map[string]namespaceMemberStateRow
		want       []cluster.Instance
	}{
		{
			name: "nil byInstance returns the input unchanged",
			instances: []cluster.Instance{
				{ID: "m1", WrittenTotal: 7, Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)}},
			},
			byInstance: nil,
			want: []cluster.Instance{
				{ID: "m1", WrittenTotal: 7, Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)}},
			},
		},
		{
			name: "empty byInstance returns the input unchanged",
			instances: []cluster.Instance{
				{ID: "m1", WrittenTotal: 7, Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)}},
			},
			byInstance: map[string]map[string]namespaceMemberStateRow{},
			want: []cluster.Instance{
				{ID: "m1", WrittenTotal: 7, Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)}},
			},
		},
		{
			// The fallback that guarantees no reader sees LESS than before the
			// table existed: an instance nothing was reported for keeps its nil
			// Sizes and Indexes, it is not handed freshly-made empty maps.
			name: "an instance with no rows is returned untouched",
			instances: []cluster.Instance{
				{ID: "old-member", WrittenTotal: 7, Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)}},
			},
			byInstance: map[string]map[string]namespaceMemberStateRow{
				"someone-else": {"ns-z": {marks: mergeTestMarks(1)}},
			},
			want: []cluster.Instance{
				{ID: "old-member", WrittenTotal: 7, Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)}},
			},
		},
		{
			name: "an instance keyed to an empty row set is returned untouched",
			instances: []cluster.Instance{
				{ID: "m1", Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)}},
			},
			byInstance: map[string]map[string]namespaceMemberStateRow{"m1": {}},
			want: []cluster.Instance{
				{ID: "m1", Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)}},
			},
		},
		{
			// The blob is rewritten by every beat, so for a namespace it names
			// it is never older than a row: marks, sizes AND index state all
			// stay the blob's, whatever a lagging row says.
			name: "the blob wins all three of marks, sizes and index state for a namespace it names",
			instances: []cluster.Instance{{
				ID:      "m1",
				Marks:   map[string]cluster.Marks{"ns-a": mergeTestMarks(5)},
				Sizes:   map[string]cluster.NamespaceSize{"ns-a": {Rows: 5, TotalBytes: 50}},
				Indexes: map[string]map[string]cluster.IndexState{"ns-a": ready},
			}},
			byInstance: map[string]map[string]namespaceMemberStateRow{"m1": {
				"ns-a": {marks: mergeTestMarks(900), hasSize: true, size: cluster.NamespaceSize{Rows: 900, TotalBytes: 9000}, indexes: building},
			}},
			want: []cluster.Instance{{
				ID:      "m1",
				Marks:   map[string]cluster.Marks{"ns-a": mergeTestMarks(5)},
				Sizes:   map[string]cluster.NamespaceSize{"ns-a": {Rows: 5, TotalBytes: 50}},
				Indexes: map[string]map[string]cluster.IndexState{"ns-a": ready},
			}},
		},
		{
			// In the blob an absent index entry has always meant "no index open
			// on this member", never "unknown" — so a stale row's declaration
			// for a namespace the blob describes must not come back.
			name: "a stale row does not resurrect an index the blob no longer declares",
			instances: []cluster.Instance{{
				ID:    "m1",
				Marks: map[string]cluster.Marks{"ns-a": mergeTestMarks(5)},
				Sizes: map[string]cluster.NamespaceSize{"ns-a": {Rows: 5}},
			}},
			byInstance: map[string]map[string]namespaceMemberStateRow{"m1": {
				"ns-a": {marks: mergeTestMarks(4), hasSize: true, size: cluster.NamespaceSize{Rows: 4}, indexes: ready},
			}},
			want: []cluster.Instance{{
				ID:      "m1",
				Marks:   map[string]cluster.Marks{"ns-a": mergeTestMarks(5)},
				Sizes:   map[string]cluster.NamespaceSize{"ns-a": {Rows: 5}},
				Indexes: map[string]map[string]cluster.IndexState{},
			}},
		},
		{
			// The rows are what lifts the MarksCap: a namespace the capped blob
			// never carried is supplied whole — marks, sizes, index state — by
			// its row, beside the blob's own untouched namespace.
			name: "rows supply the namespaces the blob lacks",
			instances: []cluster.Instance{{
				ID:      "m1",
				Marks:   map[string]cluster.Marks{"in-blob": mergeTestMarks(5)},
				Sizes:   map[string]cluster.NamespaceSize{"in-blob": {Rows: 5}},
				Indexes: map[string]map[string]cluster.IndexState{"in-blob": ready},
			}},
			byInstance: map[string]map[string]namespaceMemberStateRow{"m1": {
				"row-a": {marks: mergeTestMarks(900), hasSize: true, size: cluster.NamespaceSize{Rows: 900}, indexes: building},
				"row-b": {marks: mergeTestMarks(30), hasSize: true, size: cluster.NamespaceSize{Rows: 30}},
			}},
			want: []cluster.Instance{{
				ID: "m1",
				Marks: map[string]cluster.Marks{
					"in-blob": mergeTestMarks(5), "row-a": mergeTestMarks(900), "row-b": mergeTestMarks(30),
				},
				Sizes: map[string]cluster.NamespaceSize{
					"in-blob": {Rows: 5}, "row-a": {Rows: 900}, "row-b": {Rows: 30},
				},
				Indexes: map[string]map[string]cluster.IndexState{"in-blob": ready, "row-a": building},
			}},
		},
		{
			// A footprint that was never reported is not a zero footprint:
			// fabricating one would tell the index surface this member holds a
			// namespace it knows nothing about.
			name: "a row with no reported size contributes marks but no fabricated zero size",
			instances: []cluster.Instance{{
				ID:    "m1",
				Marks: map[string]cluster.Marks{"in-blob": mergeTestMarks(5)},
				Sizes: map[string]cluster.NamespaceSize{"in-blob": {Rows: 5}},
			}},
			byInstance: map[string]map[string]namespaceMemberStateRow{"m1": {
				"head-only": {marks: mergeTestMarks(77), hasSize: false, indexes: ready},
			}},
			want: []cluster.Instance{{
				ID:      "m1",
				Marks:   map[string]cluster.Marks{"in-blob": mergeTestMarks(5), "head-only": mergeTestMarks(77)},
				Sizes:   map[string]cluster.NamespaceSize{"in-blob": {Rows: 5}},
				Indexes: map[string]map[string]cluster.IndexState{"head-only": ready},
			}},
		},
		{
			// Tri-state on the row side: nil is "never reported" (no entry),
			// a non-nil empty map is a report of "nothing open" (an entry).
			name: "a row's never-reported index state is absent, its reported-empty state is kept",
			instances: []cluster.Instance{{
				ID: "m1",
			}},
			byInstance: map[string]map[string]namespaceMemberStateRow{"m1": {
				"never-said": {marks: mergeTestMarks(1), hasSize: true, indexes: nil},
				"said-none":  {marks: mergeTestMarks(2), hasSize: true, indexes: map[string]cluster.IndexState{}},
			}},
			want: []cluster.Instance{{
				ID: "m1",
				Marks: map[string]cluster.Marks{
					"never-said": mergeTestMarks(1), "said-none": mergeTestMarks(2),
				},
				Sizes: map[string]cluster.NamespaceSize{"never-said": {}, "said-none": {}},
				Indexes: map[string]map[string]cluster.IndexState{
					"said-none": {},
				},
			}},
		},
		{
			// One call merges a whole group: each instance takes only its own
			// rows, and an instance the table never heard from rides along
			// untouched between two that it did.
			name: "two instances do not leak into each other",
			instances: []cluster.Instance{
				{
					ID:    "m1",
					Marks: map[string]cluster.Marks{"blob-1": mergeTestMarks(1)},
					Sizes: map[string]cluster.NamespaceSize{"blob-1": {Rows: 1}},
				},
				{ID: "silent", Marks: map[string]cluster.Marks{"blob-s": mergeTestMarks(3)}},
				{
					ID:    "m2",
					Marks: map[string]cluster.Marks{"blob-2": mergeTestMarks(2)},
					Sizes: map[string]cluster.NamespaceSize{"blob-2": {Rows: 2}},
				},
			},
			byInstance: map[string]map[string]namespaceMemberStateRow{
				"m1": {"row-1": {marks: mergeTestMarks(11), hasSize: true, size: cluster.NamespaceSize{Rows: 11}, indexes: ready}},
				"m2": {
					"row-2": {marks: mergeTestMarks(22), hasSize: true, size: cluster.NamespaceSize{Rows: 22}},
					// m2's row for a namespace m1's blob names must not touch m1.
					"blob-1": {marks: mergeTestMarks(999), hasSize: true, size: cluster.NamespaceSize{Rows: 999}},
				},
			},
			want: []cluster.Instance{
				{
					ID:      "m1",
					Marks:   map[string]cluster.Marks{"blob-1": mergeTestMarks(1), "row-1": mergeTestMarks(11)},
					Sizes:   map[string]cluster.NamespaceSize{"blob-1": {Rows: 1}, "row-1": {Rows: 11}},
					Indexes: map[string]map[string]cluster.IndexState{"row-1": ready},
				},
				{ID: "silent", Marks: map[string]cluster.Marks{"blob-s": mergeTestMarks(3)}},
				{
					ID: "m2",
					Marks: map[string]cluster.Marks{
						"blob-2": mergeTestMarks(2), "row-2": mergeTestMarks(22), "blob-1": mergeTestMarks(999),
					},
					Sizes: map[string]cluster.NamespaceSize{
						"blob-2": {Rows: 2}, "row-2": {Rows: 22}, "blob-1": {Rows: 999},
					},
					Indexes: map[string]map[string]cluster.IndexState{},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeNamespaceMemberState(tc.instances, tc.byInstance)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("merged instances =\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// ── sortedDedupedUpdates / splitUpdatesAndTombstones ─────────────────

// TestSortedDedupedUpdates pins the two rules the upsert's statement relies
// on, on the pure function: batches leave in namespace order (every writer
// takes row locks in one order, or concurrent heartbeats deadlock), and a
// namespace named twice keeps only its LAST entry (Postgres fails the whole
// ON CONFLICT statement otherwise) — including when the two entries
// disagree about being a tombstone. An empty batch comes back as a NIL
// slice, which is what UpsertNamespaceMemberState's own empty-batch return
// is written against.
func TestSortedDedupedUpdates(t *testing.T) {
	tests := []struct {
		name string
		in   []cluster.NamespaceUpdate
		want []cluster.NamespaceUpdate
	}{
		{name: "nil batch is empty", in: nil, want: nil},
		{name: "empty batch is empty", in: []cluster.NamespaceUpdate{}, want: nil},
		{
			name: "entries leave in namespace order",
			in: []cluster.NamespaceUpdate{
				{Namespace: "c", Head: 3}, {Namespace: "a", Head: 1}, {Namespace: "b", Head: 2},
			},
			want: []cluster.NamespaceUpdate{
				{Namespace: "a", Head: 1}, {Namespace: "b", Head: 2}, {Namespace: "c", Head: 3},
			},
		},
		{
			name: "the last of three entries for one namespace wins",
			in: []cluster.NamespaceUpdate{
				{Namespace: "a", Head: 1}, {Namespace: "b", Head: 9}, {Namespace: "a", Head: 2}, {Namespace: "a", Head: 3},
			},
			want: []cluster.NamespaceUpdate{{Namespace: "a", Head: 3}, {Namespace: "b", Head: 9}},
		},
		{
			name: "a report after a tombstone wins",
			in:   []cluster.NamespaceUpdate{{Namespace: "a", Gone: true}, {Namespace: "a", Head: 9}},
			want: []cluster.NamespaceUpdate{{Namespace: "a", Head: 9}},
		},
		{
			name: "a tombstone after a report wins",
			in:   []cluster.NamespaceUpdate{{Namespace: "a", Head: 9}, {Namespace: "a", Gone: true}},
			want: []cluster.NamespaceUpdate{{Namespace: "a", Gone: true}},
		},
		{
			name: "a tombstone-only batch is kept, in order",
			in:   []cluster.NamespaceUpdate{{Namespace: "b", Gone: true}, {Namespace: "a", Gone: true}},
			want: []cluster.NamespaceUpdate{{Namespace: "a", Gone: true}, {Namespace: "b", Gone: true}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := sortedDedupedUpdates(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("sortedDedupedUpdates(%+v) = %+v, want %+v", tc.in, got, tc.want)
			}
		})
	}
}

// TestSortedDedupedUpdates_LeavesTheCallersSliceAlone: the batch is a wire
// value the caller still holds, so sorting and deduplicating must work on
// the copy sortedDedupedUpdates makes — the caller's slice is neither
// reordered nor overwritten in place.
func TestSortedDedupedUpdates_LeavesTheCallersSliceAlone(t *testing.T) {
	in := []cluster.NamespaceUpdate{
		{Namespace: "b", Head: 2}, {Namespace: "a", Head: 1}, {Namespace: "b", Head: 3},
	}
	before := append([]cluster.NamespaceUpdate(nil), in...)

	_ = sortedDedupedUpdates(in)

	if !reflect.DeepEqual(in, before) {
		t.Fatalf("caller's batch = %+v after sortedDedupedUpdates, want it untouched %+v", in, before)
	}
}

// TestSplitUpdatesAndTombstones: an already-sorted batch divides into the
// entries to store and the namespaces to delete, each keeping batch order.
// A tombstone-only batch has NO reports (nil, so the upsert statement is
// skipped) and a report-only batch has no tombstones (so the DELETE is).
func TestSplitUpdatesAndTombstones(t *testing.T) {
	tests := []struct {
		name        string
		in          []cluster.NamespaceUpdate
		wantReports []cluster.NamespaceUpdate
		wantGone    []string
	}{
		{name: "an empty batch has nothing of either", in: nil},
		{
			name:     "a tombstone-only batch has no reports",
			in:       []cluster.NamespaceUpdate{{Namespace: "a", Gone: true}, {Namespace: "b", Gone: true}},
			wantGone: []string{"a", "b"},
		},
		{
			name:        "a report-only batch has no tombstones",
			in:          []cluster.NamespaceUpdate{{Namespace: "a", Head: 1}, {Namespace: "b", Head: 2}},
			wantReports: []cluster.NamespaceUpdate{{Namespace: "a", Head: 1}, {Namespace: "b", Head: 2}},
		},
		{
			name: "a mixed batch is divided, each half in batch order",
			in: []cluster.NamespaceUpdate{
				{Namespace: "a", Gone: true}, {Namespace: "b", Head: 2}, {Namespace: "c", Gone: true}, {Namespace: "d", Head: 4},
			},
			wantReports: []cluster.NamespaceUpdate{{Namespace: "b", Head: 2}, {Namespace: "d", Head: 4}},
			wantGone:    []string{"a", "c"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// DeepEqual, not a length compare: a nil half and an empty-but-
			// allocated one differ here, and it is the NIL that makes
			// UpsertNamespaceMemberState skip the statement.
			reports, gone := splitUpdatesAndTombstones(tc.in)
			if !reflect.DeepEqual(reports, tc.wantReports) {
				t.Fatalf("reports = %#v, want %#v", reports, tc.wantReports)
			}

			if !reflect.DeepEqual(gone, tc.wantGone) {
				t.Fatalf("gone = %#v, want %#v", gone, tc.wantGone)
			}
		})
	}
}

// ── UpsertNamespaceMemberState, empty batch ──────────────────────────

// upsertOnStoreWithoutDB applies a batch to a Store that has NO database
// handle and turns the nil-handle panic a batch that reaches BeginTx would
// raise into an ordinary error — so a regression is reported as a test
// failure instead of taking the whole package's test binary down with it.
func upsertOnStoreWithoutDB(t *testing.T, updates []cluster.NamespaceUpdate) (err error) {
	t.Helper()

	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the batch reached the database: %v", r)
		}
	}()

	s := &Store{}
	return s.UpsertNamespaceMemberState(context.Background(), "m1", updates,
		time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC))
}

// TestUpsertNamespaceMemberState_EmptyBatchNeverTouchesTheDatabase: a beat
// with no Updates is the common case (every beat of an idle member), and it
// must cost nothing — no transaction, no statement. Proven by calling it on
// a Store with NO database: any attempt to open a transaction fails on the
// nil handle, so returning nil here means the database was never reached.
func TestUpsertNamespaceMemberState_EmptyBatchNeverTouchesTheDatabase(t *testing.T) {
	tests := []struct {
		name    string
		updates []cluster.NamespaceUpdate
	}{
		{name: "nil", updates: nil},
		{name: "empty", updates: []cluster.NamespaceUpdate{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := upsertOnStoreWithoutDB(t, tc.updates); err != nil {
				t.Fatalf("upsert of an empty batch = %v, want nil", err)
			}
		})
	}
}

// TestUpsertNamespaceMemberState_ANonEmptyBatchDoesReachTheDatabase is the
// other half of the oracle above: the no-database Store is only evidence
// that an empty batch short-circuits if a NON-empty one demonstrably does
// not. Without this, an implementation that returned nil for every batch
// would pass the empty-batch test.
func TestUpsertNamespaceMemberState_ANonEmptyBatchDoesReachTheDatabase(t *testing.T) {
	tests := []struct {
		name    string
		updates []cluster.NamespaceUpdate
	}{
		{name: "a report", updates: []cluster.NamespaceUpdate{{Namespace: "ns-a", Head: 1}}},
		{name: "a tombstone", updates: []cluster.NamespaceUpdate{{Namespace: "ns-a", Gone: true}}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := upsertOnStoreWithoutDB(t, tc.updates); err == nil {
				t.Fatal("upsert of a non-empty batch on a Store with no database = nil, want it to have reached BeginTx")
			}
		})
	}
}
