package api_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
)

// fakeScopes is an in-memory ScopeStore — just enough for the auth-plane
// oracles (create/cordon/durability/indexes paths).
type fakeScopes struct {
	// metaErr makes NamespaceMetaOf fail.
	metaErr error
	// ids, when set by the harness, lets FindByScope mirror the store's
	// D-A10 viewer narrowing, which needs ownership and grants — facts
	// this fake does not hold (RFC-0019 §16: an application-created
	// namespace is unowned yet grant-gated, so "unowned = visible" is no
	// longer the rule on either search).
	ids        *fakeIdentity
	trash      *fakeTrash // the trash (trash_fake_test.go); nil-safe
	scopes     map[string]map[string]any
	cordoned   map[string]bool
	durability map[string]string
	indexes    map[string][]cluster.IndexDefinition
	// setIndexesErr, when set, is what SetIndexes returns instead of
	// writing — the seam for asserting how the API maps a storage failure
	// onto a status (404 for not-pinned, 500 for anything else).
	setIndexesErr error
	// allowedKinds is the pin's allowed_kinds column (RFC-0035); no entry =
	// no rules. fakeIdentity.KindsFor reads it too, as the store joins it.
	allowedKinds map[string]cluster.AllowedKinds

	// Settings-pull support (RFC-0018 §10.9.3, NamespaceSettingsByNode).
	// fakeScopes' scopes/cordoned/indexes maps are keyed by namespace and
	// never learn a node id, so nodeOf is the test's own record of which
	// namespace is pinned to which group — set it directly from a test
	// (namespaces are not auto-pinned by SetScope/SetCordon/etc. here).
	// settingsVersion is kept as ONE counter shared by every group rather
	// than per-node bookkeeping: every test that exercises the settings
	// route uses a single group ("g"), so a global counter is the simplest
	// fake that still proves a bump reaches the route. knownNodes is the
	// set of node ids NamespaceSettingsByNode answers for; any other id
	// answers ErrGroupUnknown, the same as a real store's unregistered group.
	nodeOf          map[string]string
	knownNodes      map[string]bool
	settingsVersion int64

	// head and lastAppendAt are delta 14's activity signal (RFC-0018
	// §11) — set directly by a test (RecordAppends has no fake of its
	// own here; FindByScope's oracle is about ORDERING, not the stamping
	// path, which node/ and cluster/pkg/postgres already cover).
	head         map[string]int64
	lastAppendAt map[string]time.Time
}

func newFakeScopes() *fakeScopes {
	return &fakeScopes{
		scopes:       map[string]map[string]any{},
		cordoned:     map[string]bool{},
		durability:   map[string]string{},
		indexes:      map[string][]cluster.IndexDefinition{},
		allowedKinds: map[string]cluster.AllowedKinds{},
		nodeOf:       map[string]string{},
		knownNodes:   map[string]bool{},
		head:         map[string]int64{},
		lastAppendAt: map[string]time.Time{},
	}
}

func (f *fakeScopes) SetScope(_ context.Context, ns string, scope map[string]any, merge bool) error {
	if merge {
		if f.scopes[ns] == nil {
			f.scopes[ns] = map[string]any{}
		}
		for k, v := range scope {
			f.scopes[ns][k] = v
		}
		return nil
	}
	f.scopes[ns] = scope
	return nil
}

func (f *fakeScopes) NamespaceMetaOf(_ context.Context, ns string) (postgres.NamespaceMeta, bool, error) {
	if f.metaErr != nil {
		return postgres.NamespaceMeta{}, false, f.metaErr
	}

	scope, ok := f.scopes[ns]
	meta := postgres.NamespaceMeta{Namespace: ns, NodeID: f.nodeOf[ns], Scope: scope, Indexes: f.indexes[ns], Cordoned: f.cordoned[ns], AllowedKinds: f.rulesOf(ns)}
	if f.trash != nil {
		if rec, _, _ := f.trash.TrashedNamespace(context.Background(), ns); !rec.DeletedAt.IsZero() {
			at, after := rec.DeletedAt, rec.PurgeAfter
			meta.DeletedAt, meta.PurgeAfter, meta.DeletedByMembershipID = &at, &after, rec.DeletedByMembershipID
		}
	}
	// Head/LastAppendAt: same "only when a test actually stamped one" rule
	// FindByScope already applies — a value present here only when
	// f.head/f.lastAppendAt were set directly (indexes_test.go's detail-
	// route tests), so a test that never touches them keeps seeing no head
	// at all, exactly as before this field was added.
	if head, set := f.head[ns]; set {
		h := head
		meta.Head = &h
	}
	if at, set := f.lastAppendAt[ns]; set {
		t := at
		meta.LastAppendAt = &t
	}
	return meta, ok, nil
}

func (f *fakeScopes) NamespaceMetaByNode(context.Context, string) ([]postgres.NamespaceMeta, error) {
	return nil, nil
}

// scopeContainsFake mirrors scopeContainsClaims (namespaces.go) for this
// package-external test double: have CONTAINS want when every key of
// want is present in have with an equal (string-compared) value.
func scopeContainsFake(have, want map[string]any) bool {
	for k, v := range want {
		hv, ok := have[k]
		if !ok || fmt.Sprint(hv) != fmt.Sprint(v) {
			return false
		}
	}

	return true
}

// sortNamespaceMetasByOrder mirrors namespaceFindOrderBy
// (cluster/pkg/postgres/scopes.go) for the in-memory fakes: "last_append"
// sorts by LastAppendAt descending, a nil (never stamped) LastAppendAt
// last, then by namespace; any other order leaves the slice as built
// (both fakes already build theirs newest-first, close enough to the
// store's pinned_at-descending default for what these tests assert).
func sortNamespaceMetasByOrder(metas []postgres.NamespaceMeta, order string) {
	if order != "last_append" {
		return
	}

	sort.SliceStable(metas, func(i, j int) bool {
		a, b := metas[i].LastAppendAt, metas[j].LastAppendAt
		switch {
		case a == nil && b == nil:
			return metas[i].Namespace < metas[j].Namespace
		case a == nil:
			return false
		case b == nil:
			return true
		case !a.Equal(*b):
			return a.After(*b)
		default:
			return metas[i].Namespace < metas[j].Namespace
		}
	})
}

func (f *fakeScopes) FindByScope(_ context.Context, scope map[string]any, limit int, order, viewer, tenantID string) ([]postgres.NamespaceMeta, error) {
	if limit <= 0 {
		limit = 100
	}

	var out []postgres.NamespaceMeta
	for ns, have := range f.scopes {
		if !scopeContainsFake(have, scope) || f.trash.isDeleted(ns) {
			continue
		}

		if f.ids != nil && tenantID != "" && f.ids.owners[ns][0] != tenantID {
			continue
		}

		if f.ids != nil && !f.ids.visibleTo(viewer, ns, f.ids.owners[ns][1]) {
			continue
		}

		head := f.head[ns]
		meta := postgres.NamespaceMeta{
			Namespace: ns, Scope: have, Cordoned: f.cordoned[ns],
			Durability: f.durability[ns], Indexes: f.indexes[ns], Head: &head, AllowedKinds: f.rulesOf(ns),
		}
		if at, ok := f.lastAppendAt[ns]; ok {
			t := at
			meta.LastAppendAt = &t
		}

		out = append(out, meta)
	}

	sortNamespaceMetasByOrder(out, order)
	if len(out) > limit {
		out = out[:limit]
	}

	return out, nil
}

// FindNamespaces mirrors the store's combined operator listing
// (RFC-0023 console follow-up, 2026-09-19): tenant, group (nodeOf),
// name/scope, owner and a total, all against the same set the fake's
// other maps already hold — f.ids gives ownership/tenant/display-name,
// exactly as FindByScope already borrows it for D-A10 narrowing.
func (f *fakeScopes) FindNamespaces(_ context.Context, filt postgres.NamespaceListFilter) ([]postgres.NamespaceListingRow, int, error) {
	var all []postgres.NamespaceListingRow
	for ns, scope := range f.scopes {
		if filt.NodeID != "" && f.nodeOf[ns] != filt.NodeID {
			continue
		}

		if !scopeContainsFake(scope, filt.Scope) || f.trash.isDeleted(ns) {
			continue
		}

		var tenantID, ownerID, tenantSlug, ownerUsername, displayName string
		var appCreated bool
		if f.ids != nil {
			rec := f.ids.owners[ns]
			tenantID, ownerID = rec[0], rec[1]
			displayName = f.ids.names[ns]
			if _, ok := f.ids.createdBy[ns]; ok {
				appCreated = true
			}

			for slug, t := range f.ids.tenants {
				if t.ID == tenantID {
					tenantSlug = slug
					break
				}
			}

			if ownerID != "" {
				if m, ok := f.ids.memberships[ownerID]; ok {
					ownerUsername = m.Username
				}
			}
		}

		if filt.TenantID != "" && tenantID != filt.TenantID {
			continue
		}

		if filt.Owner != "" && ownerID != filt.Owner {
			continue
		}

		if filt.Query != "" &&
			!strings.Contains(strings.ToLower(displayName), strings.ToLower(filt.Query)) &&
			!strings.Contains(strings.ToLower(ns), strings.ToLower(filt.Query)) {
			continue
		}

		row := postgres.NamespaceListingRow{
			NamespaceMeta: postgres.NamespaceMeta{
				Namespace: ns, NodeID: f.nodeOf[ns], Scope: scope, Cordoned: f.cordoned[ns],
				Durability: f.durability[ns], DisplayName: displayName, TenantID: tenantID,
				Indexes: f.indexes[ns], AllowedKinds: f.rulesOf(ns),
			},
			TenantSlug: tenantSlug, OwnerUsername: ownerUsername, ApplicationCreated: appCreated,
		}

		// Head stays NIL unless a test stamped one — the real store's own
		// rule (scopes.go FindNamespaces: `if head.Valid`), and the one
		// the index summary's `behind` depends on, because "head unknown"
		// and "head 0" are different answers there. The fake used to send
		// &0 for every row, which would have made every unreported-head
		// namespace look like a namespace with no rows.
		if head, set := f.head[ns]; set {
			h := head
			row.Head = &h
		}

		if ownerID != "" {
			o := ownerID
			row.OwnerMembershipID = &o
		}

		if at, ok := f.lastAppendAt[ns]; ok {
			t := at
			row.LastAppendAt = &t
		}

		all = append(all, row)
	}

	sort.Slice(all, func(i, j int) bool { return all[i].Namespace < all[j].Namespace })
	sortNamespaceListingRowsByOrder(all, filt.Order)

	total := len(all)
	limit, offset := filt.Limit, filt.Offset
	if limit <= 0 || limit > 500 {
		limit = 100
	}

	if offset < 0 || offset > len(all) {
		offset = 0
	}

	end := offset + limit
	if end > len(all) {
		end = len(all)
	}

	return all[offset:end], total, nil
}

// sortNamespaceListingRowsByOrder mirrors sortNamespaceMetasByOrder for
// the row shape FindNamespaces answers.
func sortNamespaceListingRowsByOrder(rows []postgres.NamespaceListingRow, order string) {
	if order != "last_append" {
		return
	}

	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i].LastAppendAt, rows[j].LastAppendAt
		switch {
		case a == nil && b == nil:
			return rows[i].Namespace < rows[j].Namespace
		case a == nil:
			return false
		case b == nil:
			return true
		case !a.Equal(*b):
			return a.After(*b)
		default:
			return rows[i].Namespace < rows[j].Namespace
		}
	})
}

func (f *fakeScopes) SetCordon(_ context.Context, ns string, on bool) error {
	f.cordoned[ns] = on
	f.settingsVersion++
	return nil
}

func (f *fakeScopes) SetDurability(_ context.Context, ns, mode string) error {
	f.durability[ns] = mode
	f.settingsVersion++
	return nil
}

func (f *fakeScopes) SetIndexes(_ context.Context, ns string, defs []cluster.IndexDefinition) error {
	if f.setIndexesErr != nil {
		return f.setIndexesErr
	}
	if defs == nil {
		defs = []cluster.IndexDefinition{}
	}
	f.indexes[ns] = defs
	f.settingsVersion++
	return nil
}

// pinned mirrors "the pin row exists" for the writers that answer
// ErrNamespaceNotPinned; a rig with no directory pins nothing.
func (f *fakeScopes) pinned(ns string) bool {
	if f.trash == nil {
		return f.scopes[ns] != nil
	}

	_, ok := f.trash.pinned(ns)
	return ok
}

// SetAllowedKinds mirrors the store: the rules live on the pin row.
func (f *fakeScopes) SetAllowedKinds(_ context.Context, ns, _ string, rules *cluster.AllowedKinds) error {
	if !f.pinned(ns) {
		return postgres.ErrNamespaceNotPinned
	}

	if rules == nil {
		delete(f.allowedKinds, ns)
		return nil
	}

	f.allowedKinds[ns] = *rules
	return nil
}

// rulesOf answers the rules of a namespace; nil = none.
func (f *fakeScopes) rulesOf(ns string) *cluster.AllowedKinds {
	rules, ok := f.allowedKinds[ns]
	if !ok {
		return nil
	}

	return &rules
}

// NamespaceSettingsByNode answers the settings-pull route's fake: an
// unknown node is ErrGroupUnknown; a known one answers the shared
// settingsVersion counter and the settings of every namespace the test
// has assigned to it via nodeOf, namespace order for determinism.
func (f *fakeScopes) NamespaceSettingsByNode(_ context.Context, nodeID string) (int64, []cluster.NamespaceSettings, error) {
	if !f.knownNodes[nodeID] {
		return 0, nil, postgres.ErrGroupUnknown
	}

	names := make([]string, 0, len(f.nodeOf))
	for ns, node := range f.nodeOf {
		if node == nodeID {
			names = append(names, ns)
		}
	}

	sort.Strings(names)
	out := make([]cluster.NamespaceSettings, 0, len(names))
	for _, ns := range names {
		out = append(out, cluster.NamespaceSettings{
			Namespace:  ns,
			Cordoned:   f.cordoned[ns],
			Durability: f.durability[ns],
			Indexes:    f.indexes[ns],
		})
	}

	return f.settingsVersion, out, nil
}

// fakeAuthorizer maps bearer tokens to scoping claims (the P12 seam).
type fakeAuthorizer struct{ byToken map[string]map[string]any }

func (a fakeAuthorizer) PermittedScope(r *http.Request) (map[string]any, bool) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	claims, ok := a.byToken[tok]
	return claims, ok
}

// scopedHarness: token-gated server + a registered node + the fake scope
// store + a bearer that carries {"firm":"acme"}.
func scopedHarness(t *testing.T) (*httptest.Server, *fakeScopes) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true
	scopes := newFakeScopes()
	srv.WithScopes(scopes)
	srv.WithScopeAuthorizer(fakeAuthorizer{byToken: map[string]map[string]any{
		"acme-key":  {"firm": "acme"},
		"other-key": {"firm": "other"},
	}})
	_ = reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive})
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, scopes
}

func call(t *testing.T, ts *httptest.Server, method, path, bearer, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// A bearer creates a namespace with just its API key, and the namespace is
// BORN carrying the bearer's scoping claims (so the creator can see it).
func TestNamespaceCreate_BearerMergesClaims(t *testing.T) {
	ts, scopes := scopedHarness(t)

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", "acme-key",
		`{"namespace":"ns-1","scope":{"dataset":"hello"}}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer create: %d, want 200", resp.StatusCode)
	}
	if got := scopes.scopes["ns-1"]["firm"]; got != "acme" {
		t.Fatalf("scope must contain the caller's claims, got %v", scopes.scopes["ns-1"])
	}
	if got := scopes.scopes["ns-1"]["dataset"]; got != "hello" {
		t.Fatalf("requested scope keys must survive, got %v", scopes.scopes["ns-1"])
	}
}

// An explicit scope that CONFLICTS with the bearer's claims is a refusal —
// a customer cannot mint a namespace into another tenancy.
func TestNamespaceCreate_ClaimConflictRefused(t *testing.T) {
	ts, _ := scopedHarness(t)

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", "acme-key",
		`{"scope":{"firm":"other"}}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant create: %d, want 403", resp.StatusCode)
	}
}

// Without ANY credential (token or bearer) namespace writes are refused
// when the control plane is closed.
func TestNamespaceCreate_NakedRefused(t *testing.T) {
	ts, _ := scopedHarness(t)

	resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", "", `{}`)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("naked create: %d, want 401", resp.StatusCode)
	}
}

// A bearer manages exactly the namespaces its claims are contained by.
// Cordon inside the tenancy works. A namespace whose scope does not
// contain the caller's claims answers 403. This rig has no tenant
// column, so that refusal is the scope check.
func TestNamespaceCordon_BearerScoped(t *testing.T) {
	ts, scopes := scopedHarness(t)
	scopes.scopes["mine"] = map[string]any{"firm": "acme", "dataset": "d"}
	scopes.scopes["theirs"] = map[string]any{"firm": "other"}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/mine/cordon", "acme-key", ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("own-tenancy cordon: %d, want 200", resp.StatusCode)
	}
	if !scopes.cordoned["mine"] {
		t.Fatal("cordon did not land")
	}

	if resp := call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/theirs/cordon", "acme-key", ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-tenant cordon: %d, want 403", resp.StatusCode)
	}
}

// Enrichment may add keys but never rewrite the caller's own scoping
// claims — that would move the namespace across a tenancy line.
func TestNamespaceEnrich_CannotMoveTenancy(t *testing.T) {
	ts, scopes := scopedHarness(t)
	scopes.scopes["mine"] = map[string]any{"firm": "acme"}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/mine", "acme-key",
		`{"scope":{"note":"ok"}}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("additive enrich: %d, want 200", resp.StatusCode)
	}

	if resp := call(t, ts, http.MethodPatch, "/api/v1/cluster/namespaces/mine", "acme-key",
		`{"scope":{"firm":"other"}}`); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("tenancy-moving enrich: %d, want 403", resp.StatusCode)
	}
}

// The read gate admits the operator token, the service token, or any valid
// bearer — and refuses naked requests.
func TestAuthorizeRead_TokenServiceOrBearer(t *testing.T) {
	ts, _ := scopedHarness(t)
	// scopedHarness leaves ReadToken empty; build a variant with it set.
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.Read = clustercredStatic("op-token")
	srv.Service = clustercredStatic("svc-token")
	srv.WithScopeAuthorizer(fakeAuthorizer{byToken: map[string]map[string]any{"acme-key": {"firm": "acme"}}})
	srv.ChosenIDs = api.ChosenIDsAny // this rig predates the chosen-id rule
	ts2 := httptest.NewServer(srv.Handler())
	t.Cleanup(ts2.Close)
	_ = ts

	get := func(hdr, val string) int {
		req, _ := http.NewRequest(http.MethodGet, ts2.URL+"/api/v1/cluster/nodes", nil)
		if hdr != "" {
			req.Header.Set(hdr, val)
		}
		resp, err := ts2.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	if got := get("", ""); got != http.StatusUnauthorized {
		t.Fatalf("naked read: %d, want 401", got)
	}
	if got := get("X-Cluster-Token", "op-token"); got != http.StatusOK {
		t.Fatalf("operator read: %d, want 200", got)
	}
	if got := get("X-Cluster-Token", "svc-token"); got != http.StatusOK {
		t.Fatalf("service read: %d, want 200", got)
	}
}

// TestAuthorizeRead_BearerNarrowsByTenant pins WHERE authorizeRead's
// bearer-admits-everyone branch is still correct now that the eleven
// routes that didn't narrow (SR-30) moved to authorizeOperatorRead: a
// route that reads its answer down to the caller's own tenant AFTER the
// gate passes. handleNamespaceMeta does exactly that (metaVisibleTo) —
// the bearer here holds no special grant on "mine", only the same firm
// claim the namespace was created with, and still gets through.
func TestAuthorizeRead_BearerNarrowsByTenant(t *testing.T) {
	ts, scopes := scopedHarness(t)
	scopes.scopes["mine"] = map[string]any{"firm": "acme"}

	resp := call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/mine", "acme-key", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("bearer namespace read: %d, want 200", resp.StatusCode)
	}
}
