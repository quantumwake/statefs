package api_test

// transfer_pg_test.go — RFC-0036 step 3: a namespace transfer through the
// REAL routes, the REAL worker and the REAL Postgres store, with a fake for
// the calls to members (clustertest.TransferMembers). Skipped without
// TEST_PG_DSN.
//
// Groups and instances are made fresh for each test (names carry a run id).
// The worker takes the OLDEST transfer that is not final in the whole
// database (one transfer at a time is the rule, so a claim cannot be scoped
// to a test), so each rig first ends every stale transfer that an earlier
// failed run left behind. Test packages that run at the same time against one
// database must therefore not both create transfers; only this package does.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/cluster/clustertest"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/resources"
)

// xferTicketTTL is long enough for a test to verify a ticket it just minted.
const xferTicketTTL = 5 * time.Second

type xferRig struct {
	t      *testing.T
	store  *postgres.Store
	ts     *httptest.Server
	srv    *api.Server
	fake   *clustertest.TransferMembers
	run    string
	ga, gb string
	gc     string // a third group, for a repin during a transfer
	ns     string
	tenant postgres.Tenant
	mint   *auth.JWT
	worker *api.TransferWorker

	// Hooks for one test: wrap the identity store, or the transfer store the
	// server and the worker use. Set them, then call serve again.
	identity    func(*postgres.Store) api.IdentityStore
	transferStr func(*postgres.Store) api.TransferStore
	instStr     func(*postgres.Store) api.InstanceStore
}

func newXferRig(t *testing.T) *xferRig {
	t.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}

	ctx := context.Background()
	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Fatal("TEST_PG_DSN is set, but the database does not answer") // a skip here let the package pass untested
	}

	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	endStaleTransfers(t, dsn)
	r := &xferRig{t: t, store: store, run: fmt.Sprintf("%d", time.Now().UnixNano()), fake: &clustertest.TransferMembers{Head: 100}}
	r.ga, r.gb, r.gc = "xa-"+r.run, "xb-"+r.run, "xc-"+r.run
	for _, g := range []string{r.ga, r.gb, r.gc} {
		r.group(g)
	}

	r.tenant, err = store.CreateTenant(ctx, "xfer-"+r.run, "xfer", nil)
	if err != nil {
		t.Fatal(err)
	}

	r.ns = "xns-" + r.run
	if _, err := store.Pin(ctx, r.ns, r.ga); err != nil {
		t.Fatal(err)
	}

	if ok, err := store.ClaimNamespace(ctx, r.ns, r.tenant.ID, nil, nil); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}

	r.serve()
	return r
}

// serve (re)builds the server and the worker from the rig's hooks.
func (r *xferRig) serve() {
	if r.ts != nil {
		r.ts.Close()
	}

	r.srv = r.buildServer(r.store)
	r.ts = httptest.NewServer(r.srv.Handler())
	r.t.Cleanup(r.ts.Close)
	r.worker = r.srv.NewTransferWorker()
	r.worker.Backoff = func(int) time.Duration { return 0 }
	r.worker.PollEvery = 5 * time.Millisecond
	r.worker.CompareTimeout = 300 * time.Millisecond
	r.worker.MaxAttempts = 3
}

func (r *xferRig) buildServer(store *postgres.Store) *api.Server {
	r.t.Helper()
	router := cluster.NewRouter(store, store, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, store, store, "op-token", discard())
	srv.Read = clustercredStatic("op-token")
	srv.ConsoleToken = consoleTok
	srv.ChosenIDs = api.ChosenIDsAny
	var insts api.InstanceStore = store
	if r.instStr != nil {
		insts = r.instStr(store)
	}

	srv.WithInstances(insts).WithScopes(store).WithTrash(store)
	r.mint = auth.NewJWT([]byte("xfer-secret"), nil)
	srv.WithAuth(auth.Chain{r.mint}, r.mint, 0)
	srv.WithScopeAuthorizer(api.ClaimsAuthorizer{Srv: srv})
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		r.t.Fatal(err)
	}

	var ident api.IdentityStore = store
	if r.identity != nil {
		ident = r.identity(store)
	}

	var transfers api.TransferStore = store
	if r.transferStr != nil {
		transfers = r.transferStr(store)
	}

	srv.WithIdentity(ident, signer, xferTicketTTL)
	srv.WithTransfers(transfers).WithTransferMembers(r.fake)
	srv.SetTransferTicketMargin(-xferTicketTTL) // no wait for old tickets, unless a test sets one
	return srv
}

// group registers a node group with a leader (<g>-1) and a replica (<g>-2).
func (r *xferRig) group(g string) {
	r.t.Helper()
	ctx := context.Background()
	if err := r.store.Register(ctx, cluster.Node{ID: g, BaseURL: "http://" + g}); err != nil {
		r.t.Fatal(err)
	}

	for i, role := range []cluster.Role{cluster.RolePrimary, cluster.RoleReplica} {
		id := fmt.Sprintf("%s-%d", g, i+1)
		in := cluster.Instance{
			ID: id, NodeID: g, Role: role, BaseURL: "http://" + id, ControlURL: "http://" + id + ".invalid",
			GRPCAddr: id + ".invalid:9000",
		}
		if err := r.store.RegisterInstance(ctx, in); err != nil {
			r.t.Fatal(err)
		}
	}
}

func endStaleTransfers(t *testing.T, dsn string) {
	t.Helper()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}

	defer db.Close()
	if _, err := db.Exec(`UPDATE statefs_cluster_namespace_transfer SET state = 'cancelled', finished_at = now()
	                       WHERE state IN ('checking','copying','comparing','switching')`); err != nil {
		t.Fatal(err)
	}
}

func (r *xferRig) inst(g string, n int) string { return fmt.Sprintf("%s-%d", g, n) }

// report makes an instance tell the directory its head for the namespace, as
// a heartbeat does.
func (r *xferRig) report(id string, head int64) {
	r.t.Helper()
	hb := cluster.Heartbeat{
		Marks: map[string]cluster.Marks{r.ns: {Heard: head, Written: head}},
		Sizes: map[string]cluster.NamespaceSize{r.ns: {Rows: head, TotalBytes: 1000}},
	}
	if _, _, err := r.store.HeartbeatInstance(context.Background(), id, hb); err != nil {
		r.t.Fatal(err)
	}
}

// reportTarget is what the members of the target group do after an import.
func (r *xferRig) reportTarget(head int64) {
	r.report(r.inst(r.gb, 1), head)
	r.report(r.inst(r.gb, 2), head)
}

// importAndReport is an import that works: the target members report the head.
func (r *xferRig) importAndReport(_ cluster.Instance, _, _ string, head int64) (cluster.TransferImported, error) {
	r.reportTarget(head)
	return cluster.TransferImported{Head: head, Done: true}, nil
}

func (r *xferRig) post(path, body string) *http.Response {
	r.t.Helper()
	return moveCall(r.t, r.ts, http.MethodPost, path, consoleTok, "", body)
}

func (r *xferRig) start(target string) cluster.Transfer {
	r.t.Helper()
	resp := r.post("/api/v1/cluster/namespaces/"+r.ns+"/transfers", `{"target_group":"`+target+`","dry_run":false}`)
	wantStatus(r.t, resp, http.StatusAccepted, "start transfer")
	var out struct {
		Transfer cluster.Transfer `json:"transfer"`
	}
	decode(r.t, resp, &out)
	return out.Transfer
}

func (r *xferRig) get(id string) cluster.Transfer {
	r.t.Helper()
	tr, found, err := r.store.TransferByID(context.Background(), id)
	if err != nil || !found {
		r.t.Fatalf("transfer %s: %v %v", id, found, err)
	}

	return tr
}

// drive runs the worker until the transfer is final.
func (r *xferRig) drive(w *api.TransferWorker, id string) cluster.Transfer {
	r.t.Helper()
	for i := 0; i < 600; i++ {
		_, _ = w.RunOnce(context.Background())
		if tr := r.get(id); tr.State.Final() {
			return tr
		}

		time.Sleep(5 * time.Millisecond)
	}

	tr := r.get(id)
	r.t.Fatalf("transfer still %s after 600 rounds (error %q)", tr.State, tr.Error)
	return tr
}

func (r *xferRig) pin() (group string, cordoned bool) {
	r.t.Helper()
	g, ok, err := r.store.Lookup(context.Background(), r.ns)
	if err != nil || !ok {
		r.t.Fatalf("lookup: %v %v", ok, err)
	}

	meta, _, err := r.store.NamespaceMetaOf(context.Background(), r.ns)
	if err != nil {
		r.t.Fatal(err)
	}

	return g, meta.Cordoned
}

// wantUntouched: nothing moved, the cordon is as before, both leaders were
// released, and the leftover is only what the test names.
func (r *xferRig) wantEnded(tr cluster.Transfer, state cluster.TransferState, cordon bool) {
	r.t.Helper()
	if tr.State != state {
		r.t.Fatalf("state = %s (%s), want %s", tr.State, tr.Error, state)
	}

	if g, c := r.pin(); g != r.ga || c != cordon {
		r.t.Fatalf("pin = group %s cordoned %v, want %s %v", g, c, r.ga, cordon)
	}

	if r.fake.Count("release:"+r.inst(r.ga, 1)) == 0 || r.fake.Count("release:"+r.inst(r.gb, 1)) == 0 {
		r.t.Fatalf("both leaders must be released: %v", r.fake.Calls())
	}
}

func (r *xferRig) leftovers() []cluster.Leftover {
	r.t.Helper()
	l, err := r.store.Leftovers(context.Background(), r.ns)
	if err != nil {
		r.t.Fatal(err)
	}

	return l
}

// ---------------------------------------------------------------- happy path

func TestTransferMoveHappyPath(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = r.importAndReport
	tr := r.start(r.gb)
	if tr.State != cluster.TransferChecking || tr.SourceGroup != r.ga || tr.CordonBefore {
		t.Fatalf("created = %+v", tr)
	}

	done := r.drive(r.worker, tr.ID)
	if done.State != cluster.TransferDone || done.Head == nil || *done.Head != 100 || done.FinishedAt == nil {
		t.Fatalf("done = %+v", done)
	}

	if g, c := r.pin(); g != r.gb || c {
		t.Fatalf("pin = group %s cordoned %v, want %s false", g, c, r.gb)
	}

	if l := r.leftovers(); len(l) != 1 || l[0].Group != r.ga || l[0].Reason != cluster.LeftoverMoved || l[0].TransferID != tr.ID {
		t.Fatalf("leftover = %+v", l)
	}

	// The source leader prepared twice (the second is the §5.3 check), the
	// target leader imported from the SOURCE leader's feed address, the
	// source was NOT released (it stays frozen), the target mark was.
	if n := r.fake.Count("prepare:" + r.inst(r.ga, 1) + ":" + r.ns + ":move"); n != 2 {
		t.Fatalf("prepares = %d, want 2: %v", n, r.fake.Calls())
	}

	if r.fake.Count("import:"+r.inst(r.gb, 1)+":"+r.ns+":"+r.inst(r.ga, 1)+".invalid:9000") != 1 {
		t.Fatalf("import call wrong: %v", r.fake.Calls())
	}

	if r.fake.Count("release:"+r.inst(r.ga, 1)) != 0 || r.fake.Count("release:"+r.inst(r.gb, 1)) != 1 {
		t.Fatalf("release calls wrong: %v", r.fake.Calls())
	}

	// The cordon was pushed to the source members first, and to the new
	// group's members after the switch (cordon_before = false).
	if r.fake.Count("cordon:"+r.inst(r.ga, 1)+":"+r.ns+":true") == 0 || r.fake.Count("cordon:"+r.inst(r.gb, 2)+":"+r.ns+":false") == 0 {
		t.Fatalf("cordon pushes wrong: %v", r.fake.Calls())
	}

	// History and get.
	var list struct{ Transfers []cluster.Transfer }
	decode(t, moveCall(t, r.ts, http.MethodGet, "/api/v1/cluster/namespaces/"+r.ns+"/transfers", consoleTok, "", ""), &list)
	if len(list.Transfers) != 1 || list.Transfers[0].ID != tr.ID {
		t.Fatalf("history = %+v", list.Transfers)
	}

	wantStatus(t, moveCall(t, r.ts, http.MethodGet, "/api/v1/cluster/transfers/"+tr.ID, consoleTok, "", ""), http.StatusOK, "get")
	wantStatus(t, moveCall(t, r.ts, http.MethodGet, "/api/v1/cluster/transfers/nope", consoleTok, "", ""), http.StatusNotFound, "get unknown")
}

// A namespace that was cordoned before goes back to cordoned after the move.
func TestTransferKeepsAnOwnersCordon(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = r.importAndReport
	if err := r.store.SetCordon(context.Background(), r.ns, true); err != nil {
		t.Fatal(err)
	}

	tr := r.start(r.gb)
	if !tr.CordonBefore {
		t.Fatal("cordon_before must be true")
	}

	r.drive(r.worker, tr.ID)
	if g, c := r.pin(); g != r.gb || !c {
		t.Fatalf("pin = %s cordoned %v, want %s true", g, c, r.gb)
	}
}

// ------------------------------------------------------------- the console door

func TestTransferRoutesAreConsoleOnly(t *testing.T) {
	r := newXferRig(t)
	body := `{"target_group":"` + r.gb + `","dry_run":false}`
	for _, rt := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/cluster/namespaces/" + r.ns + "/transfers"},
		{http.MethodGet, "/api/v1/cluster/namespaces/" + r.ns + "/transfers"},
		{http.MethodGet, "/api/v1/cluster/transfers/x"},
		{http.MethodPost, "/api/v1/cluster/transfers/x/cancel"},
	} {
		resp := moveCallCluster(t, r.ts, rt.method, rt.path, "", "op-token", "", body)
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("%s %s with the cluster token: %d, want 403", rt.method, rt.path, resp.StatusCode)
		}
	}

	if _, found, _ := r.store.ActiveTransferOf(context.Background(), r.ns); found {
		t.Fatal("a refused call created a transfer")
	}
}

// ------------------------------------------------------- the checks (§5.4)

func (r *xferRig) checkCodes(target string) (codes []string, status int) {
	r.t.Helper()
	resp := r.post("/api/v1/cluster/namespaces/"+r.ns+"/transfers", `{"target_group":"`+target+`","dry_run":false}`)
	var out struct {
		Check struct {
			Refusals []struct{ Code string }
		}
	}
	decode(r.t, resp, &out)
	for _, x := range out.Check.Refusals {
		codes = append(codes, x.Code)
	}

	return codes, resp.StatusCode
}

func wantCode(t *testing.T, codes []string, status int, want string) {
	t.Helper()
	if status != http.StatusConflict || len(codes) != 1 || codes[0] != want {
		t.Fatalf("answer %d %v, want 409 [%s]", status, codes, want)
	}
}

func TestTransferChecksRefuse(t *testing.T) {
	ctx := context.Background()
	t.Run("dry run is the default and starts nothing", func(t *testing.T) {
		r := newXferRig(t)
		resp := r.post("/api/v1/cluster/namespaces/"+r.ns+"/transfers", `{"target_group":"`+r.gb+`"}`)
		wantStatus(t, resp, http.StatusOK, "dry run")
		var out struct {
			DryRun bool `json:"dry_run"`
			Check  struct {
				OK        bool
				SizeBytes int64 `json:"size_bytes"`
			}
		}
		decode(t, resp, &out)
		if !out.DryRun || !out.Check.OK {
			t.Fatalf("dry run = %+v", out)
		}

		if _, found, _ := r.store.ActiveTransferOf(ctx, r.ns); found {
			t.Fatal("a dry run created a transfer")
		}
	})

	t.Run("same group", func(t *testing.T) {
		r := newXferRig(t)
		codes, st := r.checkCodes(r.ga)
		wantCode(t, codes, st, "same_group")
	})

	t.Run("unknown target", func(t *testing.T) {
		r := newXferRig(t)
		codes, st := r.checkCodes("nope-" + r.run)
		wantCode(t, codes, st, "target_unknown")
	})

	t.Run("cordoned target", func(t *testing.T) {
		r := newXferRig(t)
		if err := r.store.SetStatus(ctx, r.gb, cluster.NodeDraining); err != nil {
			t.Fatal(err)
		}

		codes, st := r.checkCodes(r.gb)
		wantCode(t, codes, st, "target_cordoned")
	})

	t.Run("target without a leader", func(t *testing.T) {
		r := newXferRig(t)
		// A group that has a replica and no leader.
		leaderless := "xd-" + r.run
		if err := r.store.Register(ctx, cluster.Node{ID: leaderless, BaseURL: "http://" + leaderless}); err != nil {
			t.Fatal(err)
		}

		in := cluster.Instance{ID: leaderless + "-1", NodeID: leaderless, Role: cluster.RoleReplica, BaseURL: "http://x", ControlURL: "http://x.invalid"}
		if err := r.store.RegisterInstance(ctx, in); err != nil {
			t.Fatal(err)
		}

		codes, st := r.checkCodes(leaderless)
		wantCode(t, codes, st, "target_no_leader")
	})

	t.Run("target short of disk", func(t *testing.T) {
		r := newXferRig(t)
		r.report(r.inst(r.ga, 1), 100) // the source reports 1000 bytes
		hb := cluster.Heartbeat{Resources: &resources.Resources{DiskTotalBytes: 1 << 30, DiskFreeBytes: 1100}}
		if _, _, err := r.store.HeartbeatInstance(ctx, r.inst(r.gb, 2), hb); err != nil {
			t.Fatal(err)
		}

		codes, st := r.checkCodes(r.gb) // needs 1200, has 1100
		wantCode(t, codes, st, "target_no_space")
	})

	t.Run("an old copy in the target group", func(t *testing.T) {
		r := newXferRig(t)
		if err := r.store.RecordLeftover(ctx, r.ns, r.gb, "11111111-1111-1111-1111-111111111111", cluster.LeftoverMoved); err != nil {
			t.Fatal(err)
		}

		codes, st := r.checkCodes(r.gb)
		wantCode(t, codes, st, "target_has_old_copy")
	})

	t.Run("a namespace in the trash", func(t *testing.T) {
		r := newXferRig(t)
		if _, err := r.store.TrashNamespace(ctx, r.ns, nil); err != nil {
			t.Fatal(err)
		}

		codes, st := r.checkCodes(r.gb)
		wantCode(t, codes, st, "namespace_deleted")
	})

	t.Run("a second transfer", func(t *testing.T) {
		r := newXferRig(t)
		first := r.start(r.gb)
		codes, st := r.checkCodes(r.gc)
		wantCode(t, codes, st, "transfer_running")
		if got := r.get(first.ID); got.State != cluster.TransferChecking {
			t.Fatalf("the first transfer changed: %+v", got)
		}
	})

	t.Run("an unknown namespace", func(t *testing.T) {
		r := newXferRig(t)
		resp := r.post("/api/v1/cluster/namespaces/nope-"+r.run+"/transfers", `{"target_group":"`+r.gb+`"}`)
		wantStatus(t, resp, http.StatusNotFound, "unknown namespace")
	})

	t.Run("a directory that mints no tickets", func(t *testing.T) {
		r := newXferRig(t)
		router := cluster.NewRouter(r.store, r.store, cluster.NewConsistentHash(0), discard())
		srv := api.New(router, r.store, r.store, "op-token", discard())
		srv.ConsoleToken = consoleTok
		srv.WithInstances(r.store).WithScopes(r.store).WithTrash(r.store).WithTransfers(r.store).WithTransferMembers(r.fake)
		ts := httptest.NewServer(srv.Handler())
		defer ts.Close()
		resp := moveCall(t, ts, http.MethodPost, "/api/v1/cluster/namespaces/"+r.ns+"/transfers", consoleTok, "", `{"target_group":"`+r.gb+`","dry_run":false}`)
		var out struct {
			Check struct{ Refusals []struct{ Code string } }
		}
		decode(t, resp, &out)
		if resp.StatusCode != http.StatusConflict || len(out.Check.Refusals) != 1 || out.Check.Refusals[0].Code != "tickets_off" {
			t.Fatalf("answer %d %+v, want 409 tickets_off", resp.StatusCode, out)
		}
	})
}

// --------------------------------------------- failure and cancel: nothing changes

func TestTransferFailuresReleaseAndRestoreTheCordon(t *testing.T) {
	statusErr := func(code int, msg string) error { return &cluster.MemberStatusError{Status: code, Message: msg} }
	cases := []struct {
		name  string
		setup func(r *xferRig)
		want  string // in the error text
	}{
		{"prepare answers 409 (not cordoned here)", func(r *xferRig) {
			r.fake.PrepareFn = func(cluster.Instance, string, string) (cluster.TransferPrepared, error) {
				return cluster.TransferPrepared{}, statusErr(409, "a move needs the namespace cordoned on this member first")
			}
		}, "prepare on"},
		{"prepare keeps failing with 502", func(r *xferRig) {
			r.fake.PrepareFn = func(cluster.Instance, string, string) (cluster.TransferPrepared, error) {
				return cluster.TransferPrepared{}, statusErr(502, "bad gateway")
			}
		}, "gave up after 3 tries"},
		{"import answers 409 (other data)", func(r *xferRig) {
			r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
				return cluster.TransferImported{}, statusErr(409, "target holds other data")
			}
		}, "import on"},
		{"import keeps timing out", func(r *xferRig) {
			r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
				return cluster.TransferImported{}, context.DeadlineExceeded
			}
		}, "gave up after 3 tries"},
		{"the members never report the head", func(r *xferRig) {
			// import works but no member reports: the compare times out
		}, "did not report the head"},
		{"a member holds more rows than the head", func(r *xferRig) {
			r.fake.ImportFn = func(_ cluster.Instance, _, _ string, head int64) (cluster.TransferImported, error) {
				r.reportTarget(head + 5)
				return cluster.TransferImported{Head: head, Done: true}, nil
			}
		}, "more rows"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newXferRig(t)
			c.setup(r)
			tr := r.start(r.gb)
			done := r.drive(r.worker, tr.ID)
			r.wantEnded(done, cluster.TransferFailed, false)
			if !strings.Contains(done.Error, c.want) {
				t.Fatalf("error = %q, want it to contain %q", done.Error, c.want)
			}

			if !strings.Contains(done.Error, "released") {
				t.Fatalf("the release must be recorded in the error: %q", done.Error)
			}
		})
	}
}

// A failure after an import started leaves files in the target group: they
// are a recorded leftover (§4.2); a failure before it does not.
func TestTransferFailedCopyIsALeftover(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = func(cluster.Instance, string, string, int64) (cluster.TransferImported, error) {
		return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 409, Message: "boom"}
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if l := r.leftovers(); done.State != cluster.TransferFailed || len(l) != 1 || l[0].Group != r.gb || l[0].Reason != cluster.LeftoverFailedCopy {
		t.Fatalf("state %s leftover %+v", done.State, l)
	}

	r2 := newXferRig(t)
	r2.fake.PrepareFn = func(cluster.Instance, string, string) (cluster.TransferPrepared, error) {
		return cluster.TransferPrepared{}, &cluster.MemberStatusError{Status: 409, Message: "boom"}
	}

	r2.drive(r2.worker, r2.start(r2.gb).ID)
	if l := r2.leftovers(); len(l) != 0 {
		t.Fatalf("a failure before any import left %+v", l)
	}
}

func TestTransferCancelMidCopy(t *testing.T) {
	r := newXferRig(t)
	tr := r.start(r.gb)
	var calls atomic.Int32
	r.fake.ImportFn = func(_ cluster.Instance, _, _ string, head int64) (cluster.TransferImported, error) {
		if calls.Add(1) == 1 { // the operator cancels while the copy runs
			if _, err := r.store.RequestTransferCancel(context.Background(), tr.ID); err != nil {
				t.Error(err)
			}
		}

		return cluster.TransferImported{Head: 10, Done: false}, nil
	}

	done := r.drive(r.worker, tr.ID)
	r.wantEnded(done, cluster.TransferCancelled, false)
	if !strings.Contains(done.Error, "cancelled by the operator") {
		t.Fatalf("error = %q", done.Error)
	}

	if calls.Load() != 1 {
		t.Fatalf("the copy went on after the cancel: %d imports", calls.Load())
	}

	// The namespace can be transferred again to another group.
	if _, found, _ := r.store.ActiveTransferOf(context.Background(), r.ns); found {
		t.Fatal("the cancelled transfer is still active")
	}
}

func TestTransferCancelRoute(t *testing.T) {
	r := newXferRig(t)
	tr := r.start(r.gb)
	resp := r.post("/api/v1/cluster/transfers/"+tr.ID+"/cancel", "")
	wantStatus(t, resp, http.StatusAccepted, "cancel")
	done := r.drive(r.worker, tr.ID)
	if done.State != cluster.TransferCancelled {
		t.Fatalf("state = %s", done.State)
	}

	wantStatus(t, r.post("/api/v1/cluster/transfers/nope/cancel", ""), http.StatusNotFound, "cancel unknown")

	// Not once it switches: the switch's own prepare asks for a cancel.
	r2 := newXferRig(t)
	tr2 := r2.start(r2.gb)
	r2.fake.ImportFn = r2.importAndReport
	var prepares, late atomic.Int32
	r2.fake.PrepareFn = func(cluster.Instance, string, string) (cluster.TransferPrepared, error) {
		if prepares.Add(1) == 2 {
			late.Store(int32(r2.post("/api/v1/cluster/transfers/"+tr2.ID+"/cancel", "").StatusCode))
		}

		return cluster.TransferPrepared{Head: 100, Watermark: 100}, nil
	}

	if done := r2.drive(r2.worker, tr2.ID); done.State != cluster.TransferDone || late.Load() != http.StatusConflict {
		t.Fatalf("state %s, cancel while switching answered %d, want done and 409", done.State, late.Load())
	}
}

// ---------------------------------------------------------- the switch (§5.3)

// The switch refuses, and nothing changes, when the namespace changed
// between the last prepare and the transaction.
func TestTransferSwitchRefusesAChangedNamespace(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		mutate func(r *xferRig)
		want   string
		pin    func(r *xferRig) string // the group the pin must be in after
		cordon bool                    // what the pin must say after
	}{
		{"repinned to another group", func(r *xferRig) {
			if err := r.store.Repin(ctx, r.ns, r.gc); err != nil {
				r.t.Fatal(err)
			}
		}, "in group", func(r *xferRig) string { return r.gc }, false},
		{"uncordoned", func(r *xferRig) {
			if err := r.store.SetCordon(ctx, r.ns, false); err != nil {
				r.t.Fatal(err)
			}
		}, "cordon was lifted", func(r *xferRig) string { return r.ga }, false},
		{"deleted", func(r *xferRig) {
			if _, err := r.store.TrashNamespace(ctx, r.ns, nil); err != nil {
				r.t.Fatal(err)
			}
		}, "in the trash", func(r *xferRig) string { return r.ga }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newXferRig(t)
			r.fake.ImportFn = r.importAndReport
			var prepares atomic.Int32
			r.fake.PrepareFn = func(cluster.Instance, string, string) (cluster.TransferPrepared, error) {
				if prepares.Add(1) == 2 { // the switch's own prepare
					c.mutate(r)
				}

				return cluster.TransferPrepared{Head: 100, Watermark: 100}, nil
			}

			done := r.drive(r.worker, r.start(r.gb).ID)
			if done.State != cluster.TransferFailed || !strings.Contains(done.Error, c.want) {
				t.Fatalf("state %s error %q, want failed with %q", done.State, done.Error, c.want)
			}

			g, cordoned := r.pin()
			if g != c.pin(r) || cordoned != c.cordon {
				t.Fatalf("pin = %s cordoned %v, want %s %v", g, cordoned, c.pin(r), c.cordon)
			}

			for _, l := range r.leftovers() {
				if l.Reason == cluster.LeftoverMoved {
					t.Fatalf("a refused switch wrote a moved leftover: %+v", l)
				}
			}
		})
	}
}

// §5.3: the second prepare must answer the head of the first.
func TestTransferSwitchRequiresTheSameHead(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = r.importAndReport
	var prepares atomic.Int32
	r.fake.PrepareFn = func(cluster.Instance, string, string) (cluster.TransferPrepared, error) {
		head := int64(100)
		if prepares.Add(1) == 2 {
			head = 101
		}

		return cluster.TransferPrepared{Head: head, Watermark: head}, nil
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	r.wantEnded(done, cluster.TransferFailed, false)
	if !strings.Contains(done.Error, "head changed from 100 to 101") {
		t.Fatalf("error = %q", done.Error)
	}
}

// §4.1: the switch waits for the last write ticket that was minted before the
// transfer began.
func TestTransferSwitchWaitsForOldTickets(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = r.importAndReport
	r.srv.SetTransferTicketMargin(400*time.Millisecond - xferTicketTTL)
	start := time.Now()
	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferDone {
		t.Fatalf("state = %s (%s)", done.State, done.Error)
	}

	if took := time.Since(start); took < 400*time.Millisecond {
		t.Fatalf("switched after %s, before the last old ticket ended", took)
	}
}

// ----------------------------------------------------- restart and leaders

// A directory that stops in the middle of a copy: its lease runs out, a NEW
// worker on the same database continues from the row, and does not prepare
// again.
func TestTransferResumesAfterADirectoryRestart(t *testing.T) {
	r := newXferRig(t)
	tr := r.start(r.gb)
	block := make(chan struct{})
	r.fake.BlockImport = block
	a := r.srv.NewTransferWorker()
	a.Lease = time.Hour // the test ends it below, so no step depends on speed
	a.PollEvery = 5 * time.Millisecond
	ctx, stop := context.WithCancel(context.Background())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = a.RunOnce(ctx)
	}()

	waitFor(t, func() bool { return r.fake.Count("import:") == 1 })
	stop() // the directory dies; nothing releases its lease
	<-finished
	if got := r.get(tr.ID); got.State != cluster.TransferCopying || got.Head == nil || !got.ImportStarted {
		t.Fatalf("row after the stop = %+v", got)
	}

	// The lease is still held: another worker takes nothing yet.
	b := r.srv.NewTransferWorker()
	b.Backoff, b.PollEvery, b.CompareTimeout, b.Lease = r.worker.Backoff, r.worker.PollEvery, r.worker.CompareTimeout, 5*time.Second
	if claimed, _ := b.RunOnce(context.Background()); claimed {
		t.Fatal("a second worker took a transfer whose lease runs")
	}

	r.fake.BlockImport = nil
	r.fake.ImportFn = r.importAndReport
	r.sqlExec(`UPDATE statefs_cluster_namespace_transfer SET lease_until = now() - interval '1 second' WHERE id = $1`, tr.ID) // the lease ends
	done := r.drive(b, tr.ID)
	if done.State != cluster.TransferDone {
		t.Fatalf("state = %s (%s)", done.State, done.Error)
	}

	// Prepare ran once before the stop and once for the switch: the new
	// worker did not start over.
	if n := r.fake.Count("prepare:"); n != 2 {
		t.Fatalf("prepares = %d, want 2: %v", n, r.fake.Calls())
	}

	if n := r.fake.Count("import:"); n != 2 {
		t.Fatalf("imports = %d, want 2 (one cut, one resumed)", n)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); time.Now().Before(end); {
		if ok() {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatal("condition not reached")
}

// A new target leader during the copy: import runs again on it.
func TestTransferTargetLeaderChangeImportsAgain(t *testing.T) {
	r := newXferRig(t)
	var calls atomic.Int32
	r.fake.ImportFn = func(m cluster.Instance, ns, src string, head int64) (cluster.TransferImported, error) {
		if calls.Add(1) == 1 {
			if _, err := r.store.Promote(context.Background(), r.gb, r.inst(r.gb, 2), "test"); err != nil {
				t.Errorf("promote: %v", err)
			}

			return cluster.TransferImported{}, &cluster.MemberStatusError{Status: 502, Message: "the leader went away"}
		}

		return r.importAndReport(m, ns, src, head)
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferDone {
		t.Fatalf("state = %s (%s)", done.State, done.Error)
	}

	if r.fake.Count("import:"+r.inst(r.gb, 1)) != 1 || r.fake.Count("import:"+r.inst(r.gb, 2)) != 1 || done.TargetLeader != r.inst(r.gb, 2) {
		t.Fatalf("imports wrong (leader %s): %v", done.TargetLeader, r.fake.Calls())
	}
}

// A new source leader after the first prepare: prepare runs again on it, and
// it must answer the same head.
func TestTransferSourceLeaderChangePreparesAgain(t *testing.T) {
	r := newXferRig(t)
	r.fake.ImportFn = r.importAndReport
	var prepares atomic.Int32
	r.fake.PrepareFn = func(cluster.Instance, string, string) (cluster.TransferPrepared, error) {
		if prepares.Add(1) == 1 {
			if _, err := r.store.Promote(context.Background(), r.ga, r.inst(r.ga, 2), "test"); err != nil {
				t.Errorf("promote: %v", err)
			}
		}

		return cluster.TransferPrepared{Head: 100, Watermark: 100}, nil
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferDone {
		t.Fatalf("state = %s (%s)", done.State, done.Error)
	}

	if r.fake.Count("prepare:"+r.inst(r.ga, 1)) != 1 || r.fake.Count("prepare:"+r.inst(r.ga, 2)) < 1 {
		t.Fatalf("prepare calls wrong: %v", r.fake.Calls())
	}

	if r.fake.Count("import:"+r.inst(r.gb, 1)+":"+r.ns+":"+r.inst(r.ga, 2)+".invalid:9000") != 1 {
		t.Fatalf("import must pull from the NEW source leader: %v", r.fake.Calls())
	}

	// The prepare on the new leader comes BEFORE the import (not only as the
	// switch's own check).
	calls := r.fake.Calls()
	firstOnNew, firstImport := -1, -1
	for i, c := range calls {
		if firstOnNew < 0 && strings.HasPrefix(c, "prepare:"+r.inst(r.ga, 2)) {
			firstOnNew = i
		}

		if firstImport < 0 && strings.HasPrefix(c, "import:") {
			firstImport = i
		}
	}

	if firstOnNew < 0 || firstOnNew > firstImport {
		t.Fatalf("prepare on the new source leader must come before the import: %v", calls)
	}
}

// ------------------------------------------------- refusals while it runs (§4.3)

func TestTransferRefusesChangesWhileItRuns(t *testing.T) {
	r := newXferRig(t)
	tr := r.start(r.gb)
	opDo := func(method, path, body string) *http.Response {
		return opCall(t, r.ts, method, path, body)
	}
	refused := func(what string, resp *http.Response) {
		t.Helper()
		var out struct {
			Code       string `json:"code"`
			TransferID string `json:"transfer_id"`
		}
		decode(t, resp, &out)
		if resp.StatusCode != http.StatusConflict || out.Code != "transfer_running" || out.TransferID != tr.ID {
			t.Fatalf("%s: %d %+v, want 409 transfer_running naming %s", what, resp.StatusCode, out, tr.ID)
		}
	}

	refused("cordon", opDo(http.MethodPost, "/api/v1/cluster/namespaces/"+r.ns+"/cordon", ``))
	refused("uncordon", opDo(http.MethodPost, "/api/v1/cluster/namespaces/"+r.ns+"/uncordon", ``))
	refused("delete", opDo(http.MethodDelete, "/api/v1/cluster/namespaces/"+r.ns, ``))
	refused("repin", opDo(http.MethodPost, "/api/v1/cluster/state/"+r.ns+"/repin", `{"node_id":"`+r.gc+`","without_data":true}`))

	// Restore: it cannot be in the trash by a route (delete is refused), so
	// force the state through the store.
	if _, err := r.store.TrashNamespace(context.Background(), r.ns, nil); err != nil {
		t.Fatal(err)
	}

	refused("restore", opDo(http.MethodPost, "/api/v1/cluster/namespaces/"+r.ns+"/restore", ``))
	if _, err := r.store.RestoreNamespace(context.Background(), r.ns); err != nil {
		t.Fatal(err)
	}

	// A change of organization: a dry run names the refusal.
	other, err := r.store.CreateTenant(context.Background(), "xfer-o-"+r.run, "other", nil)
	if err != nil {
		t.Fatal(err)
	}

	resp := r.post("/api/v1/cluster/namespaces/move", `{"from_tenant":"`+r.tenant.Slug+`","to_tenant":"`+other.Slug+`","namespaces":["`+r.ns+`"],"dry_run":true}`)
	var plan postgres.NamespaceMovePlan
	decode(t, resp, &plan)
	if len(plan.Namespaces) != 1 || plan.Namespaces[0].Refusal != postgres.MoveRefusalTransferRunning {
		t.Fatalf("org move plan = %+v, want transfer_running", plan.Namespaces)
	}

	// And nothing changed.
	if g, c := r.pin(); g != r.ga || c {
		t.Fatalf("pin = %s cordoned %v", g, c)
	}

	// After the transfer ends the same calls work again.
	r.post("/api/v1/cluster/transfers/"+tr.ID+"/cancel", "")
	r.drive(r.worker, tr.ID)
	wantStatus(t, opDo(http.MethodPost, "/api/v1/cluster/namespaces/"+r.ns+"/cordon", ``), http.StatusOK, "cordon after the transfer")
}

func TestRepinNeedsWithoutData(t *testing.T) {
	r := newXferRig(t)
	for _, body := range []string{`{"node_id":"` + r.gc + `"}`, `{"node_id":"` + r.gc + `","without_data":false}`} {
		resp := opCall(t, r.ts, http.MethodPost, "/api/v1/cluster/state/"+r.ns+"/repin", body)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("repin %s: %d, want 400", body, resp.StatusCode)
		}
	}

	if g, _ := r.pin(); g != r.ga {
		t.Fatalf("a refused repin moved the namespace to %s", g)
	}

	wantStatus(t, opCall(t, r.ts, http.MethodPost, "/api/v1/cluster/state/"+r.ns+"/repin",
		`{"node_id":"`+r.gc+`","without_data":true}`), http.StatusOK, "repin with without_data")
}

// -------------------------------------------------------------------- tickets

func TestTransferNoWriteTicketWhileItRuns(t *testing.T) {
	r := newXferRig(t)
	ctx := context.Background()
	ident, err := r.store.CreateIdentity(ctx, "xfer-alice-"+r.run, "person", nil)
	if err != nil {
		t.Fatal(err)
	}

	m, err := r.store.AddMembership(ctx, ident.ID, r.tenant.ID, true, nil)
	if err != nil {
		t.Fatal(err)
	}

	id := auth.Identity{
		Username: ident.Username, IdentityID: ident.ID, Kind: "person", TenantSlug: r.tenant.Slug, TenantID: r.tenant.ID,
		MembershipID: m.ID, IsAdmin: true, Caps: []string{auth.CapRead, auth.CapWrite},
	}
	tok, err := r.mint.Mint(id.Claims(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	if p, _ := mintKinds(t, r.ts, tok, r.ns, "write"); p.Group != r.ga {
		t.Fatalf("group before = %q, want %q", p.Group, r.ga)
	}

	r.fake.ImportFn = r.importAndReport
	tr := r.start(r.gb)
	resp := call(t, r.ts, http.MethodGet, "/auth/ticket?ns="+r.ns+"&verbs=write", tok, "")
	var refusal struct{ Code string }
	decode(t, resp, &refusal)
	if resp.StatusCode != http.StatusLocked || refusal.Code != "namespace_moving" {
		t.Fatalf("write ticket during the transfer: %d %+v, want 423 namespace_moving", resp.StatusCode, refusal)
	}

	wantStatus(t, call(t, r.ts, http.MethodGet, "/auth/ticket?ns="+r.ns+"&verbs=read,write", tok, ""), http.StatusLocked, "read+write ticket")
	if p, _ := mintKinds(t, r.ts, tok, r.ns, "read"); p.Group != r.ga {
		t.Fatalf("a read ticket during the transfer names %q, want the old group", p.Group)
	}

	if done := r.drive(r.worker, tr.ID); done.State != cluster.TransferDone {
		t.Fatalf("state = %s (%s)", done.State, done.Error)
	}

	// After the switch the ticket names the NEW group: the old group's
	// members refuse it by the step 1 check (see below).
	if p, _ := mintKinds(t, r.ts, tok, r.ns, "write"); p.Group != r.gb {
		t.Fatalf("group after = %q, want %q", p.Group, r.gb)
	}
}

// A new target leader AFTER the import was done: the compare finds that the
// leader is not the one that imported, and the copy runs again on it.
func TestTransferTargetLeaderChangeAfterImportCopiesAgain(t *testing.T) {
	r := newXferRig(t)
	var calls atomic.Int32
	r.fake.ImportFn = func(m cluster.Instance, ns, src string, head int64) (cluster.TransferImported, error) {
		ans, err := r.importAndReport(m, ns, src, head)
		if calls.Add(1) == 1 {
			if _, perr := r.store.Promote(context.Background(), r.gb, r.inst(r.gb, 2), "test"); perr != nil {
				t.Errorf("promote: %v", perr)
			}
		}

		return ans, err
	}

	done := r.drive(r.worker, r.start(r.gb).ID)
	if done.State != cluster.TransferDone || done.TargetLeader != r.inst(r.gb, 2) {
		t.Fatalf("state %s leader %s (%s)", done.State, done.TargetLeader, done.Error)
	}

	if r.fake.Count("import:"+r.inst(r.gb, 2)) != 1 {
		t.Fatalf("the new target leader must import: %v", r.fake.Calls())
	}
}

// At most one transfer of a namespace is not final: the store enforces it.
func TestTransferCreateIsExclusive(t *testing.T) {
	r := newXferRig(t)
	in := cluster.TransferNew{Namespace: r.ns, TargetGroup: r.gb, TicketsWait: 0}
	first, err := r.store.CreateTransfer(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}

	_, err = r.store.CreateTransfer(context.Background(), in)
	var running *cluster.TransferRunningError
	if !errors.Is(err, cluster.ErrTransferRunning) || !errors.As(err, &running) || running.Transfer.ID != first.ID {
		t.Fatalf("second create = %v, want ErrTransferRunning naming %s", err, first.ID)
	}
}
