package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// fakePending is an in-memory api.PendingDeleteStore: rows keyed by id,
// and UnpinWithPendingDeletes unpins through the same directory the server
// uses, as the real store does in one transaction. Like the real store it
// decides who owes the delete itself: every roster member of the group
// (members) plus every departed one, minus contacted. The store's own
// semantics (one transaction, the quarantine, the races) are the Postgres
// tests'.
type fakePending struct {
	mu         sync.Mutex
	dir        cluster.Directory
	members    func(group string) []cluster.Instance
	departed   []string
	rows       []cluster.PendingDeleteRow
	group      string
	unpinned   []string
	contacted  [][]string // contacted per UnpinWithPendingDeletes call
	unpinErr   error
	cleared    [][]string // ids per ClearPendingDeletes call
	clearErr   error
	released   []string
	releaseErr error
	nextID     int
}

func (f *fakePending) UnpinWithPendingDeletes(ctx context.Context, ns, group string, contacted []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.contacted = append(f.contacted, contacted)
	if f.unpinErr != nil {
		return nil, f.unpinErr
	}

	took := map[string]bool{}
	for _, id := range contacted {
		took[id] = true
	}

	var owing []string
	for _, m := range f.members(group) {
		owing = append(owing, m.ID)
	}

	owing = append(owing, f.departed...)
	var out []string
	for _, inst := range owing {
		if took[inst] {
			continue
		}

		f.nextID++
		f.rows = append(f.rows, cluster.PendingDeleteRow{
			ID: fmt.Sprintf("00000000-0000-0000-0000-%012d", f.nextID), Instance: inst, Namespace: ns,
		})
		out = append(out, inst)
	}

	f.unpinned = append(f.unpinned, ns)
	return out, f.dir.Unpin(ctx, ns)
}

func (f *fakePending) ListPendingDeletes(context.Context, string) ([]cluster.PendingDeleteRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cluster.PendingDeleteRow(nil), f.rows...), nil
}

func (f *fakePending) ClearPendingDeletes(_ context.Context, _ string, ids []string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleared = append(f.cleared, ids)
	return len(ids), f.clearErr
}

func (f *fakePending) PendingDeleteNamespaces(_ context.Context, instance string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []string
	for _, r := range f.rows {
		if r.Instance == instance {
			out = append(out, r.Namespace)
		}
	}

	return out, nil
}

func (f *fakePending) ReleasePendingDeletes(_ context.Context, _, instance, _ string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.releaseErr != nil {
		return 0, f.releaseErr
	}

	f.released = append(f.released, instance)
	return 1, nil
}

// pdInstances overrides promotion so a test can make the store refuse.
type pdInstances struct {
	*fakeInstances
	promoteErr  error
	registerErr error
}

func (p *pdInstances) RegisterInstance(context.Context, cluster.Instance) error { return p.registerErr }

func (p *pdInstances) PromoteWithFork(context.Context, string, string, string, map[string]cluster.Marks) (int64, error) {
	return 1, p.promoteErr
}

// pdRig is a directory with the scope store, an instance store, the
// identity signer and a fake pending store; withSigner=false builds the
// open-data-plane variant (no ticket key).
type pdRig struct {
	ts      *httptest.Server
	dir     cluster.Directory
	pending *fakePending
	inst    *pdInstances
	signer  *vault.StaticEd25519
	live    *httptest.Server
}

func newPDRig(t *testing.T, withSigner bool, dir cluster.Directory) *pdRig {
	t.Helper()
	if dir == nil {
		dir = inmem.NewDirectory()
	}

	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true
	srv.ChosenIDs = api.ChosenIDsAny

	scopes := newFakeScopes()
	scopes.knownNodes["g"] = true
	srv.WithScopes(scopes)

	// A live member answers its delete with 200.
	live := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(live.Close)

	inst := &pdInstances{fakeInstances: &fakeInstances{
		byGroup: map[string][]cluster.Instance{"g": {
			{ID: "m1", NodeID: "g", Status: cluster.InstanceActive, ControlURL: live.URL},
			{ID: "m2", NodeID: "g", Status: cluster.InstanceDead, ControlURL: "http://m2:1"},
		}},
		terms: map[string][]cluster.TermRecord{},
	}}
	srv.WithInstances(inst)

	rig := &pdRig{dir: dir, inst: inst, live: live}
	if withSigner {
		ids := newFakeIdentity()
		scopes.ids = ids
		ids.scopes = scopes
		signer, err := vault.GenerateStaticEd25519()
		if err != nil {
			t.Fatal(err)
		}

		// Bearer seats (a _cluster seat with chosen caps) validate through
		// the same chain the identity harness uses.
		minter := auth.NewJWT([]byte("test-secret"), nil)
		srv.WithAuth(auth.Chain{minter}, minter, 0)
		srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})
		srv.WithIdentity(ids, signer, 0)
		rig.signer = signer
	}

	rig.pending = &fakePending{dir: dir, group: "g", members: func(group string) []cluster.Instance { return inst.byGroup[group] }}
	srv.WithPendingDeletes(rig.pending)
	_ = reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive})
	rig.ts = httptest.NewServer(srv.Handler())
	t.Cleanup(rig.ts.Close)
	return rig
}

func (r *pdRig) pin(t *testing.T, ns string) {
	t.Helper()
	if _, err := r.dir.Pin(context.Background(), ns, "g"); err != nil {
		t.Fatal(err)
	}
}

// TestTeardownWritesPendingRowForDeadMember: with a signer, a skipped
// (dead) member becomes a row, written through the I-2 call instead of the
// bare Unpin; the answer says the delete is incomplete and names it.
func TestTeardownWritesPendingRowForDeadMember(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.pin(t, "acme-orders")

	resp := opCall(t, rig.ts, http.MethodDelete, "/api/v1/cluster/namespaces/acme-orders", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("teardown: %d, want 200", resp.StatusCode)
	}

	var out struct {
		Deleted  string            `json:"deleted"`
		Members  map[string]string `json:"members"`
		Complete *bool             `json:"complete"`
		Pending  []string          `json:"pending"`
	}
	decode(t, resp, &out)

	if out.Complete == nil || *out.Complete {
		t.Fatalf("complete = %v, want false", out.Complete)
	}

	if len(out.Pending) != 1 || out.Pending[0] != "m2" {
		t.Fatalf("pending = %v, want [m2]", out.Pending)
	}

	if out.Members["m2"] != "pending: deletes on return" || out.Members["m1"] != "deleted" || out.Deleted != "acme-orders" {
		t.Fatalf("members = %v deleted = %q", out.Members, out.Deleted)
	}

	if len(rig.pending.rows) != 1 || rig.pending.rows[0].Instance != "m2" || rig.pending.rows[0].Namespace != "acme-orders" {
		t.Fatalf("rows = %+v, want one row for m2/acme-orders", rig.pending.rows)
	}

	if _, pinned, _ := rig.dir.Lookup(context.Background(), "acme-orders"); pinned {
		t.Fatal("the namespace is still pinned after the teardown")
	}
}

// TestTeardownWithoutSignerWritesNoRows: RFC-0029 §10 step 2. Unsigned rows
// could never clear, so with no ticket key the dead member is skipped and
// unpinned exactly as before — and the answer still says complete.
func TestTeardownWithoutSignerWritesNoRows(t *testing.T) {
	rig := newPDRig(t, false, nil)
	rig.pin(t, "acme-orders")

	resp := opCall(t, rig.ts, http.MethodDelete, "/api/v1/cluster/namespaces/acme-orders", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("teardown: %d, want 200", resp.StatusCode)
	}

	var out struct {
		Members  map[string]string `json:"members"`
		Complete *bool             `json:"complete"`
		Pending  []string          `json:"pending"`
	}
	decode(t, resp, &out)

	if len(rig.pending.rows) != 0 || len(rig.pending.unpinned) != 0 {
		t.Fatalf("rows = %+v unpinned via pending store = %v; want none", rig.pending.rows, rig.pending.unpinned)
	}

	if out.Members["m2"] != "skipped (dead or no control url)" {
		t.Fatalf("m2 outcome = %q, want today's skip string", out.Members["m2"])
	}

	if out.Complete == nil || !*out.Complete || len(out.Pending) != 0 {
		t.Fatalf("complete = %v pending = %v, want true / none", out.Complete, out.Pending)
	}

	if _, pinned, _ := rig.dir.Lookup(context.Background(), "acme-orders"); pinned {
		t.Fatal("the namespace is still pinned")
	}
}

// TestTeardownAllLiveIsComplete: no skipped member, no rows, complete:true
// and no pending field.
func TestTeardownAllLiveIsComplete(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.inst.byGroup["g"][1].Status = cluster.InstanceActive
	rig.inst.byGroup["g"][1].ControlURL = rig.live.URL
	rig.pin(t, "ns")

	body := rawBody(t, opCall(t, rig.ts, http.MethodDelete, "/api/v1/cluster/namespaces/ns", ""))
	if !strings.Contains(body, `"complete":true`) || strings.Contains(body, `"pending"`) {
		t.Fatalf("body %s, want complete:true and no pending", body)
	}

	if len(rig.pending.rows) != 0 {
		t.Fatalf("rows = %+v, want none", rig.pending.rows)
	}
}

// TestTeardownLiveMemberErrorKeepsPinAndWritesNoRow: a live member that
// errors still answers 502 and keeps the pin; no row is written even though
// another member is dead (the retry will see the whole picture again).
func TestTeardownLiveMemberErrorKeepsPinAndWritesNoRow(t *testing.T) {
	rig := newPDRig(t, true, nil)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	t.Cleanup(failing.Close)
	rig.inst.byGroup["g"][0].ControlURL = failing.URL
	rig.pin(t, "ns")

	if resp := opCall(t, rig.ts, http.MethodDelete, "/api/v1/cluster/namespaces/ns", ""); resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("live member error: %d, want 502", resp.StatusCode)
	}

	if _, pinned, _ := rig.dir.Lookup(context.Background(), "ns"); !pinned {
		t.Fatal("the pin was dropped on a live member's error")
	}

	if len(rig.pending.rows) != 0 {
		t.Fatalf("rows = %+v, want none", rig.pending.rows)
	}
}

func settingsOf(t *testing.T, rig *pdRig, group string) cluster.GroupSettings {
	t.Helper()
	resp := opCall(t, rig.ts, http.MethodGet, "/api/v1/cluster/groups/"+group+"/settings", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("settings: %d, want 200", resp.StatusCode)
	}

	var gs cluster.GroupSettings
	decode(t, resp, &gs)
	return gs
}

// TestSettingsServesSignedPendingDeletes: each entry verifies under the
// ticket key with THIS group id and no other (I-10), expires about
// PendingDeleteTTL out, and is signed fresh on every answer.
func TestSettingsServesSignedPendingDeletes(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.pending.rows = []cluster.PendingDeleteRow{{ID: "11111111-1111-1111-1111-111111111111", Instance: "m2", Namespace: "gone"}}

	pub, err := rig.signer.PublicKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	gs := settingsOf(t, rig, "g")
	if len(gs.Deleted) != 1 {
		t.Fatalf("deleted = %+v, want one entry", gs.Deleted)
	}

	e := gs.Deleted[0]
	if e.Namespace != "gone" || e.PendingID != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("entry = %+v", e)
	}

	if !ticket.VerifyPendingDelete(pub, "g", e.Namespace, e.PendingID, e.ExpiresAt, e.Sig) {
		t.Fatal("the entry does not verify under the ticket key with the group id")
	}

	if ticket.VerifyPendingDelete(pub, "other-group", e.Namespace, e.PendingID, e.ExpiresAt, e.Sig) {
		t.Fatal("the entry verifies under a DIFFERENT group id")
	}

	until := time.Until(time.Unix(e.ExpiresAt, 0))
	if until < cluster.PendingDeleteTTL-time.Minute || until > cluster.PendingDeleteTTL+time.Minute {
		t.Fatalf("expires in %v, want about %v", until, cluster.PendingDeleteTTL)
	}
}

// TestSettingsLeavesOutRowForPinnedNamespace: I-8. A row whose namespace
// has a live pin is never served; an unpinned one in the same answer is.
func TestSettingsLeavesOutRowForPinnedNamespace(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.pin(t, "live-ns")
	rig.pending.rows = []cluster.PendingDeleteRow{
		{ID: "11111111-1111-1111-1111-111111111111", Instance: "m2", Namespace: "live-ns"},
		{ID: "22222222-2222-2222-2222-222222222222", Instance: "m2", Namespace: "gone"},
	}

	gs := settingsOf(t, rig, "g")
	if len(gs.Deleted) != 1 || gs.Deleted[0].Namespace != "gone" {
		t.Fatalf("deleted = %+v, want only the unpinned namespace", gs.Deleted)
	}

	events := rawBody(t, opCall(t, rig.ts, http.MethodGet, "/api/v1/cluster/events", ""))
	if !strings.Contains(events, "pending-delete-alarm") {
		t.Fatalf("no alarm event recorded: %s", events)
	}
}

// TestSettingsWithoutSignerServesNoDeletes: no ticket key, nothing to sign
// with, nothing served.
func TestSettingsWithoutSignerServesNoDeletes(t *testing.T) {
	rig := newPDRig(t, false, nil)
	rig.pending.rows = []cluster.PendingDeleteRow{{ID: "11111111-1111-1111-1111-111111111111", Instance: "m2", Namespace: "gone"}}

	if gs := settingsOf(t, rig, "g"); len(gs.Deleted) != 0 {
		t.Fatalf("deleted = %+v, want none", gs.Deleted)
	}
}

func beat(t *testing.T, rig *pdRig, instance, body string) cluster.HeartbeatAck {
	t.Helper()
	resp := opCall(t, rig.ts, http.MethodPost, "/api/v1/cluster/instances/"+instance+"/heartbeat", body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat: %d, want 200", resp.StatusCode)
	}

	var ack cluster.HeartbeatAck
	decode(t, resp, &ack)
	return ack
}

// TestHeartbeatClearsConfirmedDeletesAndCarriesDirectoryClock: I-3 and
// I-10. The ids reach the store, and EVERY ack carries the directory's
// clock, even a beat that confirms nothing.
func TestHeartbeatClearsConfirmedDeletesAndCarriesDirectoryClock(t *testing.T) {
	rig := newPDRig(t, true, nil)

	ack := beat(t, rig, "m2", `{"deletes_applied":["11111111-1111-1111-1111-111111111111"]}`)
	if len(rig.pending.cleared) != 1 || len(rig.pending.cleared[0]) != 1 || rig.pending.cleared[0][0] != "11111111-1111-1111-1111-111111111111" {
		t.Fatalf("cleared = %v, want the confirmed id", rig.pending.cleared)
	}

	if d := time.Since(time.Unix(ack.DirectoryUnix, 0)); d < -5*time.Second || d > 5*time.Second {
		t.Fatalf("ack.DirectoryUnix = %d, not the directory's now", ack.DirectoryUnix)
	}

	if ack := beat(t, rig, "m2", `{}`); ack.DirectoryUnix == 0 {
		t.Fatal("a beat with nothing to confirm carries no directory clock")
	}

	if len(rig.pending.cleared) != 1 {
		t.Fatalf("an empty deletes_applied reached the store: %v", rig.pending.cleared)
	}
}

// TestHeartbeatClearFailureDoesNotFailTheBeat: a clear error is logged and
// the ack still goes out, with the clock.
func TestHeartbeatClearFailureDoesNotFailTheBeat(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.pending.clearErr = errors.New("db down")

	if ack := beat(t, rig, "m2", `{"deletes_applied":["11111111-1111-1111-1111-111111111111"]}`); ack.DirectoryUnix == 0 {
		t.Fatal("the failed clear dropped the directory clock")
	}
}

// TestPromoteRefusedWithUnappliedDeletesIs409: both the early pre-check
// (rows exist) and the store's typed refusal map to 409 with the plain
// sentence naming the member and namespace.
func TestPromoteRefusedWithUnappliedDeletesIs409(t *testing.T) {
	t.Run("pre-check", func(t *testing.T) {
		rig := newPDRig(t, true, nil)
		rig.pending.rows = []cluster.PendingDeleteRow{{ID: "x", Instance: "m3", Namespace: "acme-orders"}}

		resp := opCall(t, rig.ts, http.MethodPost, "/api/v1/cluster/groups/g/promote", `{"instance_id":"m3"}`)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("promote: %d, want 409", resp.StatusCode)
		}

		want := "m3 has 1 unapplied delete (acme-orders); it applies on its next settings pull"
		if body := rawBody(t, resp); !strings.Contains(body, want) {
			t.Fatalf("body %s, want %q", body, want)
		}
	})

	t.Run("store refusal", func(t *testing.T) {
		rig := newPDRig(t, true, nil)
		rig.inst.promoteErr = &cluster.UnappliedDeletesError{Instance: "m3", Namespaces: []string{"a", "b"}}

		resp := opCall(t, rig.ts, http.MethodPost, "/api/v1/cluster/groups/g/promote", `{"instance_id":"m3","drained":true}`)
		if resp.StatusCode != http.StatusConflict {
			t.Fatalf("promote: %d, want 409", resp.StatusCode)
		}

		if body := rawBody(t, resp); !strings.Contains(body, "m3 has 2 unapplied deletes (a, b)") {
			t.Fatalf("body %s", body)
		}
	})

	t.Run("allowed without rows", func(t *testing.T) {
		rig := newPDRig(t, true, nil)
		if resp := opCall(t, rig.ts, http.MethodPost, "/api/v1/cluster/groups/g/promote", `{"instance_id":"m3","drained":true}`); resp.StatusCode != http.StatusOK {
			t.Fatalf("promote: %d, want 200", resp.StatusCode)
		}
	})
}

// deletingDir refuses every new pin and every repin-as-insert, as the
// Postgres store does for a name being deleted (I-6).
type deletingDir struct{ cluster.Directory }

func (deletingDir) Pin(context.Context, string, string) (string, error) {
	return "", &cluster.NamespaceDeletingError{Namespace: "ns", Instances: []string{"m3"}}
}

func (deletingDir) Repin(context.Context, string, string) error {
	return &cluster.NamespaceDeletingError{Namespace: "ns", Instances: []string{"m3"}}
}

// TestPinOfDeletingNameIs409: every API path that creates a pin through
// the router answers 409 "namespace still being deleted (on m3)": the
// resolve route and the namespace create route; and the operator repin.
func TestPinOfDeletingNameIs409(t *testing.T) {
	rig := newPDRig(t, true, deletingDir{inmem.NewDirectory()})

	for _, c := range []struct{ name, method, path, body string }{
		{"resolve", http.MethodPost, "/api/v1/cluster/resolve/ns", ``},
		{"create", http.MethodPost, "/api/v1/cluster/namespaces", `{"namespace":"ns"}`},
		{"repin", http.MethodPost, "/api/v1/cluster/state/ns/repin", `{"node_id":"g","without_data":true}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			resp := opCall(t, rig.ts, c.method, c.path, c.body)
			if resp.StatusCode != http.StatusConflict {
				t.Fatalf("%s: %d, want 409 (%s)", c.name, resp.StatusCode, rawBody(t, resp))
			}

			if body := rawBody(t, resp); !strings.Contains(body, "namespace still being deleted (on m3)") {
				t.Fatalf("%s body %q", c.name, body)
			}
		})
	}
}

// TestReleaseRouteAuth: the release route is the cluster credential or a
// cluster seat holding manage, never anonymous and never a bare cluster
// token's absence; it answers {released, retired}.
func TestReleaseRouteAuth(t *testing.T) {
	rig := newPDRig(t, true, nil)
	path := "/api/v1/cluster/groups/g/members/m3/pending-deletes"

	req, _ := http.NewRequest(http.MethodDelete, rig.ts.URL+path, nil)
	resp, err := rig.ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no credential: %d, want 401", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodDelete, rig.ts.URL+path, nil)
	req.Header.Set("X-Cluster-Token", "wrong")
	if resp, err = rig.ts.Client().Do(req); err != nil {
		t.Fatal(err)
	}

	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d, want 401", resp.StatusCode)
	}

	if len(rig.pending.released) != 0 {
		t.Fatalf("a refused call released rows: %v", rig.pending.released)
	}

	// A _cluster seat holding write but not manage is 403: the route needs
	// manage, not the write-or-manage floor.
	priv := seatClusterService(t, rig.ts, "pd-writer", []string{"write"})
	_, writeTok, _ := exchangeApplication(t, rig.ts, "pd-writer", priv, http.StatusOK)
	if resp := call(t, rig.ts, http.MethodDelete, path, writeTok, ""); resp.StatusCode != http.StatusForbidden {
		t.Fatalf("write-only cluster seat: %d, want 403", resp.StatusCode)
	}

	if len(rig.pending.released) != 0 {
		t.Fatalf("a write-only seat released rows: %v", rig.pending.released)
	}

	resp = opCall(t, rig.ts, http.MethodDelete, path, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("operator: %d, want 200", resp.StatusCode)
	}

	var out struct {
		Released int    `json:"released"`
		Retired  string `json:"retired"`
	}
	decode(t, resp, &out)
	if out.Released != 1 || out.Retired != "m3" || len(rig.pending.released) != 1 || rig.pending.released[0] != "m3" {
		t.Fatalf("answer %+v released %v", out, rig.pending.released)
	}
}

// TestReleaseOfOtherGroupsMemberIs409: the store's typed refusal names the
// group the instance belongs to and the route changes nothing.
func TestReleaseOfOtherGroupsMemberIs409(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.pending.releaseErr = &cluster.InstanceGroupError{Instance: "m3", Group: "g2"}

	resp := opCall(t, rig.ts, http.MethodDelete, "/api/v1/cluster/groups/g/members/m3/pending-deletes", "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("release under the wrong group: %d, want 409", resp.StatusCode)
	}

	if body := rawBody(t, resp); !strings.Contains(body, "m3 belongs to group g2") {
		t.Fatalf("body %q", body)
	}

	if len(rig.pending.released) != 0 {
		t.Fatalf("a refused release released rows: %v", rig.pending.released)
	}
}

// TestRegisterOfRetiredInstanceIsRefused: the store's typed refusal is a 403.
func TestRegisterOfRetiredInstanceIsRefused(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.inst.registerErr = cluster.ErrInstanceRetired

	resp := opCall(t, rig.ts, http.MethodPost, "/api/v1/cluster/instances/register", `{"instance_id":"m3","node_id":"g"}`)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("register retired: %d, want 403", resp.StatusCode)
	}
}

// TestTeardownWritesRowForDepartedMember: a member purged from the roster
// (or deregistered) is invisible to the fan-out, yet owes the delete. With
// every ROSTER member live and deleted, the teardown must still go through
// the store, which knows the departed ones; the answer names the departed
// member as pending and is not complete. The store is told exactly who
// took the delete.
func TestTeardownWritesRowForDepartedMember(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.inst.byGroup["g"] = rig.inst.byGroup["g"][:1] // m1 only, live
	rig.pending.departed = []string{"m9"}
	rig.pin(t, "acme-orders")

	resp := opCall(t, rig.ts, http.MethodDelete, "/api/v1/cluster/namespaces/acme-orders", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("teardown: %d, want 200", resp.StatusCode)
	}

	var out struct {
		Members  map[string]string `json:"members"`
		Complete *bool             `json:"complete"`
		Pending  []string          `json:"pending"`
	}
	decode(t, resp, &out)

	if out.Complete == nil || *out.Complete || len(out.Pending) != 1 || out.Pending[0] != "m9" {
		t.Fatalf("complete = %v pending = %v, want false / [m9]", out.Complete, out.Pending)
	}

	if out.Members["m9"] != "pending: deletes on return" || out.Members["m1"] != "deleted" {
		t.Fatalf("members = %v", out.Members)
	}

	if len(rig.pending.contacted) != 1 || len(rig.pending.contacted[0]) != 1 || rig.pending.contacted[0][0] != "m1" {
		t.Fatalf("contacted = %v, want [[m1]]", rig.pending.contacted)
	}
}

// TestTeardownRacedIs409AndKeepsThePin: the store's ErrDeleteRaced (the
// group changed between the fan-out and the unpin) is a 409 the caller
// retries; the pin stays.
func TestTeardownRacedIs409AndKeepsThePin(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.pending.unpinErr = cluster.ErrDeleteRaced
	rig.pin(t, "ns")

	resp := opCall(t, rig.ts, http.MethodDelete, "/api/v1/cluster/namespaces/ns", "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("raced teardown: %d, want 409", resp.StatusCode)
	}

	if body := rawBody(t, resp); !strings.Contains(body, "retry") {
		t.Fatalf("body %s, want the retry sentence", body)
	}

	if _, pinned, _ := rig.dir.Lookup(context.Background(), "ns"); !pinned {
		t.Fatal("a raced teardown dropped the pin")
	}
}

// TestReleaseOfLiveMemberIs409: §7. The store refuses a live member; the
// route answers 409 with the plain sentence and releases nothing.
func TestReleaseOfLiveMemberIs409(t *testing.T) {
	rig := newPDRig(t, true, nil)
	rig.pending.releaseErr = &cluster.InstanceLiveError{Instance: "m3"}

	resp := opCall(t, rig.ts, http.MethodDelete, "/api/v1/cluster/groups/g/members/m3/pending-deletes", "")
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("release of a live member: %d, want 409", resp.StatusCode)
	}

	if body := rawBody(t, resp); !strings.Contains(body, "m3 is live; it clears its own deletes on its next pull") {
		t.Fatalf("body %s", body)
	}

	if len(rig.pending.released) != 0 {
		t.Fatalf("released = %v, want none", rig.pending.released)
	}
}

// TestPendingDeleteSkewMatchesTheMembers: the quarantine's arithmetic
// (cluster.PendingDeleteQuarantine) is built on the skew the MEMBER uses
// to accept an entry (ticket.DefaultSkew, node/pendingdelete.go). If the
// two ever drift apart, the quarantine no longer covers the member.
func TestPendingDeleteSkewMatchesTheMembers(t *testing.T) {
	if cluster.PendingDeleteSkew != ticket.DefaultSkew {
		t.Fatalf("cluster.PendingDeleteSkew %v != ticket.DefaultSkew %v", cluster.PendingDeleteSkew, ticket.DefaultSkew)
	}

	if cluster.PendingDeleteQuarantine < cluster.PendingDeleteTTL+2*ticket.DefaultSkew {
		t.Fatalf("quarantine %v < TTL %v + 2*skew", cluster.PendingDeleteQuarantine, cluster.PendingDeleteTTL)
	}
}
