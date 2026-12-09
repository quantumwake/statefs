package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// pinnedNamespace registers a node and pins one namespace to it — the
// minimum SetScope/SetDurability/SetIndexes need (they all refuse an
// unpinned namespace).
func pinnedNamespace(t *testing.T, s *Store, prefix string) (namespace, nodeID string) {
	t.Helper()
	ctx := context.Background()
	nodeID = prefix + "-node"
	namespace = prefix + "-ns"
	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register node: %v", err)
	}
	if _, err := s.Pin(ctx, namespace, nodeID); err != nil {
		t.Fatalf("pin: %v", err)
	}
	return namespace, nodeID
}

// TestSetIndexesRoundTrip: a namespace's declared indexes (P15 §1) survive
// SetIndexes -> NamespaceMetaOf, and PATCH .../indexes' "empty list drops
// every index" reads back as an EMPTY array, not an absent field — the
// wire distinction between "never declared" (indexes_json NULL) and
// "declared, then dropped to nothing" (indexes_json '[]').
func TestSetIndexesRoundTrip(t *testing.T) {
	s := pgStore(t)
	// A unique prefix per run: the dev Postgres persists across test
	// invocations (docker volume), and Pin/Register are both idempotent
	// upserts, so a fixed name would read back a PREVIOUS run's leftover
	// indexes_json instead of a truly fresh pin.
	ns, _ := pinnedNamespace(t, s, t.Name()+time.Now().Format("150405.000000"))
	ctx := context.Background()

	meta, ok, err := s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("fresh pin: ok=%v err=%v", ok, err)
	}
	if meta.Indexes != nil {
		t.Fatalf("fresh pin should declare nothing, got %+v", meta.Indexes)
	}

	defs := []cluster.IndexDefinition{
		{Name: "by_user", Type: "hash", Column: "user"},
		{Name: "by_seq", Type: "btree", Column: "seq"},
	}
	if err := s.SetIndexes(ctx, ns, defs); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	meta, ok, err = s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta: ok=%v err=%v", ok, err)
	}
	if len(meta.Indexes) != 2 || meta.Indexes[0].Name != "by_user" || meta.Indexes[1].Type != "btree" {
		t.Fatalf("indexes did not round-trip: %+v", meta.Indexes)
	}

	if err := s.SetIndexes(ctx, ns, nil); err != nil {
		t.Fatalf("drop indexes: %v", err)
	}

	meta, ok, err = s.NamespaceMetaOf(ctx, ns)
	if err != nil || !ok {
		t.Fatalf("namespace meta after drop: ok=%v err=%v", ok, err)
	}
	// The point of the drop: EMPTY, not nil. len()==0 would be satisfied by
	// a nil slice too, and nil is the "never declared" answer — the very
	// state this must be distinguishable from.
	if meta.Indexes == nil {
		t.Fatal("dropped indexes read back as nil (never declared); want an empty declaration")
	}
	if len(meta.Indexes) != 0 {
		t.Fatalf("dropped indexes still present: %+v", meta.Indexes)
	}

	// And the distinction must survive to the wire, which is what a
	// consumer of the namespace record actually reads.
	body, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	if !bytes.Contains(body, []byte(`"indexes":[]`)) {
		t.Fatalf(`namespace record must carry "indexes":[] after a drop, got %s`, body)
	}
}

// TestSetIndexesUnpinnedRefused: SetIndexes on a namespace with no pin row
// is refused, the same rule SetScope/SetDurability/SetCordon apply — and
// refused with ErrNamespaceNotPinned specifically, because that is what
// lets the API answer 404 for it and 500 for a real storage failure
// (cluster/pkg/api's statusForScopeWrite).
func TestSetIndexesUnpinnedRefused(t *testing.T) {
	s := pgStore(t)
	err := s.SetIndexes(context.Background(), t.Name()+time.Now().Format("150405.000000")+"-nope",
		[]cluster.IndexDefinition{{Name: "a", Type: "hash", Column: "c"}})
	if err == nil {
		t.Fatal("set indexes on an unpinned namespace: want error, got nil")
	}
	if !errors.Is(err, ErrNamespaceNotPinned) {
		t.Fatalf("want ErrNamespaceNotPinned, got %v", err)
	}
}

// TestSettingsVersionBumpsPerGroup: every settings write to a namespace
// pinned to a group bumps that group's settings_version by exactly one
// (RFC-0018 §10.4 I-2), a write to an unpinned namespace advances nothing
// and answers the existing not-pinned error, and NamespaceSettingsByNode
// (§10.9.3) answers the version alongside what the rows actually carry,
// including the Indexes three-state distinction (nil / [] / a list).
func TestSettingsVersionBumpsPerGroup(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := t.Name() + time.Now().Format("150405.000000") + "-group"
	namespaceA := nodeID + "-a"
	namespaceB := nodeID + "-b"

	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register group: %v", err)
	}
	if _, err := s.Pin(ctx, namespaceA, nodeID); err != nil {
		t.Fatalf("pin a: %v", err)
	}
	if _, err := s.Pin(ctx, namespaceB, nodeID); err != nil {
		t.Fatalf("pin b: %v", err)
	}

	version, settings, err := s.NamespaceSettingsByNode(ctx, nodeID)
	if err != nil {
		t.Fatalf("initial settings: %v", err)
	}
	if version != 0 {
		t.Fatalf("fresh group settings_version = %d, want 0", version)
	}
	if len(settings) != 2 {
		t.Fatalf("initial settings = %+v, want 2 namespaces", settings)
	}
	for _, entry := range settings {
		if entry.Indexes != nil {
			t.Fatalf("fresh pin %q should declare nothing, got %+v", entry.Namespace, entry.Indexes)
		}
	}

	// Three settings writes: cordon A, durability B, indexes A.
	if err := s.SetCordon(ctx, namespaceA, true); err != nil {
		t.Fatalf("set cordon: %v", err)
	}
	if err := s.SetDurability(ctx, namespaceB, "sync"); err != nil {
		t.Fatalf("set durability: %v", err)
	}
	definitions := []cluster.IndexDefinition{{Name: "by_user", Type: "hash", Column: "user"}}
	if err := s.SetIndexes(ctx, namespaceA, definitions); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	version, settings, err = s.NamespaceSettingsByNode(ctx, nodeID)
	if err != nil {
		t.Fatalf("settings after writes: %v", err)
	}
	if version != 3 {
		t.Fatalf("settings_version after 3 writes = %d, want 3", version)
	}

	byNamespace := map[string]cluster.NamespaceSettings{}
	for _, entry := range settings {
		byNamespace[entry.Namespace] = entry
	}

	entryA, ok := byNamespace[namespaceA]
	if !ok {
		t.Fatalf("namespace %q missing from settings: %+v", namespaceA, settings)
	}
	if !entryA.Cordoned {
		t.Fatalf("namespace %q cordoned = false, want true", namespaceA)
	}
	if len(entryA.Indexes) != 1 || entryA.Indexes[0].Name != "by_user" {
		t.Fatalf("namespace %q indexes = %+v, want [by_user]", namespaceA, entryA.Indexes)
	}

	entryB, ok := byNamespace[namespaceB]
	if !ok {
		t.Fatalf("namespace %q missing from settings: %+v", namespaceB, settings)
	}
	if entryB.Durability != "sync" {
		t.Fatalf("namespace %q durability = %q, want sync", namespaceB, entryB.Durability)
	}
	if entryB.Indexes != nil {
		t.Fatalf("namespace %q never declared indexes, got %+v", namespaceB, entryB.Indexes)
	}

	// A write to an unpinned namespace advances nothing and answers the
	// existing not-pinned error.
	unpinned := nodeID + "-nope"
	if err := s.SetCordon(ctx, unpinned, true); err == nil {
		t.Fatal("cordon on an unpinned namespace: want error, got nil")
	}
	if err := s.SetDurability(ctx, unpinned, "sync"); err == nil {
		t.Fatal("durability on an unpinned namespace: want error, got nil")
	}
	if err := s.SetIndexes(ctx, unpinned, definitions); !errors.Is(err, ErrNamespaceNotPinned) {
		t.Fatalf("indexes on an unpinned namespace: want ErrNamespaceNotPinned, got %v", err)
	}

	version, _, err = s.NamespaceSettingsByNode(ctx, nodeID)
	if err != nil {
		t.Fatalf("settings after unpinned writes: %v", err)
	}
	if version != 3 {
		t.Fatalf("settings_version after unpinned writes = %d, want still 3", version)
	}

	// SetIndexes(ns, nil) drops to an empty, non-nil declaration — the
	// same "declared, then dropped" distinction NamespaceMetaOf carries.
	if err := s.SetIndexes(ctx, namespaceA, nil); err != nil {
		t.Fatalf("drop indexes: %v", err)
	}
	_, settings, err = s.NamespaceSettingsByNode(ctx, nodeID)
	if err != nil {
		t.Fatalf("settings after drop: %v", err)
	}
	for _, entry := range settings {
		if entry.Namespace != namespaceA {
			continue
		}
		if entry.Indexes == nil {
			t.Fatal("dropped indexes read back as nil (never declared); want an empty declaration")
		}
		if len(entry.Indexes) != 0 {
			t.Fatalf("dropped indexes still present: %+v", entry.Indexes)
		}
	}
}

// TestNamespaceSettingsByNodeUnknownGroup: a nodeID with no group row at
// all is ErrGroupUnknown, distinct from a registered group with no pins.
func TestNamespaceSettingsByNodeUnknownGroup(t *testing.T) {
	s := pgStore(t)
	_, _, err := s.NamespaceSettingsByNode(context.Background(), t.Name()+time.Now().Format("150405.000000")+"-nogroup")
	if !errors.Is(err, ErrGroupUnknown) {
		t.Fatalf("unregistered group: want ErrGroupUnknown, got %v", err)
	}
}

// TestSettingsVersionConcurrentWritesAreGapless is the oracle for I-2's
// load-bearing half (RFC-0018 §10.4): the bump takes the GROUP row's lock,
// so settings writes to DIFFERENT namespaces of one group still serialise.
// Concurrency is the only way to catch a bump that reads its old value
// under a racing write — a serial test passes either way. writerCount
// concurrent SetCordon calls must leave settings_version at exactly
// writerCount: no lost bump (which would let a member miss a change) and
// no skipped number (which would break "a version implies every lower
// write committed").
func TestSettingsVersionConcurrentWritesAreGapless(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	nodeID := t.Name() + time.Now().Format("150405.000000") + "-group"

	if err := s.Register(ctx, cluster.Node{ID: nodeID, BaseURL: "http://x"}); err != nil {
		t.Fatalf("register group: %v", err)
	}

	const writerCount = 8
	namespaces := make([]string, writerCount)
	for i := range namespaces {
		namespaces[i] = fmt.Sprintf("%s-ns%d", nodeID, i)
		if _, err := s.Pin(ctx, namespaces[i], nodeID); err != nil {
			t.Fatalf("pin %s: %v", namespaces[i], err)
		}
	}

	start := make(chan struct{})
	failures := make(chan error, writerCount)
	var writers sync.WaitGroup
	writers.Add(writerCount)
	for _, namespace := range namespaces {
		go func(namespace string) {
			defer writers.Done()
			<-start
			if err := s.SetCordon(ctx, namespace, true); err != nil {
				failures <- err
			}
		}(namespace)
	}

	close(start)
	writers.Wait()
	close(failures)
	for err := range failures {
		t.Fatalf("concurrent set cordon: %v", err)
	}

	version, settings, err := s.NamespaceSettingsByNode(ctx, nodeID)
	if err != nil {
		t.Fatalf("settings after concurrent writes: %v", err)
	}

	if version != writerCount {
		t.Fatalf("settings_version after %d concurrent writes = %d, want %d (a lost or skipped bump)", writerCount, version, writerCount)
	}

	for _, entry := range settings {
		if !entry.Cordoned {
			t.Fatalf("namespace %q was not cordoned by its writer", entry.Namespace)
		}
	}
}

// TestFindNamespacesCarriesDeclarationAndHead: the console's index summary
// is computed from a LISTING row (cluster/pkg/api's attachIndexSummaries),
// not from NamespaceMetaOf, so the listing query must carry the two fields
// it keys off — the declaration in all THREE of its states, and the head.
// TestSetIndexesRoundTrip proves the three states through NamespaceMetaOf;
// this proves the same distinction survives the listing's own JOIN, and
// that a namespace whose head has never been recorded answers head 0 — the
// pin column's DEFAULT (schema.sql: `ADD COLUMN ... head BIGINT DEFAULT
// 0`), distinct from the NULL a repin leaves. Both mean "nothing to
// measure against", which is why indexRowsBehind (cluster/pkg/api) omits
// `behind` for head <= 0 rather than answering 0 and reading as
// "caught up".
func TestFindNamespacesCarriesDeclarationAndHead(t *testing.T) {
	s := pgStore(t)
	ctx := context.Background()
	stamp := time.Now().Format("150405.000000")
	_, nodeID := pinnedNamespace(t, s, t.Name()+stamp+"-a")

	// Three namespaces in ONE group: never declared, declared, dropped.
	never := t.Name() + stamp + "-a-ns"
	declared := t.Name() + stamp + "-declared"
	dropped := t.Name() + stamp + "-dropped"
	for _, ns := range []string{declared, dropped} {
		if _, err := s.Pin(ctx, ns, nodeID); err != nil {
			t.Fatalf("pin %s: %v", ns, err)
		}
	}

	defs := []cluster.IndexDefinition{{Name: "by_user", Type: "hash", Column: "user"}}
	if err := s.SetIndexes(ctx, declared, defs); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	if err := s.SetIndexes(ctx, dropped, defs); err != nil {
		t.Fatalf("set indexes: %v", err)
	}

	if err := s.SetIndexes(ctx, dropped, nil); err != nil {
		t.Fatalf("drop indexes: %v", err)
	}

	// Only `declared` gets a head, through the same path a heartbeat uses.
	if err := s.RecordAppends(ctx, nodeID, cluster.RolePrimary, map[string]int64{declared: 5000}, time.Now().UTC()); err != nil {
		t.Fatalf("record appends: %v", err)
	}

	rows, _, err := s.FindNamespaces(ctx, NamespaceListFilter{NodeID: nodeID, Limit: 100})
	if err != nil {
		t.Fatalf("find namespaces: %v", err)
	}

	byNs := map[string]NamespaceListingRow{}
	for _, row := range rows {
		byNs[row.Namespace] = row
	}

	if got := byNs[never]; got.Indexes != nil {
		t.Fatalf("never-declared listing row = %+v, want a nil declaration", got.Indexes)
	}

	if got := byNs[never]; got.Head == nil || *got.Head != 0 {
		t.Fatalf("never-appended listing row head = %v, want 0 (the pin column's DEFAULT)", got.Head)
	}

	got := byNs[declared]
	if len(got.Indexes) != 1 || got.Indexes[0].Name != "by_user" {
		t.Fatalf("declared listing row = %+v, want one by_user index", got.Indexes)
	}

	if got.Head == nil || *got.Head != 5000 {
		t.Fatalf("declared listing row head = %v, want 5000", got.Head)
	}

	// The drop must read as an EMPTY declaration on the LISTING too: nil
	// would make the console render it as "never declared", and the
	// summary treats nil and [] alike only because the column has no room
	// for the difference — the row itself must still carry it.
	if d := byNs[dropped].Indexes; d == nil {
		t.Fatal("dropped listing row read back as nil (never declared); want an empty declaration")
	} else if len(d) != 0 {
		t.Fatalf("dropped listing row still declares %+v", d)
	}
}
