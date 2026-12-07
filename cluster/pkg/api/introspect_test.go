package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/pkg/clustercred"
)

const (
	operatorToken = "operator-token"
	serviceToken  = "service-token"
)

// introspectRig is a directory with the env break-glass validator (a
// static user) and a JWT minter: the shape of an open dev rig, with the
// limited service credential the query service holds.
type introspectRig struct {
	ts     *httptest.Server
	minter *auth.JWT
	reg    *inmem.Registry
}

func newIntrospectRig(t *testing.T, withAuth bool) *introspectRig {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, operatorToken, discard())
	srv.Service = clustercred.NewStatic(serviceToken)

	minter := auth.NewJWT([]byte("introspect-secret"), nil)
	if withAuth {
		static := auth.NewStatic([]auth.StaticUser{{Username: "ops", Password: "pw", Claims: auth.Claims{"tenant": "acme"}}})
		srv.WithAuth(auth.Chain{static, minter}, minter, 0)
	}

	if err := reg.Register(context.Background(), cluster.Node{ID: "g1", BaseURL: "http://10.0.0.1:8876", Status: cluster.NodeActive, LastHeartbeat: time.Now()}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &introspectRig{ts: ts, minter: minter, reg: reg}
}

func (r *introspectRig) post(t *testing.T, path, token string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if s, ok := body.(string); ok {
		rd = strings.NewReader(s)
	} else if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}

	req, _ := http.NewRequest(http.MethodPost, r.ts.URL+path, rd)
	if token != "" {
		req.Header.Set(clustercred.Header, token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// TestIntrospect_ServiceGate: /auth/introspect answers only the operator
// or the limited service credential. Anyone else learns nothing, not even
// whether a token is live.
func TestIntrospect_ServiceGate(t *testing.T) {
	rig := newIntrospectRig(t, true)
	live, err := rig.minter.Mint(auth.Claims{"sub": "alice", "tenant": "acme"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	for name, tok := range map[string]string{"no credential": "", "wrong credential": "guess"} {
		code, out := rig.post(t, "/auth/introspect", tok, map[string]string{"token": live})
		if code != http.StatusUnauthorized || out["active"] != nil {
			t.Fatalf("%s: HTTP %d %v", name, code, out)
		}
	}

	for name, tok := range map[string]string{"operator": operatorToken, "service": serviceToken} {
		code, out := rig.post(t, "/auth/introspect", tok, map[string]string{"token": live})
		claims, _ := out["claims"].(map[string]any)
		if code != http.StatusOK || out["active"] != true || claims["sub"] != "alice" || claims["tenant"] != "acme" {
			t.Fatalf("%s: HTTP %d %v", name, code, out)
		}
	}
}

// TestIntrospect_InactiveTokens: a forged, expired or malformed bearer is
// answered active:false with no claims (never an error a caller might
// mistake for "try again"); a request with no token is a 400.
func TestIntrospect_InactiveTokens(t *testing.T) {
	rig := newIntrospectRig(t, true)
	expired, _ := auth.NewJWT([]byte("introspect-secret"), func() time.Time { return time.Now().Add(-time.Hour) }).
		Mint(auth.Claims{"sub": "alice"}, time.Minute)
	forged, _ := auth.NewJWT([]byte("another-secret"), nil).Mint(auth.Claims{"sub": "alice"}, time.Minute)

	for name, tok := range map[string]string{"expired": expired, "forged": forged, "not a jwt": "a.b", "password form": "ops:wrong"} {
		code, out := rig.post(t, "/auth/introspect", serviceToken, map[string]string{"token": tok})
		if code != http.StatusOK || out["active"] != false || out["claims"] != nil {
			t.Fatalf("%s: HTTP %d %v", name, code, out)
		}
	}

	for name, body := range map[string]any{"empty token": map[string]string{"token": ""}, "not json": "{token"} {
		if code, _ := rig.post(t, "/auth/introspect", serviceToken, body); code != http.StatusBadRequest {
			t.Fatalf("%s: HTTP %d, want 400", name, code)
		}
	}

	off := newIntrospectRig(t, false)
	if code, _ := off.post(t, "/auth/introspect", serviceToken, map[string]string{"token": "x"}); code != http.StatusServiceUnavailable {
		t.Fatalf("auth disabled: HTTP %d, want 503", code)
	}
}

// TestServiceToken_NeverReachesTheOperatorPlane: the query service holds
// the service credential so a compromised query pod cannot evict or
// cordon nodes. The operator token can; the service token is refused and
// the node is unchanged.
func TestServiceToken_NeverReachesTheOperatorPlane(t *testing.T) {
	rig := newIntrospectRig(t, true)
	ctx := context.Background()

	for _, path := range []string{"/api/v1/cluster/nodes/g1/cordon", "/api/v1/cluster/nodes/g1/uncordon"} {
		if code, _ := rig.post(t, path, serviceToken, nil); code != http.StatusUnauthorized {
			t.Fatalf("service token on %s: HTTP %d, want 401", path, code)
		}
	}

	if n, _, _ := rig.reg.Get(ctx, "g1"); n.Status != cluster.NodeActive {
		t.Fatalf("a refused cordon changed the node to %s", n.Status)
	}

	if code, out := rig.post(t, "/api/v1/cluster/nodes/g1/cordon", operatorToken, nil); code != http.StatusOK || out["status"] != "cordoned" {
		t.Fatalf("operator cordon: HTTP %d %v", code, out)
	}

	if n, _, _ := rig.reg.Get(ctx, "g1"); n.Status != cluster.NodeDraining {
		t.Fatalf("cordon left the node %s", n.Status)
	}

	if code, out := rig.post(t, "/api/v1/cluster/nodes/g1/uncordon", operatorToken, nil); code != http.StatusOK || out["status"] != "uncordoned" {
		t.Fatalf("operator uncordon: HTTP %d %v", code, out)
	}

	if n, _, _ := rig.reg.Get(ctx, "g1"); n.Status != cluster.NodeActive {
		t.Fatalf("uncordon left the node %s", n.Status)
	}

	if code, _ := rig.post(t, "/api/v1/cluster/nodes/nobody/cordon", operatorToken, nil); code != http.StatusNotFound {
		t.Fatalf("cordon of an unknown node: HTTP %d, want 404", code)
	}

	// A bearer with no cluster seat is refused the operator plane too.
	tok, _ := rig.minter.Mint(auth.Claims{"sub": "alice", "tenant": "acme"}, time.Minute)
	req, _ := http.NewRequest(http.MethodPost, rig.ts.URL+"/api/v1/cluster/nodes/g1/cordon", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("tenant bearer on the operator plane: HTTP %d, want 401", resp.StatusCode)
	}
}

// TestLogin_BreakGlass: with no identity store, /auth/login exchanges the
// env break-glass credential for an acting token with the default TTL;
// the token it mints introspects as its user. A wrong password is 401 and
// mints nothing; with auth off the route is 503.
func TestLogin_BreakGlass(t *testing.T) {
	rig := newIntrospectRig(t, true)

	code, out := rig.post(t, "/auth/login", "", map[string]string{"username": "ops", "password": "pw"})
	if code != http.StatusOK || out["token"] == nil {
		t.Fatalf("login: HTTP %d %v", code, out)
	}

	if ttl, _ := out["expires_in"].(float64); time.Duration(ttl)*time.Second != api.ActingTokenTTL {
		t.Fatalf("expires_in %v, want the acting-token TTL %v", out["expires_in"], api.ActingTokenTTL)
	}

	_, in := rig.post(t, "/auth/introspect", serviceToken, map[string]any{"token": out["token"]})
	claims, _ := in["claims"].(map[string]any)
	if in["active"] != true || claims["sub"] != "ops" || claims["tenant"] != "acme" {
		t.Fatalf("the minted token introspects as %v", in)
	}

	if code, out := rig.post(t, "/auth/login", "", map[string]string{"username": "ops", "password": "nope"}); code != http.StatusUnauthorized || out["token"] != nil {
		t.Fatalf("wrong password: HTTP %d %v", code, out)
	}

	if code, _ := rig.post(t, "/auth/login", "", "username=ops"); code != http.StatusBadRequest {
		t.Fatalf("form body: HTTP %d, want 400", code)
	}

	off := newIntrospectRig(t, false)
	if code, _ := off.post(t, "/auth/login", "", map[string]string{"username": "ops", "password": "pw"}); code != http.StatusServiceUnavailable {
		t.Fatalf("auth disabled: HTTP %d, want 503", code)
	}
}
