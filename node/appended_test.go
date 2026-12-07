// appended_test.go — buildHeartbeat's activity signal (delta 14 / RFC-0018
// §11): rises reported, unchanged namespaces silent, the cap and its
// overflow carry-over, a recreated namespace resetting its baseline, and a
// deleted namespace being forgotten. White-box (package node) so the tests
// can inspect n.reportedHeads directly rather than infer it from the wire.
package node

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/pkg/types"
)

// appendRows appends count records to namespace on n's engine directly —
// bypassing the door (n.Append), which bareNode never wires up, exactly as
// buildHeartbeat's own NamespaceSize reads bypass it.
func appendRows(t *testing.T, n *Node, ctx context.Context, namespace string, count int) {
	t.Helper()

	records := make([]types.Record, count)
	for i := range records {
		records[i] = types.Record{"i": int64(i)}
	}

	if _, err := n.eng.Append(ctx, namespace, records); err != nil {
		t.Fatalf("append %d rows to %q: %v", count, namespace, err)
	}
}

// TestAppendedSince_RisesReported: two namespaces appended before the
// first-ever heartbeat both show up in Appended at their full head — the
// baseline for a namespace never reported before is zero.
func TestAppendedSince_RisesReported(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	ctx := context.Background()

	appendRows(t, n, ctx, "a", 10)
	appendRows(t, n, ctx, "b", 4)

	hb, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("buildHeartbeat: %v", err)
	}

	if hb.Appended["a"] != 10 || hb.Appended["b"] != 4 {
		t.Fatalf("Appended = %v, want {a:10, b:4}", hb.Appended)
	}

	if hb.AppendedOverflow != 0 {
		t.Fatalf("AppendedOverflow = %d, want 0", hb.AppendedOverflow)
	}

	if n.reportedHeads["a"] != 10 || n.reportedHeads["b"] != 4 {
		t.Fatalf("reportedHeads = %v, want {a:10, b:4} (the baseline advances for every namespace sent)", n.reportedHeads)
	}
}

// TestAppendedSince_UnchangedNotReported: a second heartbeat with no new
// rows carries no Appended entry for a namespace whose head has not moved
// since it was last reported.
func TestAppendedSince_UnchangedNotReported(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	ctx := context.Background()

	appendRows(t, n, ctx, "a", 10)
	if _, err := n.buildHeartbeat(ctx); err != nil {
		t.Fatalf("first buildHeartbeat: %v", err)
	}

	hb, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("second buildHeartbeat: %v", err)
	}

	if len(hb.Appended) != 0 {
		t.Fatalf("Appended = %v, want empty (head unchanged since last report)", hb.Appended)
	}
}

// TestAppendedSince_CapAndOverflowCarriesToNextBeat: with AppendedCap=1 and
// two namespaces rising in the same beat, only the larger rise is sent and
// the smaller counts as overflow; the smaller's un-advanced baseline means
// its full rise is still there — and now the only candidate — on the next
// beat.
func TestAppendedSince_CapAndOverflowCarriesToNextBeat(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	n.cfg.AppendedCap = 1
	ctx := context.Background()

	appendRows(t, n, ctx, "big", 10)
	appendRows(t, n, ctx, "small", 5)

	hb, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("first buildHeartbeat: %v", err)
	}

	if len(hb.Appended) != 1 || hb.Appended["big"] != 10 {
		t.Fatalf("Appended = %v, want exactly {big:10} (the larger rise wins the one slot)", hb.Appended)
	}

	if hb.AppendedOverflow != 1 {
		t.Fatalf("AppendedOverflow = %d, want 1 (small's rise did not fit)", hb.AppendedOverflow)
	}

	if _, sent := n.reportedHeads["small"]; sent {
		t.Fatalf("reportedHeads[small] = %v, want absent — an overflowed namespace's baseline must not advance", n.reportedHeads["small"])
	}

	hb, err = n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("second buildHeartbeat: %v", err)
	}

	if len(hb.Appended) != 1 || hb.Appended["small"] != 5 {
		t.Fatalf("Appended = %v, want exactly {small:5} carried over from the overflow", hb.Appended)
	}

	if hb.AppendedOverflow != 0 {
		t.Fatalf("AppendedOverflow = %d, want 0 (big is unchanged, small now fits alone)", hb.AppendedOverflow)
	}
}

// TestAppendedSince_RecreateResetsBaseline: a namespace deleted and reborn
// with FEWER rows than its old high-water mark resets the baseline
// silently — no Appended entry for the drop — and a later rise past the
// new, lower baseline reports normally.
func TestAppendedSince_RecreateResetsBaseline(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	ctx := context.Background()

	appendRows(t, n, ctx, "r", 20)
	if _, err := n.buildHeartbeat(ctx); err != nil {
		t.Fatalf("first buildHeartbeat: %v", err)
	}

	if err := n.eng.DeleteNamespace(ctx, "r"); err != nil {
		t.Fatalf("delete namespace: %v", err)
	}

	appendRows(t, n, ctx, "r", 5)
	hb, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("second buildHeartbeat: %v", err)
	}

	if _, reported := hb.Appended["r"]; reported {
		t.Fatalf("Appended = %v, want no entry for r (5 < the stale baseline 20 — a reset, not a rise)", hb.Appended)
	}

	if n.reportedHeads["r"] != 5 {
		t.Fatalf("reportedHeads[r] = %d, want 5 (the baseline resets to the recreated namespace's head)", n.reportedHeads["r"])
	}

	appendRows(t, n, ctx, "r", 3) // 5 -> 8, a genuine rise past the NEW baseline
	hb, err = n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("third buildHeartbeat: %v", err)
	}

	if hb.Appended["r"] != 8 {
		t.Fatalf("Appended[r] = %v, want 8 (a rise past the reset baseline)", hb.Appended)
	}
}

// TestAppendedSince_DeletedForgotten: a namespace that stops existing is
// dropped from reportedHeads entirely, not merely left unreported — so a
// namespace later recreated under the same name starts from a clean
// baseline rather than one a prior incarnation left behind.
func TestAppendedSince_DeletedForgotten(t *testing.T) {
	n := bareNode(t, 2*time.Second)
	ctx := context.Background()

	appendRows(t, n, ctx, "d", 7)
	if _, err := n.buildHeartbeat(ctx); err != nil {
		t.Fatalf("first buildHeartbeat: %v", err)
	}

	if _, tracked := n.reportedHeads["d"]; !tracked {
		t.Fatalf("reportedHeads[d] missing before deletion — the earlier report did not stick")
	}

	if err := n.eng.DeleteNamespace(ctx, "d"); err != nil {
		t.Fatalf("delete namespace: %v", err)
	}

	hb, err := n.buildHeartbeat(ctx)
	if err != nil {
		t.Fatalf("second buildHeartbeat: %v", err)
	}

	if _, reported := hb.Appended["d"]; reported {
		t.Fatalf("Appended = %v, want no entry for a deleted namespace", hb.Appended)
	}

	if _, tracked := n.reportedHeads["d"]; tracked {
		t.Fatalf("reportedHeads[d] still present after deletion, want forgotten")
	}
}

// baselineNode is a Node with nothing but what appendedSince reads — the
// cap and the baseline map. The two tests below drive appendedSince
// directly rather than through buildHeartbeat (no engine can be made to
// fail one NamespaceSize read on demand, nor to produce two exactly equal
// rises reproducibly), so an engine would be dead weight here.
func baselineNode(appendedCap int) *Node {
	return &Node{cfg: Config{AppendedCap: appendedCap}, reportedHeads: map[string]int64{}}
}

// TestAppendedSince_SizingFailureKeepsBaseline: buildHeartbeat SKIPS a
// namespace whose NamespaceSize read fails, so such a namespace is in the
// held list but absent from sizes. That is not a deletion: its baseline
// must survive, or its whole head re-reports as a rise on the next beat,
// burning cap slots and inflating appended_overflow for a namespace that
// never moved. Calls appendedSince directly — the only way to present the
// held/sizes disagreement a failing engine read produces.
func TestAppendedSince_SizingFailureKeepsBaseline(t *testing.T) {
	n := baselineNode(512)

	held := []string{"sized", "unsizable"}
	sized := map[string]cluster.NamespaceSize{"sized": {Rows: 3}, "unsizable": {Rows: 9}}
	if appended, overflow := n.appendedSince(held, sized); len(appended) != 2 || overflow != 0 {
		t.Fatalf("first beat: appended=%v overflow=%d, want both namespaces reported", appended, overflow)
	}

	// The second beat's sizing read fails for "unsizable" — held, unsized.
	appended, overflow := n.appendedSince(held, map[string]cluster.NamespaceSize{"sized": {Rows: 3}})
	if len(appended) != 0 || overflow != 0 {
		t.Fatalf("beat with a failed sizing read: appended=%v overflow=%d, want nothing reported", appended, overflow)
	}

	if n.reportedHeads["unsizable"] != 9 {
		t.Fatalf("reportedHeads[unsizable] = %d, want 9 — a failed size read is not a deletion", n.reportedHeads["unsizable"])
	}

	// And once it sizes again at the same head, it is still not a rise.
	if appended, _ := n.appendedSince(held, sized); len(appended) != 0 {
		t.Fatalf("recovered beat: appended=%v, want empty (the head never moved)", appended)
	}

	// A namespace genuinely gone from the held list IS forgotten.
	n.appendedSince([]string{"sized"}, map[string]cluster.NamespaceSize{"sized": {Rows: 3}})
	if _, tracked := n.reportedHeads["unsizable"]; tracked {
		t.Fatalf("reportedHeads = %v, want unsizable forgotten once it left the held list", n.reportedHeads)
	}
}

// TestAppendedSince_TieBreakIsDeterministic: two namespaces rising by the
// SAME amount compete for one cap slot; the name breaks the tie, so which
// one is sent does not depend on map iteration order. Run enough times
// that an untied sort would almost certainly disagree with itself.
func TestAppendedSince_TieBreakIsDeterministic(t *testing.T) {
	held := []string{"alpha", "beta"}
	sizes := map[string]cluster.NamespaceSize{"alpha": {Rows: 5}, "beta": {Rows: 5}}

	for attempt := 0; attempt < 64; attempt++ {
		appended, overflow := baselineNode(1).appendedSince(held, sizes)
		if len(appended) != 1 || appended["alpha"] != 5 || overflow != 1 {
			t.Fatalf("attempt %d: appended=%v overflow=%d, want {alpha:5} and 1 overflow (the name breaks an equal rise)", attempt, appended, overflow)
		}
	}
}

// TestAppendedSince_RestartBacklogNeverDelaysRealActivity: the restart shape with NOTHING
// pre-seeded, which is the only shape a restarted process ever has.
//
// 5,000 idle namespaces holding large heads plus one small namespace
// that is appended to every beat. Beat 1 is a pure backlog drain: no
// namespace has a previous local sample, so none is "moving" and the cap
// goes to the largest heads. From beat 2 the busy namespace is the only
// one whose head MOVED since the last sample, so it is reported at once
// — two beats (~4s at the default interval), not the ten the
// reported-state tier left it waiting.
func TestAppendedSince_RestartBacklogNeverDelaysRealActivity(t *testing.T) {
	const (
		idleNamespaces = 5000
		slots          = 512
	)

	n := baselineNode(slots)
	held := make([]string, 0, idleNamespaces+1)
	sizes := map[string]cluster.NamespaceSize{"busy": {Rows: 3}}
	held = append(held, "busy")
	for i := 0; i < idleNamespaces; i++ {
		name := fmt.Sprintf("idle-%04d", i)
		held = append(held, name)
		sizes[name] = cluster.NamespaceSize{Rows: int64(100_000 + i)}
	}

	// Beat 1: a cold process. Nothing moved (there was no earlier sample
	// to move from), so this is the backlog drain — and the busy
	// namespace, whose head is tiny, does not make the cut.
	appended, overflow := n.appendedSince(held, sizes)
	if len(appended) != slots || overflow != int64(idleNamespaces+1-slots) {
		t.Fatalf("beat 1: %d appended, %d overflow — want a full cap (%d) and the rest overflowed", len(appended), overflow, slots)
	}

	// Beat 2: the busy namespace is appended to. It is now the only
	// namespace whose head moved since the previous sample, so it leads
	// the whole beat however large the backlog behind it is.
	sizes["busy"] = cluster.NamespaceSize{Rows: 6}
	appended, _ = n.appendedSince(held, sizes)
	if appended["busy"] != 6 {
		t.Fatalf("beat 2: appended[busy] = %d (present=%t), want 6 — observed activity must outrank a 5,000-namespace backlog",
			appended["busy"], appended["busy"] != 0)
	}
}

// TestAppendedSince_NewNamespaceNeverStarves: the starvation the
// reported-state tier introduced — while MORE than
// AppendedCap already-known namespaces rise every single beat, a
// namespace first seen mid-flight must still be reported. Ageing inside
// the tier is what guarantees it: a rise that keeps losing climbs to the
// front of its tier beat by beat.
//
// 600 busy namespaces (cap 512, so 88 lose every beat) plus one new
// namespace created on beat 2 and appended to every beat after it.
func TestAppendedSince_NewNamespaceNeverStarves(t *testing.T) {
	const (
		busyNamespaces = 600
		slots          = 512
	)

	n := baselineNode(slots)
	held := make([]string, 0, busyNamespaces+1)
	sizes := map[string]cluster.NamespaceSize{}
	for i := 0; i < busyNamespaces; i++ {
		name := fmt.Sprintf("busy-%04d", i)
		held = append(held, name)
		sizes[name] = cluster.NamespaceSize{Rows: int64(1000 + i)}
	}

	n.appendedSince(held, sizes) // beat 1: the cold-start backlog

	held = append(held, "newcomer")
	reported := 0
	for beat := 2; beat <= 12 && reported == 0; beat++ {
		for i := 0; i < busyNamespaces; i++ {
			name := fmt.Sprintf("busy-%04d", i)
			sizes[name] = cluster.NamespaceSize{Rows: sizes[name].Rows + int64(10+i)}
		}

		sizes["newcomer"] = cluster.NamespaceSize{Rows: sizes["newcomer"].Rows + 1}
		appended, _ := n.appendedSince(held, sizes)
		if _, ok := appended["newcomer"]; ok {
			reported = beat
		}
	}

	if reported == 0 {
		t.Fatal("newcomer was never reported in 11 beats behind 600 continuously busy namespaces — ageing does not lift it out of starvation")
	}

	t.Logf("newcomer first reported on beat %d", reported)
	if reported > 5 {
		t.Fatalf("newcomer first reported on beat %d; ageing should lift it within a few beats, not %d", reported, reported)
	}
}

// TestAppendedSince_QuietRiseNeverStarvesBehindSaturatedActivity: ageing
// only reorders WITHIN a
// tier, so with `moved` as the sort's primary key a namespace appended
// ONCE and then quiet would never be reported at all while more than
// AppendedCap namespaces move every beat. That is a genuine append the
// directory would never learn about. takeRises reserves a share of the
// cap for the oldest waiting rises, so it lands.
//
// 600 namespaces appended to on every beat (cap 512, so 88 lose each
// beat and the tier never empties), plus one namespace appended a single
// time and then left alone.
func TestAppendedSince_QuietRiseNeverStarvesBehindSaturatedActivity(t *testing.T) {
	const (
		busyNamespaces = 600
		slots          = 512
	)

	n := baselineNode(slots)
	held := make([]string, 0, busyNamespaces+1)
	sizes := map[string]cluster.NamespaceSize{}
	for i := 0; i < busyNamespaces; i++ {
		name := fmt.Sprintf("busy-%04d", i)
		held = append(held, name)
		sizes[name] = cluster.NamespaceSize{Rows: int64(1000 + i)}
	}

	n.appendedSince(held, sizes) // beat 1: the cold-start backlog

	// The quiet namespace appears, is appended to once, and never again.
	held = append(held, "quiet")
	sizes["quiet"] = cluster.NamespaceSize{Rows: 7}

	reported := 0
	for beat := 2; beat <= 20 && reported == 0; beat++ {
		for i := 0; i < busyNamespaces; i++ {
			name := fmt.Sprintf("busy-%04d", i)
			sizes[name] = cluster.NamespaceSize{Rows: sizes[name].Rows + int64(10+i)}
		}

		appended, _ := n.appendedSince(held, sizes)
		if appended["quiet"] == 7 {
			reported = beat
		}
	}

	if reported == 0 {
		t.Fatal("a namespace appended once and then quiet was never reported behind 600 continuously busy ones — the drain reserve does not work")
	}

	t.Logf("quiet rise reported on beat %d", reported)
	if reported > 4 {
		t.Fatalf("quiet rise first reported on beat %d, want it within a few beats of the append", reported)
	}
}

// TestAppendedSince_PreRestartAppendSurvivesSaturation: the same reserve,
// in the shape §11 promises is never lost — a namespace appended between
// a member's last report and its restart. After the restart its head
// stands above nothing (the baseline is empty) and it never moves again,
// so it is a tier-0 rise for good; the reserve is what gets it out.
func TestAppendedSince_PreRestartAppendSurvivesSaturation(t *testing.T) {
	const (
		busyNamespaces = 600
		slots          = 512
	)

	n := baselineNode(slots) // a freshly restarted process: every map empty
	held := make([]string, 0, busyNamespaces+1)
	sizes := map[string]cluster.NamespaceSize{"stranded": {Rows: 42}}
	held = append(held, "stranded")
	for i := 0; i < busyNamespaces; i++ {
		name := fmt.Sprintf("busy-%04d", i)
		held = append(held, name)
		sizes[name] = cluster.NamespaceSize{Rows: int64(100_000 + i)}
	}

	reported := 0
	for beat := 1; beat <= 20 && reported == 0; beat++ {
		if beat > 1 {
			for i := 0; i < busyNamespaces; i++ {
				name := fmt.Sprintf("busy-%04d", i)
				sizes[name] = cluster.NamespaceSize{Rows: sizes[name].Rows + int64(10+i)}
			}
		}

		appended, _ := n.appendedSince(held, sizes)
		if appended["stranded"] == 42 {
			reported = beat
		}
	}

	if reported == 0 {
		t.Fatal("a pre-restart append was never reported behind 600 continuously busy namespaces")
	}

	t.Logf("stranded pre-restart append reported on beat %d", reported)
}
