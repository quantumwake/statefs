// routeticket_test.go pins RFC-0027 §6.3.1/I-6: the stream proxy holds no
// credential of its own, so the route answers a request that carries a
// grant ticket verifying for THAT namespace and read — under the member's
// own check (signature, exp, MAC over the request, replay) — and nothing
// else: another namespace's ticket, an expired one, a bare unsigned one
// or a write-only one fall through to the bearer rules and are refused.
package api_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/quantumwake/statefs/cluster/pkg/api"
	"github.com/quantumwake/statefs/cluster/pkg/auth"
	"github.com/quantumwake/statefs/cluster/pkg/cluster"
	"github.com/quantumwake/statefs/cluster/pkg/inmem"
	"github.com/quantumwake/statefs/cluster/pkg/vault"
	"github.com/quantumwake/statefs/pkg/ticket"
)

// ticketRouteHarness is tenantWallHarness handing back the directory's own
// ticket signer, so a test can mint exactly what /auth/ticket would.
func ticketRouteHarness(t *testing.T) (*httptest.Server, vault.KeySigner) {
	t.Helper()
	dir := inmem.NewDirectory()
	reg := inmem.NewRegistry()
	router := cluster.NewRouter(dir, reg, cluster.NewConsistentHash(0), discard())
	srv := api.New(router, reg, dir, "op-token", discard())
	srv.AllowPrivateNodes = true
	srv.Read = clustercredStatic("read-token")
	minter := auth.NewJWT([]byte("test-secret"), nil)
	srv.WithAuth(auth.Chain{minter}, minter, 0)
	instances := &fakeInstances{byGroup: map[string][]cluster.Instance{}, terms: map[string][]cluster.TermRecord{}}
	instances.primary = map[string]cluster.Instance{"g": leakyPrimary()}
	srv.WithInstances(instances)
	ids := newFakeIdentity()
	ids.owners["mine"] = [2]string{"t-a", ""}
	signer, err := vault.GenerateStaticEd25519()
	if err != nil {
		t.Fatal(err)
	}
	srv.WithIdentity(ids, signer, 0)
	if err := reg.Register(context.Background(), cluster.Node{ID: "g", BaseURL: "http://g:1", Status: cluster.NodeActive}); err != nil {
		t.Fatal(err)
	}
	if _, err := dir.Pin(context.Background(), "mine", "g"); err != nil {
		t.Fatal(err)
	}
	srv.ChosenIDs = api.ChosenIDsAny
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, signer
}

func TestRouteAnswer_AcceptsAGrantTicketForThatNamespace(t *testing.T) {
	ts, harnessSigner := ticketRouteHarness(t)
	mint := func(namespace string, verbs []string, ttl time.Duration) string {
		t.Helper()
		raw, err := ticket.MintSigned(context.Background(), harnessSigner, ticket.Payload{Sub: "alice", User: "u-alice", Tenant: "t-a", Namespace: namespace, Verbs: verbs, Exp: time.Now().Add(ttl).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	get := func(namespace, raw string, sign bool) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/cluster/route/"+namespace, nil)
		if raw != "" {
			if sign {
				if err := ticket.SignRequest(req, raw, nil, time.Now()); err != nil {
					t.Fatal(err)
				}
			} else {
				req.Header.Set(ticket.HeaderTicket, raw)
			}
		}
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(body)
	}

	if code, body := get("mine", mint("mine", []string{ticket.VerbRead}, time.Minute), true); code != http.StatusOK {
		t.Fatalf("a read ticket for mine, signed: %d %s, want 200", code, body)
	}
	if code, _ := get("mine", mint("other", []string{ticket.VerbRead}, time.Minute), true); code != http.StatusUnauthorized {
		t.Fatalf("a ticket for another namespace: %d, want 401", code)
	}
	if code, _ := get("mine", mint("mine", []string{ticket.VerbRead}, -2*time.Minute), true); code != http.StatusUnauthorized {
		t.Fatalf("an expired ticket: %d, want 401", code)
	}
	if code, _ := get("mine", mint("mine", []string{ticket.VerbWrite}, time.Minute), true); code != http.StatusUnauthorized {
		t.Fatalf("a write-only ticket: %d, want 401", code)
	}
	if code, _ := get("mine", mint("mine", []string{ticket.VerbRead}, time.Minute), false); code != http.StatusUnauthorized {
		t.Fatalf("a bare ticket header with no MAC: %d, want 401", code)
	}
	if code, _ := get("mine", "", false); code != http.StatusUnauthorized {
		t.Fatalf("no credential at all: %d, want 401", code)
	}
}
