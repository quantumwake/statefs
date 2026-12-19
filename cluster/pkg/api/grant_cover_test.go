package api_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
)

// errTransfers fails ActiveTransferOf. The other methods exist so the
// value satisfies TransferStore. This test calls only ActiveTransferOf.
type errTransfers struct{ err error }

func (e errTransfers) CreateTransfer(context.Context, cluster.TransferNew) (cluster.Transfer, error) {
	return cluster.Transfer{}, e.err
}
func (e errTransfers) TransferByID(context.Context, string) (cluster.Transfer, bool, error) {
	return cluster.Transfer{}, false, e.err
}
func (e errTransfers) ActiveTransferOf(context.Context, string) (cluster.Transfer, bool, error) {
	return cluster.Transfer{}, false, e.err
}
func (e errTransfers) TransfersOf(context.Context, string, int) ([]cluster.Transfer, error) {
	return nil, e.err
}
func (e errTransfers) ClaimTransfer(context.Context, string, time.Duration) (cluster.Transfer, bool, error) {
	return cluster.Transfer{}, false, e.err
}
func (e errTransfers) RenewTransferLease(context.Context, string, string, time.Duration) error {
	return e.err
}
func (e errTransfers) ReleaseTransferLease(context.Context, string, string) error { return e.err }
func (e errTransfers) UpdateTransfer(context.Context, string, string, cluster.TransferPatch) (cluster.Transfer, error) {
	return cluster.Transfer{}, e.err
}
func (e errTransfers) RequestTransferCancel(context.Context, string) (cluster.Transfer, error) {
	return cluster.Transfer{}, e.err
}
func (e errTransfers) SwitchTransfer(context.Context, string, string) error { return e.err }
func (e errTransfers) OwedReleases(context.Context, int) ([]cluster.Transfer, error) {
	return nil, e.err
}
func (e errTransfers) SettleRelease(context.Context, string, []string, time.Duration) error {
	return e.err
}
func (e errTransfers) RecordLeftover(context.Context, string, string, string, string) error {
	return e.err
}
func (e errTransfers) LeftoverIn(context.Context, string, string) (string, bool, bool, error) {
	return "", false, false, e.err
}
func (e errTransfers) TargetMembersOn(context.Context, string, string) ([]cluster.Instance, error) {
	return nil, e.err
}

type failSigner struct{ vault.KeySigner }

func (failSigner) Sign(context.Context, []byte) ([]byte, error) {
	return nil, errors.New("sign down")
}

func wantStatusText(t *testing.T, resp *http.Response, status int, text string) {
	t.Helper()
	body := bodyOf(t, resp)
	if resp.StatusCode != status || !strings.Contains(body, text) {
		t.Fatalf("got %d %s, want %d containing %q", resp.StatusCode, body, status, text)
	}
}

// TestGrantHandlerErrorPaths walks the grant and access functions along
// the branches a successful request does not take.
func TestGrantHandlerErrorPaths(t *testing.T) {
	ts, ids, signer, srv := identityHarnessWithConsole(t, "")
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"other","display_name":"Other","admin":{"username":"mallory","password":"m"}}`), "other")
	admin, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"bob","password":"bob"}`), "bob")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"sam","password":"sam"}`), "sam")
	bob, _ := exchange(t, ts, `{"username":"bob","password":"bob"}`, http.StatusOK)
	sam, _ := exchange(t, ts, `{"username":"sam","password":"sam"}`, http.StatusOK)
	foreign, _ := exchange(t, ts, `{"username":"mallory","password":"m"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"bobs"}`), "bobs")
	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces?tenant=acme", `{"namespace":"open","scope":{"tenant":"acme"}}`), "open")

	// No ns, a bad verb, and a name that is not pinned.
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket", bob, ""), http.StatusBadRequest, "ns is required")
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=admin", bob, ""), http.StatusBadRequest, "verbs must be read and/or write")
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=missing&verbs=read", bob, ""), http.StatusNotFound, "namespace not pinned")

	// A grant that was never saved. Delete does not look the pin up:
	// a missing row is "unknown grant" for a name that exists and for
	// one that does not.
	wantStatusText(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=bob&namespace=bobs", admin, ""), http.StatusNotFound, "unknown grant")

	// An owner shares a namespace that is not in the tenant.
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", bob, `{"username":"alice","namespace":"missing","access":"read"}`), http.StatusNotFound, "namespace not in this tenant")

	// The pin's tenant decides once the scope would let the other
	// tenant's admin through the scope check. The record uses the same
	// tenant column.
	savedScope := ids.scopes.scopes["bobs"]
	ids.scopes.scopes["bobs"] = map[string]any{"tenant": "other"}
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/bobs/cordon", foreign, ""), http.StatusNotFound, "namespace not pinned")
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/bobs", foreign, ""), http.StatusNotFound, "namespace not pinned")
	ids.scopes.scopes["bobs"] = savedScope

	storeErr := errors.New("store down")
	ids.listGrantsErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/tenant/grants", admin, ""), http.StatusInternalServerError, "internal error")
	ids.listGrantsErr = nil

	ids.deleteGrantErr = storeErr
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/grants", admin, `{"username":"bob","namespace":"bobs","access":"read"}`), "grant bob")
	wantStatusText(t, call(t, ts, http.MethodDelete, "/api/v1/tenant/grants?username=bob&namespace=bobs", admin, ""), http.StatusInternalServerError, "internal error")
	ids.deleteGrantErr = nil

	ids.ownerErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", admin, `{"username":"bob","namespace":"bobs","access":"read"}`), http.StatusInternalServerError, "internal error")
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", bob, `{"username":"alice","namespace":"bobs","access":"read"}`), http.StatusInternalServerError, "internal error")
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/bobs", bob, ""), http.StatusNotFound, "namespace not pinned")
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", bob, ""), http.StatusInternalServerError, "internal error")
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/bobs/cordon", bob, ""), http.StatusInternalServerError, "internal error")
	ids.ownerErr = nil

	ids.upsertGrantErr = postgres.ErrNamespaceNotPinned
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", admin, `{"username":"bob","namespace":"bobs","access":"read"}`), http.StatusNotFound, "namespace not in this tenant")
	ids.upsertGrantErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/tenant/grants", admin, `{"username":"bob","namespace":"bobs","access":"write","kinds":[]}`), http.StatusInternalServerError, "internal error")
	ids.upsertGrantErr = nil

	ids.creatorErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=open&verbs=read", bob, ""), http.StatusInternalServerError, "internal error")
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/open", bob, ""), http.StatusNotFound, "namespace not pinned")
	ids.creatorErr = nil

	ids.kindsErr = postgres.ErrNamespaceNotPinned
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=write", bob, ""), http.StatusNotFound, "namespace not pinned")
	ids.kindsErr = nil

	ids.trash.trashErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", bob, ""), http.StatusInternalServerError, "internal error")
	ids.trash.trashErr = nil

	ids.scopes.metaErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/bobs/cordon", bob, ""), http.StatusInternalServerError, "internal error")
	ids.scopes.metaErr = nil

	// No identity row for a namespace whose scope still exists.
	saved := ids.owners["bobs"]
	delete(ids.owners, "bobs")
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/bobs", bob, ""), http.StatusOK, "bobs")
	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/bobs/cordon", bob, ""), http.StatusForbidden, "namespace is owned by another member")
	ids.owners["bobs"] = saved

	// A sponsor_access other than read or own gives the sponsor nothing.
	// The sponsor is a member: an admin never consults sponsorship.
	bobSeat, ok := ids.seatByUsername("bob")
	if !ok {
		t.Fatal("bob has no seat")
	}

	sponsor, ok := ids.seatByUsername("sam")
	if !ok {
		t.Fatal("sam has no seat")
	}

	ids.sponsorSeat(bobSeat.ID, sponsor.ID, "sideways")
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", sam, ""), http.StatusForbidden, "no grant covers read")
	ids.sponsorSeat(bobSeat.ID, sponsor.ID, "own")
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/bobs", sam, ""), http.StatusOK, "bobs")
	// A read sponsor sees the live record. The sponsor check answers
	// before the grant read, so a failed grant read is still 200.
	ids.sponsorSeat(bobSeat.ID, sponsor.ID, "read")
	ids.grantErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/bobs", sam, ""), http.StatusOK, "bobs")
	ids.grantErr = nil

	// A seat that is not a sponsor reaches GrantFor. A failed grant
	// read hides the record. bobs is owned by bob, so the seat needs
	// a grant.
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"ned","password":"ned"}`), "ned")
	ned, _ := exchange(t, ts, `{"username":"ned","password":"ned"}`, http.StatusOK)
	ids.grantErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/bobs", ned, ""), http.StatusNotFound, "namespace not pinned")
	ids.grantErr = nil

	// A token with no caps claim is the pre-capability seat.
	minter := auth.NewJWT([]byte("test-secret"), nil)
	bare, err := minter.Mint(auth.Claims{
		"sub": "bob", "identity": bobSeat.IdentityID, "kind": "person", "tenant": "acme",
		"tenant_id": bobSeat.TenantID, "membership": bobSeat.ID,
	}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	wantStatusText(t, call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/bobs/cordon", bare, ""), http.StatusOK, "cordoned")

	srv.WithTransfers(errTransfers{err: storeErr})
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=write", bob, ""), http.StatusInternalServerError, "internal error")

	srv.WithIdentity(ids, failSigner{signer}, 0)
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", bob, ""), http.StatusInternalServerError, "mint failed")

	srv.WithIdentity(ids, nil, 0)
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", bob, ""), http.StatusNotFound, "ticket minting not enabled")
}

// TestTrashVisibleWithoutAnIdentityStore reads a route while the trash
// is on and the identity store is off. trashVisibleTo then allows the
// operator through.
func TestTrashVisibleWithoutAnIdentityStore(t *testing.T) {
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.Read = clustercredStatic("op-token")
	if _, err := dir.Pin(context.Background(), "gone", "g"); err != nil {
		t.Fatal(err)
	}

	trash := newFakeTrash(nil, nil, dir)
	trash.deleted["gone"] = postgres.TrashRecord{Namespace: "gone", DeletedAt: time.Now().UTC(), TenantID: "t"}
	srv.WithTrash(trash)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	wantStatusText(t, opCall(t, ts, http.MethodGet, "/api/v1/cluster/route/gone", ""), http.StatusOK, "gone")
	wantStatusText(t, opCall(t, ts, http.MethodGet, "/api/v1/tenant/grants", ""), http.StatusServiceUnavailable, "identity not enabled")
}

// TestClusterSeatSeesNoTrashedRecord: a _cluster seat is refused the
// record of a deleted namespace, including one whose pin has no tenant.
func TestClusterSeatSeesNoTrashedRecord(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	admin, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", admin, `{"namespace":"old"}`), "old")
	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/old", ""), "trash old")
	rec := ids.owners["old"]
	rec[0] = ""
	ids.owners["old"] = rec
	// The scope has to let the cluster seat through the scope wall, so
	// the record check reaches the cluster-seat clause.
	ids.scopes.scopes["old"] = map[string]any{"tenant": "_cluster"}
	priv := seatClusterService(t, ts, "w-cluster-seat", []string{"read"})
	_, tok, _ := exchangeApplication(t, ts, "w-cluster-seat", priv, http.StatusOK)
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/old", tok, ""), http.StatusNotFound, "namespace not pinned")
}

// TestGrantStoreErrorsAnswerAsTheRouteSays covers the grant error
// returns whose route answer was not already in TestGrantHandlerErrorPaths.
// A failed count is 500. A failed sponsor lookup allows nothing. A failed
// grant sweep does not turn a finished purge into a 500.
func TestGrantStoreErrorsAnswerAsTheRouteSays(t *testing.T) {
	ts, ids, _ := identityHarness(t)
	must := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("setup %s: %d %s", what, resp.StatusCode, bodyOf(t, resp))
		}
	}

	must(opCall(t, ts, http.MethodPost, "/api/v1/cluster/tenants", `{"slug":"acme","display_name":"Acme","admin":{"username":"alice","password":"a"}}`), "acme")
	admin, _ := exchange(t, ts, `{"username":"alice","password":"a"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"bob","password":"bob"}`), "bob")
	must(call(t, ts, http.MethodPost, "/api/v1/tenant/members", admin, `{"username":"sam","password":"sam"}`), "sam")
	bob, _ := exchange(t, ts, `{"username":"bob","password":"bob"}`, http.StatusOK)
	sam, _ := exchange(t, ts, `{"username":"sam","password":"sam"}`, http.StatusOK)
	must(call(t, ts, http.MethodPost, "/api/v1/cluster/namespaces", bob, `{"namespace":"bobs"}`), "bobs")

	storeErr := errors.New("store down")
	ids.grantCountsErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/tenant/graph", admin, ""), http.StatusInternalServerError, "internal error")
	ids.grantCountsErr = nil

	bobSeat, ok := ids.seatByUsername("bob")
	if !ok {
		t.Fatal("bob has no seat")
	}

	sponsor, ok := ids.seatByUsername("sam")
	if !ok {
		t.Fatal("sam has no seat")
	}

	ids.sponsorSeat(bobSeat.ID, sponsor.ID, "read")
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/bobs", sam, ""), http.StatusOK, "bobs")
	ids.sponsorErr = storeErr
	wantStatusText(t, call(t, ts, http.MethodGet, "/api/v1/cluster/namespaces/bobs", sam, ""), http.StatusNotFound, "namespace not pinned")
	wantStatusText(t, call(t, ts, http.MethodGet, "/auth/ticket?ns=bobs&verbs=read", sam, ""), http.StatusForbidden, "no grant covers read")
	ids.sponsorErr = nil

	must(opCall(t, ts, http.MethodDelete, "/api/v1/cluster/namespaces/bobs", ""), "trash bobs")
	ids.deleteGrantsErr = storeErr
	wantStatusText(t, opCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/bobs/purge", `{"confirm":"bobs"}`), http.StatusOK, "bobs")
}
