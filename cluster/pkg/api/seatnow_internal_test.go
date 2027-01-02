package api

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/auth"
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
	listErr   error
	list      []postgres.Authenticator
}

func (e *edgeStore) MembershipByID(_ context.Context, id string) (postgres.Membership, error) {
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
	if e.credErr != nil {
		return "", "", false, e.credErr
	}

	return "public_key", e.credAuth, e.credFound, nil
}

func (e *edgeStore) ListAuthenticators(context.Context, string) ([]postgres.Authenticator, error) {
	if e.listErr != nil {
		return nil, e.listErr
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
