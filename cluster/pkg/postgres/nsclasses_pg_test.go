package postgres

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// Namespace classes (nsclasses.go) against a real Postgres (compose, or
// TEST_PG_DSN): what counts as a class, what counts as Data, and that the
// counts and the page are about one set. The visibility rules themselves
// (tenant wall, D-A10) are pinned end to end by the API package's
// namespaceclasses_pg_test.go.

type classFixture struct {
	t      *testing.T
	s      *Store
	ctx    context.Context
	run    string
	group  string
	tenant Tenant
}

func newClassFixture(t *testing.T) *classFixture {
	t.Helper()
	s := pgStore(t)
	f := &classFixture{t: t, s: s, ctx: context.Background(), run: fmt.Sprintf("%d", time.Now().UnixNano())}
	f.group = "cls-g-" + f.run
	if err := s.Register(f.ctx, cluster.Node{ID: f.group, BaseURL: "http://" + f.group}); err != nil {
		t.Fatal(err)
	}

	tenant, err := s.CreateTenant(f.ctx, "cls-t-"+f.run, "Classes", nil)
	if err != nil {
		t.Fatal(err)
	}

	f.tenant = tenant
	return f
}

// ns pins an operator-made namespace (unowned, no creator) with scope.
func (f *classFixture) ns(name string, scope map[string]any) string {
	f.t.Helper()
	ns := "cls-" + name + "-" + f.run
	if _, err := f.s.Pin(f.ctx, ns, f.group); err != nil {
		f.t.Fatal(err)
	}

	if ok, err := f.s.ClaimNamespace(f.ctx, ns, f.tenant.ID, nil, nil); err != nil || !ok {
		f.t.Fatalf("claim %s: %v %v", ns, ok, err)
	}

	if err := f.s.SetScope(f.ctx, ns, scope, false); err != nil {
		f.t.Fatal(err)
	}

	return ns
}

func (f *classFixture) page(filt TenantNamespaceFilter) []string {
	f.t.Helper()
	filt.TenantID, filt.Limit = f.tenant.ID, PageCap
	metas, err := f.s.FindTenantNamespaces(f.ctx, filt)
	if err != nil {
		f.t.Fatal(err)
	}

	out := []string{}
	for _, m := range metas {
		out = append(out, strings.TrimSuffix(strings.TrimPrefix(m.Namespace, "cls-"), "-"+f.run))
	}

	sort.Strings(out)
	return out
}

func (f *classFixture) counts(filt TenantNamespaceFilter) NamespaceClassCounts {
	f.t.Helper()
	filt.TenantID = f.tenant.ID
	c, err := f.s.NamespaceClassCounts(f.ctx, filt)
	if err != nil {
		f.t.Fatal(err)
	}

	return c
}

func TestNamespaceClassSemantics(t *testing.T) {
	f := newClassFixture(t)
	f.ns("chan", map[string]any{"class": []any{"shared"}})
	f.ns("sess", map[string]any{"class": []any{"private", "session"}})
	f.ns("dup", map[string]any{"class": []any{"shared", "shared"}}) // counted once
	f.ns("lone", map[string]any{"class": "shared"})                 // a lone string reads as ["shared"]
	f.ns("raw", map[string]any{"firm": "x"})                        // no class key: Data
	f.ns("empty", map[string]any{"class": []any{}})                 // no class strings: Data
	f.ns("junk", map[string]any{"class": []any{7, "", nil}})        // no class strings: Data
	f.ns("nullc", map[string]any{"class": nil})                     // null: Data

	shared := f.page(TenantNamespaceFilter{Class: "shared"})
	if want := []string{"chan", "dup", "lone"}; fmt.Sprint(shared) != fmt.Sprint(want) {
		t.Fatalf("class=shared: %v, want %v", shared, want)
	}

	// Groups are not exclusive: sess is in both private and session.
	if got := f.page(TenantNamespaceFilter{Class: "session"}); fmt.Sprint(got) != "[sess]" {
		t.Fatalf("class=session: %v", got)
	}

	data := f.page(TenantNamespaceFilter{Unclassified: true})
	if want := []string{"empty", "junk", "nullc", "raw"}; fmt.Sprint(data) != fmt.Sprint(want) {
		t.Fatalf("unclassified: %v, want %v", data, want)
	}

	c := f.counts(TenantNamespaceFilter{Class: "shared"})
	if c.All != 8 || c.Unclassified != 4 || c.Total != 3 || c.Truncated {
		t.Fatalf("counts: %+v", c)
	}

	got := map[string]int{}
	for _, cc := range c.Classes {
		got[cc.Class] = cc.Count
	}

	if fmt.Sprint(got) != fmt.Sprint(map[string]int{"private": 1, "session": 1, "shared": 3}) {
		t.Fatalf("per class: %v", got)
	}

	// Busiest class first.
	if c.Classes[0].Class != "shared" {
		t.Fatalf("order: %+v", c.Classes)
	}

	// FindByName is the same set with no class filter.
	all, err := f.s.FindByName(f.ctx, f.tenant.ID, "", "", "", PageCap, 0, "")
	if err != nil || len(all) != c.All {
		t.Fatalf("FindByName answered %d (%v), counts.all %d", len(all), err, c.All)
	}

	// The name search narrows the counts and the page together.
	c = f.counts(TenantNamespaceFilter{Query: "cls-s"})
	if c.All != 1 || c.Unclassified != 0 || len(c.Classes) != 2 {
		t.Fatalf("q=cls-s counts: %+v", c)
	}
}

// TestNamespaceClassCountCap: a product writing one class per namespace
// cannot turn the counts into a listing; the busiest classes come back
// and Truncated says there are more.
func TestNamespaceClassCountCap(t *testing.T) {
	f := newClassFixture(t)
	f.ns("busy-a", map[string]any{"class": []any{"busy"}})
	f.ns("busy-b", map[string]any{"class": []any{"busy"}})
	for i := 0; i < classCountCap+2; i++ {
		f.ns(fmt.Sprintf("u%d", i), map[string]any{"class": []any{fmt.Sprintf("unique-%03d", i)}})
	}

	c := f.counts(TenantNamespaceFilter{})
	if len(c.Classes) != classCountCap || !c.Truncated || c.Classes[0].Class != "busy" || c.Classes[0].Count != 2 {
		t.Fatalf("capped counts: %d classes, truncated %v, first %+v", len(c.Classes), c.Truncated, c.Classes[0])
	}
}

// TestNamespaceClassFilterUsesScopeIndex: the class filter is a GIN
// containment the planner can serve from idx_pin_scope (forced here,
// since a test table is too small for the planner to prefer an index).
func TestNamespaceClassFilterUsesScopeIndex(t *testing.T) {
	f := newClassFixture(t)
	f.ns("chan", map[string]any{"class": []any{"shared"}})
	tx, err := f.s.db.BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(f.ctx, `SET LOCAL enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}

	pred, args, err := classPredicate(TenantNamespaceFilter{Class: "shared"}, nil)
	if err != nil {
		t.Fatal(err)
	}

	rows, err := tx.QueryContext(f.ctx, `EXPLAIN SELECT p.namespace FROM statefs_cluster_namespace_pin p WHERE `+pred, args...)
	if err != nil {
		t.Fatal(err)
	}

	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}

		plan.WriteString(line + "\n")
	}

	if !strings.Contains(plan.String(), "idx_pin_scope") {
		t.Fatalf("class filter plan does not use idx_pin_scope:\n%s", plan.String())
	}
}

// Tags are scope.tags: strings in a list, or a lone string. Any other shape
// matches nothing and breaks nothing.
func TestTagSearchShapes(t *testing.T) {
	f := newClassFixture(t)
	f.ns("list", map[string]any{"tags": []any{"red-team", 7, nil}})
	f.ns("lone", map[string]any{"tags": "Red"})
	f.ns("object", map[string]any{"tags": map[string]any{"red": "red"}})
	f.ns("null", map[string]any{"tags": nil})
	f.ns("none", map[string]any{"note": "red"})

	if got := f.page(TenantNamespaceFilter{Query: "red", Tags: true}); fmt.Sprint(got) != "[list lone]" {
		t.Fatalf("q=red with tags: %v", got)
	}

	if got := f.page(TenantNamespaceFilter{Query: "red"}); len(got) != 0 {
		t.Fatalf("q=red without tags: %v", got)
	}

	if got := f.page(TenantNamespaceFilter{Tags: true}); len(got) != 5 {
		t.Fatalf("no query lists everything: %v", got)
	}
}
