package node

// rejoin_gate_test.go — the branches of (*Node).runGate (the rejoin gate,
// node/loops.go) that the rig-driven gate tests cannot reach.
//
// The rig tests (TestRejoinGateDiscardsForkedSuffix, TestRejoinGateArchivesForkedSuffix)
// manufacture ONE real fork and prove the happy path end to end. What they
// cannot do is make the ledger answer 404 or 500 on demand, hand the gate a
// record that omits a namespace the member holds, or run with no Reconciler.
// Those are exactly the guards that decide whether the gate DESTROYS data,
// so they are pinned here against the smallest real collaborators: an
// httptest directory that serves the term-record route, and a real engine
// in a temp dir. No cluster, no database, no clock — runGate is a
// synchronous function of (ledger record, engine heads, Reconciler), so
// every case is deterministic.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/node/directory"
	"github.com/quantumwake/statefs/pkg/types"
)

const gateGroup = "gate-group"

// reconcileCall is one Reconcile invocation, exactly as the gate made it.
type reconcileCall struct {
	ns               string
	term, fork, head int64
}

// recordingReconciler records every call and answers with err. runGate is
// synchronous, so the slice needs no lock.
type recordingReconciler struct {
	calls []reconcileCall
	err   error
}

func (r *recordingReconciler) Reconcile(_ context.Context, ns string, term, fork, head int64) error {
	r.calls = append(r.calls, reconcileCall{ns: ns, term: term, fork: fork, head: head})
	return r.err
}

// gateDirectory counts the requests the fake directory served.
type gateDirectory struct {
	hits atomic.Int64
}

// newGateDirectory starts a fake directory that plays the term-record route
// for one term: status 200 serves rec as JSON, any other status answers that
// status with an error body. It returns the real client pointed at it. The
// handler also pins WHICH record the gate asks for: this group, the term it
// is adopting — asking for any other path is a test failure.
func newGateDirectory(t *testing.T, term int64, status int, rec cluster.TermRecord) (*directory.Client, *gateDirectory) {
	t.Helper()

	gd := &gateDirectory{}
	wantPath := fmt.Sprintf("/api/v1/cluster/groups/%s/terms/%d", gateGroup, term)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gd.hits.Add(1)
		if r.URL.Path != wantPath {
			t.Errorf("gate asked the directory for %s, want %s", r.URL.Path, wantPath)
			http.NotFound(w, r)
			return
		}

		if status != http.StatusOK {
			http.Error(w, "gate test: forced status", status)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(rec); err != nil {
			t.Errorf("encode term record: %v", err)
		}
	}))
	t.Cleanup(srv.Close)

	return directory.New(srv.URL, "", nil), gd
}

// gateNode builds the minimal Node runGate touches — cfg (GroupID,
// Reconcile), log, eng, dir — over a bareNode's real engine, seeded with
// rows[ns] rows per namespace (so Head(ns) == rows[ns]).
func gateNode(t *testing.T, cli *directory.Client, reconciler Reconciler, rows map[string]int) *Node {
	t.Helper()

	n := bareNode(t, 0)
	n.dir = cli
	n.cfg.GroupID = gateGroup
	n.cfg.Reconcile = reconciler

	ctx := context.Background()
	for name, count := range rows {
		recs := make([]types.Record, count)
		for i := range recs {
			recs[i] = types.Record{"i": int64(i)}
		}

		if _, err := n.eng.Append(ctx, name, recs); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}

		head, err := n.eng.Head(ctx, name)
		if err != nil || head != int64(count) {
			t.Fatalf("seed %s: head = %d, %v; want %d", name, head, err, count)
		}
	}

	return n
}

// TestRunGateLedgerErrors pins the two ways the ledger read can fail. A 404
// (no ledger row for the term) clears the gate — "nothing recorded, nothing
// to verify against" — and must NOT reconcile, even though the member holds
// rows; any OTHER directory error must surface so the follow loop retries
// instead of adopting the term unverified.
func TestRunGateLedgerErrors(t *testing.T) {
	const term = 7

	t.Run("no ledger record adopts without verification", func(t *testing.T) {
		cli, gd := newGateDirectory(t, term, http.StatusNotFound, cluster.TermRecord{})
		rec := &recordingReconciler{}
		n := gateNode(t, cli, rec, map[string]int{"alpha": 5})

		if err := n.runGate(context.Background(), term); err != nil {
			t.Fatalf("runGate on a missing ledger row = %v, want nil (gate clears)", err)
		}

		if gd.hits.Load() != 1 {
			t.Fatalf("directory hits = %d, want 1", gd.hits.Load())
		}

		if len(rec.calls) != 0 {
			t.Fatalf("Reconcile called %d times on a missing ledger row, want 0: %+v", len(rec.calls), rec.calls)
		}
	})

	t.Run("other directory error is returned, not swallowed", func(t *testing.T) {
		cli, _ := newGateDirectory(t, term, http.StatusInternalServerError, cluster.TermRecord{})
		rec := &recordingReconciler{}
		n := gateNode(t, cli, rec, map[string]int{"alpha": 5})

		err := n.runGate(context.Background(), term)
		if err == nil {
			t.Fatal("runGate on a directory 500 = nil, want the error (the loop must retry, not adopt unverified)")
		}

		if errors.Is(err, directory.ErrNotFound) {
			t.Fatalf("a 500 must not read as ErrNotFound (that clears the gate): %v", err)
		}

		if !strings.Contains(err.Error(), "500") {
			t.Fatalf("err = %v, want the directory's HTTP 500", err)
		}

		if len(rec.calls) != 0 {
			t.Fatalf("Reconcile called on a failed ledger read: %+v", rec.calls)
		}
	})
}

// TestRunGateNeverTruncatesOnAmbiguity pins the guard RFC-0024 keeps
// unchanged for old, capped ledger rows: a namespace ABSENT from the
// record's PromotionMarks is skipped, never reconciled, however many rows
// the engine holds for it. Absence means "the candidate had nothing" or
// "the marks were capped" (D4-1) — truncating on that ambiguity destroys
// good data. Regression it pins: treating absent as fork point 0.
func TestRunGateNeverTruncatesOnAmbiguity(t *testing.T) {
	const term = 9

	cases := []struct {
		name  string
		marks map[string]cluster.Marks
	}{
		{"record has no marks at all", nil},
		{"record has marks for other namespaces only", map[string]cluster.Marks{"other": {Written: 100}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, _ := newGateDirectory(t, term, http.StatusOK, cluster.TermRecord{
				NodeID: gateGroup, Term: term, PromotionMarks: tc.marks,
			})
			rec := &recordingReconciler{}
			// The member holds 50 rows for "alpha", which the record omits.
			n := gateNode(t, cli, rec, map[string]int{"alpha": 50})

			if err := n.runGate(context.Background(), term); err != nil {
				t.Fatalf("runGate = %v, want nil", err)
			}

			if len(rec.calls) != 0 {
				t.Fatalf("Reconcile called for a namespace absent from the record: %+v", rec.calls)
			}
		})
	}
}

// TestRunGateHeadWithinForkIsNotForked pins the strict inequality: a head at
// or below the candidate's written position is a member that is caught up
// or BEHIND, not one holding a forked suffix — behind is the follower's
// ordinary job, and reconciling it would truncate rows the new timeline
// does adopt. Regression it pins: head < fork.Written (or ==) reconciling.
func TestRunGateHeadWithinForkIsNotForked(t *testing.T) {
	const term = 3

	cases := []struct {
		name    string
		written int64
		rows    int
	}{
		{"head equals fork", 10, 10},
		{"head below fork", 10, 4},
		{"empty engine, fork beyond", 10, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, _ := newGateDirectory(t, term, http.StatusOK, cluster.TermRecord{
				NodeID: gateGroup, Term: term,
				PromotionMarks: map[string]cluster.Marks{"alpha": {Written: tc.written}},
			})
			rec := &recordingReconciler{}
			rows := map[string]int{}
			if tc.rows > 0 {
				rows["alpha"] = tc.rows
			}

			n := gateNode(t, cli, rec, rows)

			if err := n.runGate(context.Background(), term); err != nil {
				t.Fatalf("runGate = %v, want nil", err)
			}

			if len(rec.calls) != 0 {
				t.Fatalf("Reconcile called with head <= fork: %+v", rec.calls)
			}
		})
	}
}

// TestRunGateForkedWithoutReconciler pins the loud stall: a forked suffix
// with no Reconciler must return ErrForkedNoReconciler (so the loop keeps
// refusing to follow), never proceed to follow over forked rows. The
// production default is ArchiveTruncate; a nil here is a Config that
// bypassed withDefaults, and the gate must fail closed.
func TestRunGateForkedWithoutReconciler(t *testing.T) {
	const term = 4

	cli, _ := newGateDirectory(t, term, http.StatusOK, cluster.TermRecord{
		NodeID: gateGroup, Term: term,
		PromotionMarks: map[string]cluster.Marks{"alpha": {Written: 3}},
	})
	n := gateNode(t, cli, nil, map[string]int{"alpha": 8})

	err := n.runGate(context.Background(), term)
	if !errors.Is(err, ErrForkedNoReconciler) {
		t.Fatalf("runGate = %v, want ErrForkedNoReconciler", err)
	}

	// The message names the suffix so the operator can act on it.
	for _, want := range []string{"alpha", "[3, 8)", "term 4"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %q, want it to mention %q", err, want)
		}
	}
}

// TestRunGateReconcilesForkedSuffix pins the Reconcile contract: called
// exactly once, with (namespace, term, fork.Written, head) — the half-open
// forked range [fork, head) the Reconciler will quarantine. Off-by-one in
// either bound would archive good rows or leave forked ones. A Reconciler
// failure must come back wrapped with the namespace and still satisfy
// errors.Is against the original, so the loop retries the gate.
func TestRunGateReconcilesForkedSuffix(t *testing.T) {
	const term = 11

	record := cluster.TermRecord{
		NodeID: gateGroup, Term: term,
		PromotionMarks: map[string]cluster.Marks{"alpha": {Written: 6}},
	}

	t.Run("called once with the exact range", func(t *testing.T) {
		cli, _ := newGateDirectory(t, term, http.StatusOK, record)
		rec := &recordingReconciler{}
		n := gateNode(t, cli, rec, map[string]int{"alpha": 9})

		if err := n.runGate(context.Background(), term); err != nil {
			t.Fatalf("runGate = %v, want nil", err)
		}

		want := []reconcileCall{{ns: "alpha", term: term, fork: 6, head: 9}}
		if len(rec.calls) != 1 || rec.calls[0] != want[0] {
			t.Fatalf("Reconcile calls = %+v, want exactly %+v", rec.calls, want)
		}
	})

	t.Run("reconciler error is wrapped and unwrappable", func(t *testing.T) {
		cli, _ := newGateDirectory(t, term, http.StatusOK, record)
		boom := errors.New("archive disk full")
		rec := &recordingReconciler{err: boom}
		n := gateNode(t, cli, rec, map[string]int{"alpha": 9})

		err := n.runGate(context.Background(), term)
		if err == nil {
			t.Fatal("runGate swallowed a Reconciler error; the gate would clear over a forked suffix")
		}

		if !errors.Is(err, boom) {
			t.Fatalf("err = %v, want errors.Is(err, the Reconciler's error)", err)
		}

		if !strings.Contains(err.Error(), "gate reconcile alpha") {
			t.Fatalf("err = %q, want the \"gate reconcile alpha\" wrap", err)
		}

		if len(rec.calls) != 1 {
			t.Fatalf("Reconcile calls = %d, want 1", len(rec.calls))
		}
	})
}

// TestRunGateReconcilesOnlyTheForkedNamespace pins per-namespace judgment:
// with several namespaces in one record, only the one whose head passes its
// own fork point is reconciled; a caught-up one and one behind are left
// alone, and a held namespace the record omits is left alone too. runGate
// walks the record's marks in random map order, so the assertion is on the
// ONE call expected — a count and its contents, never a position in a
// longer list. Regression it pins: one namespace's fork triggering (or
// suppressing) reconciliation of another.
func TestRunGateReconcilesOnlyTheForkedNamespace(t *testing.T) {
	const term = 5

	cli, _ := newGateDirectory(t, term, http.StatusOK, cluster.TermRecord{
		NodeID: gateGroup, Term: term,
		PromotionMarks: map[string]cluster.Marks{
			"caught": {Written: 4},  // head 4: equal, not forked
			"behind": {Written: 20}, // head 2: behind, not forked
			"forked": {Written: 3},  // head 7: [3, 7) is the suffix
		},
	})
	rec := &recordingReconciler{}
	n := gateNode(t, cli, rec, map[string]int{"caught": 4, "behind": 2, "forked": 7, "omitted": 30})

	if err := n.runGate(context.Background(), term); err != nil {
		t.Fatalf("runGate = %v, want nil", err)
	}

	want := reconcileCall{ns: "forked", term: term, fork: 3, head: 7}
	if len(rec.calls) != 1 || rec.calls[0] != want {
		t.Fatalf("Reconcile calls = %+v, want exactly [%+v]", rec.calls, want)
	}
}

// TestRunGateHeadError pins that an engine that cannot answer Head for a
// namespace in the record fails the gate (wrapped "gate head <ns>") rather
// than skipping it: an unverifiable namespace must keep the gate armed, not
// silently clear it. The failure is manufactured deterministically: the
// engine is closed, and the namespace was never appended, so Head falls
// through to the manifest, whose database is closed.
func TestRunGateHeadError(t *testing.T) {
	const term = 6

	cli, _ := newGateDirectory(t, term, http.StatusOK, cluster.TermRecord{
		NodeID: gateGroup, Term: term,
		PromotionMarks: map[string]cluster.Marks{"never-appended": {Written: 1}},
	})
	rec := &recordingReconciler{}
	n := gateNode(t, cli, rec, nil)

	// bareNode's own cleanup closes the engine again; Engine.Close is
	// idempotent, so the double close is safe — do not "fix" it.
	if err := n.eng.Close(); err != nil {
		t.Fatalf("close engine: %v", err)
	}

	err := n.runGate(context.Background(), term)
	if err == nil {
		t.Fatal("runGate = nil with an engine that cannot report Head, want the error")
	}

	if !strings.Contains(err.Error(), "gate head never-appended") {
		t.Fatalf("err = %q, want the \"gate head never-appended\" wrap", err)
	}

	if len(rec.calls) != 0 {
		t.Fatalf("Reconcile called after a Head failure: %+v", rec.calls)
	}
}
