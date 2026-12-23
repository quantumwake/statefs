package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/quantumwake/statefs/pkg/index"
	"github.com/quantumwake/statefs/pkg/types"
)

// dropBlock removes the block that starts at row from the namespace's blocks,
// which is what older versions could leave.
func dropBlock(t *testing.T, e *Engine, row int64) {
	t.Helper()
	blocks, err := e.SealedBlocks(context.Background(), "ns")
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if b.RowStart == row {
			if err := e.manifest.TombstoneBlocks(context.Background(), []string{b.ID}); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("no block at %d", row)
}

// insertBlock puts a row of the manifest in place, with no file.
func insertBlock(t *testing.T, e *Engine, id string, start, end int64, rows int) {
	t.Helper()
	if err := e.manifest.InsertBlock(context.Background(), &types.Block{
		ID: id, Namespace: "ns", Path: "ns/blocks/" + id, RowStart: start, RowEnd: end, RowCount: rows, Status: types.BlockStatusActive, Tier: types.TierLocal,
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCheckRowsNamesEachFault: at the start, and in one line for each change.
func TestCheckRowsNamesEachFault(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		spoil func(e *Engine)
		want  RowFaults
		count RowFaultCounts
		line  string
	}{
		{"whole", func(*Engine) {}, RowFaults{}, RowFaultCounts{}, ""},
		{"gap", func(e *Engine) { dropBlock(t, e, 20) }, RowFaults{Missing: []RowRange{{20, 40}}}, RowFaultCounts{Missing: 1}, "level=ERROR"},
		{"gap at row 0", func(e *Engine) { dropBlock(t, e, 0) }, RowFaults{Missing: []RowRange{{0, 20}}}, RowFaultCounts{Missing: 1}, "level=ERROR"},
		{"doubled", func(e *Engine) { insertBlock(t, e, "twice", 10, 29, 20) }, RowFaults{Doubled: []RowRange{{10, 20}, {20, 30}}}, RowFaultCounts{Doubled: 1}, "level=WARN"},
		{"displaced", func(e *Engine) { insertBlock(t, e, "merged", 60, 69, 15) }, RowFaults{Displaced: []RowRange{{60, 70}}}, RowFaultCounts{Displaced: 1}, "level=ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := coverageConfig(t)
			cfg.WALRetainUnacked = false // a kept file would bring the rows back
			e := openEngine(t, cfg)
			for i := range 3 {
				applyRows(t, e, 20*i, 20*i+20)
				sealTail(t, e)
			}
			tc.spoil(e)
			if err := e.Close(); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			e, err := NewEngine(cfg, slog.New(slog.NewTextHandler(&out, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			if got := e.RowFaults(); got != tc.count {
				t.Fatalf("counts after the start %+v, want %+v", got, tc.count)
			}
			got, err := e.CheckRows(ctx, "ns") // a second look adds no line
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("faults %+v, %v, want %+v", got, err, tc.want)
			}

			lines := strings.Count(out.String(), "level=ERROR") + strings.Count(out.String(), "level=WARN")
			if tc.line == "" && lines != 0 || tc.line != "" && (lines != 1 || !strings.Contains(out.String(), tc.line)) {
				t.Fatalf("log, want one line with %q:\n%s", tc.line, out.String())
			}

			names := e.NamespacesMissingRows()
			if (len(names) > 0) != (tc.count.Missing > 0) {
				t.Fatalf("namespaces with missing rows: %v", names)
			}
			if err := e.DeleteNamespace(ctx, "ns"); err != nil {
				t.Fatal(err)
			}
			if got := e.RowFaults(); got != (RowFaultCounts{}) {
				t.Fatalf("counts after the delete %+v", got)
			}
		})
	}
}

// TestRowsWanted: what a bootstrap asks for. Rows that are only in the tail
// are not wanted when nothing else is, so a member that is whole fetches
// nothing. When something is, they are, so the blocks stay in row order.
func TestRowsWanted(t *testing.T) {
	ctx := context.Background()
	e := openEngine(t, coverageConfig(t))
	defer e.Close()
	for i := range 3 {
		applyRows(t, e, 20*i, 20*i+20)
		sealTail(t, e)
	}
	applyRows(t, e, 60, 75)

	ask := func(end int64, want []RowRange) {
		t.Helper()
		got, err := e.RowsWanted(ctx, "ns", end)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("wanted below %d: %v, %v, want %v", end, got, err, want)
		}
	}
	ask(0, nil)
	ask(60, nil)
	ask(75, nil)
	ask(76, []RowRange{{60, 76}})
	dropBlock(t, e, 20)
	ask(20, nil)
	ask(21, []RowRange{{20, 21}})
	ask(75, []RowRange{{20, 40}, {60, 75}})

	if Overlaps([]RowRange{{20, 40}}, 0, 19) || Overlaps([]RowRange{{20, 40}}, 40, 50) ||
		!Overlaps([]RowRange{{20, 40}}, 39, 50) || !Overlaps([]RowRange{{20, 40}}, 0, 20) {
		t.Fatal("Overlaps: a range includes its start and not its end; first and last are both included")
	}
}

// TestAFilledGapIsInTheIndexes: an index that was made over a gap has no entry
// for the rows in it. After the leader's block came in, a lookup finds them.
func TestAFilledGapIsInTheIndexes(t *testing.T) {
	ctx := context.Background()
	leader := leaderOf(t, 20, 20, 20)
	e := openEngine(t, coverageConfig(t))
	defer e.Close()
	for i := range 3 {
		applyRows(t, e, 20*i, 20*i+20)
		sealTail(t, e)
	}
	dropBlock(t, e, 20)
	if err := e.SetIndexes(ctx, "ns", []index.Definition{{Name: "by_user", Type: "hash", Column: "v"}}); err != nil {
		t.Fatal(err)
	}
	applyRows(t, e, 60, 65) // opens the index and brings it to the head

	before := countedSize(t, e)
	installFrom(t, leader, e, 20)
	holdsRows(t, e, 65)
	if after := countedSize(t, e); after.Blocks != before.Blocks+1 || after.BlockBytes <= before.BlockBytes {
		t.Fatalf("the size went from %+v to %+v", before, after)
	}
	for _, row := range []int{0, 19, 20, 39, 40, 64} {
		if got := lookupUser(t, e, "ns", makeRecs(row, 1)[0]["v"].(string)); !reflect.DeepEqual(got, []int64{int64(row)}) {
			t.Fatalf("the index answers %v for row %d", got, row)
		}
	}
}

// TestACutOfANamespaceWithAGap: a cut of the unsealed rows leaves the gap on
// the list. A cut inside the blocks sets the whole namespace aside, so the
// gap goes from the list too.
func TestACutOfANamespaceWithAGap(t *testing.T) {
	ctx := context.Background()
	cfg := coverageConfig(t)
	cfg.WALRetainUnacked = false // a kept file would bring the rows back
	e := openEngine(t, cfg)
	defer e.Close()
	for row := 0; row < 60; row += 20 {
		applyRows(t, e, row, row+20)
		sealTail(t, e)
	}
	applyRows(t, e, 60, 70)
	dropBlock(t, e, 20)
	if _, err := e.CheckRows(ctx, "ns"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		row     int64
		missing int
	}{{65, 1}, {50, 0}} {
		if _, err := e.TruncateToFork(ctx, "ns", tc.row, fmt.Sprintf("cut-%d", tc.row)); err != nil {
			t.Fatal(err)
		}
		if got := e.NamespacesMissingRows(); len(got) != tc.missing {
			t.Fatalf("after a cut at %d: %v", tc.row, got)
		}
	}
}

// TestTheStartFindsAGapInsideTheTail: no block has a row yet, and a WAL file
// in the middle is gone. The query over the blocks sees nothing of this. The
// start says it, and the member does not wait for a second start.
func TestTheStartFindsAGapInsideTheTail(t *testing.T) {
	for name, seal := range map[string]bool{"first rows in the WAL": false, "first rows in a block": true} {
		t.Run(name, func(t *testing.T) {
			cfg := coverageConfig(t)
			cfg.WALRetainUnacked = false
			e := openEngine(t, cfg)
			applyRows(t, e, 0, 20)
			if seal {
				sealTail(t, e)
			}
			e.sealErr = func() error { return errors.New("injected: no seal") }
			for from := 20; from < 60; from += 20 {
				e.rotateActive(context.Background(), "ns")
				applyRows(t, e, from, from+20)
			}
			e.stopSealer()
			crash(e)
			if err := os.Remove(e.walFilePath("ns", 20)); err != nil {
				t.Fatal(err)
			}

			e = openEngine(t, cfg)
			defer e.Close()
			stored, _ := e.rowFaults.Load("ns")
			if want := (RowFaults{Missing: []RowRange{{20, 40}}}); !reflect.DeepEqual(stored, want) {
				t.Fatalf("the start found %+v, want %+v", stored, want)
			}
		})
	}
}
