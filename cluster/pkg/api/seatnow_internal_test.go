package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/pkg/clustercred"
)

func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// countingStore counts seat reads. Any other store call fails the test.
type countingStore struct {
	IdentityStore
	reads int
}

func (c *countingStore) MembershipByID(context.Context, string) (postgres.Membership, error) {
	c.reads++
	return postgres.Membership{}, nil
}

// TestSeatNowSkips: a directory with no identity store is not read.
// A cluster seat is read. A live row with no jti is not refused.
func TestSeatNowSkips(t *testing.T) {
	s := &Server{log: quietLog()}
	id := auth.Identity{MembershipID: "m"}
	if d := s.seatNow(context.Background(), id); d != nil {
		t.Fatal("a directory with no identity store refuses a seat")
	}

	if s.seatClosed(context.Background(), id) {
		t.Fatal("a directory with no identity store closes a seat")
	}

	store := &countingStore{}
	s.identity = store
	cluster := auth.Identity{TenantSlug: postgres.ClusterTenantSlug, MembershipID: "app"}
	if d := s.seatNow(context.Background(), cluster); d != nil || store.reads != 1 {
		t.Fatalf("a cluster seat: denial %v reads %d, want one read and no refusal", d, store.reads)
	}

	if s.seatClosed(context.Background(), cluster) || store.reads != 2 {
		t.Fatalf("a live cluster seat was closed, reads %d", store.reads)
	}
}

// errStore fails every membership lookup.
type errStore struct {
	IdentityStore
	reads int
}

func (e *errStore) MembershipByID(context.Context, string) (postgres.Membership, error) {
	e.reads++
	return postgres.Membership{}, errors.New("db down")
}

// TestSeatClosedOnLookupError: a failed lookup closes the seat. seatClosed
// stays closed when the denial carries the error. seatNow keeps that error.
func TestSeatClosedOnLookupError(t *testing.T) {
	store := &errStore{}
	s := &Server{log: quietLog(), identity: store}
	id := auth.Identity{MembershipID: "m", TenantID: "t"}
	if !s.seatClosed(context.Background(), id) {
		t.Fatal("a failed lookup left the seat open")
	}

	d := s.seatNow(context.Background(), id)
	if d == nil || d.err == nil {
		t.Fatalf("a failed lookup answered %#v", d)
	}

	if store.reads != 2 {
		t.Fatalf("reads %d, want 2", store.reads)
	}
}

// TestSeatNowActorMembership: a token with no act_membership is one read
// and is not refused. A token that names an application reads that seat
// too. The zero row is not a cluster seat, so the answer is seat_retired.
func TestSeatNowActorMembership(t *testing.T) {
	store := &countingStore{}
	s := &Server{log: quietLog(), identity: store}
	plain := auth.Identity{MembershipID: "m", TenantSlug: "acme"}
	if d := s.seatNow(context.Background(), plain); d != nil || store.reads != 1 {
		t.Fatalf("an ordinary token: denial %v reads %d", d, store.reads)
	}

	store.reads = 0
	acting := plain
	acting.ActorMembership = "app-seat"
	d := s.seatNow(context.Background(), acting)
	if d == nil || d.code != "seat_retired" || store.reads != 2 {
		t.Fatalf("act_as with no application seat: %+v reads %d", d, store.reads)
	}
}

// edgeStore answers the seat reads the error paths need.
type edgeStore struct {
	IdentityStore
	members   map[string]postgres.Membership
	memberErr map[string]error
	credErr   error
	credFound bool
	credAuth  string
	credCalls int
	listErr   error
	list      []postgres.Authenticator
	lists     map[string][]postgres.Authenticator
	listed    string
	listCalls int
	seatReads int
}

func (e *edgeStore) MembershipByID(_ context.Context, id string) (postgres.Membership, error) {
	e.seatReads++
	if err := e.memberErr[id]; err != nil {
		return postgres.Membership{}, err
	}

	m, ok := e.members[id]
	if !ok {
		return postgres.Membership{}, sql.ErrNoRows
	}

	return m, nil
}

func (e *edgeStore) TokenCredential(context.Context, string) (string, string, bool, error) {
	e.credCalls++
	if e.credErr != nil {
		return "", "", false, e.credErr
	}

	return "public_key", e.credAuth, e.credFound, nil
}

func (e *edgeStore) ListAuthenticators(_ context.Context, identityID string) ([]postgres.Authenticator, error) {
	e.listCalls++
	e.listed = identityID
	if e.listErr != nil {
		return nil, e.listErr
	}

	if e.lists != nil {
		return e.lists[identityID], nil
	}

	return e.list, nil
}

// TestSeatNowApplicationAndKeyEdges covers the lookup failures and the
// key answers that a live row does not produce.
func TestSeatNowApplicationAndKeyEdges(t *testing.T) {
	target := auth.Identity{MembershipID: "m", TenantID: "t", TenantSlug: "acme", IdentityID: "id-m"}
	live := postgres.Membership{ID: "m", TenantID: "t", TenantSlug: "acme"}
	base := &edgeStore{members: map[string]postgres.Membership{"m": live}, memberErr: map[string]error{}}
	s := &Server{log: quietLog(), identity: base}
	acting := target
	acting.ActorMembership = "app"

	base.memberErr["app"] = sql.ErrNoRows
	if d := s.seatNow(context.Background(), acting); d == nil || d.code != "seat_retired" || d.err != nil {
		t.Fatalf("a missing application seat: %+v", d)
	}

	base.memberErr["app"] = errors.New("db down")
	if d := s.seatNow(context.Background(), acting); d == nil || d.err == nil {
		t.Fatalf("an application lookup that fails: %+v", d)
	}

	delete(base.memberErr, "app")
	base.members["app"] = postgres.Membership{ID: "app", TenantID: "c", TenantSlug: postgres.ClusterTenantSlug, ActAs: true}
	cluster := auth.Identity{
		MembershipID: "app", TenantID: "c", TenantSlug: postgres.ClusterTenantSlug,
		IdentityID: "id-app", JTI: "j1", Caps: []string{"tenant.read"},
	}

	base.credErr = errors.New("db down")
	if d := s.seatNow(context.Background(), cluster); d == nil || d.err == nil {
		t.Fatalf("a key lookup that fails: %+v", d)
	}

	base.credErr = nil
	base.credFound = false
	if d := s.seatNow(context.Background(), cluster); d != nil {
		t.Fatalf("a missing issue row refused the token: %+v", d)
	}

	base.credFound = true
	base.credAuth = "a1"
	base.listErr = errors.New("db down")
	if d := s.seatNow(context.Background(), cluster); d == nil || d.err == nil {
		t.Fatalf("a key list that fails: %+v", d)
	}

	base.listErr = nil
	gone := time.Now()
	base.list = []postgres.Authenticator{
		{ID: "other", Caps: []string{"tenant.read"}},
		{ID: "a1", Caps: []string{"tenant.read"}, DisabledAt: &gone},
	}
	if d := s.seatNow(context.Background(), cluster); d == nil || d.code != "token_out_of_date" {
		t.Fatalf("a disabled key: %+v", d)
	}

	base.list = []postgres.Authenticator{{ID: "a1", Caps: []string{"tenant.write"}}}
	if d := s.seatNow(context.Background(), cluster); d == nil || d.code != "token_out_of_date" {
		t.Fatalf("a key that lost a capability: %+v", d)
	}

	base.list = []postgres.Authenticator{{ID: "other", Caps: []string{"tenant.read"}}}
	if d := s.seatNow(context.Background(), cluster); d == nil || d.code != "token_out_of_date" {
		t.Fatalf("a key that is not in the list: %+v", d)
	}

	if !capsCover([]string{"manage"}, []string{"tenant.read"}) {
		t.Fatal("manage covers tenant.read on a cluster seat")
	}

	if capsCover([]string{"tenant.read"}, []string{"tenant.write"}) {
		t.Fatal("tenant.read covers tenant.write")
	}
}

// claimAuthn returns one fixed bearer.
type claimAuthn struct{ claims auth.Claims }

func (c claimAuthn) Validate(context.Context, string) (auth.Claims, error) {
	return c.claims, nil
}

// TestOperatorSeatEdges: a cluster seat with manage and no identity
// store is the operator. The same seat, once the store refuses it, is
// written by authorizeOperatorRead and is not the operator.
func TestOperatorSeatEdges(t *testing.T) {
	claims := auth.Claims{
		"identity": "id-ops", "tenant_id": "t-cluster", "tenant": postgres.ClusterTenantSlug,
		"membership": "m-ops", "caps": []string{auth.CapManage},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/cluster/nodes", nil)
	req.Header.Set("Authorization", "Bearer t")
	open := &Server{
		log: quietLog(), authn: claimAuthn{claims},
		cluster: clustercred.NewStatic("secret"),
	}
	if !open.isOperatorCaller(req) {
		t.Fatal("a manage seat with no identity store is the operator")
	}

	store := &edgeStore{memberErr: map[string]error{"m-ops": sql.ErrNoRows}}
	closed := &Server{
		log: quietLog(), authn: claimAuthn{claims}, identity: store,
		cluster: clustercred.NewStatic("secret"),
	}
	rec := httptest.NewRecorder()
	if closed.authorizeOperatorRead(rec, req) {
		t.Fatal("a removed manage seat was admitted as the operator")
	}

	if rec.Code != http.StatusForbidden {
		t.Fatalf("a removed manage seat: %d %s", rec.Code, rec.Body.String())
	}
}

// TestActAsKeyUsesTheApplication: the key is the application's.
// The target's own authenticators do not decide. A live key whose caps
// are scopes still passes, because the token carries the target's caps.
// A deleted key, a disabled key, and a key that is not on the application
// are out of date. A missing issue row is not.
func TestActAsKeyUsesTheApplication(t *testing.T) {
	acting := auth.Identity{
		MembershipID: "m", TenantID: "t", TenantSlug: "acme", IdentityID: "person",
		ActorMembership: "app", JTI: "j-act", Caps: []string{auth.CapRead, auth.CapWrite, auth.CapOwn},
	}
	store := &edgeStore{
		members: map[string]postgres.Membership{
			"m":   {ID: "m", TenantID: "t", TenantSlug: "acme", IdentityID: "person"},
			"app": {ID: "app", TenantID: "c", TenantSlug: postgres.ClusterTenantSlug, IdentityID: "app-id", ActAs: true},
		},
		memberErr: map[string]error{},
		credFound: true,
		credAuth:  "key-1",
		lists: map[string][]postgres.Authenticator{
			"person": {{ID: "person-key", Caps: []string{auth.CapRead}}},
			"app-id": {{ID: "key-1", Caps: []string{"tenant.read"}}},
		},
	}
	s := &Server{log: quietLog(), identity: store}
	if d := s.seatNow(context.Background(), acting); d != nil {
		t.Fatalf("a live application key: %+v", d)
	}

	if store.listed != "app-id" {
		t.Fatalf("the key list was %q, want the application", store.listed)
	}

	if store.seatReads != 2 || store.credCalls != 1 || store.listCalls != 1 {
		t.Fatalf("reads seat %d issue %d key %d, want 2, 1, 1", store.seatReads, store.credCalls, store.listCalls)
	}

	store.credAuth = ""
	store.seatReads, store.credCalls, store.listCalls = 0, 0, 0
	if d := s.seatNow(context.Background(), acting); d == nil || d.code != "token_out_of_date" {
		t.Fatalf("a deleted key: %+v", d)
	}

	if store.listCalls != 0 {
		t.Fatalf("a deleted key listed authenticators %d times", store.listCalls)
	}

	store.credAuth = "key-1"
	gone := time.Now()
	store.lists["app-id"] = []postgres.Authenticator{{ID: "key-1", Caps: []string{"tenant.read"}, DisabledAt: &gone}}
	if d := s.seatNow(context.Background(), acting); d == nil || d.code != "token_out_of_date" {
		t.Fatalf("a disabled key: %+v", d)
	}

	store.lists["app-id"] = []postgres.Authenticator{{ID: "other", Caps: []string{"tenant.read"}}}
	if d := s.seatNow(context.Background(), acting); d == nil || d.code != "token_out_of_date" {
		t.Fatalf("a key that is not the application's: %+v", d)
	}

	store.credFound = false
	if d := s.seatNow(context.Background(), acting); d != nil {
		t.Fatalf("a missing issue row refused the token: %+v", d)
	}
}

// opView is the namespace list and the index detail, and nothing else.
type opView struct{}

func (opView) SetScope(context.Context, string, map[string]any, bool) error { return nil }
func (opView) NamespaceMetaOf(context.Context, string) (postgres.NamespaceMeta, bool, error) {
	return postgres.NamespaceMeta{Namespace: "orders", NodeID: "g"}, true, nil
}
func (opView) FindByScope(context.Context, map[string]any, int, string, string, string) ([]postgres.NamespaceMeta, error) {
	return nil, nil
}
func (opView) NamespaceMetaByNode(context.Context, string) ([]postgres.NamespaceMeta, error) {
	return nil, nil
}
func (opView) SetCordon(context.Context, string, bool) error       { return nil }
func (opView) SetDurability(context.Context, string, string) error { return nil }
func (opView) SetIndexes(context.Context, string, []cluster.IndexDefinition) error {
	return nil
}
func (opView) SetAllowedKinds(context.Context, string, string, *cluster.AllowedKinds) error {
	return nil
}
func (opView) NamespaceSettingsByNode(context.Context, string) (int64, []cluster.NamespaceSettings, error) {
	return 0, nil, nil
}
func (opView) FindNamespaces(context.Context, postgres.NamespaceListFilter) ([]postgres.NamespaceListingRow, int, error) {
	return []postgres.NamespaceListingRow{{NamespaceMeta: postgres.NamespaceMeta{Namespace: "orders"}}}, 1, nil
}

// TestRemovedOperatorIsNotTheList: isOperatorCaller reads the seat.
// A removed operator seat is refused on the namespace list and on the
// index detail. A live seat is admitted. Without that read both routes
// answer 200 for the removed seat.
func TestRemovedOperatorIsNotTheList(t *testing.T) {
	claims := auth.Claims{
		"identity": "id-ops", "tenant_id": "t-cluster", "tenant": postgres.ClusterTenantSlug,
		"membership": "m-ops", "caps": []string{auth.CapManage},
	}
	live := &edgeStore{members: map[string]postgres.Membership{
		"m-ops": {ID: "m-ops", TenantID: "t-cluster", TenantSlug: postgres.ClusterTenantSlug, IsAdmin: true},
	}, memberErr: map[string]error{}}
	removed := &edgeStore{memberErr: map[string]error{"m-ops": sql.ErrNoRows}}
	newSrv := func(store *edgeStore) *Server {
		return &Server{
			log: quietLog(), authn: claimAuthn{claims}, identity: store, scopes: opView{},
			cluster: clustercred.NewStatic("secret"), Read: clustercred.NewStatic(""),
		}
	}

	list := func(s *Server) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/cluster/namespaces?group=g", nil)
		req.Header.Set("Authorization", "Bearer t")
		rec := httptest.NewRecorder()
		s.handleNamespaceFind(rec, req)
		return rec
	}
	detail := func(s *Server) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/cluster/namespaces/orders/indexes", nil)
		req.SetPathValue("ns", "orders")
		req.Header.Set("Authorization", "Bearer t")
		rec := httptest.NewRecorder()
		s.handleNamespaceIndexesDetail(rec, req)
		return rec
	}

	if rec := list(newSrv(live)); rec.Code != http.StatusOK {
		t.Fatalf("a live operator lists namespaces: %d %s", rec.Code, rec.Body.String())
	}

	if rec := detail(newSrv(live)); rec.Code != http.StatusOK {
		t.Fatalf("a live operator reads the index detail: %d %s", rec.Code, rec.Body.String())
	}

	if rec := list(newSrv(removed)); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "a cluster seat is not a tenant") {
		t.Fatalf("a removed operator lists namespaces: %d %s", rec.Code, rec.Body.String())
	}

	if rec := detail(newSrv(removed)); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "lacks the read capability") {
		t.Fatalf("a removed operator reads the index detail: %d %s", rec.Code, rec.Body.String())
	}
}

// TestIntrospectRefusesWhatTheDirectoryRefuses: a valid token is active
// false when the directory refuses the seat, including a deleted act_as
// key. A live seat stays active. A failed lookup is 500.
func TestIntrospectRefusesWhatTheDirectoryRefuses(t *testing.T) {
	post := func(s *Server) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/auth/introspect", strings.NewReader(`{"token":"t"}`))
		req.Header.Set(clustercred.Header, "secret")
		rec := httptest.NewRecorder()
		s.handleIntrospect(rec, req)
		return rec
	}
	active := func(rec *httptest.ResponseRecorder) (int, bool, bool) {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil && rec.Code == http.StatusOK {
			t.Fatal(err)
		}

		v, ok := out["active"].(bool)
		return rec.Code, ok, v
	}
	base := func(claims auth.Claims, store *edgeStore) *Server {
		return &Server{
			log: quietLog(), authn: claimAuthn{claims}, identity: store,
			cluster: clustercred.NewStatic("secret"),
		}
	}

	liveClaims := auth.Claims{
		"sub": "ada", "identity": "id-ada", "tenant_id": "t", "tenant": "acme",
		"membership": "m", "caps": []string{auth.CapRead},
	}
	liveStore := &edgeStore{members: map[string]postgres.Membership{
		"m": {ID: "m", TenantID: "t", TenantSlug: "acme", IdentityID: "id-ada"},
	}, memberErr: map[string]error{}}
	if code, ok, on := active(post(base(liveClaims, liveStore))); code != http.StatusOK || !ok || !on {
		t.Fatalf("a live seat: %d active-present %v value %v", code, ok, on)
	}

	removed := &edgeStore{memberErr: map[string]error{"m": sql.ErrNoRows}}
	if code, ok, on := active(post(base(liveClaims, removed))); code != http.StatusOK || !ok || on {
		t.Fatalf("a removed seat: %d active-present %v value %v", code, ok, on)
	}

	demotedClaims := auth.Claims{
		"sub": "ada", "identity": "id-ada", "tenant_id": "t", "tenant": "acme",
		"membership": "m", "is_admin": true, "caps": []string{auth.CapManage},
	}
	demoted := &edgeStore{members: map[string]postgres.Membership{
		"m": {ID: "m", TenantID: "t", TenantSlug: "acme", IsAdmin: false},
	}, memberErr: map[string]error{}}
	if code, ok, on := active(post(base(demotedClaims, demoted))); code != http.StatusOK || !ok || on {
		t.Fatalf("a demoted token: %d active-present %v value %v", code, ok, on)
	}

	down := &edgeStore{memberErr: map[string]error{"m": errors.New("db down")}}
	if rec := post(base(liveClaims, down)); rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), `"active":true`) {
		t.Fatalf("a failed lookup: %d %s", rec.Code, rec.Body.String())
	}

	actClaims := auth.Claims{
		"sub": "ada", "identity": "id-ada", "tenant_id": "t", "tenant": "acme",
		"membership": "m", "act": "app", "act_membership": "app", "jti": "j-act",
		"caps": []string{auth.CapRead},
	}
	actStore := &edgeStore{
		members: map[string]postgres.Membership{
			"m":   {ID: "m", TenantID: "t", TenantSlug: "acme", IdentityID: "id-ada"},
			"app": {ID: "app", TenantID: "c", TenantSlug: postgres.ClusterTenantSlug, IdentityID: "app-id", ActAs: true},
		},
		memberErr: map[string]error{},
		credFound: true,
		credAuth:  "",
	}
	if code, ok, on := active(post(base(actClaims, actStore))); code != http.StatusOK || !ok || on {
		t.Fatalf("an act_as token with a deleted key: %d active-present %v value %v", code, ok, on)
	}
}
