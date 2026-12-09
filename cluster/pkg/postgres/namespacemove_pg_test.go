// namespacemove_pg_test.go — RFC-0023's move against a REAL Postgres.
//
// Why this file exists: every other test of the move runs on an
// in-memory fake that RE-IMPLEMENTS the planner in Go. Production runs
// the SQL in namespacemove.go, once, on the owner's real namespaces.
// Nothing but a real database proves the jsonb merge, the unique-index
// collisions, the FOR UPDATE serialisation, or the audit round trip. So
// everything here asserts against DATABASE ROWS read back with plain
// SELECTs — never against the plan the code under test just returned.
//
// Running it:
//
//	docker run -d --rm --name statefs-move-pg \
//	  -e POSTGRES_PASSWORD=pw -p 55433:5432 postgres:16
//	TEST_DATABASE_URL='postgres://postgres:pw@localhost:55433/postgres?sslmode=disable' \
//	  go test ./cluster/pkg/postgres/ -run 'PG' -race -count=1
//	docker rm -f statefs-move-pg
//
// postgres:16 is the major version deploy/charts/statefs-directory's
// values.yaml pins (postgres:16-alpine).
//
// SKIPPED unless TEST_DATABASE_URL (or the repo's older TEST_PG_DSN) is
// set. Unlike the pre-existing pgStore helper in instances_test.go this
// one has NO default DSN on purpose: these tests create and DROP
// schemas, and a default pointing at a developer's live cluster
// database is a footgun this file will not hand anyone.
//
// Isolation: every test gets its OWN Postgres schema (search_path),
// migrated from scratch and dropped on cleanup, so tests never see each
// other's tenants, pins or audit rows and may run in any order.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/cluster"
)

// ── harness ──────────────────────────────────────────────────────────

// moveTestDSN answers the base DSN, or "" when this file must skip.
func moveTestDSN() string {
	if dsn := os.Getenv("TEST_DATABASE_URL"); dsn != "" {
		return dsn
	}

	return os.Getenv("TEST_PG_DSN")
}

// pgMoveStore opens a REAL store on a private, freshly migrated schema
// and drops it afterwards. One helper, reusable by every test here.
func pgMoveStore(t *testing.T) *Store {
	t.Helper()

	dsn := moveTestDSN()
	if dsn == "" {
		t.Skip("set TEST_DATABASE_URL (see this file's header for the docker line)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	root, err := New(ctx, dsn, Options{})
	if err != nil || root.Ping(ctx) != nil {
		t.Skipf("no Postgres reachable at TEST_DATABASE_URL: %v", err)
	}

	// The schema name must be a plain identifier: it is the ONE piece of
	// SQL here that cannot be a bind parameter, so it is generated, never
	// taken from anything a caller supplies.
	schema := "mv_" + strings.ReplaceAll(newTestUUID(t), "-", "")[:24]
	if _, err := root.db.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}

	t.Cleanup(func() {
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer dropCancel()
		if _, err := root.db.ExecContext(dropCtx, `DROP SCHEMA `+schema+` CASCADE`); err != nil {
			t.Errorf("drop schema %s: %v", schema, err)
		}

		_ = root.Close()
	})

	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}

	s, err := New(ctx, dsn+separator+"options=-csearch_path%3D"+schema, Options{})
	if err != nil {
		t.Fatalf("open store on schema %s: %v", schema, err)
	}

	t.Cleanup(func() { _ = s.Close() })

	if err := s.Migrate(ctx); err != nil {
		t.Fatalf("migrate schema %s: %v", schema, err)
	}

	return s
}

func newTestUUID(t *testing.T) string {
	t.Helper()
	id, err := newRandomUUID()
	if err != nil {
		t.Fatalf("uuid: %v", err)
	}

	return id
}

// fixture is the little world each test seeds: one group, two tenants,
// and whatever seats and pins the test asks for.
type fixture struct {
	t     *testing.T
	store *Store
	ctx   context.Context
	node  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	s := pgMoveStore(t)
	f := &fixture{t: t, store: s, ctx: context.Background(), node: "group-a"}
	if err := s.Register(f.ctx, cluster.Node{ID: f.node, BaseURL: "http://member"}); err != nil {
		t.Fatalf("register group: %v", err)
	}

	return f
}

// tenant creates a tenant. createdBySeat non-empty mimics a PORTAL-made
// tenant (an application's own sign-up path stamps created_by_membership_id);
// empty is the operator-made kind.
func (f *fixture) tenant(slug, createdBySeat string) Tenant {
	f.t.Helper()
	var by *string
	if createdBySeat != "" {
		by = &createdBySeat
	}

	tn, err := f.store.CreateTenant(f.ctx, slug, slug, by)
	if err != nil {
		f.t.Fatalf("create tenant %s: %v", slug, err)
	}

	return tn
}

// seat creates (or reuses) the identity and seats it in tenantID. The
// reuse matters: the motivating case is ONE identity holding a seat in
// BOTH tenants.
func (f *fixture) seat(username string, tenantID string) Membership {
	f.t.Helper()
	id, ok, err := f.store.IdentityByUsername(f.ctx, username)
	if err != nil {
		f.t.Fatalf("identity lookup %s: %v", username, err)
	}

	if !ok {
		id, err = f.store.CreateIdentity(f.ctx, username, "person", nil)
		if err != nil {
			f.t.Fatalf("create identity %s: %v", username, err)
		}
	}

	m, err := f.store.AddMembership(f.ctx, id.ID, tenantID, false, nil)
	if err != nil {
		f.t.Fatalf("seat %s: %v", username, err)
	}

	return m
}

// pinSpec is everything a seeded namespace may carry, so a test can put
// a realistically FULL row in front of the move and prove the move left
// every part of it alone.
type pinSpec struct {
	namespace   string
	tenantID    string
	owner       *string
	createdBy   *string
	displayName string
	scope       map[string]any
	cordoned    bool
	durability  string
	indexes     []cluster.IndexDefinition
	head        int64
}

func (f *fixture) pin(spec pinSpec) {
	f.t.Helper()
	if _, err := f.store.Pin(f.ctx, spec.namespace, f.node); err != nil {
		f.t.Fatalf("pin %s: %v", spec.namespace, err)
	}

	if spec.tenantID != "" || spec.owner != nil || spec.createdBy != nil {
		ok, err := f.store.ClaimNamespace(f.ctx, spec.namespace, spec.tenantID, spec.owner, spec.createdBy)
		if err != nil || !ok {
			f.t.Fatalf("claim %s: ok=%v err=%v", spec.namespace, ok, err)
		}
	}

	if spec.displayName != "" {
		if err := f.store.SetNamespaceDisplayName(f.ctx, spec.namespace, spec.displayName); err != nil {
			f.t.Fatalf("display name %s: %v", spec.namespace, err)
		}
	}

	if spec.scope != nil {
		if err := f.store.SetScope(f.ctx, spec.namespace, spec.scope, false); err != nil {
			f.t.Fatalf("scope %s: %v", spec.namespace, err)
		}
	}

	if spec.cordoned {
		if err := f.store.SetCordon(f.ctx, spec.namespace, true); err != nil {
			f.t.Fatalf("cordon %s: %v", spec.namespace, err)
		}
	}

	if spec.durability != "" {
		if err := f.store.SetDurability(f.ctx, spec.namespace, spec.durability); err != nil {
			f.t.Fatalf("durability %s: %v", spec.namespace, err)
		}
	}

	if spec.indexes != nil {
		if err := f.store.SetIndexes(f.ctx, spec.namespace, spec.indexes); err != nil {
			f.t.Fatalf("indexes %s: %v", spec.namespace, err)
		}
	}

	if spec.head > 0 {
		at := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
		if err := f.store.RecordAppends(f.ctx, f.node, cluster.RolePrimary,
			map[string]int64{spec.namespace: spec.head}, at); err != nil {
			f.t.Fatalf("record appends %s: %v", spec.namespace, err)
		}
	}
}

func (f *fixture) grant(membershipID, namespace, access string) {
	f.t.Helper()
	if err := f.store.UpsertGrant(f.ctx, membershipID, namespace, access, nil); err != nil {
		f.t.Fatalf("grant %s on %s: %v", membershipID, namespace, err)
	}
}

// ── row-level snapshots (the assertions this file trusts) ────────────

// pinRow is EVERY column of a pin, read straight out of the table.
// `*::text` on the jsonb columns is deliberate: it captures Postgres's
// own normalised rendering, so "byte-identical" here means what the
// database actually stores, not what Go would re-marshal.
type pinRow struct {
	Namespace    string
	NodeID       string
	PinnedAt     time.Time
	Scope        string
	Cordoned     bool
	Durability   string
	DisplayName  string
	TenantID     sql.NullString
	Owner        sql.NullString
	CreatedBy    sql.NullString
	IndexesJSON  sql.NullString
	Head         sql.NullInt64
	LastAppendAt sql.NullTime
}

const pinRowColumns = `namespace, node_id, pinned_at, scope::text, cordoned, durability, display_name,
	tenant_id::text, owner_membership_id::text, created_by_membership_id, indexes_json::text, head, last_append_at`

func allPinRows(t *testing.T, s *Store) map[string]pinRow {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT `+pinRowColumns+` FROM statefs_cluster_namespace_pin`)
	if err != nil {
		t.Fatalf("read pins: %v", err)
	}

	defer rows.Close()
	out := map[string]pinRow{}
	for rows.Next() {
		var p pinRow
		if err := rows.Scan(&p.Namespace, &p.NodeID, &p.PinnedAt, &p.Scope, &p.Cordoned, &p.Durability,
			&p.DisplayName, &p.TenantID, &p.Owner, &p.CreatedBy, &p.IndexesJSON, &p.Head, &p.LastAppendAt); err != nil {
			t.Fatalf("scan pin: %v", err)
		}

		out[p.Namespace] = p
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("read pins: %v", err)
	}

	return out
}

// allGrantRows answers every grant in the database as "membership|ns|access",
// sorted — a whole-table fingerprint a test can compare before and after.
func allGrantRows(t *testing.T, s *Store) []string {
	t.Helper()
	rows, err := s.db.QueryContext(context.Background(),
		`SELECT membership_id::text, namespace, access FROM statefs_grant ORDER BY membership_id, namespace`)
	if err != nil {
		t.Fatalf("read grants: %v", err)
	}

	defer rows.Close()
	var out []string
	for rows.Next() {
		var mid, ns, access string
		if err := rows.Scan(&mid, &ns, &access); err != nil {
			t.Fatalf("scan grant: %v", err)
		}

		out = append(out, mid+"|"+ns+"|"+access)
	}

	if err := rows.Err(); err != nil {
		t.Fatalf("read grants: %v", err)
	}

	return out
}

// diffPins names every pin column that changed, so a failure says WHICH
// column drifted rather than "the rows differ".
func diffPins(before, after pinRow) []string {
	var changed []string
	add := func(name string, a, b any) {
		if fmt.Sprint(a) != fmt.Sprint(b) {
			changed = append(changed, fmt.Sprintf("%s: %v -> %v", name, a, b))
		}
	}

	add("node_id", before.NodeID, after.NodeID)
	add("pinned_at", before.PinnedAt, after.PinnedAt)
	add("scope", before.Scope, after.Scope)
	add("cordoned", before.Cordoned, after.Cordoned)
	add("durability", before.Durability, after.Durability)
	add("display_name", before.DisplayName, after.DisplayName)
	add("tenant_id", before.TenantID, after.TenantID)
	add("owner_membership_id", before.Owner, after.Owner)
	add("created_by_membership_id", before.CreatedBy, after.CreatedBy)
	add("indexes_json", before.IndexesJSON, after.IndexesJSON)
	add("head", before.Head, after.Head)
	add("last_append_at", before.LastAppendAt, after.LastAppendAt)
	return changed
}

func mustMarshalJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	return string(b)
}

func mustJSONMap(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("scope %q: %v", raw, err)
	}

	return m
}

// worldFixture is the shape most tests want: a source tenant with three
// owned namespaces and a target tenant, both seated.
type worldFixture struct {
	*fixture
	src, dst       Tenant
	srcOwner       Membership
	dstOwner       Membership
	srcFriend      Membership
	dstFriend      Membership
	movableScope   map[string]any
	namespaceNames []string
}

func newWorld(t *testing.T) *worldFixture {
	f := newFixture(t)
	w := &worldFixture{fixture: f}
	w.src = f.tenant("dev.example", "")
	w.srcOwner = f.seat("agent-1", w.src.ID)
	// The target mimics a PORTAL-made tenant: created_by_membership_id
	// names the seat that signed up for it (an application's own path), as
	// against the source, which an operator made with that column NULL.
	w.dst = f.tenant("quantumwake", w.srcOwner.ID)
	w.dstOwner = f.seat("agent-1", w.dst.ID) // SAME identity, both tenants
	w.srcFriend = f.seat("colleague", w.src.ID)
	w.dstFriend = f.seat("colleague", w.dst.ID)

	w.movableScope = map[string]any{"tenant": "dev.example", "firm": "acme", "tags": []any{"a", "b"}}
	for i := range 3 {
		ns := fmt.Sprintf("ns-%d", i)
		w.namespaceNames = append(w.namespaceNames, ns)
		scope := map[string]any{}
		for k, v := range w.movableScope {
			scope[k] = v
		}

		owner := w.srcOwner.ID
		f.pin(pinSpec{
			namespace: ns, tenantID: w.src.ID, owner: &owner,
			displayName: "Display " + ns, scope: scope, durability: "sync",
			indexes: []cluster.IndexDefinition{{Name: "idx", Type: "btree", Column: "c"}},
			head:    int64(10 + i),
		})
	}

	return w
}

func (w *worldFixture) moveAll(dryRun bool) (NamespaceMovePlan, error) {
	return w.store.MoveNamespaces(w.ctx, NamespaceMoveRequest{
		FromTenant: w.src.Slug, ToTenant: w.dst.Slug, All: true,
		Owners:  map[string]string{"agent-1": "agent-1"},
		DryRun:  dryRun,
		MovedBy: "console", Note: "the owner's migration",
	})
}

// ── the tests ────────────────────────────────────────────────────────

// TestPGMoveDryRunWritesNothingAndAgreesWithTheRun is I-3 and the dry
// run's whole promise, proven against rows rather than the returned
// plan: the database is byte-identical after a dry run, and the plan the
// real run executes is the plan the dry run showed.
func TestPGMoveDryRunWritesNothingAndAgreesWithTheRun(t *testing.T) {
	w := newWorld(t)
	beforePins := allPinRows(t, w.store)
	beforeGrants := allGrantRows(t, w.store)

	dry, err := w.moveAll(true)
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}

	if !dry.DryRun {
		t.Fatal("dry run did not mark itself as one")
	}

	for ns, before := range beforePins {
		if changed := diffPins(before, allPinRows(t, w.store)[ns]); len(changed) > 0 {
			t.Fatalf("dry run changed %s: %v", ns, changed)
		}
	}

	if got := allGrantRows(t, w.store); fmt.Sprint(got) != fmt.Sprint(beforeGrants) {
		t.Fatalf("dry run changed grants: %v -> %v", beforeGrants, got)
	}

	var audits int
	if err := w.store.db.QueryRow(`SELECT count(*) FROM statefs_namespace_move`).Scan(&audits); err != nil {
		t.Fatalf("count audits: %v", err)
	}

	if audits != 0 {
		t.Fatalf("dry run wrote %d audit rows", audits)
	}

	run, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("real run: %v", err)
	}

	// Everything but the batch id and the dry_run flag must agree. The
	// comparison is on the JSON the console actually receives — the
	// structs carry pointers, and comparing those compares addresses.
	dry.BatchID, run.BatchID = "", ""
	dry.DryRun, run.DryRun = false, false
	if dryJSON, runJSON := mustMarshalJSON(t, dry), mustMarshalJSON(t, run); dryJSON != runJSON {
		t.Fatalf("dry-run plan and run plan disagree:\ndry: %s\nrun: %s", dryJSON, runJSON)
	}
}

// TestPGMoveRewritesOnlyTenantOwnerAndScopeTenant is RFC-0023 §1's
// evidence table as an assertion: three columns change, and EVERY other
// column and EVERY other scope key is byte-identical afterwards.
func TestPGMoveRewritesOnlyTenantOwnerAndScopeTenant(t *testing.T) {
	w := newWorld(t)
	before := allPinRows(t, w.store)

	if _, err := w.moveAll(false); err != nil {
		t.Fatalf("move: %v", err)
	}

	after := allPinRows(t, w.store)
	for _, ns := range w.namespaceNames {
		b, a := before[ns], after[ns]
		if a.TenantID.String != w.dst.ID {
			t.Fatalf("%s tenant_id = %q, want the target's %q", ns, a.TenantID.String, w.dst.ID)
		}

		if a.Owner.String != w.dstOwner.ID {
			t.Fatalf("%s owner = %q, want the TARGET seat %q (not the source seat %q)",
				ns, a.Owner.String, w.dstOwner.ID, w.srcOwner.ID)
		}

		beforeScope, afterScope := mustJSONMap(t, b.Scope), mustJSONMap(t, a.Scope)
		if afterScope["tenant"] != w.dst.Slug {
			t.Fatalf("%s scope tenant = %v, want %q", ns, afterScope["tenant"], w.dst.Slug)
		}

		delete(beforeScope, "tenant")
		delete(afterScope, "tenant")
		if fmt.Sprint(beforeScope) != fmt.Sprint(afterScope) {
			t.Fatalf("%s: a scope key other than \"tenant\" changed: %v -> %v", ns, beforeScope, afterScope)
		}

		// Blank the three columns the move is ALLOWED to touch, then
		// demand the rest of the row is untouched.
		b.TenantID, a.TenantID = sql.NullString{}, sql.NullString{}
		b.Owner, a.Owner = sql.NullString{}, sql.NullString{}
		b.Scope, a.Scope = "", ""
		if changed := diffPins(b, a); len(changed) > 0 {
			t.Fatalf("%s: the move changed columns it must not touch: %v", ns, changed)
		}
	}
}

// TestPGMoveScopeEdgeCases: the jsonb merge on a scope that has NO
// tenant key at all, and on one whose "tenant" is not a string. Both
// must end up with the target slug as a STRING and nothing else
// disturbed — `scope || jsonb_build_object(...)` on a '{}' scope is the
// case a Go fake cannot prove.
func TestPGMoveScopeEdgeCases(t *testing.T) {
	w := newWorld(t)
	owner := w.srcOwner.ID
	w.pin(pinSpec{namespace: "ns-empty-scope", tenantID: w.src.ID, owner: &owner, displayName: "Empty"})
	w.pin(pinSpec{namespace: "ns-odd-tenant", tenantID: w.src.ID, owner: &owner, displayName: "Odd",
		scope: map[string]any{"tenant": 42.0, "keep": "me"}})

	if _, err := w.moveAll(false); err != nil {
		t.Fatalf("move: %v", err)
	}

	after := allPinRows(t, w.store)
	empty := mustJSONMap(t, after["ns-empty-scope"].Scope)
	if empty["tenant"] != w.dst.Slug || len(empty) != 1 {
		t.Fatalf("empty scope became %v, want exactly {tenant: %q}", empty, w.dst.Slug)
	}

	odd := mustJSONMap(t, after["ns-odd-tenant"].Scope)
	if odd["tenant"] != w.dst.Slug {
		t.Fatalf("non-string tenant became %#v, want the target slug as a string", odd["tenant"])
	}

	if odd["keep"] != "me" {
		t.Fatalf("the merge disturbed another key: %v", odd)
	}
}

// TestPGMoveUnownedPinMoves pins the state that really exists in this
// schema — tenant_id set, owner_membership_id NULL (an operator-created
// namespace inside a tenant) — and records what the plan does with it:
// it moves, still unowned, and is NOT refused no_owner.
func TestPGMoveUnownedPinMoves(t *testing.T) {
	w := newWorld(t)
	w.pin(pinSpec{namespace: "ns-unowned", tenantID: w.src.ID, displayName: "Unowned"})

	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	for _, item := range plan.Namespaces {
		if item.Namespace != "ns-unowned" {
			continue
		}

		if item.Refusal != "" {
			t.Fatalf("an unowned pin was refused %q; it has no owner to map, which is not an error", item.Refusal)
		}
	}

	row := allPinRows(t, w.store)["ns-unowned"]
	if row.TenantID.String != w.dst.ID {
		t.Fatalf("unowned pin did not move: tenant_id = %q", row.TenantID.String)
	}

	if row.Owner.Valid {
		t.Fatalf("unowned pin gained an owner %q", row.Owner.String)
	}
}

// TestPGMoveGrantsMappedAndDropped: the grant rewrite, asserted on the
// grant TABLE. A grantee seated in both tenants maps by username (with
// no entry in owners at all); one seated only in the source is dropped.
func TestPGMoveGrantsMappedAndDropped(t *testing.T) {
	w := newWorld(t)
	stranger := w.seat("stranger", w.src.ID) // no seat in the target
	w.grant(w.srcFriend.ID, "ns-0", "write")
	w.grant(stranger.ID, "ns-0", "read")

	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	grants := allGrantRows(t, w.store)
	wantMapped := w.dstFriend.ID + "|ns-0|write"
	if !contains(grants, wantMapped) {
		t.Fatalf("the grantee seated in BOTH tenants did not map to the target seat: %v", grants)
	}

	for _, g := range grants {
		if strings.HasPrefix(g, stranger.ID+"|") || strings.HasPrefix(g, w.srcFriend.ID+"|") {
			t.Fatalf("a source-tenant grant survived the move: %q in %v", g, grants)
		}
	}

	if plan.Totals.GrantsMapped != 1 || plan.Totals.GrantsDropped != 1 {
		t.Fatalf("totals: mapped=%d dropped=%d, want 1/1", plan.Totals.GrantsMapped, plan.Totals.GrantsDropped)
	}
}

// TestPGMoveGrantsDropMode: grants:"drop" leaves the namespace with no
// grant rows at all.
func TestPGMoveGrantsDropMode(t *testing.T) {
	w := newWorld(t)
	w.grant(w.srcFriend.ID, "ns-0", "write")

	if _, err := w.store.MoveNamespaces(w.ctx, NamespaceMoveRequest{
		FromTenant: w.src.Slug, ToTenant: w.dst.Slug, All: true,
		Owners: map[string]string{"agent-1": "agent-1"},
		// GrantsMode drop
		GrantsMode: "drop", MovedBy: "console",
	}); err != nil {
		t.Fatalf("move: %v", err)
	}

	if got := allGrantRows(t, w.store); len(got) != 0 {
		t.Fatalf("grants:\"drop\" left %v", got)
	}
}

// TestPGMoveTwoGranteesOntoOneSeatKeepsTheHigherAccess is the primary
// key collision the plan itself creates: two source grantees mapped onto
// ONE target seat both write (membership_id, namespace), which is a
// single row. It must never raise a raw SQL error, and the surviving row
// must be the HIGHER access — never whichever the loop happened to write
// last (alphabetical order by username would otherwise decide who can
// write to the owner's data).
func TestPGMoveTwoGranteesOntoOneSeatKeepsTheHigherAccess(t *testing.T) {
	for _, order := range []struct {
		name            string
		aliceAccess     string
		bobAccess       string
		wantFinalAccess string
	}{
		// "alice" sorts before "bob": one order has the higher access
		// written first, the other has it written last.
		{"higher first", "write", "read", "write"},
		{"higher last", "read", "write", "write"},
	} {
		t.Run(order.name, func(t *testing.T) {
			w := newWorld(t)
			alice := w.seat("alice", w.src.ID)
			bob := w.seat("bob", w.src.ID)
			w.grant(alice.ID, "ns-0", order.aliceAccess)
			w.grant(bob.ID, "ns-0", order.bobAccess)

			if _, err := w.store.MoveNamespaces(w.ctx, NamespaceMoveRequest{
				FromTenant: w.src.Slug, ToTenant: w.dst.Slug, All: true,
				Owners: map[string]string{
					"agent-1": "agent-1",
					"alice":   "colleague",
					"bob":     "colleague",
				},
				MovedBy: "console",
			}); err != nil {
				t.Fatalf("move: %v (two grantees mapping to one seat must not error)", err)
			}

			access := ""
			for _, g := range allGrantRows(t, w.store) {
				parts := strings.Split(g, "|")
				if parts[0] == w.dstFriend.ID && parts[1] == "ns-0" {
					access = parts[2]
				}
			}

			if access != order.wantFinalAccess {
				t.Fatalf("two grantees collapsed onto one seat left access=%q, want %q", access, order.wantFinalAccess)
			}
		})
	}
}

// TestPGMoveGranteeWhoBecomesTheOwnerKeepsTheGrant pins the decision in
// planGrantsForMove's doc comment: the redundant grant is preserved, so
// that a move followed by a reverse is the identity.
func TestPGMoveGranteeWhoBecomesTheOwnerKeepsTheGrant(t *testing.T) {
	w := newWorld(t)
	// The SOURCE owner also holds a grant on its own namespace.
	w.grant(w.srcOwner.ID, "ns-0", "write")
	beforeGrants := allGrantRows(t, w.store)

	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	want := w.dstOwner.ID + "|ns-0|write"
	if got := allGrantRows(t, w.store); !contains(got, want) {
		t.Fatalf("the new owner's own grant was dropped: %v, want %q", got, want)
	}

	// And a reverse puts the original back exactly.
	if _, err := w.store.ReverseNamespaceMove(w.ctx, plan.BatchID, "console", "putting it back"); err != nil {
		t.Fatalf("reverse: %v", err)
	}

	if got := allGrantRows(t, w.store); fmt.Sprint(got) != fmt.Sprint(beforeGrants) {
		t.Fatalf("move+reverse was not the identity on grants: %v -> %v", beforeGrants, got)
	}
}

// TestPGMoveAuditRowsAreComplete: one row per namespace, carrying the
// before/after grants and the WHOLE original scope, so a reversal has
// everything it needs without recomputing anything.
func TestPGMoveAuditRowsAreComplete(t *testing.T) {
	w := newWorld(t)
	w.grant(w.srcFriend.ID, "ns-0", "read")
	beforeScope := mustJSONMap(t, allPinRows(t, w.store)["ns-0"].Scope)

	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	audits, err := w.store.ListNamespaceMoves(w.ctx, 0)
	if err != nil {
		t.Fatalf("list moves: %v", err)
	}

	if len(audits) != len(w.namespaceNames) {
		t.Fatalf("%d audit rows for %d namespaces", len(audits), len(w.namespaceNames))
	}

	for _, a := range audits {
		if a.BatchID != plan.BatchID {
			t.Fatalf("%s: audit batch %q != plan batch %q", a.Namespace, a.BatchID, plan.BatchID)
		}

		if a.FromTenantID != w.src.ID || a.ToTenantID != w.dst.ID {
			t.Fatalf("%s: audit tenants %s -> %s wrong", a.Namespace, a.FromTenantID, a.ToTenantID)
		}

		if a.FromTenantSlug != w.src.Slug || a.ToTenantSlug != w.dst.Slug {
			t.Fatalf("%s: audit slugs %s -> %s wrong", a.Namespace, a.FromTenantSlug, a.ToTenantSlug)
		}

		if a.MovedBy != "console" {
			t.Fatalf("%s: moved_by = %q, want \"console\"", a.Namespace, a.MovedBy)
		}

		if a.Note != "the owner's migration" {
			t.Fatalf("%s: note = %q", a.Namespace, a.Note)
		}

		if a.FromOwnerMembershipID == nil || *a.FromOwnerMembershipID != w.srcOwner.ID {
			t.Fatalf("%s: from_owner not recorded", a.Namespace)
		}

		if a.ToOwnerMembershipID == nil || *a.ToOwnerMembershipID != w.dstOwner.ID {
			t.Fatalf("%s: to_owner not recorded", a.Namespace)
		}

		if a.MovedAt.IsZero() {
			t.Fatalf("%s: moved_at not stamped", a.Namespace)
		}

		if a.ReversedAt != nil {
			t.Fatalf("%s: a fresh move is already marked reversed", a.Namespace)
		}

		if a.Namespace != "ns-0" {
			continue
		}

		if fmt.Sprint(a.FromScope) != fmt.Sprint(beforeScope) {
			t.Fatalf("ns-0: from_scope %v != the scope before the move %v", a.FromScope, beforeScope)
		}

		if len(a.GrantsBefore) != 1 || a.GrantsBefore[0].MembershipID != w.srcFriend.ID {
			t.Fatalf("ns-0: grants_before = %v, want the source grant", a.GrantsBefore)
		}

		if len(a.GrantsAfter) != 1 || a.GrantsAfter[0].MembershipID != w.dstFriend.ID {
			t.Fatalf("ns-0: grants_after = %v, want the mapped grant", a.GrantsAfter)
		}
	}
}

// TestPGMoveRefusalCodes walks every refusal RFC-0023 §6.3 names,
// through the real planner.
func TestPGMoveRefusalCodes(t *testing.T) {
	w := newWorld(t)
	other := w.tenant("third-party", "")
	otherOwner := w.seat("outsider", other.ID)
	w.pin(pinSpec{namespace: "ns-elsewhere", tenantID: other.ID, owner: &otherOwner.ID, displayName: "Elsewhere"})

	// An owner with no seat in the target at all.
	orphanOwner := w.seat("orphan", w.src.ID)
	w.pin(pinSpec{namespace: "ns-orphan", tenantID: w.src.ID, owner: &orphanOwner.ID, displayName: "Orphan"})

	for _, tc := range []struct {
		name      string
		req       NamespaceMoveRequest
		namespace string
		want      string
	}{
		{
			name: "not_found", namespace: "ns-nonexistent", want: MoveRefusalNotFound,
			req: NamespaceMoveRequest{FromTenant: w.src.Slug, ToTenant: w.dst.Slug,
				Namespaces: []string{"ns-nonexistent"}, DefaultOwner: "agent-1"},
		},
		{
			name: "not_in_from_tenant", namespace: "ns-elsewhere", want: MoveRefusalNotInFromTenant,
			req: NamespaceMoveRequest{FromTenant: w.src.Slug, ToTenant: w.dst.Slug,
				Namespaces: []string{"ns-elsewhere"}, DefaultOwner: "agent-1"},
		},
		{
			name: "owner_not_seated", namespace: "ns-orphan", want: MoveRefusalOwnerNotSeated,
			req: NamespaceMoveRequest{FromTenant: w.src.Slug, ToTenant: w.dst.Slug,
				Namespaces: []string{"ns-orphan"}, Owners: map[string]string{"orphan": "orphan"}},
		},
		{
			name: "no_owner", namespace: "ns-orphan", want: MoveRefusalNoOwner,
			req: NamespaceMoveRequest{FromTenant: w.src.Slug, ToTenant: w.dst.Slug,
				Namespaces: []string{"ns-orphan"}},
		},
		{
			name: "same_tenant", namespace: "ns-0", want: MoveRefusalSameTenant,
			req: NamespaceMoveRequest{FromTenant: w.src.Slug, ToTenant: w.src.Slug,
				Namespaces: []string{"ns-0"}, DefaultOwner: "agent-1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.DryRun = true
			plan, err := w.store.MoveNamespaces(w.ctx, tc.req)
			if err != nil {
				t.Fatalf("plan: %v", err)
			}

			for _, item := range plan.Namespaces {
				if item.Namespace != tc.namespace {
					continue
				}

				if item.Refusal != tc.want {
					t.Fatalf("%s refusal = %q, want %q", tc.namespace, item.Refusal, tc.want)
				}

				return
			}

			t.Fatalf("%s is missing from the plan entirely: %+v", tc.namespace, plan.Namespaces)
		})
	}

	// The cluster tenant, on either side. Migrate seeds it, so this
	// creates it only if some future schema stops doing so.
	if _, ok, err := w.store.TenantBySlug(w.ctx, ClusterTenantSlug); err != nil {
		t.Fatalf("look up the cluster tenant: %v", err)
	} else if !ok {
		if _, err := w.store.CreateTenant(w.ctx, ClusterTenantSlug, "cluster", nil); err != nil {
			t.Fatalf("create cluster tenant: %v", err)
		}
	}

	plan, err := w.store.MoveNamespaces(w.ctx, NamespaceMoveRequest{
		FromTenant: w.src.Slug, ToTenant: ClusterTenantSlug, Namespaces: []string{"ns-0"},
		DefaultOwner: "agent-1", DryRun: true,
	})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	if plan.Namespaces[0].Refusal != MoveRefusalTargetIsCluster {
		t.Fatalf("_cluster as the target: refusal = %q", plan.Namespaces[0].Refusal)
	}

	// An unknown slug is a caller mistake, not a per-namespace refusal.
	if _, err := w.store.MoveNamespaces(w.ctx, NamespaceMoveRequest{
		FromTenant: "no-such-tenant", ToTenant: w.dst.Slug, All: true, DryRun: true,
	}); !errors.Is(err, ErrUnknownTenant) {
		t.Fatalf("unknown from_tenant: err = %v, want ErrUnknownTenant", err)
	}
}

// TestPGMoveNameCollisions: the uq_pin_tenant_display_name index must
// surface as a name_collision REFUSAL, never as a raw SQL error — both
// against a name already in the target tenant, and between two
// namespaces colliding inside ONE batch.
func TestPGMoveNameCollisions(t *testing.T) {
	t.Run("against the target tenant", func(t *testing.T) {
		w := newWorld(t)
		// A namespace already in the TARGET wearing the same display name.
		w.pin(pinSpec{namespace: "ns-target-twin", tenantID: w.dst.ID, owner: &w.dstOwner.ID, displayName: "Display ns-0"})

		plan, err := w.moveAll(false)
		if !errors.Is(err, ErrNamespaceMoveRefused) {
			t.Fatalf("err = %v, want ErrNamespaceMoveRefused (never a raw SQL unique-violation)", err)
		}

		if err != nil && strings.Contains(err.Error(), "uq_pin_tenant_display_name") {
			t.Fatalf("the raw index name leaked to the caller: %v", err)
		}

		found := false
		for _, item := range plan.Namespaces {
			if item.Namespace == "ns-0" && item.Refusal == MoveRefusalNameCollision {
				found = true
			}
		}

		if !found {
			t.Fatalf("ns-0 was not refused name_collision: %+v", plan.Namespaces)
		}

		// I-4: a refused batch wrote nothing.
		if allPinRows(t, w.store)["ns-0"].TenantID.String != w.src.ID {
			t.Fatal("a refused batch moved a namespace anyway")
		}
	})

	// Two namespaces colliding WITHIN one batch: the planner carries an
	// inBatchNames guard for it, and this proves the guard can never be
	// needed — which is worth pinning, because if it ever CAN be needed
	// the unique index would raise a raw SQL error instead of a refusal.
	//
	// Every candidate the planner name-checks is (a) in from_tenant, by
	// the not_in_from_tenant refusal that runs first, and (b) carrying a
	// non-empty display name, by the `if item.DisplayName != ""` guard.
	// uq_pin_tenant_display_name is UNIQUE (tenant_id, display_name)
	// WHERE display_name <> '', so two such rows cannot both exist. The
	// assertion below is that the database really does forbid it.
	t.Run("two identical names cannot coexist in the source tenant", func(t *testing.T) {
		w := newWorld(t)
		w.pin(pinSpec{namespace: "ns-a", tenantID: w.src.ID, owner: &w.srcOwner.ID, displayName: "Twin"})
		if _, err := w.store.Pin(w.ctx, "ns-b", w.node); err != nil {
			t.Fatalf("pin: %v", err)
		}

		if ok, err := w.store.ClaimNamespace(w.ctx, "ns-b", w.src.ID, &w.srcOwner.ID, nil); err != nil || !ok {
			t.Fatalf("claim: %v", err)
		}

		if err := w.store.SetNamespaceDisplayName(w.ctx, "ns-b", "Twin"); err == nil {
			t.Fatal("the source tenant accepted two identical display names — the planner's " +
				"inBatchNames guard is now reachable, and a batch could raise a raw unique-violation")
		}
	})
}

// TestPGMoveOneRefusalChangesNothing is I-4 at the row level: snapshot
// EVERY pin and EVERY grant, run a batch in which exactly one namespace
// refuses, and demand the database is untouched.
func TestPGMoveOneRefusalChangesNothing(t *testing.T) {
	w := newWorld(t)
	w.grant(w.srcFriend.ID, "ns-0", "write")
	orphanOwner := w.seat("orphan", w.src.ID)
	w.pin(pinSpec{namespace: "ns-orphan", tenantID: w.src.ID, owner: &orphanOwner.ID, displayName: "Orphan"})

	beforePins := allPinRows(t, w.store)
	beforeGrants := allGrantRows(t, w.store)

	plan, err := w.moveAll(false)
	if !errors.Is(err, ErrNamespaceMoveRefused) {
		t.Fatalf("err = %v, want ErrNamespaceMoveRefused", err)
	}

	if plan.Totals.Refused != 1 {
		t.Fatalf("refused = %d, want exactly 1 (%+v)", plan.Totals.Refused, plan.Namespaces)
	}

	afterPins := allPinRows(t, w.store)
	if len(afterPins) != len(beforePins) {
		t.Fatalf("pin count changed: %d -> %d", len(beforePins), len(afterPins))
	}

	for ns, before := range beforePins {
		if changed := diffPins(before, afterPins[ns]); len(changed) > 0 {
			t.Fatalf("a refused batch still changed %s: %v", ns, changed)
		}
	}

	if got := allGrantRows(t, w.store); fmt.Sprint(got) != fmt.Sprint(beforeGrants) {
		t.Fatalf("a refused batch changed grants: %v -> %v", beforeGrants, got)
	}

	var audits int
	if err := w.store.db.QueryRow(`SELECT count(*) FROM statefs_namespace_move`).Scan(&audits); err != nil {
		t.Fatalf("count audits: %v", err)
	}

	if audits != 0 {
		t.Fatalf("a refused batch wrote %d audit rows", audits)
	}
}

// TestPGMoveAllTouchesOnlyTheSourceTenant: all:true must leave every
// other tenant's namespaces — and unowned, tenant-less pins — alone.
func TestPGMoveAllTouchesOnlyTheSourceTenant(t *testing.T) {
	w := newWorld(t)
	other := w.tenant("bystander", "")
	otherOwner := w.seat("bystander-user", other.ID)
	w.pin(pinSpec{namespace: "ns-bystander", tenantID: other.ID, owner: &otherOwner.ID, displayName: "Bystander"})
	w.pin(pinSpec{namespace: "ns-tenantless", displayName: ""}) // never claimed at all

	before := allPinRows(t, w.store)
	if _, err := w.moveAll(false); err != nil {
		t.Fatalf("move: %v", err)
	}

	after := allPinRows(t, w.store)
	for _, ns := range []string{"ns-bystander", "ns-tenantless"} {
		if changed := diffPins(before[ns], after[ns]); len(changed) > 0 {
			t.Fatalf("all:true touched %s, which is not in from_tenant: %v", ns, changed)
		}
	}
}

// TestPGMoveReverseRestoresRows is I-5: after a reverse, every pin is
// byte-for-byte what it was before the move, the grants are back on the
// ORIGINAL seats, and the audit rows are stamped.
func TestPGMoveReverseRestoresRows(t *testing.T) {
	w := newWorld(t)
	w.grant(w.srcFriend.ID, "ns-0", "write")
	beforePins := allPinRows(t, w.store)
	beforeGrants := allGrantRows(t, w.store)

	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	if _, err := w.store.ReverseNamespaceMove(w.ctx, plan.BatchID, "console", "putting it back"); err != nil {
		t.Fatalf("reverse: %v", err)
	}

	afterPins := allPinRows(t, w.store)
	for ns, before := range beforePins {
		if changed := diffPins(before, afterPins[ns]); len(changed) > 0 {
			t.Fatalf("reverse did not restore %s byte-for-byte: %v", ns, changed)
		}
	}

	if got := allGrantRows(t, w.store); fmt.Sprint(got) != fmt.Sprint(beforeGrants) {
		t.Fatalf("reverse did not restore grants: %v -> %v", beforeGrants, got)
	}

	audits, err := w.store.ListNamespaceMoves(w.ctx, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	for _, a := range audits {
		if a.ReversedAt == nil {
			t.Fatalf("%s: audit row not stamped reversed", a.Namespace)
		}

		if a.ReversedBy == nil || *a.ReversedBy != "console" {
			t.Fatalf("%s: reversed_by = %v", a.Namespace, a.ReversedBy)
		}

		// The reversal's own note is stored, not silently dropped: with
		// one shared console login it is the only record of WHY the move
		// was put back, and it must not overwrite the move's own note.
		if a.ReversedNote != "putting it back" {
			t.Fatalf("%s: reversed_note = %q, want the note the reversal was called with", a.Namespace, a.ReversedNote)
		}

		if a.Note != "the owner's migration" {
			t.Fatalf("%s: the reversal overwrote the move's own note: %q", a.Namespace, a.Note)
		}
	}

	// A second reversal of the same batch must refuse.
	if _, err := w.store.ReverseNamespaceMove(w.ctx, plan.BatchID, "console", "putting it back"); !errors.Is(err, ErrNamespaceMoveReversalRefused) {
		t.Fatalf("second reverse: err = %v, want ErrNamespaceMoveReversalRefused", err)
	}

	// An unknown batch is a 404, not a refusal.
	if _, err := w.store.ReverseNamespaceMove(w.ctx, newTestUUID(t), "console", ""); !errors.Is(err, ErrNamespaceMoveBatchNotFound) {
		t.Fatalf("unknown batch: err = %v, want ErrNamespaceMoveBatchNotFound", err)
	}
}

// TestPGMoveReverseRefusedWhenTheOldSeatIsGone: the reversal's whole
// window. Once the source seat is deleted there is nothing to restore
// ownership to, so the reversal refuses and writes nothing.
func TestPGMoveReverseRefusedWhenTheOldSeatIsGone(t *testing.T) {
	w := newWorld(t)
	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	if ok, err := w.store.RemoveMembership(w.ctx, w.src.ID, "agent-1"); err != nil || !ok {
		t.Fatalf("remove the source seat: ok=%v err=%v", ok, err)
	}

	beforePins := allPinRows(t, w.store)
	result, err := w.store.ReverseNamespaceMove(w.ctx, plan.BatchID, "console", "putting it back")
	if !errors.Is(err, ErrNamespaceMoveReversalRefused) {
		t.Fatalf("err = %v, want ErrNamespaceMoveReversalRefused", err)
	}

	for _, item := range result.Namespaces {
		if item.Refusal != ReversalRefusalOldOwnerGone {
			t.Fatalf("%s: refusal = %q, want %q", item.Namespace, item.Refusal, ReversalRefusalOldOwnerGone)
		}
	}

	afterPins := allPinRows(t, w.store)
	for ns, before := range beforePins {
		if changed := diffPins(before, afterPins[ns]); len(changed) > 0 {
			t.Fatalf("a refused reversal still changed %s: %v", ns, changed)
		}
	}
}

// TestPGMoveSameIdentitySeatedInBothTenants is the motivating case:
// agent-1 holds a seat in the source AND in the target, and
// the owners map is the identity onto itself. The resolved owner must be
// the TARGET tenant's membership id — mapping by username alone, or
// keeping the source membership, both silently leave the namespace owned
// by a seat in the tenant it just left.
func TestPGMoveSameIdentitySeatedInBothTenants(t *testing.T) {
	w := newWorld(t)
	w.grant(w.srcOwner.ID, "ns-1", "read") // the same identity is also a grantee

	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	if w.srcOwner.ID == w.dstOwner.ID {
		t.Fatal("the fixture did not make two distinct seats for one identity")
	}

	for _, ns := range w.namespaceNames {
		row := allPinRows(t, w.store)[ns]
		if row.Owner.String != w.dstOwner.ID {
			t.Fatalf("%s owner = %q, want the TARGET seat %q (the source seat is %q)",
				ns, row.Owner.String, w.dstOwner.ID, w.srcOwner.ID)
		}
	}

	for _, g := range allGrantRows(t, w.store) {
		if strings.HasPrefix(g, w.srcOwner.ID+"|") {
			t.Fatalf("a grant is still held by the SOURCE seat after the move: %q", g)
		}
	}

	for _, item := range plan.Namespaces {
		if item.NewOwner == nil || item.NewOwner.Tenant != w.dst.Slug {
			t.Fatalf("%s: the plan's new owner is %+v", item.Namespace, item.NewOwner)
		}
	}
}

// TestPGMoveLargeBatch is the owner's batch size with room to spare:
// 3,000 namespaces in ONE call. It reports the wall time, and asserts
// the work is linear-ish rather than quadratic by comparing against a
// 300-namespace run in the same schema shape.
func TestPGMoveLargeBatch(t *testing.T) {
	if testing.Short() {
		t.Skip("large batch")
	}

	elapsed := func(count int) time.Duration {
		w := newWorld(t)
		owner := w.srcOwner.ID
		for i := range count {
			ns := fmt.Sprintf("bulk-%05d", i)
			if _, err := w.store.Pin(w.ctx, ns, w.node); err != nil {
				t.Fatalf("pin: %v", err)
			}

			if ok, err := w.store.ClaimNamespace(w.ctx, ns, w.src.ID, &owner, nil); err != nil || !ok {
				t.Fatalf("claim: %v", err)
			}
		}

		start := time.Now()
		plan, err := w.moveAll(false)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("move %d: %v", count, err)
		}

		if plan.Totals.Movable != count+len(w.namespaceNames) {
			t.Fatalf("moved %d of %d", plan.Totals.Movable, count)
		}

		return took
	}

	small := elapsed(300)
	large := elapsed(3000)
	t.Logf("move of 300 namespaces: %s", small)
	t.Logf("move of 3,000 namespaces: %s", large)
	t.Logf("ratio (10x the rows): %.2fx", float64(large)/float64(small))

	// Quadratic would be ~100x for 10x the rows. Allow a generous 30x
	// for per-statement overhead and noise; anything above that is a
	// shape problem, not jitter.
	if float64(large) > 30*float64(small) {
		t.Fatalf("10x the namespaces cost %.1fx the time (%s -> %s): the move is not linear in the batch size",
			float64(large)/float64(small), small, large)
	}
}

// TestPGMoveConcurrentBatches: two identical batches at once (an
// operator double-clicking, or two directory replicas both serving the
// console). Exactly ONE may write. Run with -count=5.
//
// The two request shapes behave differently, and both are correct:
//
//   - all:true — the loser's own `WHERE tenant_id = <source> FOR UPDATE`
//     blocks on the winner's locks, then re-evaluates against the
//     committed rows, which no longer match. It finds NOTHING to move,
//     so it answers an EMPTY plan and no error. Nothing is written, and
//     no namespace moves twice.
//   - named namespaces — the loser DOES lock those rows and sees them in
//     the target tenant, so every one comes back not_in_from_tenant: the
//     clean refusal.
//
// The invariant both must satisfy, and what this really asserts: one
// batch id in the audit table, and every namespace moved exactly once.
func TestPGMoveConcurrentBatches(t *testing.T) {
	for _, mode := range []string{"all", "named"} {
		t.Run(mode, func(t *testing.T) {
			w := newWorld(t)
			move := func() (NamespaceMovePlan, error) {
				req := NamespaceMoveRequest{
					FromTenant: w.src.Slug, ToTenant: w.dst.Slug,
					Owners:  map[string]string{"agent-1": "agent-1"},
					MovedBy: "console",
				}
				if mode == "all" {
					req.All = true
				} else {
					req.Namespaces = append([]string(nil), w.namespaceNames...)
				}

				return w.store.MoveNamespaces(w.ctx, req)
			}

			var wg sync.WaitGroup
			results := make([]error, 2)
			plans := make([]NamespaceMovePlan, 2)
			start := make(chan struct{})
			for i := range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					plans[i], results[i] = move()
				}()
			}

			close(start)
			wg.Wait()

			moved, quiet, refused := 0, 0, 0
			for i, err := range results {
				switch {
				case err == nil && plans[i].Totals.Movable > 0:
					moved++
				case err == nil:
					quiet++ // an empty plan: the candidates were gone by the time it looked
				case errors.Is(err, ErrNamespaceMoveRefused):
					refused++
					for _, item := range plans[i].Namespaces {
						if item.Refusal != MoveRefusalNotInFromTenant && item.Refusal != MoveRefusalNotFound {
							t.Fatalf("the loser refused %q, want a clean not_in_from_tenant", item.Refusal)
						}
					}
				default:
					if strings.Contains(err.Error(), "deadlock") {
						t.Fatalf("two concurrent batches deadlocked: %v", err)
					}

					t.Fatalf("unexpected error from a concurrent batch: %v", err)
				}
			}

			if moved != 1 {
				t.Fatalf("%d of two concurrent batches moved namespaces, want exactly 1 "+
					"(quiet=%d refused=%d)", moved, quiet, refused)
			}

			if mode == "named" && refused != 1 {
				t.Fatalf("a named-namespace loser must refuse cleanly; refused=%d quiet=%d", refused, quiet)
			}

			// Exactly one batch's worth of audit rows exists, and each
			// namespace appears in it exactly once.
			var batches, auditRows int
			if err := w.store.db.QueryRow(
				`SELECT count(DISTINCT batch_id), count(*) FROM statefs_namespace_move`).Scan(&batches, &auditRows); err != nil {
				t.Fatalf("count batches: %v", err)
			}

			if batches != 1 {
				t.Fatalf("%d batches wrote audit rows, want 1", batches)
			}

			if auditRows != len(w.namespaceNames) {
				t.Fatalf("%d audit rows for %d namespaces — something moved twice",
					auditRows, len(w.namespaceNames))
			}
		})
	}
}

// TestPGMoveConcurrentPinWriterDoesNotSlipThrough: a rename (the pin
// writer most likely to race a move) issued while the move holds its
// locks must either wait for the move and land on the MOVED row, or
// fail cleanly — never deadlock, and never leave the pin half-moved.
func TestPGMoveConcurrentPinWriterDoesNotSlipThrough(t *testing.T) {
	w := newWorld(t)

	// Hold the move open mid-transaction by taking the same lock it does,
	// from a transaction this test controls, and then racing a rename.
	tx, err := w.store.db.BeginTx(w.ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}

	if _, err := tx.ExecContext(w.ctx,
		`SELECT 1 FROM statefs_cluster_namespace_pin WHERE namespace = 'ns-0' FOR UPDATE`); err != nil {
		t.Fatalf("lock: %v", err)
	}

	renamed := make(chan error, 1)
	go func() {
		renamed <- w.store.SetNamespaceDisplayName(w.ctx, "ns-0", "Renamed While Locked")
	}()

	select {
	case err := <-renamed:
		_ = tx.Rollback()
		t.Fatalf("the rename did NOT wait for the pin lock (err=%v): the move's FOR UPDATE does not "+
			"serialise against SetNamespaceDisplayName", err)
	case <-time.After(750 * time.Millisecond):
		// Correct: it is blocked on the row lock the move would hold.
	}

	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	select {
	case err := <-renamed:
		if err != nil {
			t.Fatalf("rename after the lock released: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the rename never completed after the lock released — it deadlocked or hung")
	}
}

// TestPGMoveContextCancellationWritesNothing: a cancelled context must
// roll the whole transaction back, not commit half a batch.
func TestPGMoveContextCancellationWritesNothing(t *testing.T) {
	w := newWorld(t)
	before := allPinRows(t, w.store)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := w.store.MoveNamespaces(ctx, NamespaceMoveRequest{
		FromTenant: w.src.Slug, ToTenant: w.dst.Slug, All: true,
		Owners: map[string]string{"agent-1": "agent-1"}, MovedBy: "console",
	}); err == nil {
		t.Fatal("a cancelled context returned no error")
	}

	after := allPinRows(t, w.store)
	for ns, b := range before {
		if changed := diffPins(b, after[ns]); len(changed) > 0 {
			t.Fatalf("a cancelled move still changed %s: %v", ns, changed)
		}
	}
}

// ── the new listing SQL (FindNamespaces) ─────────────────────────────

// TestPGFindNamespacesFilters exercises the operator console's combined
// listing against real SQL: every filter, the total, the cap, a negative
// offset, and a scope parameter that is a jsonb PARAMETER rather than
// anything concatenated into the statement.
func TestPGFindNamespacesFilters(t *testing.T) {
	w := newWorld(t)
	if err := w.store.Register(w.ctx, cluster.Node{ID: "group-b", BaseURL: "http://b"}); err != nil {
		t.Fatalf("register group-b: %v", err)
	}

	if _, err := w.store.Pin(w.ctx, "ns-elsewhere", "group-b"); err != nil {
		t.Fatalf("pin: %v", err)
	}

	if ok, err := w.store.ClaimNamespace(w.ctx, "ns-elsewhere", w.src.ID, &w.srcFriend.ID, nil); err != nil || !ok {
		t.Fatalf("claim: %v", err)
	}

	if err := w.store.SetScope(w.ctx, "ns-elsewhere", map[string]any{"tenant": "dev.example", "firm": "other"}, false); err != nil {
		t.Fatalf("scope: %v", err)
	}

	for _, tc := range []struct {
		name   string
		filter NamespaceListFilter
		want   int
	}{
		{"tenant only", NamespaceListFilter{TenantID: w.src.ID}, 4},
		{"group only", NamespaceListFilter{NodeID: "group-b"}, 1},
		{"tenant and group", NamespaceListFilter{TenantID: w.src.ID, NodeID: "group-a"}, 3},
		{"scope containment", NamespaceListFilter{Scope: map[string]any{"firm": "acme"}}, 3},
		{"scope and tenant", NamespaceListFilter{TenantID: w.src.ID, Scope: map[string]any{"firm": "other"}}, 1},
		{"owner", NamespaceListFilter{Owner: w.srcFriend.ID}, 1},
		{"name substring", NamespaceListFilter{Query: "ns-1"}, 1},
		{"display name substring", NamespaceListFilter{Query: "Display"}, 3},
		{"no match", NamespaceListFilter{TenantID: w.dst.ID}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, total, err := w.store.FindNamespaces(w.ctx, tc.filter)
			if err != nil {
				t.Fatalf("find: %v", err)
			}

			if total != tc.want {
				t.Fatalf("total = %d, want %d", total, tc.want)
			}

			if len(rows) != tc.want {
				t.Fatalf("rows = %d, want %d (the count and the page must agree on one WHERE)", len(rows), tc.want)
			}
		})
	}

	// Every field the console needs is populated.
	rows, _, err := w.store.FindNamespaces(w.ctx, NamespaceListFilter{Query: "ns-0"})
	if err != nil || len(rows) != 1 {
		t.Fatalf("find ns-0: %d rows, %v", len(rows), err)
	}

	row := rows[0]
	switch {
	case row.TenantSlug != w.src.Slug:
		t.Fatalf("tenant_slug = %q", row.TenantSlug)
	case row.OwnerUsername != "agent-1":
		t.Fatalf("owner_username = %q", row.OwnerUsername)
	case row.NodeID != "group-a":
		t.Fatalf("node_id = %q", row.NodeID)
	case row.Head == nil || *row.Head != 10:
		t.Fatalf("head = %v", row.Head)
	case row.LastAppendAt == nil:
		t.Fatal("last_append_at is nil")
	case row.DisplayName != "Display ns-0":
		t.Fatalf("display_name = %q", row.DisplayName)
	case len(row.Indexes) != 1:
		t.Fatalf("indexes = %v", row.Indexes)
	case row.Durability != "sync":
		t.Fatalf("durability = %q", row.Durability)
	case row.Scope["firm"] != "acme":
		t.Fatalf("scope = %v", row.Scope)
	case row.ApplicationCreated:
		t.Fatal("an operator-created namespace is flagged application_created")
	}

	// An application-created pin carries the flag.
	app := w.seat("app-seat", w.src.ID)
	w.pin(pinSpec{namespace: "ns-app", tenantID: w.src.ID, createdBy: &app.ID, displayName: "App Made"})
	appRows, _, err := w.store.FindNamespaces(w.ctx, NamespaceListFilter{Query: "ns-app"})
	if err != nil || len(appRows) != 1 {
		t.Fatalf("find ns-app: %v", err)
	}

	if !appRows[0].ApplicationCreated {
		t.Fatal("an application-created namespace is not flagged")
	}

	// A negative offset and an over-cap limit must be clamped, not passed
	// to Postgres (which refuses a negative OFFSET outright).
	if _, _, err := w.store.FindNamespaces(w.ctx, NamespaceListFilter{Offset: -5, Limit: 100000}); err != nil {
		t.Fatalf("a negative offset / over-cap limit must be clamped, not rejected: %v", err)
	}

	// A scope value carrying SQL metacharacters is a parameter, not text
	// spliced into the statement.
	if _, total, err := w.store.FindNamespaces(w.ctx,
		NamespaceListFilter{Scope: map[string]any{"firm": "'; DROP TABLE statefs_cluster_namespace_pin; --"}}); err != nil || total != 0 {
		t.Fatalf("a scope value with SQL metacharacters: total=%d err=%v", total, err)
	}

	var stillThere int
	if err := w.store.db.QueryRow(`SELECT count(*) FROM statefs_cluster_namespace_pin`).Scan(&stillThere); err != nil {
		t.Fatalf("the pin table did not survive the injection probe: %v", err)
	}

	// order=last_append is a whitelist, and an arbitrary order string
	// falls back to the default rather than reaching the statement.
	if _, _, err := w.store.FindNamespaces(w.ctx,
		NamespaceListFilter{Order: "last_append"}); err != nil {
		t.Fatalf("order=last_append: %v", err)
	}

	if _, _, err := w.store.FindNamespaces(w.ctx,
		NamespaceListFilter{Order: "namespace; DROP TABLE statefs_cluster_namespace_pin"}); err != nil {
		t.Fatalf("an unknown order must fall back, not reach the statement: %v", err)
	}
}

// TestPGFindNamespacesPagingIsStable: the page and the total come from
// one WHERE, and paging through with limit/offset visits every row once.
func TestPGFindNamespacesPagingIsStable(t *testing.T) {
	w := newWorld(t)
	owner := w.srcOwner.ID
	for i := range 25 {
		ns := fmt.Sprintf("page-%03d", i)
		if _, err := w.store.Pin(w.ctx, ns, w.node); err != nil {
			t.Fatalf("pin: %v", err)
		}

		if ok, err := w.store.ClaimNamespace(w.ctx, ns, w.src.ID, &owner, nil); err != nil || !ok {
			t.Fatalf("claim: %v", err)
		}
	}

	seen := map[string]int{}
	var total int
	for offset := 0; offset < 100; offset += 10 {
		rows, got, err := w.store.FindNamespaces(w.ctx,
			NamespaceListFilter{TenantID: w.src.ID, Limit: 10, Offset: offset})
		if err != nil {
			t.Fatalf("page at %d: %v", offset, err)
		}

		total = got
		for _, r := range rows {
			seen[r.Namespace]++
		}

		if len(rows) == 0 {
			break
		}
	}

	if total != 28 {
		t.Fatalf("total = %d, want 28", total)
	}

	if len(seen) != 28 {
		t.Fatalf("paging visited %d distinct namespaces, want 28 — the ORDER BY is not a total order", len(seen))
	}

	for ns, n := range seen {
		if n != 1 {
			t.Fatalf("%s appeared on %d pages", ns, n)
		}
	}
}

// ── the seat-removal guard (item 8) ──────────────────────────────────

// TestPGNamespacesOwnedByCount is the guard's own query against real
// rows, including the state that must NOT count: a namespace the seat
// merely has a grant on.
func TestPGNamespacesOwnedByCount(t *testing.T) {
	w := newWorld(t)
	w.grant(w.srcFriend.ID, "ns-0", "write")

	n, err := w.store.NamespacesOwnedByCount(w.ctx, w.srcOwner.ID)
	if err != nil {
		t.Fatalf("count: %v", err)
	}

	if n != 3 {
		t.Fatalf("the owning seat owns %d, want 3", n)
	}

	if n, err = w.store.NamespacesOwnedByCount(w.ctx, w.srcFriend.ID); err != nil || n != 0 {
		t.Fatalf("a grantee that owns nothing counted %d (err %v)", n, err)
	}

	// After the move the SOURCE seat owns nothing and the TARGET seat
	// owns everything — which is what makes the runbook's order legal.
	if _, err := w.moveAll(false); err != nil {
		t.Fatalf("move: %v", err)
	}

	if n, err = w.store.NamespacesOwnedByCount(w.ctx, w.srcOwner.ID); err != nil || n != 0 {
		t.Fatalf("after the move the source seat still owns %d (err %v)", n, err)
	}

	if n, err = w.store.NamespacesOwnedByCount(w.ctx, w.dstOwner.ID); err != nil || n != 3 {
		t.Fatalf("after the move the target seat owns %d, want 3 (err %v)", n, err)
	}
}

// TestPGTenantDeleteStillCascades: the audit table must not hold a
// tenant hostage (no FK), and deleting the emptied source tenant must
// still work after a move — with the audit rows surviving it.
func TestPGTenantDeleteStillCascades(t *testing.T) {
	w := newWorld(t)
	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	if ok, err := w.store.DeleteTenant(w.ctx, w.src.Slug); err != nil || !ok {
		t.Fatalf("delete the emptied source tenant: ok=%v err=%v", ok, err)
	}

	audits, err := w.store.ListNamespaceMoves(w.ctx, 0)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	if len(audits) != len(w.namespaceNames) {
		t.Fatalf("deleting the source tenant took %d audit rows with it",
			len(w.namespaceNames)-len(audits))
	}

	for _, a := range audits {
		if a.BatchID != plan.BatchID || a.FromTenantSlug != w.src.Slug {
			t.Fatalf("an audit row lost its provenance: %+v", a)
		}
	}
}

// TestPGMoveListOrderIsDeterministic: the console's history must not
// shuffle rows that share a moved_at (every row of one batch does).
func TestPGMoveListOrderIsDeterministic(t *testing.T) {
	w := newWorld(t)
	if _, err := w.moveAll(false); err != nil {
		t.Fatalf("move: %v", err)
	}

	// Every row of a batch shares one moved_at, so only a tie-breaker
	// makes the order total. Rewriting the FIRST namespace's row moves
	// its tuple to the end of the heap, which is what makes a seq scan
	// hand it back LAST — the order an ORDER BY on moved_at alone would
	// then report, and the reason this test can tell the two apart.
	if _, err := w.store.db.Exec(
		`UPDATE statefs_namespace_move SET note = note WHERE namespace = $1`, w.namespaceNames[0]); err != nil {
		t.Fatalf("rewrite a row to disturb the heap order: %v", err)
	}

	var first []string
	for attempt := range 5 {
		audits, err := w.store.ListNamespaceMoves(w.ctx, 0)
		if err != nil {
			t.Fatalf("list: %v", err)
		}

		var order []string
		for _, a := range audits {
			order = append(order, a.Namespace)
		}

		if attempt == 0 {
			first = order
			continue
		}

		if fmt.Sprint(order) != fmt.Sprint(first) {
			t.Fatalf("the history list is not deterministic across reads: %v then %v", first, order)
		}
	}

	sorted := append([]string(nil), first...)
	sort.Strings(sorted)
	if fmt.Sprint(first) != fmt.Sprint(sorted) {
		t.Fatalf("rows sharing one moved_at are not tie-broken into a stable order: %v", first)
	}
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}

	return false
}

// TestPGMoveReverseKeepsLabelsEditedAfterTheMove: a reversal undoes what
// the move did, the scope's tenant key, and nothing else. An owner or a
// client that edits a label between the move and its reversal (parley
// retitles a session) must find that edit still there afterwards.
func TestPGMoveReverseKeepsLabelsEditedAfterTheMove(t *testing.T) {
	w := newWorld(t)
	before := allPinRows(t, w.store)["ns-0"]

	plan, err := w.moveAll(false)
	if err != nil {
		t.Fatalf("move: %v", err)
	}

	if err := w.store.SetScope(w.ctx, "ns-0", map[string]any{"title": "edited after the move"}, true); err != nil {
		t.Fatalf("edit a label after the move: %v", err)
	}

	if _, err := w.store.ReverseNamespaceMove(w.ctx, plan.BatchID, "console", "putting it back"); err != nil {
		t.Fatalf("reverse: %v", err)
	}

	after := allPinRows(t, w.store)["ns-0"]
	if after.TenantID != before.TenantID || after.Owner != before.Owner {
		t.Fatalf("tenant or owner not restored: before %+v after %+v", before, after)
	}

	var title, tenant, beforeTenant sql.NullString
	if err := w.store.db.QueryRowContext(w.ctx,
		`SELECT scope->>'title', scope->>'tenant' FROM statefs_cluster_namespace_pin WHERE namespace = 'ns-0'`).Scan(&title, &tenant); err != nil {
		t.Fatalf("read scope: %v", err)
	}
	if err := w.store.db.QueryRowContext(w.ctx, `SELECT ($1::jsonb)->>'tenant'`, before.Scope).Scan(&beforeTenant); err != nil {
		t.Fatalf("read the old tenant key: %v", err)
	}

	if title.String != "edited after the move" {
		t.Fatalf("the label edited after the move was lost: title = %q", title.String)
	}
	if tenant != beforeTenant {
		t.Fatalf("scope.tenant = %v, want the pre-move value %v", tenant, beforeTenant)
	}
}

// TestPGMoveRefusesANamespaceInTheTrash: a namespace in the trash is
// refused with namespace_deleted, named or swept up by all:true, and the
// refused batch writes nothing. A reversal whose namespace went to the
// trash after the move refuses with the same code. Restored, the
// namespace moves.
func TestPGMoveRefusesANamespaceInTheTrash(t *testing.T) {
	w := newWorld(t)
	if _, err := w.store.TrashNamespace(w.ctx, "ns-1", nil); err != nil {
		t.Fatalf("trash ns-1: %v", err)
	}

	refusalOf := func(plan NamespaceMovePlan, ns string) string {
		t.Helper()
		for _, item := range plan.Namespaces {
			if item.Namespace == ns {
				return item.Refusal
			}
		}

		t.Fatalf("%s missing from the plan: %+v", ns, plan.Namespaces)
		return ""
	}

	beforePins := allPinRows(t, w.store)
	named := NamespaceMoveRequest{
		FromTenant: w.src.Slug, ToTenant: w.dst.Slug, Namespaces: []string{"ns-1"},
		Owners: map[string]string{"agent-1": "agent-1"}, MovedBy: "console",
	}

	plan, err := w.store.MoveNamespaces(w.ctx, named)
	if !errors.Is(err, ErrNamespaceMoveRefused) {
		t.Fatalf("named move: err = %v, want ErrNamespaceMoveRefused", err)
	}

	if got := refusalOf(plan, "ns-1"); got != MoveRefusalNamespaceDeleted {
		t.Fatalf("named move: refusal = %q, want %q", got, MoveRefusalNamespaceDeleted)
	}

	plan, err = w.moveAll(false)
	if !errors.Is(err, ErrNamespaceMoveRefused) {
		t.Fatalf("all:true move: err = %v, want ErrNamespaceMoveRefused", err)
	}

	if got := refusalOf(plan, "ns-1"); got != MoveRefusalNamespaceDeleted {
		t.Fatalf("all:true move: refusal = %q, want %q", got, MoveRefusalNamespaceDeleted)
	}

	if plan.Totals.Refused != 1 || plan.Totals.Movable != 2 {
		t.Fatalf("all:true totals = %+v, want 1 refused and 2 movable", plan.Totals)
	}

	afterPins := allPinRows(t, w.store)
	for ns, before := range beforePins {
		if changed := diffPins(before, afterPins[ns]); len(changed) > 0 {
			t.Fatalf("a refused batch still changed %s: %v", ns, changed)
		}
	}

	if _, err := w.store.RestoreNamespace(w.ctx, "ns-1"); err != nil {
		t.Fatalf("restore ns-1: %v", err)
	}

	plan, err = w.moveAll(false)
	if err != nil {
		t.Fatalf("move after restore: %v", err)
	}

	if _, err := w.store.TrashNamespace(w.ctx, "ns-0", nil); err != nil {
		t.Fatalf("trash ns-0 after the move: %v", err)
	}

	result, err := w.store.ReverseNamespaceMove(w.ctx, plan.BatchID, "console", "putting it back")
	if !errors.Is(err, ErrNamespaceMoveReversalRefused) {
		t.Fatalf("reverse: err = %v, want ErrNamespaceMoveReversalRefused", err)
	}

	for _, item := range result.Namespaces {
		if item.Namespace == "ns-0" && item.Refusal != ReversalRefusalNamespaceDeleted {
			t.Fatalf("reverse ns-0: refusal = %q, want %q", item.Refusal, ReversalRefusalNamespaceDeleted)
		}
	}
}
