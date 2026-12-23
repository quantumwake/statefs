package api_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/postgres"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
)

// TestLastAdministratorRoute is the HTTP answer of the member route.
//
// The operator's DELETE, the operator's PATCH, and the operator's DELETE
// of an identity-provider seat each get 409 last_admin, including in a
// tenant an application created. The application that created the tenant
// does not: its DELETE of the last administrator is 200, including an
// identity-provider seat, and it can then seat another administrator.
// A tenant administrator's DELETE gets 200
// when that administrator remains, and 409 last_admin when the seat that
// would remain has sponsor_signin and could not sign in.
func TestLastAdministratorRoute(t *testing.T) {
	r := newLastAdminRig(t)

	t.Run("operator delete", func(t *testing.T) {
		tn, admin := r.soleAdmin("opdel")
		resp := opCall(t, r.ts, http.MethodDelete, r.memberPath(tn, admin), "")
		r.wantLastAdmin(resp, "the operator's DELETE")
		r.stillAdmin(tn, admin)
	})

	t.Run("operator patch", func(t *testing.T) {
		tn, admin := r.soleAdmin("oppatch")
		resp := opCall(t, r.ts, http.MethodPatch, r.memberPath(tn, admin), `{"is_admin":false}`)
		r.wantLastAdmin(resp, "the operator's PATCH")
		r.stillAdmin(tn, admin)
	})

	t.Run("operator disable", func(t *testing.T) {
		tn, admin := r.soleAdmin("opidp")
		if _, err := r.store.AddAuthenticator(context.Background(), admin.identityID, auth.KindJWTClaims, "",
			"idp-"+admin.username, "", "idp", nil, &tn.ID, nil, nil); err != nil {
			t.Fatal(err)
		}

		resp := opCall(t, r.ts, http.MethodDelete, r.memberPath(tn, admin), "")
		r.wantLastAdmin(resp, "the operator's DELETE of an identity-provider seat")
		r.stillAdmin(tn, admin)
	})

	t.Run("application delete", func(t *testing.T) {
		tn, admin, tok := r.applicationTenant("appdel")
		resp := call(t, r.ts, http.MethodDelete, r.memberPath(tn, admin), tok, "")
		var gone map[string]any
		decode(t, resp, &gone)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("an application's DELETE of the last administrator: %d %v, want 200", resp.StatusCode, gone)
		}

		if _, ok, err := r.store.MembershipOf(context.Background(), admin.identityID, tn.ID); err != nil || ok {
			t.Fatalf("the removed administrator: ok %v err %v, want gone", ok, err)
		}

		next := "reseat-" + r.run
		resp = call(t, r.ts, http.MethodPost, "/api/v1/tenant/members?tenant="+tn.Slug, tok,
			fmt.Sprintf(`{"username":%q,"is_admin":true}`, next))
		var seated struct {
			Member struct {
				IsAdmin bool `json:"is_admin"`
			} `json:"member"`
		}
		decode(t, resp, &seated)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !seated.Member.IsAdmin {
			t.Fatalf("the application seats another administrator: %d %+v, want 200 and an administrator", resp.StatusCode, seated)
		}
	})

	t.Run("application disable", func(t *testing.T) {
		tn, admin, tok := r.applicationTenant("appidp")
		if _, err := r.store.AddAuthenticator(context.Background(), admin.identityID, auth.KindJWTClaims, "",
			"idp-"+admin.username, "", "idp", nil, &tn.ID, nil, nil); err != nil {
			t.Fatal(err)
		}

		resp := call(t, r.ts, http.MethodDelete, r.memberPath(tn, admin), tok, "")
		var gone map[string]any
		decode(t, resp, &gone)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || gone["disabled"] != true {
			t.Fatalf("an application's disable of the last administrator: %d %v, want 200 disabled", resp.StatusCode, gone)
		}

		m, ok, err := r.store.MembershipOf(context.Background(), admin.identityID, tn.ID)
		if err != nil || !ok || m.RetiredAt == nil {
			t.Fatalf("the disabled administrator: %+v ok %v err %v, want retired", m, ok, err)
		}

		next := "reseat-idp-" + r.run
		resp = call(t, r.ts, http.MethodPost, "/api/v1/tenant/members?tenant="+tn.Slug, tok,
			fmt.Sprintf(`{"username":%q,"is_admin":true}`, next))
		var seated struct {
			Member struct {
				IsAdmin bool `json:"is_admin"`
			} `json:"member"`
		}
		decode(t, resp, &seated)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !seated.Member.IsAdmin {
			t.Fatalf("the application seats another administrator: %d %+v, want 200 and an administrator", resp.StatusCode, seated)
		}
	})

	t.Run("operator disable in a tenant an application created", func(t *testing.T) {
		tn, admin, _ := r.applicationTenant("opappidp")
		if _, err := r.store.AddAuthenticator(context.Background(), admin.identityID, auth.KindJWTClaims, "",
			"idp-"+admin.username, "", "idp", nil, &tn.ID, nil, nil); err != nil {
			t.Fatal(err)
		}

		resp := opCall(t, r.ts, http.MethodDelete, r.memberPath(tn, admin), "")
		r.wantLastAdmin(resp, "the operator's disable in a tenant an application created")
		r.stillAdmin(tn, admin)
	})

	t.Run("operator delete in a tenant an application created", func(t *testing.T) {
		tn, admin, _ := r.applicationTenant("opapp")
		resp := opCall(t, r.ts, http.MethodDelete, r.memberPath(tn, admin), "")
		r.wantLastAdmin(resp, "the operator in a tenant an application created")
		r.stillAdmin(tn, admin)
	})

	t.Run("tenant administrator who remains", func(t *testing.T) {
		tn, target := r.soleAdmin("tadel")
		caller := r.admin(tn, "caller")
		tok := r.adminToken(tn, caller)
		resp := call(t, r.ts, http.MethodDelete, r.memberPath(tn, target), tok, "")
		var out map[string]any
		decode(t, resp, &out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("a tenant administrator's DELETE while they remain: %d %v, want 200", resp.StatusCode, out)
		}

		if _, ok, err := r.store.MembershipOf(context.Background(), target.identityID, tn.ID); err != nil || ok {
			t.Fatalf("the removed seat: ok %v err %v, want gone", ok, err)
		}

		r.stillAdmin(tn, caller)
	})

	t.Run("tenant administrator who could not sign in", func(t *testing.T) {
		tn, target := r.soleAdmin("tasign")
		caller := r.admin(tn, "signed")
		if _, err := r.db.ExecContext(context.Background(),
			`UPDATE statefs_membership SET sponsor_id = $1, sponsor_signin = true WHERE id = $2`,
			target.membershipID, caller.membershipID); err != nil {
			t.Fatal(err)
		}

		tok := r.adminToken(tn, caller)
		resp := call(t, r.ts, http.MethodDelete, r.memberPath(tn, target), tok, "")
		r.wantLastAdmin(resp, "a tenant administrator whose seat has sponsor_signin")
		r.stillAdmin(tn, target)
		r.stillAdmin(tn, caller)
	})
}

// lastAdminRig is one API server on the test Postgres.
type lastAdminRig struct {
	t     *testing.T
	ts    *httptest.Server
	store *postgres.Store
	db    *sql.DB
	mint  *auth.JWT
	run   string
}

type lastAdminSeat struct {
	identityID, membershipID, username string
}

func newLastAdminRig(t *testing.T) *lastAdminRig {
	t.Helper()
	dsn := os.Getenv("TEST_PG_DSN")
	if dsn == "" {
		t.Skip("TEST_PG_DSN not set")
	}

	ctx := context.Background()
	store, err := postgres.New(ctx, dsn, postgres.Options{})
	if err != nil || store.Ping(ctx) != nil {
		t.Fatal("TEST_PG_DSN is set, but the database does not answer")
	}

	t.Cleanup(func() { _ = store.Close() })
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = db.Close() })
	router := cluster.NewRouter(store, store, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, store, store, "op-token", discard())
	mint := auth.NewJWT([]byte("last-admin-test"), nil)
	srv.WithAuth(auth.Chain{mint}, mint, 0)
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}

	srv.WithIdentity(store, signer, 0)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &lastAdminRig{t: t, ts: ts, store: store, db: db, mint: mint, run: fmt.Sprintf("%d", time.Now().UnixNano())}
}

func (r *lastAdminRig) soleAdmin(prefix string) (postgres.Tenant, lastAdminSeat) {
	r.t.Helper()
	ctx := context.Background()
	slug := prefix + "-" + r.run
	tn, err := r.store.CreateTenant(ctx, slug, prefix, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	return tn, r.admin(tn, "admin")
}

func (r *lastAdminRig) admin(tn postgres.Tenant, name string) lastAdminSeat {
	r.t.Helper()
	ctx := context.Background()
	username := name + "-" + tn.Slug
	id, err := r.store.CreateIdentity(ctx, username, "person", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	m, err := r.store.AddMembership(ctx, id.ID, tn.ID, true, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	return lastAdminSeat{identityID: id.ID, membershipID: m.ID, username: id.Username}
}

func (r *lastAdminRig) adminToken(tn postgres.Tenant, s lastAdminSeat) string {
	r.t.Helper()
	tok, err := r.mint.Mint(auth.Identity{
		Username: s.username, IdentityID: s.identityID, Kind: "person",
		TenantSlug: tn.Slug, TenantID: tn.ID, MembershipID: s.membershipID,
		IsAdmin: true, Caps: []string{auth.CapRead, auth.CapWrite, auth.CapManage},
	}.Claims(), time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}

	return tok
}

// applicationTenant seats an application, a tenant that application
// created, and one administrator the application created. The token is
// the application's.
func (r *lastAdminRig) applicationTenant(prefix string) (postgres.Tenant, lastAdminSeat, string) {
	r.t.Helper()
	ctx := context.Background()
	clusterTenant, ok, err := r.store.TenantBySlug(ctx, postgres.ClusterTenantSlug)
	if err != nil || !ok {
		r.t.Fatalf("cluster tenant: %v %v", ok, err)
	}

	app, err := r.store.CreateIdentity(ctx, prefix+"-app-"+r.run, "application", nil)
	if err != nil {
		r.t.Fatal(err)
	}

	appSeat, err := r.store.AddMembership(ctx, app.ID, clusterTenant.ID, false, nil)
	if err != nil {
		r.t.Fatal(err)
	}

	tn, err := r.store.CreateTenant(ctx, prefix+"-"+r.run, prefix, &appSeat.ID)
	if err != nil {
		r.t.Fatal(err)
	}

	username := prefix + "-admin-" + r.run
	person, err := r.store.CreateIdentity(ctx, username, "person", &app.ID)
	if err != nil {
		r.t.Fatal(err)
	}

	m, err := r.store.AddMembership(ctx, person.ID, tn.ID, true, &app.ID)
	if err != nil {
		r.t.Fatal(err)
	}

	tok, err := r.mint.Mint(auth.Identity{
		Username: app.Username, IdentityID: app.ID, Kind: "application",
		TenantSlug: postgres.ClusterTenantSlug, TenantID: clusterTenant.ID, MembershipID: appSeat.ID,
		Caps: []string{auth.ScopeMemberCreate},
	}.Claims(), time.Hour)
	if err != nil {
		r.t.Fatal(err)
	}

	return tn, lastAdminSeat{identityID: person.ID, membershipID: m.ID, username: person.Username}, tok
}

func (r *lastAdminRig) memberPath(tn postgres.Tenant, s lastAdminSeat) string {
	return "/api/v1/tenant/members/" + s.username + "?tenant=" + tn.Slug
}

func (r *lastAdminRig) wantLastAdmin(resp *http.Response, who string) {
	r.t.Helper()
	var out map[string]any
	decode(r.t, resp, &out)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || code(out) != "last_admin" {
		r.t.Fatalf("%s: %d %v, want 409 last_admin", who, resp.StatusCode, out)
	}
}

func (r *lastAdminRig) stillAdmin(tn postgres.Tenant, s lastAdminSeat) {
	r.t.Helper()
	m, ok, err := r.store.MembershipOf(context.Background(), s.identityID, tn.ID)
	if err != nil || !ok || !m.IsAdmin || m.RetiredAt != nil {
		r.t.Fatalf("%s after the refusal: %+v %v %v", s.username, m, ok, err)
	}
}
